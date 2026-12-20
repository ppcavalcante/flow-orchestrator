package workflow

// SQLiteStore — a decomposed, row-based WorkflowStore backed by pure-Go
// modernc.org/sqlite (M15 ph66). Unlike the FB/JSON stores (whole-workflow blob per
// file), the durable unit here is a ROW: one row per workflow + one row per node +
// typed data/waits rows. This structurally removes the M14 deep-durable O(N²)
// re-serialization tail (per-node incremental UPSERT lands in ph67) and unlocks
// indexed visibility (ph69). ph66 scope: the FULL decomposed Save (all rows) + Load
// (reassemble a byte-identical WorkflowData) implementing the frozen base interface.
//
// FIDELITY CONTRACT: SQLiteStore.Load reconstructs a WorkflowData whose Snapshot() is
// byte-identical to the same WorkflowData through the FB/JSON path. To achieve that it
// mirrors the FB store's type-collapse EXACTLY: int/int32/int64 → int64; float32/
// float64 → float64; bool → bool; string + complex → the JSON/string form. int64 rides
// an INTEGER-affinity column (the spike-proven byte-safe path; never a float scan
// destination — the type-affinity landmine).
//
// Durability: ph66 uses a safe default (synchronous=FULL + WAL). The Strict/Batched
// mode knob + Syncer floor are ph68. Single-writer connection + busy_timeout (SQLite
// is single-writer even in WAL). NOT multi-process-safe (the Locker is in-process).

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver (CGO_ENABLED=0)
)

// sqliteSchema is the decomposed schema. workflows: one row per run (the run-level
// scalars). nodes: one row per node (status + output). data_kv: typed data entries
// (kind discriminates the Go type for faithful reconstruction). waits: durable timer
// fireAt per parked node (M10). All FK-scoped by workflow_id.
const sqliteSchema = `
CREATE TABLE IF NOT EXISTS workflows (
    id            TEXT PRIMARY KEY,
    rolling_back  INTEGER NOT NULL DEFAULT 0,
    trigger_cause INTEGER NOT NULL DEFAULT 0,
    updated_at    INTEGER NOT NULL DEFAULT 0,
    saga_debt     INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS nodes (
    workflow_id TEXT NOT NULL,
    node_name   TEXT NOT NULL,
    status      TEXT NOT NULL,     -- NodeStatus string ("pending"/…); '' = output-only node (no status entry), NOT persisted as a status
    output      TEXT,
    has_output  INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (workflow_id, node_name)
);
CREATE TABLE IF NOT EXISTS data_kv (
    workflow_id TEXT NOT NULL,
    key         TEXT NOT NULL,
    kind        INTEGER NOT NULL,  -- kvInt | kvBool | kvFloat | kvString
    i_val       INTEGER,           -- INTEGER-affinity: int64 byte-safe
    f_val       REAL,
    s_val       TEXT,
    PRIMARY KEY (workflow_id, key)
);
CREATE TABLE IF NOT EXISTS waits (
    workflow_id TEXT NOT NULL,
    node_name   TEXT NOT NULL,
    fire_at     INTEGER NOT NULL,  -- absolute unix-nanos int64, INTEGER-affinity
    PRIMARY KEY (workflow_id, node_name)
);
-- ph70 visibility indexes (WorkflowQuery, SQL-05). Additive (no data change). Only the two
-- indexes the interface's queries ACTUALLY use are created (EXPLAIN-verified — ph70-F1):
--   idx_nodes_status      → ListByNodeStatus (WHERE status=?, covering for DISTINCT workflow_id)
--   idx_workflows_rolling_back → ListRollingBack (WHERE rolling_back=1)
-- The since/updated_at filter rides these + the workflows PK (a residual on the fetched row),
-- so NO updated_at index is created — it would be pure write-amplification on the durable path
-- for zero read benefit (YAGNI; re-add if a bare WHERE-updated_at>=? query ever lands).
-- CREATE INDEX IF NOT EXISTS is idempotent, so an existing (ph66-69) DB gains these on the next
-- open — a ONE-TIME synchronous build proportional to the existing nodes rows (O(N log N) under
-- a write lock; safe under the single-process modernc driver), then free on every later open.
CREATE INDEX IF NOT EXISTS idx_nodes_status ON nodes(status, workflow_id);
CREATE INDEX IF NOT EXISTS idx_workflows_rolling_back ON workflows(rolling_back);
-- M16 (ph74) durable lease row for cross-process competing consumers (DEC-M16-D2). One row per
-- CLAIMED workflow: owner_id = the claiming process's opaque identity; expiry = wall-clock lease
-- deadline (a LIVENESS heuristic — decides WHEN re-claim is offered, NEVER safety, DEC-M16-D3);
-- fencing_token = the monotonic, DB-issued SAFETY arbiter (decides WHOSE write wins). Additive
-- (new table, no migration); empty + unused in single-process mode. The fencing CAS re-reads
-- fencing_token inside the checkpoint IMMEDIATE txn and rejects a stale-token write.
-- M26 R3: one row the Batched durability barrier rewrites with synchronous=FULL (fullSyncBarrierLocked).
CREATE TABLE IF NOT EXISTS durability_barrier (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    n  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS leases (
    workflow_id   TEXT PRIMARY KEY,
    owner_id      TEXT NOT NULL,
    expiry        INTEGER NOT NULL,  -- unix-nanos lease deadline; liveness heuristic, NOT safety
    fencing_token INTEGER NOT NULL,  -- monotonic DB-issued token; the SOLE safety arbiter (DEC-M16-D3)
    lease_rev     INTEGER NOT NULL DEFAULT 0 -- M26: bumped by EVERY write of this engine (pre-M26 writers leave it unchanged; see leaseFenceSchema)
);
-- M17 (ph80) durable WORK QUEUE for Tier-1 dispatch (DF-1). One row per submitted workflow; a pool
-- worker ClaimNext()s the oldest pending row of a matching type, rides the M16 fencing CAS on the
-- leases table (orthogonal — this table never touches the fencing arbiter), and drives it. Additive/
-- opt-in; empty + unused unless Enqueue/ClaimNext are called. The state lifecycle is pending ->
-- claimed -> (done | failed | cancelled); terminal rows are NEVER re-claimed (the C2 reclaim guard).
CREATE TABLE IF NOT EXISTS work_queue (
    workflow_id     TEXT PRIMARY KEY,       -- shares the workflows/leases id space (one queue entry per run)
    type            TEXT NOT NULL,          -- caller's dispatch type (the ClaimNext typeFilter key)
    input           BLOB,                   -- opaque caller payload, nullable
    enqueued_at     INTEGER NOT NULL,       -- unix-nanos submit time; the FIFO ordering key
    state           TEXT NOT NULL,          -- pending | claimed | done | failed | cancelled
    attempts        INTEGER NOT NULL DEFAULT 0, -- bumped on each ClaimNext claim
    updated_at      INTEGER NOT NULL,       -- unix-nanos of the last state transition
    wq_rev          INTEGER NOT NULL DEFAULT 0, -- M26: bumped by every state change of this engine (see leaseFenceSchema)
    cancel_requested INTEGER,               -- M18 ph87: unix-nanos of an operator cancel request; NULL = not requested.
                                            -- The durable INTENT that splits operator-cancel (terminalize cancelled)
                                            -- from AF1 drain/crash (leave claimed). Additive/nullable — no FB change.
    parent_id       TEXT,                   -- M19 ph94: the PARENT workflow's mailbox address for a sub-workflow child
    parent_signal   TEXT,                   -- (parent_id = parent WorkflowID, parent_signal = completion-signal name).
                                            -- NULL = a plain M17 dispatch (no parent) → RunNext emits no completion signal.
                                            -- CONTROL-plane metadata (alongside cancel_requested/state) — the child's input
                                            -- BLOB structurally cannot reach it, so attacker input can never forge the
                                            -- completion target (DEC-P94-PARENT-ADDRESS-COLUMN, defense-by-construction).
                                            -- Additive/nullable, engine-set at EnqueueSubWorkflow. Orthogonal to the M16
                                            -- fencing arbiter (leases table) — never touches the fencing CAS.
    depth           INTEGER NOT NULL DEFAULT 0, -- M19 ph95: sub-workflow NESTING depth (the COMP-CLOSE DoS ceiling).
                                            -- ENGINE-SET at EnqueueSubWorkflow (parent_depth+1), NEVER user-supplied —
                                            -- same defense-by-construction as parent_id: a user cannot forge a low depth
                                            -- to bypass the ceiling. A plain M17 Enqueue is depth 0 (the DEFAULT). RunNext
                                            -- projects it back into the child drive-stack so a type-ref chain is bounded
                                            -- across the dispatch (F-P94-04). NOT NULL DEFAULT 0 → a legit row is never NULL;
                                            -- the read path treats a NULL as corruption (fail-safe refuse, DEC-P95-DEPTH-DEFENSIVE-READ).
    parked          INTEGER                 -- M20 ph98: NULL = a running (or plain-pending->claimed) row; non-NULL (unix-nanos
                                            -- of the park) = the row is claimed BUT parked (a dispatched sub-workflow child
                                            -- that returned ErrSuspended, DEC-P98-PARKED-COLUMN). The state string stays
                                            -- 'claimed' (M18 read-model + dispatch state machine untouched by construction);
                                            -- this nullable discriminator is the ONLY split. The concurrency cap counts
                                            -- running slots as state='claimed' AND parked IS NULL -- a parked child is NOT a
                                            -- slot (so K parked parents awaiting a capped child never deadlock the cap).
                                            -- SET at the runNext park path; CLEARED on the reclaim/re-claim flip (running again).
    owner_host      TEXT                    -- M25 §14.B2: DESIGNATED-HOST binding for a host-local run. NULL =
                                            -- generic (any worker's ClaimNext may claim/reclaim it — unchanged M17).
                                            -- Non-NULL = HOST-BOUND: the generic ClaimNext scan EXCLUDES it
                                            -- (owner_host IS NULL), so a generic worker can never steal it, and ONLY
                                            -- ClaimNextForHost(host=owner_host) may claim OR reclaim it — so a dead
                                            -- host's work is never silently executed elsewhere and keeps its durable
                                            -- identity. Set atomically at EnqueueForHost (admission == enqueue, no
                                            -- theft window). Additive/nullable; orthogonal to the fencing arbiter.
    business_key    BLOB                    -- M26 R1: the run's exclusion key (NULL = unkeyed). At most one
                                            -- NON-TERMINAL row per key (idx_wq_active_business_key, created with
                                            -- the require-key triggers in admissionSchema after the ALTERs below).
);
-- PARTIAL index over ONLY claimable rows: the ClaimNext scan (WHERE state='pending' [AND type IN …]
-- ORDER BY enqueued_at) is fully index-covered, and terminal rows never bloat it.
CREATE INDEX IF NOT EXISTS idx_wq_claimable ON work_queue(type, enqueued_at) WHERE state='pending';
-- M19 (ph93) durable SIGNAL MAILBOX for the SignalStore interface (M10 signals: approvals,
-- wait-for-signal, ph92 sub-workflow completion). One row per un-acked signal per workflow.
-- SEPARATE from the WorkflowData snapshot tables (nodes/data_kv) — mailbox-outside-snapshot
-- (MH37-1): a Save/checkpoint rewrites the snapshot rows, never this table, so a delivered
-- signal can NEVER be clobbered by a concurrent checkpoint. NO FK to workflows: a signal may
-- be delivered before the instance exists (early-signal buffering, topology-independent
-- delivery). PRIMARY KEY (workflow_id, sig_id) gives BOTH the idempotent-by-id UNIQUE and the
-- ON CONFLICT target (a re-delivered sig_id is a no-op). Additive CREATE TABLE IF NOT EXISTS
-- (ph80/ph87 pattern) — an existing DB gains it on next open.
CREATE TABLE IF NOT EXISTS signals (
    workflow_id TEXT NOT NULL,
    sig_id      TEXT NOT NULL,
    name        TEXT NOT NULL,
    payload     TEXT,                  -- JSON-encoded (marshalSignalPayload); '' = nil payload. DeliverSignal
                                        -- always writes a non-NULL string, but the READ path (TakeSignals)
                                        -- scans via sql.NullString so a NULL from a corrupt DB / foreign
                                        -- writer decodes to nil, never bricking the read (F-P93-ADV-1). No
                                        -- NOT NULL constraint: it would give false confidence (constraints
                                        -- don't protect a corrupt DB — the read-path robustness is the defense).
    enqueued_at INTEGER NOT NULL,      -- unix-nanos delivery time (a tiebreak; sig_id is the primary sort)
    PRIMARY KEY (workflow_id, sig_id)  -- idempotent-by-id UNIQUE + the ON CONFLICT target; NO FK to workflows
);
-- M20 (ph100) durable SCHEDULES: a cron / interval / one-shot schedule that fires a run of target_type onto
-- the work_queue when next_fire_time passes. The FENCING for one-writer-per-schedule reuses the M16 leases
-- table (claimLocked keyed by "schedule:"+id) -- NO lease columns here (a second fencing scheme is barred,
-- DEC-P100-FENCE-PER-SCHEDULE). Additive CREATE TABLE IF NOT EXISTS (the ph80/ph87/ph93 pattern) -- an existing
-- M17/M19 DB gains it on next open, no data loss (DEC-P100-MIGRATION). All time columns are unix-nanos read
-- through the INJECTED lease clock (s.nowNanos, DEC-P100-CLOCK-SEAM) so a FakeClock drives the due-check.
CREATE TABLE IF NOT EXISTS schedules (
    id             TEXT PRIMARY KEY,       -- the caller's schedule id (idempotent re-register target, SCHED-05)
    kind           TEXT NOT NULL,          -- 'cron' | 'interval' | 'oneshot' (the fire-advance discriminator)
    spec           TEXT NOT NULL,          -- cron: the 5-field spec; interval: the period in nanos (as text); oneshot: ''
    target_type    TEXT NOT NULL,          -- the work_queue dispatch type the fire enqueues (RunNext resolves type->DAG)
    next_fire_time INTEGER NOT NULL,       -- unix-nanos of the next due slot; THE SAFETY ARBITER (poller cadence is liveness)
    missed_policy  TEXT NOT NULL,          -- always 'skip' (skip-to-next); reserved slot for a future catch-up policy (DEC-P100-MISSED-RUN; AUD-067 removed the WithCatchupOnce 'catchup' writer)
    paused         INTEGER NOT NULL DEFAULT 0, -- 0 = active, 1 = paused (a paused schedule never fires; SCHED-03)
    created_at     INTEGER NOT NULL,       -- unix-nanos (audit / tiebreak)
    updated_at     INTEGER NOT NULL,       -- unix-nanos of the last fire/lifecycle transition
    input          BLOB,                   -- JSON-object bytes seeded into each fired run (NULL = no input); copied verbatim to work_queue.input at fire (SCHED-INPUT)
    business_key   BLOB                    -- M26 R1: each fired run's business key (NULL = unkeyed); a fire JOINS the key's active run
);
-- CLAIMABLE index: the poller scans active, non-paused, due rows oldest-fire-first.
CREATE INDEX IF NOT EXISTS idx_sched_due ON schedules(next_fire_time) WHERE paused=0;`

// data_kv.kind discriminators — mirror the FB store's typed vectors so Load
// reconstructs the SAME Go type the FB path yields (byte-identical Snapshot).
const (
	kvInt    = 0 // int/int32/int64 → int64
	kvBool   = 1 // bool
	kvFloat  = 2 // float32/float64 → float64
	kvString = 3 // string + complex(JSON) → string
)

// SQLiteStore is a decomposed row-based WorkflowStore (M15). It holds a single-writer
// *sql.DB. Construct with NewSQLiteStore.
//
// shadow (ph67) carries, per workflow, the last-COMMITTED encoded row-set so that
// SaveCheckpoint can diff the incoming snapshot and UPSERT/DELETE only what changed —
// O(Δ) per level, not O(nodes) (the M14 O(N²) fix). It is a durability-neutral CACHE:
// it is rebuilt from the durable journal on Load/reopen, and updated only AFTER a
// successful COMMIT, so a crash mid-checkpoint leaves both the DB and the shadow at the
// pre-crash committed frontier. Guarded by mu (the *sql.DB already serializes writes via
// SetMaxOpenConns(1); mu additionally guards the shadow map against a concurrent Load).
type SQLiteStore struct {
	familyHandle    string
	familyPins      map[string]*familyPin // live local epochs, under mu, allocated only on first pin
	pruneHook       func(bool)            // test only, called before and after the family commit
	retention       bool                  // immutable for this handle
	unlockRetention func()
	db              *sql.DB
	path            string
	mu              sync.Mutex
	bounds          deferralBounds // M26 R4b-3c: this handle's monotonic deadlines of durable deferrals (own mutex)
	// M26 R4d-2b: the timed-park maintenance cursor (rotating, with wraparound) and a test-only monotonic clock.
	// Guarded by mu.
	repairCursor string
	monoForTest  func() time.Time
	guardEvery   time.Duration // M26 R5a-1: the lease guard's renewal interval (0 = no guard)
	shadow       map[string]*shadowState
	// shadowRev[id]: the journal revision shadow[id] reflects. A checkpoint diffs against the shadow only while the
	// journal is still at that revision (checked under its write lock); otherwise another handle wrote, and the shadow
	// is rebuilt from the rows. Guarded by mu.
	shadowRev map[string]int64
	// ph68 durability: dur is the resolved mode; ckptCount tracks per-workflow checkpoint
	// count so Batched(K) forces a durable wal_checkpoint(TRUNCATE) every Kth SaveCheckpoint
	// (bounding a power-loss to ≤K un-checkpointed levels). Both guarded by mu.
	dur       sqliteDurability
	ckptCount map[string]uint
	// barrierOwed: a Batched durability barrier was attempted and has not been confirmed since; the next commit on
	// this handle pays it before writing (barrierBeforeCommitLocked). Guarded by mu.
	barrierOwed bool
	// barrierGen[id]: the claim generation under which this handle last passed a takeover baseline barrier for id
	// (barrierBeforeCommitLocked). Guarded by mu.
	barrierGen map[string]string
	// ownRev[id]: id's journal revision as this handle last left it (its own commit, or the revision its baseline
	// barrier covered). A different revision before a checkpoint means another handle wrote since: the checkpoint
	// then passes a new baseline, so commits of several handles never add up beyond K unconfirmed. Guarded by mu.
	ownRev map[string]int64
	// M16 (ph74): tokenState[workflowID] = the fencing token this PROCESS's claim holds for a
	// workflow (0 = no claim). Set by Claim, cleared by Release; read inside the checkpoint
	// IMMEDIATE txn to CAS against leases.fencing_token. Race-free WITHOUT a per-token lock
	// because the executor's Locker (workflow.go:215) already serializes all in-process drives
	// of one WorkflowID across the whole load→run→checkpoint span — so there is never an
	// in-process concurrent writer on the same workflow's token (the M15 shadow TOCTOU class,
	// ph67, does not apply). Still guarded by mu (uniform with shadow/ckptCount). Empty +
	// unused when mp=false (the CAS is mp-gated), so the single-process path is untouched.
	tokenState map[string]FencingToken
	// claimSeqs (M26 R6): the receipt sequence of this handle's current queue claim per workflow (mu).
	claimSeqs map[string]uint64
	// settleFaultForTest (tests only) runs at "begin" (before the settlement transaction) and may inject a settlement
	// fault at "commit" (the write fails; rolled back) or "ack" (committed, but the reply is lost). Set before use.
	settleFaultForTest func(stage string) error
	// M16 (ph75): clock + leaseTTL govern the LEASE liveness only (Claim/Renew expiry +
	// renew-on-checkpoint). Default clock = SystemClock; tests inject a FakeClock to make
	// lease-lapse deterministic. DEC-M16-D3: expiry is a LIVENESS heuristic read through the
	// clock; the fencing TOKEN is the sole SAFETY arbiter and NEVER reads the clock, so a clock
	// skew/fake can never cause a safety violation. The store's updated_at writes stay on
	// unixNanoNow() (hot/fidelity path — det-tax + FB-fidelity untouched).
	clock    Clock
	leaseTTL time.Duration
	// M18 (ph86): the optional dispatch-metrics hook (OBS-MET). nil = zero-cost — every increment site is
	// a single `if s.metrics != nil` nil check; no counter/alloc/bridge when unset. Opt-in via
	// WithDispatchMetrics. Distinct from the M14 per-workflow metrics (Workflow.MetricsConfig), untouched.
	metrics *DispatchMetrics
	// M20 (ph98): the concurrency caps (CAP-01..05). IMMUTABLE — resolved from WithCaps at construction and
	// never mutated → ClaimNext reads it inside its BEGIN IMMEDIATE txn with no new lock. Zero-value (unset)
	// ⇒ isUnbounded() ⇒ the cap gate is skipped ⇒ the M17 claim path is byte-behavior-unchanged (CAP-05).
	caps Caps
}

// NewSQLiteStore opens (creating if absent) a SQLite DB at path and ensures the
// decomposed schema. Single-writer connection (SetMaxOpenConns(1)) + busy_timeout.
// Durability defaults to Strict (synchronous=FULL + fullfsync=1, power-loss-durable per
// checkpoint); pass WithSQLiteDurability(SQLiteBatched(k)) to opt into group-commit (ph68).
//
// path is a file path, optionally with SQLite URI query options (for example "jobs.db?cache=private" or
// "file:jobs.db?mode=rwc"). It may not carry _pragma options (ErrValidation): the store sets busy_timeout,
// synchronous and fullfsync itself on every connection, and switches the database to WAL once, after its
// engine-feature check. With WithMultiProcess, a _txlock option other than "immediate" is refused too.
func NewSQLiteStore(path string, opts ...SQLiteOption) (*SQLiteStore, error) {
	return openRetentionStore(path, false, opts...)
}

func openRetentionStore(path string, exclusive bool, opts ...SQLiteOption) (result *SQLiteStore, openErr error) {
	ctx := context.Background()
	dur := defaultDurability()
	for _, opt := range opts {
		opt(&dur)
	}
	guardEvery, err := resolveLeaseGuard(dur) // before anything is created on disk
	if err != nil {
		return nil, err
	}
	//nolint:gosec // G703: `path` is the caller's own store-construction DB path (trusted
	// construction input, not request-derived); the interprocedural taint tracker anchors here
	// via openSQLiteDB(path,...), but no external data reaches the filesystem/DSN.
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("failed to create directory: %w", err)
	}
	// M16 C1: multi-process mode opens with _txlock=immediate so every BeginTx acquires the
	// write lock UP FRONT. M15's default DEFERRED txns let two OS-process writers both BEGIN
	// then deadlock on lock upgrade (proven in the ph73 spike); IMMEDIATE serializes them.
	// Connection-local pragmas apply to every physical connection in both modes.
	db, err := openSQLiteDB(path, dur)
	if err != nil {
		return nil, fmt.Errorf("%w: open sqlite: %w", ErrIO, err)
	}
	// SQLite is single-writer even in WAL; one connection serializes writes and
	// avoids "database is locked" under the in-process lease.
	db.SetMaxOpenConns(1)
	// busy_timeout first, then the durability-mode pragmas (journal_mode/synchronous/
	// fullfsync). No FOREIGN KEY is declared — child-row cleanup is manual-by-design in
	// Save's clean-overwrite loop + Delete — so foreign_keys is intentionally NOT set.
	// M26: the engine-feature gate runs right after busy_timeout and BEFORE the persistent WAL change and any DDL —
	// a binary that will refuse this store must not first change anything in it (journal_mode=WAL is persistent).
	if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout=5000"); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: pragma busy_timeout: %w", ErrIO, err)
	}
	unlock, err := retentionBarrier(ctx, db, exclusive)
	if err != nil {
		_ = db.Close() //nolint:errcheck // failed open
		return nil, err
	}
	defer func() {
		if result == nil && unlock != nil {
			unlock()
		}
	}()
	if err := checkEngineFeatures(ctx, db); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, err
	}
	for _, pragma := range dur.pragmas() {
		if _, err := db.ExecContext(ctx, pragma); err != nil {
			db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
			return nil, fmt.Errorf("%w: pragma %q: %w", ErrIO, pragma, err)
		}
	}
	if _, err := db.ExecContext(ctx, engineFeaturesSchema); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: engine features schema: %w", ErrIO, err)
	}
	if _, err := db.ExecContext(ctx, sqliteSchema); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: schema: %w", ErrIO, err)
	}
	if _, err := db.ExecContext(ctx, reservedLeaseIDSchema); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: reserved lease id schema: %w", ErrIO, err)
	}
	// M18 ph87: additive migration for the cancel_requested column. CREATE TABLE IF NOT EXISTS above
	// gives NEW DBs the column, but an existing v0.16 work_queue predates it — ADD it idempotently. SQLite
	// has no ADD COLUMN IF NOT EXISTS, so we run the ALTER and TOLERATE the "duplicate column name" error
	// (the column already exists = the desired state). Any OTHER error is a real schema fault, surfaced.
	if _, err := db.ExecContext(ctx, `ALTER TABLE work_queue ADD COLUMN cancel_requested INTEGER`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column name") {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: cancel_requested migration: %w", ErrIO, err)
	}
	// M26 R5: additive saga-debt column (same idempotent ADD COLUMN pattern; an existing row backfills to 0 = no debt).
	if _, err := db.ExecContext(ctx, `ALTER TABLE workflows ADD COLUMN saga_debt INTEGER NOT NULL DEFAULT 0`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column name") {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: saga_debt migration: %w", ErrIO, err)
	}
	// M19 ph94: additive parent-address columns for sub-workflow queue children (same ADD COLUMN
	// pattern — an existing DB gains them on next open; "duplicate column name" = already migrated).
	for _, col := range []string{"parent_id TEXT", "parent_signal TEXT"} {
		if _, err := db.ExecContext(ctx, "ALTER TABLE work_queue ADD COLUMN "+col); err != nil && //nolint:gosec // G202: col is a hardcoded literal, not user input
			!strings.Contains(err.Error(), "duplicate column name") {
			db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
			return nil, fmt.Errorf("%w: %s migration: %w", ErrIO, col, err)
		}
	}
	// M19 ph95: additive sub-workflow nesting-depth column (same idempotent ADD COLUMN pattern). NOT NULL
	// DEFAULT 0 is a valid SQLite ADD COLUMN (a constant default backfills existing rows to 0 — a pre-ph95
	// row is a top-level dispatch = depth 0, correct). Engine-set at EnqueueSubWorkflow; NEVER user input.
	if _, err := db.ExecContext(ctx, `ALTER TABLE work_queue ADD COLUMN depth INTEGER NOT NULL DEFAULT 0`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column name") {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: depth migration: %w", ErrIO, err)
	}
	// M20 ph98: additive nullable `parked` discriminator (same idempotent ADD COLUMN pattern). NULLABLE
	// with no default → an existing M19 row backfills to NULL = "running/not-parked", the correct default
	// (a pre-ph98 claimed row was never a parked child). Set at the runNext park path, cleared on re-claim.
	if _, err := db.ExecContext(ctx, `ALTER TABLE work_queue ADD COLUMN parked INTEGER`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column name") {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: parked migration: %w", ErrIO, err)
	}
	// SCHED-INPUT: additive nullable `input` column on schedules so a scheduled fire can carry parameters
	// (same idempotent ADD COLUMN pattern). NULLABLE with no default → an existing schedules row backfills to
	// NULL = "no input", which is exactly the prior behaviour (the fire enqueued a nil-input run).
	if _, err := db.ExecContext(ctx, `ALTER TABLE schedules ADD COLUMN input BLOB`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column name") {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: schedules input migration: %w", ErrIO, err)
	}
	// M25 §14.B2: additive nullable `owner_host` column on work_queue (same idempotent ADD COLUMN pattern).
	// NULLABLE with no default → an existing row backfills to NULL = "generic / not host-bound", exactly the
	// prior behaviour (any worker's ClaimNext could claim it). Set only at EnqueueForHost; the generic
	// ClaimNext scan gains `AND owner_host IS NULL`, which matches every pre-B2 row → byte-behavior-unchanged.
	if _, err := db.ExecContext(ctx, `ALTER TABLE work_queue ADD COLUMN owner_host TEXT`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column name") {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: owner_host migration: %w", ErrIO, err)
	}
	// M26 R1: additive nullable business_key columns (same idempotent ADD COLUMN pattern; NULL = unkeyed, the
	// prior behaviour), then the keyed-admission index/triggers/tables that reference them. (The engine-feature
	// gate already ran, before any DDL.)
	for _, m := range []string{"work_queue ADD COLUMN business_key BLOB", "schedules ADD COLUMN business_key BLOB",
		"leases ADD COLUMN lease_rev INTEGER NOT NULL DEFAULT 0",
		"work_queue ADD COLUMN wq_rev INTEGER NOT NULL DEFAULT 0",
		// M26 R8: a queued child's pinned definition version (NULL = unpinned), and the claim revision every
		// R8 claim bumps — trg_wq_pinned_claim refuses a claim of a pinned row that does not.
		"work_queue ADD COLUMN child_version TEXT", "work_queue ADD COLUMN claim_rev INTEGER NOT NULL DEFAULT 0"} {
		if _, err := db.ExecContext(ctx, "ALTER TABLE "+m); err != nil && //nolint:gosec // G202: m is a hardcoded literal
			!strings.Contains(err.Error(), "duplicate column name") {
			db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
			return nil, fmt.Errorf("%w: %s migration: %w", ErrIO, m, err)
		}
	}
	for _, m := range readyRunMigrations { // M26 R3d-2a
		if _, err := db.ExecContext(ctx, "ALTER TABLE "+m); err != nil && //nolint:gosec // G202: m is a hardcoded literal
			!strings.Contains(err.Error(), "duplicate column name") {
			db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
			return nil, fmt.Errorf("%w: %s migration: %w", ErrIO, m, err)
		}
	}
	for _, m := range attemptLedgerMigrations { // M26 R4a
		if _, err := db.ExecContext(ctx, "ALTER TABLE "+m); err != nil && //nolint:gosec // G202: m is a hardcoded literal
			!strings.Contains(err.Error(), "duplicate column name") {
			db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
			return nil, fmt.Errorf("%w: %s migration: %w", ErrIO, m, err)
		}
	}
	for _, m := range scheduleDecisionMigrations { // M26 R2
		if _, err := db.ExecContext(ctx, "ALTER TABLE "+m); err != nil && //nolint:gosec // G202: m is a hardcoded literal
			!strings.Contains(err.Error(), "duplicate column name") {
			db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
			return nil, fmt.Errorf("%w: %s migration: %w", ErrIO, m, err)
		}
	}
	if _, err := db.ExecContext(ctx, admissionSchema); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: admission schema: %w", ErrIO, err)
	}
	if _, err := db.ExecContext(ctx, leaseFenceSchema); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: lease fence schema: %w", ErrIO, err)
	}
	if _, err := db.ExecContext(ctx, journalRevSchema); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: journal revision schema: %w", ErrIO, err)
	}
	if _, err := db.ExecContext(ctx, dispatchReceiptSchema); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: dispatch receipt schema: %w", ErrIO, err)
	}
	if _, err := db.ExecContext(ctx, scheduleDecisionSchema); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: schedule decision schema: %w", ErrIO, err)
	}
	if _, err := db.ExecContext(ctx, childVersionSchema); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: child version schema: %w", ErrIO, err)
	}
	if _, err := db.ExecContext(ctx, rollbackGuardSchema); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: rollback guard schema: %w", ErrIO, err)
	}
	// M26 R3d-2a: LAST — the ready-run guards reference columns the migrations above add, and must see every other
	// trigger already installed.
	if _, err := db.ExecContext(ctx, readyRunSchema); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: ready run schema: %w", ErrIO, err)
	}
	if _, err := db.ExecContext(ctx, attemptLedgerDDL); err != nil { // M26 R4a: after the attempt_rev migration
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: attempt ledger schema: %w", ErrIO, err)
	}
	// M26 R4d: after ready_runs and attempt_runs exist (fresh databases) and on every open of an upgraded one.
	for _, m := range attemptQueueMigrations {
		if _, err := db.ExecContext(ctx, "ALTER TABLE "+m); err != nil && //nolint:gosec // G202: m is a hardcoded literal
			!strings.Contains(err.Error(), "duplicate column name") {
			db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
			return nil, fmt.Errorf("%w: %s migration: %w", ErrIO, m, err)
		}
	}
	if _, err := db.ExecContext(ctx, attemptQueueSchema); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on the error path
		return nil, fmt.Errorf("%w: attempt queue schema: %w", ErrIO, err)
	}
	if err := installDirectSchema(ctx, db); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on failed open
		return nil, fmt.Errorf("%w: direct drive schema: %w", ErrIO, err)
	}
	// M16 (ph75): resolve the lease-liveness clock + TTL (defaults when unset). Lease liveness only.
	clock := dur.clock
	if clock == nil {
		clock = SystemClock()
	}
	leaseTTL := dur.leaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultLeaseTTL
	}
	on, err := verifyRetention(ctx, db)
	if err != nil || (on && unlock == nil) {
		_ = db.Close() //nolint:errcheck // failed open
		if err == nil {
			err = fmt.Errorf("%w: missing retention barrier", ErrValidation)
		}
		return nil, err
	}
	var handle string
	if on {
		handle = rand.Text()
		familyHandles.Store(handle, struct{}{})
	}
	return &SQLiteStore{
		familyHandle: handle, retention: on, unlockRetention: unlock,
		db:         db,
		path:       path,
		shadow:     make(map[string]*shadowState),
		dur:        dur,
		ckptCount:  make(map[string]uint),
		barrierGen: make(map[string]string),
		ownRev:     make(map[string]int64),
		guardEvery: guardEvery,
		shadowRev:  make(map[string]int64),
		tokenState: make(map[string]FencingToken),
		claimSeqs:  make(map[string]uint64),
		clock:      clock,
		leaseTTL:   leaseTTL,
		metrics:    dur.dispatchMetrics,
		caps:       dur.caps, // M20 ph98: immutable cap config; zero-value ⇒ unbounded ⇒ M17 unchanged.
	}, nil
}

// Close releases the underlying DB. Not part of WorkflowStore; call at shutdown.
func (s *SQLiteStore) Close() error {
	err := s.db.Close()
	if s.retention {
		familyHandles.Delete(s.familyHandle)
	}
	if s.unlockRetention != nil {
		s.unlockRetention()
	}
	return err
}

// Save writes the FULL decomposed state of data in ONE transaction (crash-atomic
// level boundary — the spike-proven COMMIT atomicity). It replaces any prior state for
// this workflow (delete-then-insert within the txn) so a re-Save is a clean overwrite.
//
// ph67-F1: Save holds s.mu across its ENTIRE transaction (matching saveIncremental/Load),
// so the shadow-vs-DB frontier can never be read-then-mutated out from under a concurrent
// SaveCheckpoint. Uniform lock order (mu → DB conn) across every mutating path rules out
// both the coherence TOCTOU and any lock-inversion deadlock. The single DB conn already
// serializes the SQL, so mu adds ~zero contention.
func (s *SQLiteStore) Save(data *WorkflowData) error {
	if data != nil {
		if err := s.rawEntry(context.Background(), data.GetWorkflowID()); err != nil {
			return err
		}
	}
	return s.save(data, nil, driveFence{})
}

// saveBound is Save fenced by the claim f a drive is bound to (see driveFence).
func (s *SQLiteStore) saveBound(data *WorkflowData, f driveFence) error {
	return s.recheckFenceAfter(s.save(data, nil, f), f)
}

// journalRevision returns workflowID's journal revision (0 = never written); see journalRevSchema.
func (s *SQLiteStore) journalRevision(workflowID string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return readJournalRev(context.Background(), s.db, workflowID)
}

func readJournalRev(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, workflowID string) (int64, error) {
	var rev int64
	err := q.QueryRowContext(ctx, `SELECT rev FROM journal_revs WHERE workflow_id = ?`, workflowID).Scan(&rev)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, nil
	case err != nil:
		return 0, classifyTxErr("read journal revision", err)
	}
	return rev, nil
}

// saveIfIdentity is Save, but only if — inside the same transaction — the journal is still at revision `rev` (read
// before the drive loaded it) and no other owner holds it (M26 R8). It is how a drive binds or migrates a
// definition identity: another drive that wrote the journal meanwhile (bound, migrated or simply progressed it,
// claimed or not) makes it refuse with ErrDefinitionChanged, and a live claim by another owner with ErrFencedOut;
// nothing is written either way.
func (s *SQLiteStore) saveIfIdentity(data *WorkflowData, rev int64) error {
	return s.saveIfIdentityBound(data, rev, driveFence{})
}

// saveIfIdentityBound is saveIfIdentity fenced by the claim f a drive is bound to (see driveFence).
func (s *SQLiteStore) saveIfIdentityBound(data *WorkflowData, rev int64, f driveFence) error {
	id := data.GetWorkflowID()
	if err := s.rawEntry(context.Background(), id); err != nil {
		return err
	}
	return s.recheckFenceAfter(s.save(data, func(ctx context.Context, tx *sql.Tx) error {
		if s.dur.mp && s.fenceTokenLocked(id, f) == 0 {
			// checkFencingLocked does not fence a handle holding no claim; an identity write must not go around an owner.
			var owner string
			err := tx.QueryRowContext(ctx, `SELECT owner_id FROM leases WHERE workflow_id = ?`, id).Scan(&owner)
			switch {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return classifyTxErr("read lease owner", err)
			case owner != "":
				return fmt.Errorf("%w: workflow %q is claimed by %q; this handle holds no claim", ErrFencedOut, id, owner)
			}
		}
		current, err := readJournalRev(ctx, tx, id)
		if err != nil {
			return err
		}
		if current != rev {
			return fmt.Errorf("%w (%w): workflow %q, while this drive prepared its definition identity; nothing was written — re-drive it",
				ErrJournalChanged, ErrDefinitionChanged, id)
		}
		return nil
	}, f), f)
}

// save writes data in one transaction; precondition, if set, runs after the fencing check and may refuse it. Under
// Batched it starts over (retryForeignWrite) when another handle wrote between its revision read and its write lock.
func (s *SQLiteStore) save(data *WorkflowData, precondition func(context.Context, *sql.Tx) error, f driveFence) error {
	return retryForeignWrite(func() error { return s.saveOnce(data, precondition, f) })
}

func (s *SQLiteStore) saveOnce(data *WorkflowData, precondition func(context.Context, *sql.Tx) error, f driveFence) error {
	ctx := context.Background()
	if data == nil {
		return fmt.Errorf("%w: cannot save nil workflow data", ErrValidation)
	}
	id := data.GetWorkflowID()
	if err := validateWorkflowID(id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fullSaveBaselineLocked(ctx, id, f); err != nil {
		return err
	}
	if err := s.barrierBeforeCommitLocked(ctx, id, f, false); err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		// BEGIN IMMEDIATE (mp mode) acquires the write lock HERE — a contended writer that waits
		// past busy_timeout surfaces SQLITE_BUSY at this boundary. Classify it as ErrBusy (transient,
		// retryable) so a competing consumer can distinguish it from ErrFencedOut. Clean abort: no
		// txn was opened, so nothing was written. (MAJOR-5)
		return classifyTxErr("begin", err)
	}
	// Roll back on any error path; a successful Commit makes this a no-op.
	committed := false
	defer func() {
		if !committed {
			tx.Rollback() //nolint:errcheck,gosec // best-effort; the real error is already returned
		}
	}()

	if err := s.foreignWriteInTxLocked(ctx, tx, id, 0, false); err != nil {
		return err
	}
	if err := refuseAttemptBoundTx(ctx, tx, id, false); err != nil { // M26 R4a
		return err
	}
	// M16 (ph74): the FENCING CAS rides this IMMEDIATE txn (no-op single-process / non-claimed).
	preRev, err := s.checkJournalFencingLocked(ctx, tx, id, f, data)
	if err != nil {
		return err
	}
	if precondition != nil {
		if err := precondition(ctx, tx); err != nil {
			return err
		}
	}

	// Clean overwrite: drop the workflow's prior rows, then rewrite. The table + id
	// column names are HARDCODED literals (this loop + idCol), never user input — only
	// the `?`-bound workflowID carries external data — so this concatenation is not an
	// injection surface.
	// M26 R3d-2a: a queued ready run (checkFencingLocked admitted it only under its queue authority) keeps its
	// workflows anchor — an active managed anchor is never deleted (trg_workflows_ready_delete) — and has it
	// overwritten in place below; its subordinate rows are replaced as for any run.
	managed := f.queue != nil
	for _, tbl := range []string{"workflows", "nodes", "data_kv", "waits"} {
		if managed && tbl == "workflows" {
			continue
		}
		//nolint:gosec // G202: table/id-col are hardcoded literals, not user input; the only user value is the ?-bound id
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl+" WHERE "+idCol(tbl)+" = ?", id); err != nil {
			if strings.Contains(err.Error(), sqlDirectBound) {
				return classifyTxErr("clear journal", err)
			}
			return fmt.Errorf("%w: clear %s: %w", ErrIO, tbl, err)
		}
	}

	if data.sagaDebtBits() != 0 { // M26 R5: the guard precedes the first debt bit
		if err := installSagaDebtGuard(ctx, tx, true); err != nil {
			return err
		}
	}
	// workflows row (run-level scalars).
	anchor := `INSERT INTO workflows (id, rolling_back, trigger_cause, updated_at, saga_debt) VALUES (?,?,?,?,?)`
	if managed {
		anchor += ` ON CONFLICT(id) DO UPDATE SET rolling_back = excluded.rolling_back, trigger_cause = excluded.trigger_cause,
		  updated_at = excluded.updated_at, saga_debt = excluded.saga_debt`
	}
	if err := journalWrite(ctx, tx, anchor,
		id, boolToInt(data.IsRollingBack()), int64(data.TriggerCause()), unixNanoNow(), int64(data.sagaDebtBits()),
	); err != nil {
		return fmt.Errorf("insert workflow: %w", err)
	}
	if err := checkAnchorRevLocked(ctx, tx, id, preRev); err != nil {
		return err
	}

	if err := writeFullRowsTx(ctx, tx, id, data); err != nil {
		return err
	}
	rev, err := readJournalRev(ctx, tx, id)
	if err != nil {
		return err
	}

	if err := f.checkGuards(); err != nil { // M26 R5a-1: the last authorization before COMMIT
		return err
	}
	if err := tx.Commit(); err != nil {
		return classifyTxErr("commit", err) // SQLITE_BUSY at commit → ErrBusy (transient); else ErrIO.
	}
	committed = true
	noteQueueRev(f, preRev)
	if f.family != nil {
		f.family.revision = rev
	}
	s.noteOwnRevLocked(id, rev)
	// A full Save is a clean overwrite → the shadow now equals the full written state,
	// so a subsequent SaveCheckpoint diffs against it correctly. Advanced AFTER commit
	// (crash-safety ordering); s.mu is held for the whole method (see ph67-F1 note).
	//
	// This re-encode cannot refuse: every value here already passed the same guards on
	// the way into the committed rows above. It is checked anyway rather than discarded,
	// because the alternative is an ignored error whose safety rests on a claim about the
	// caller. If it ever DOES fire the commit has already happened, so the shadow is left
	// unadvanced and the next checkpoint hydrates it from the DB's committed frontier —
	// the same recovery path a fresh process takes (ph67-AF1).
	sh, serr := shadowFromData(data)
	if serr != nil {
		return serr
	}
	s.setShadowLocked(id, sh, rev)
	// A full Save is durable in every mode (ADR 0012: the run's final save is its completion floor). Under Batched the
	// commit ran with synchronous=NORMAL, so it passes the barrier here, after the shadow already matches the commit.
	// A failure follows a landed commit: it is owed, and the caller sees the error and re-saves.
	if !s.dur.strict {
		s.barrierOwed = true
		if err := s.fullSyncBarrierLocked(ctx); err != nil {
			return fmt.Errorf("%w: %w", errCommittedNotDurable, err)
		}
		s.barrierOwed = false
		s.barrierGen[id] = s.commitGenLocked(id, f) // everything up to this full Save is durable: a baseline
		s.ckptCount[id] = 0
	}
	return nil
}

// SaveCheckpoint implements Checkpointer (ph67 — the incremental per-node write). It
// diffs data against the store's in-memory shadow of the last-committed row-set and, in
// ONE transaction (one crash-atomic level boundary), UPSERTs only the changed/new rows,
// DELETEs rows that vanished, and updates the workflow-row scalars if they changed —
// O(Δ) per level, not O(nodes). The shadow is updated only AFTER a successful COMMIT, so
// a crash mid-checkpoint leaves the DB AND the shadow at the pre-crash committed frontier.
//
// Byte-identity to a full Save (the ph66 hold) is preserved: the UNION of all committed
// UPSERT/DELETEs reconstructs exactly the row-set Save would write, and Load reads rows
// order-independently. A workflow with no shadow yet (first checkpoint, or the first
// after a reopen before any Load) writes every row (the diff baseline is empty) —
// degenerating to a correct full write.
func (s *SQLiteStore) SaveCheckpoint(data *WorkflowData) error {
	if data != nil {
		if err := s.rawEntry(context.Background(), data.GetWorkflowID()); err != nil {
			return err
		}
	}
	return retryForeignWrite(func() error { return s.saveIncremental(data, driveFence{}) })
}

// saveCheckpointBound is SaveCheckpoint fenced by the claim f a drive is bound to (see driveFence).
func (s *SQLiteStore) saveCheckpointBound(data *WorkflowData, f driveFence) error {
	return s.recheckFenceAfter(retryForeignWrite(func() error { return s.saveIncremental(data, f) }), f)
}

// Load reassembles the WorkflowData from its decomposed rows. A missing workflow →
// ErrNotFound. A corrupt/garbage DB → a clean typed ErrCorruptData/ErrIO, never a panic.
//
// p67-AF2: Load holds s.mu across its DB reads AND the shadow rebuild, so it is atomic
// w.r.t. a concurrent SaveCheckpoint — the rebuilt shadow always reflects exactly the DB
// state Load just read, never a frontier a checkpoint advanced past in between (which
// could otherwise clobber the shadow with a staler baseline and skip a later diff write).
func (s *SQLiteStore) Load(workflowID string) (*WorkflowData, error) {
	ctx := context.Background()
	if err := validateWorkflowID(workflowID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.liveLocked(ctx, s.db, workflowID, false); err != nil {
		return nil, err
	}

	rev, err := readJournalRev(ctx, s.db, workflowID) // before the rows: a write in between shows as a revision change
	if err != nil {
		return nil, err
	}
	data, err := loadSQLiteWorkflow(ctx, s.db, workflowID)
	// A different handle may have removed the rows between the reads.
	if e := s.liveLocked(ctx, s.db, workflowID, false); e != nil {
		return nil, e
	}
	if err != nil {
		return nil, err
	}

	// ph67 resume-into: rebuild the incremental diff baseline from the just-loaded
	// (durable, committed) state, so a crash → reopen → Load → continue run's first
	// post-resume SaveCheckpoint diffs against the real committed frontier — not an empty
	// baseline that would needlessly re-write every row (correct, but O(N)) NOR a stale
	// one that would miss/over-write a row. The shadow mirrors what Load reconstructed.
	// (s.mu is already held for the whole Load — see the AF2 note above; no re-lock.)
	//
	// This re-encode cannot refuse either: scanNodes/scanDataKV reconstruct every complex
	// value as the raw STRING it was stored as (decodeOutput is the identity), and a
	// string is not walked. Propagated for the same reason as the post-commit advance.
	sh, serr := shadowFromData(data)
	if serr != nil {
		return nil, serr
	}
	s.setShadowLocked(workflowID, sh, rev)

	return data, nil
}

// sqliteWorkflowQueryer shares reconstruction between the writer and read snapshots.
type sqliteWorkflowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func loadSQLiteWorkflow(ctx context.Context, q sqliteWorkflowQueryer, workflowID string) (*WorkflowData, error) {
	// The workflows row anchors even a workflow without data or nodes.
	var rollingBack, triggerCause, sagaDebt int64
	err := q.QueryRowContext(ctx,
		`SELECT rolling_back, trigger_cause, saga_debt FROM workflows WHERE id = ?`, workflowID,
	).Scan(&rollingBack, &triggerCause, &sagaDebt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, workflowID)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: load workflow: %w", ErrCorruptData, err)
	}

	data := NewWorkflowData(workflowID)
	rows, err := q.QueryContext(ctx, `SELECT key, kind, i_val, f_val, s_val FROM data_kv WHERE workflow_id = ?`, workflowID)
	if err != nil {
		return nil, fmt.Errorf("%w: query data: %w", ErrCorruptData, err)
	}
	if err := scanDataKV(rows, data); err != nil {
		return nil, err
	}
	nrows, err := q.QueryContext(ctx, `SELECT node_name, status, output, has_output FROM nodes WHERE workflow_id = ?`, workflowID)
	if err != nil {
		return nil, fmt.Errorf("%w: query nodes: %w", ErrCorruptData, err)
	}
	if err := scanNodes(nrows, data); err != nil {
		return nil, err
	}
	wrows, err := q.QueryContext(ctx, `SELECT node_name, fire_at FROM waits WHERE workflow_id = ?`, workflowID)
	if err != nil {
		return nil, fmt.Errorf("%w: query waits: %w", ErrCorruptData, err)
	}
	if err := scanWaits(wrows, data); err != nil {
		return nil, err
	}
	data.SetRollingBack(rollingBack != 0)
	if triggerCause >= 0 && triggerCause <= int64(TriggerDeadlineExceeded) {
		data.SetTriggerCause(TriggerCause(triggerCause))
	}
	data.setSagaDebt(sagaDebtBitsOf(sagaDebt), true)
	return data, nil
}

// sagaDebtBitsOf keeps only the known saga-debt bits of a stored value (M26 R5).
func sagaDebtBitsOf(v int64) uint8 { return uint8(v) & (sagaDebtOwn | sagaDebtChild) } //nolint:gosec // masked to two bits

// ListWorkflows returns all workflow IDs (the workflows-table PKs).
func (s *SQLiteStore) ListWorkflows() ([]string, error) {
	ctx := context.Background()
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM workflows ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("%w: list: %w", ErrIO, err)
	}
	defer rows.Close() //nolint:errcheck // read-only query
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("%w: scan id: %w", ErrCorruptData, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%w: rows: %w", ErrCorruptData, err)
	}
	return ids, nil
}

// Delete removes a workflow and all its decomposed rows in one transaction.
// A missing workflow → ErrNotFound.
func (s *SQLiteStore) Delete(workflowID string) error {
	if err := s.rawEntry(context.Background(), workflowID); err != nil {
		return err
	}
	ctx := context.Background()
	if err := validateWorkflowID(workflowID); err != nil {
		return err
	}
	s.mu.Lock() // ph67-F1: hold mu across the whole txn (uniform mu → conn order).
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%w: begin: %w", ErrIO, err)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback() //nolint:errcheck,gosec // best-effort
		}
	}()

	if err := s.liveLocked(ctx, tx, workflowID, false); err != nil {
		return err
	}
	if err := refuseAttemptBoundTx(ctx, tx, workflowID, true); err != nil { // M26 R4a: an active ledger is its drive's
		return err
	}
	// M26 R3d-2a: an active queued ready run's journal and mailbox belong to its queue drive — refused before anything
	// is deleted. (A managed run that has reached a terminal state may be deleted like any other.)
	var activeManaged int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM ready_runs r JOIN work_queue q ON q.workflow_id = r.workflow_id
		WHERE r.workflow_id = ? AND q.state IN ('pending', 'claimed'))`, workflowID).Scan(&activeManaged); err != nil {
		return classifyTxErr("delete ready check", err)
	}
	if activeManaged == 1 {
		return readyManagedError("delete", workflowID)
	}
	// M26 R5: a journal owing saga debt (a committed rollback not confirmed, an inline child's) is the only record of
	// effects still to undo — refused until the debt is discharged.
	if err := refuseSagaDebt(ctx, tx, workflowID); err != nil {
		return err
	}

	// Reclaim the durable mailbox FIRST + UNCONDITIONALLY — the SQLite analog of the file stores'
	// removeSignalDir, which reclaims the mailbox even for a never-Saved workflow (early-buffered
	// signals with NO workflows row; ph37 F2 — no background GC). Doing it before the workflows-row
	// check + committing it below (even on the ErrNotFound path) means an early-buffered mailbox is
	// never orphaned. (F-P93-R1.)
	if _, err := tx.ExecContext(ctx, `DELETE FROM signals WHERE workflow_id = ?`, workflowID); err != nil {
		return classifyTxErr("delete signals", err)
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM workflows WHERE id = ?`, workflowID)
	if err != nil {
		return classifyTxErr("delete workflow", err)
	}
	n, raErr := res.RowsAffected()
	if raErr != nil {
		return fmt.Errorf("%w: rows affected: %w", ErrIO, raErr)
	}
	if n == 0 {
		// The snapshot did not exist — but a mailbox MAY have (early buffering). Commit the signals
		// reclaim so it is not leaked, THEN report ErrNotFound (the snapshot-absence contract is
		// unchanged for callers).
		if cerr := tx.Commit(); cerr != nil {
			return fmt.Errorf("%w: commit: %w", ErrIO, cerr)
		}
		committed = true
		return fmt.Errorf("%w: %s", ErrNotFound, workflowID)
	}
	// The snapshot existed — reclaim its remaining rows in the same txn.
	for _, tbl := range []string{"nodes", "data_kv", "waits"} {
		//nolint:gosec // G202: table names are hardcoded literals, not user input; only the ?-bound id is external
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl+" WHERE workflow_id = ?", workflowID); err != nil {
			return fmt.Errorf("%w: delete %s: %w", ErrIO, tbl, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%w: commit: %w", ErrIO, err)
	}
	committed = true
	// The workflow is gone → drop its incremental diff baseline AND its checkpoint-cadence
	// counter (ph68-F3: leaving ckptCount grows the map unboundedly over deleted ids and
	// carries a stale cadence into a reused id). Both pruned; s.mu held for the whole method.
	delete(s.shadow, workflowID)
	delete(s.ckptCount, workflowID)
	delete(s.barrierGen, workflowID)
	delete(s.ownRev, workflowID)
	delete(s.shadowRev, workflowID)
	return nil
}

// writeFullRowsTx writes the subordinate rows of a full save (nodes, outputs, data_kv, waits) in tx, after the caller
// cleared them. Shared by the ordinary full save and the ledger-bearing one.
func writeFullRowsTx(ctx context.Context, tx sqlExecer, id string, data *WorkflowData) error {
	// node rows (status + output). Output is encoded the SAME way the FB store does
	// (a string passes through; anything else is JSON-marshalled) so the reloaded
	// output is byte-identical.
	var saveErr error
	data.ForEachNodeStatus(func(node string, st NodeStatus) {
		if saveErr != nil {
			return
		}
		out, has := data.GetOutput(node)
		enc := ""
		if has {
			e, eerr := encodeOutput(node, out)
			if eerr != nil {
				saveErr = eerr // (iii-c): captured beside the encode, checked below.
				return
			}
			enc = e
		}
		if err := journalWrite(ctx, tx,
			`INSERT INTO nodes (workflow_id, node_name, status, output, has_output) VALUES (?,?,?,?,?)`,
			id, node, string(st), enc, boolToInt(has),
		); err != nil {
			saveErr = fmt.Errorf("insert node %q: %w", node, err)
		}
	})
	if saveErr != nil {
		return saveErr
	}

	// An output MAY exist for a node that has no explicit status entry. The FB store
	// keeps outputs and nodeStatus as INDEPENDENT maps — an output-only node has NO
	// status. Persist such a node with an EMPTY status sentinel ('') so Load restores
	// only the output, never inventing a Pending status (which would redden fidelity vs
	// the FB round-trip). Nodes already written above carry a real status and are left
	// untouched by ON CONFLICT (their status is NOT downgraded).
	data.ForEachOutput(func(node string, out interface{}) {
		if saveErr != nil {
			return
		}
		enc, eerr := encodeOutput(node, out)
		if eerr != nil {
			saveErr = eerr // (iii-c): captured beside the encode, checked below.
			return
		}
		if err := journalWrite(ctx, tx,
			`INSERT INTO nodes (workflow_id, node_name, status, output, has_output) VALUES (?,?,'',?,1)
			 ON CONFLICT(workflow_id, node_name) DO UPDATE SET output=excluded.output, has_output=1`,
			id, node, enc,
		); err != nil {
			saveErr = fmt.Errorf("insert output %q: %w", node, err)
		}
	})
	if saveErr != nil {
		return saveErr
	}

	// typed data_kv rows — mirror the FB type dispatch so Load reconstructs the SAME
	// Go type (byte-identical Snapshot).
	data.ForEach(func(k string, value interface{}) {
		if saveErr != nil {
			return
		}
		kind, iv, fv, sv, eerr := encodeKV(k, value)
		if eerr != nil {
			saveErr = eerr // (iii-c): captured beside the encode, checked below.
			return
		}
		if err := journalWrite(ctx, tx,
			`INSERT INTO data_kv (workflow_id, key, kind, i_val, f_val, s_val) VALUES (?,?,?,?,?,?)`,
			id, k, kind, iv, fv, sv,
		); err != nil {
			saveErr = fmt.Errorf("insert data %q: %w", k, err)
		}
	})
	if saveErr != nil {
		return saveErr
	}

	// waits rows (M10 durable timer fireAt).
	data.ForEachWait(func(node string, fireAt int64) {
		if saveErr != nil {
			return
		}
		if err := journalWrite(ctx, tx,
			`INSERT INTO waits (workflow_id, node_name, fire_at) VALUES (?,?,?)`,
			id, node, fireAt,
		); err != nil {
			saveErr = fmt.Errorf("insert wait %q: %w", node, err)
		}
	})
	if saveErr != nil {
		return saveErr
	}
	return nil
}
