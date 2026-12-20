package workflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Keyed admission (M26 P0+P1 — relay R1): "atomic enqueue or join by business key".
//
// A recurring business job can be started by several racing triggers (a timer, an operator, a CLI), each with
// its own request id and possibly a different input. The first request wins; the others learn the active run's
// id and that their input was unused; a retried request (lost response) gets the ORIGINAL decision back, even
// after the winner finished.
//
// WHERE THE INVARIANTS LIVE (the mixed-fleet rule: "a mixed fleet must never silently bypass an invariant").
// The two invariants are enforced by SQLite itself, so they bind EVERY writer — including an older engine
// binary that has never heard of business keys:
//
//   - at most one NON-TERMINAL run per key: a partial UNIQUE index over business_key for state IN
//     ('pending','claimed'). Every non-terminal lifecycle stage (pending, running, delayed retry = pending,
//     parked = claimed, reclaim, cancellation drain, saga rollback) is pending|claimed, so ONLY a committed
//     terminal transition (done|failed|cancelled) releases the key. A lease lapse or a clock jump changes no
//     state, so it can never release a key.
//   - a type that REQUIRES a key admits no unkeyed row: BEFORE INSERT triggers on work_queue and schedules
//     abort an unkeyed insert for such a type. An old binary's plain Enqueue / schedule create / schedule fire
//     / sub-workflow child for that type therefore FAILS loudly instead of bypassing the rule.
//
// Binaries from this release on ALSO refuse to open for writes a store that declares an engine feature they do
// not implement (engine_features, checked in NewSQLiteStore) — the forward gate for later persisted semantics.

// MaxBusinessKeyLen bounds a business key (compared as exact opaque bytes).
const MaxBusinessKeyLen = 256

// MaxAdmissionRequestIDLen bounds an admission request id.
const MaxAdmissionRequestIDLen = 256

var (
	// ErrBusinessKeyRequired is returned when the submission's type requires a business key (RequireBusinessKey) and none was
	// given — a plain Enqueue/EnqueueForHost/EnqueueSubWorkflow, an unkeyed schedule, or an unkeyed fire.
	ErrBusinessKeyRequired = fmt.Errorf("%w: business key required for this type", ErrValidation)
	// ErrAdmissionRequestConflict is returned when a request id is reused for a DIFFERENT request (type, key, workflow id or
	// input differ from the request that id first admitted). A genuine retry must resend the identical request.
	ErrAdmissionRequestConflict = fmt.Errorf("%w: admission request id reused for a different request", ErrValidation)
	// ErrAdmissionIDConflict is returned when the proposed workflow id already belongs to a run that is not this key's active
	// winner (an unrelated queued run, a finished run, or a directly driven journal). Use a fresh workflow id.
	ErrAdmissionIDConflict = fmt.Errorf("%w: proposed workflow id belongs to an unrelated run", ErrValidation)
	// ErrBusinessKeyNotQuiescent is returned when RequireBusinessKey refuses because the type still has non-terminal unkeyed
	// work or unkeyed schedules — enabling the requirement then would leave work that bypasses it.
	ErrBusinessKeyNotQuiescent = fmt.Errorf("%w: type has unkeyed active work or unkeyed schedules", ErrValidation)
	// ErrStoreFeatureUnsupported is returned when the store declares an engine feature this binary does not implement, so
	// writing to it could bypass that feature's invariants. Upgrade the binary.
	ErrStoreFeatureUnsupported = errors.New("store uses an engine feature this binary does not implement")
)

// Admission is one keyed submission request for EnqueueOrJoin.
type Admission struct {
	RequestID   string // the caller's idempotency id for THIS request; a retry resends it unchanged
	WorkflowID  string // the run id to create if this request wins; unused when it joins
	Type        string // the dispatch type
	BusinessKey string // the exclusion key (opaque bytes, exact comparison, 1..MaxBusinessKeyLen bytes)
	Input       []byte // the run input if this request wins; unused when it joins
}

// AdmissionResult is EnqueueOrJoin's committed decision.
type AdmissionResult struct {
	WorkflowID string // the active run for the key: this request's id when Created, else the existing winner's
	Created    bool   // true: this request created the run; false: it joined an existing one (its input unused)
	Replayed   bool   // true: a retry of an already-decided request id; the fields are the ORIGINAL decision
}

const (
	featureBusinessKey = "business_key.v1"

	// sqlKeyRequiredMsg is the RAISE text of the require-key triggers; classifyAdmissionWriteErr maps it.
	sqlKeyRequiredMsg = "flow-orchestrator: business key required for this type"
)

// knownEngineFeatures is every engine_features name this binary implements.
var knownEngineFeatures = map[string]bool{featureBusinessKey: true, featureChildVersion: true, featureScheduleDecisions: true,
	featureReadyQueue: true, featureAttemptLedger: true, featureAttemptQueue: true, featureDirectDrive: true, featureRetention: true,
	featureSagaDebt: true, featureDirectAttempt: true}

// admissionSchema runs AFTER the additive ALTERs (the index and triggers reference business_key, which an
// existing database only gains there). Every statement is IF NOT EXISTS → idempotent on every open.
// sqlKeyShapeMsg / sqlKeyedScheduleVisibleMsg are RAISE texts of the key-shape and keyed-schedule-hidden
// triggers. The engine never issues such writes; they refuse foreign or older writers.
const (
	sqlKeyShapeMsg             = "flow-orchestrator: business key must be a 1..256-byte blob"
	sqlKeyedScheduleVisibleMsg = "flow-orchestrator: a keyed schedule cannot be made visible to pre-M26 pollers"
	maxBusinessKeyLenSQL       = "256" // = MaxBusinessKeyLen (TestAdmissionSchema_KeyLenMatchesConstant pins it)
)

const admissionSchema = `
CREATE TABLE IF NOT EXISTS type_policies (
    type                 TEXT PRIMARY KEY,
    require_business_key INTEGER NOT NULL DEFAULT 0, -- 1 = no unkeyed row of this type may be inserted
    updated_at           INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS admission_receipts (
    request_id   TEXT PRIMARY KEY,  -- the caller's request id (the replay key)
    fingerprint  BLOB NOT NULL,     -- sha256 over (type, key, proposed workflow id, input)
    workflow_id  TEXT NOT NULL,     -- the decided winner
    created      INTEGER NOT NULL,  -- 1 = this request created the winner; 0 = it joined
    committed_at INTEGER NOT NULL   -- unix-nanos
);
CREATE INDEX IF NOT EXISTS idx_sched_due_keyed ON schedules(next_fire_time) WHERE paused=2;
CREATE UNIQUE INDEX IF NOT EXISTS idx_wq_active_business_key ON work_queue(business_key)
    WHERE business_key IS NOT NULL AND state IN ('pending','claimed');
-- An insert of an id that already exists is a dedupe no-op (ON CONFLICT DO NOTHING), not a new unkeyed run, so
-- it is exempt: a parent re-enqueueing a child that finished before the policy was enabled must not fail.
CREATE TRIGGER IF NOT EXISTS trg_wq_require_business_key BEFORE INSERT ON work_queue
    WHEN NEW.business_key IS NULL
     AND EXISTS (SELECT 1 FROM type_policies p WHERE p.type = NEW.type AND p.require_business_key = 1)
     AND NOT EXISTS (SELECT 1 FROM work_queue w WHERE w.workflow_id = NEW.workflow_id)
BEGIN SELECT RAISE(ABORT, '` + sqlKeyRequiredMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_wq_require_business_key_retype BEFORE UPDATE OF type ON work_queue
    WHEN NEW.business_key IS NULL
     AND EXISTS (SELECT 1 FROM type_policies p WHERE p.type = NEW.type AND p.require_business_key = 1)
BEGIN SELECT RAISE(ABORT, '` + sqlKeyRequiredMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_wq_business_key_immutable BEFORE UPDATE OF business_key ON work_queue
    WHEN OLD.business_key IS NOT NEW.business_key
BEGIN SELECT RAISE(ABORT, 'flow-orchestrator: business key is immutable'); END;
-- One storage class for keys: a TEXT and a BLOB with the same bytes would otherwise be two index entries.
CREATE TRIGGER IF NOT EXISTS trg_wq_business_key_shape BEFORE INSERT ON work_queue
    WHEN NEW.business_key IS NOT NULL
     AND (typeof(NEW.business_key) <> 'blob' OR length(NEW.business_key) NOT BETWEEN 1 AND ` + maxBusinessKeyLenSQL + `)
BEGIN SELECT RAISE(ABORT, '` + sqlKeyShapeMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_sched_require_business_key BEFORE INSERT ON schedules
    WHEN NEW.business_key IS NULL
     AND EXISTS (SELECT 1 FROM type_policies p WHERE p.type = NEW.target_type AND p.require_business_key = 1)
BEGIN SELECT RAISE(ABORT, '` + sqlKeyRequiredMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_sched_business_key_shape BEFORE INSERT ON schedules
    WHEN NEW.business_key IS NOT NULL
     AND (typeof(NEW.business_key) <> 'blob' OR length(NEW.business_key) NOT BETWEEN 1 AND ` + maxBusinessKeyLenSQL + `)
BEGIN SELECT RAISE(ABORT, '` + sqlKeyShapeMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_sched_business_key_immutable BEFORE UPDATE OF business_key ON schedules
    WHEN OLD.business_key IS NOT NEW.business_key
BEGIN SELECT RAISE(ABORT, 'flow-orchestrator: business key is immutable'); END;
-- A keyed schedule is never paused=0: older pollers fire exactly the paused=0 rows and cannot honor a key.
CREATE TRIGGER IF NOT EXISTS trg_sched_keyed_hidden_insert BEFORE INSERT ON schedules
    WHEN NEW.business_key IS NOT NULL AND NEW.paused = 0
BEGIN SELECT RAISE(ABORT, '` + sqlKeyedScheduleVisibleMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_sched_keyed_hidden_update BEFORE UPDATE OF paused ON schedules
    WHEN NEW.business_key IS NOT NULL AND NEW.paused = 0
BEGIN SELECT RAISE(ABORT, '` + sqlKeyedScheduleVisibleMsg + `'); END;`

// legacyScheduleCollisionSQL matches (in a leases trigger) a lease named "schedule:<id>" that a LEGACY workflow of
// that name — created before the prefix was reserved — may own. A pre-M26 DeleteSchedule deletes that row whether or
// not the schedule exists, so a delete of it keeps the lease as it was (it lapses on its own) instead of expiring
// a workflow's live lease (round-3 review).
const legacyScheduleCollisionSQL = `substr(OLD.workflow_id, 1, 9) = 'schedule:'
     AND (EXISTS (SELECT 1 FROM work_queue WHERE workflow_id = OLD.workflow_id)
       OR EXISTS (SELECT 1 FROM workflows WHERE id = OLD.workflow_id))`

// sqlPreM26LeaseWriterMsg is the RAISE text of the lease fence.
const sqlPreM26LeaseWriterMsg = "flow-orchestrator: this store uses business keys; pre-M26 engine binaries may not run or settle work"

// leaseFenceSchema protects lease safety against PRE-M26 engine binaries sharing the store (mixed fleet). Those
// binaries cannot be changed, only refused by the database:
//
//   - trg_leases_delete_expires / _keeps_legacy (always): a lease row is never deleted. A pre-M26 Release /
//     DeleteSchedule DELETE is turned into an expire (empty owner_id, expiry 0), keeping the fencing token so the
//     next claim bumps past it —
//     deleting it restarted tokens at 1 and let a stale owner pass the `fencing_token <= held` guards.
//   - trg_leases_fence_insert/_update (once the store uses business keys — the business_key.v1 feature): every lease
//     write of this engine bumps lease_rev; a write that does not is a pre-M26 binary and is refused. Such a binary
//     can then neither claim, renew, fire a schedule nor checkpoint — it fails loudly instead of bypassing key
//     exclusion (its poller could otherwise fire a keyed schedule unkeyed after a stale scan, and its heartbeat
//     stops on cancel). Before the first keyed use, pre-M26 binaries keep working.
//   - trg_wq_fence_leave_claimed (same activation): every work_queue state change of this engine bumps wq_rev; a
//     pre-M26 binary moving a row OUT of `claimed` without it is refused. Such a binary can no longer claim, so
//     any claimed row is another engine's run — its plain no-claim MarkDone/MarkFailed (no lease check at all)
//     would otherwise free the key while that run is still executing.
const leaseFenceSchema = `
CREATE TRIGGER IF NOT EXISTS trg_leases_delete_expires AFTER DELETE ON leases
    WHEN NOT (` + legacyScheduleCollisionSQL + `)
BEGIN
    -- AFTER, not BEFORE: SQLite leaves a BEFORE trigger that modifies the row being deleted undefined.
    INSERT INTO leases(workflow_id, owner_id, expiry, fencing_token, lease_rev)
    VALUES (OLD.workflow_id, '', 0, OLD.fencing_token, OLD.lease_rev + 1);
END;
CREATE TRIGGER IF NOT EXISTS trg_leases_delete_keeps_legacy AFTER DELETE ON leases
    WHEN ` + legacyScheduleCollisionSQL + `
BEGIN
    INSERT INTO leases(workflow_id, owner_id, expiry, fencing_token, lease_rev)
    VALUES (OLD.workflow_id, OLD.owner_id, OLD.expiry, OLD.fencing_token, OLD.lease_rev + 1);
END;
CREATE TRIGGER IF NOT EXISTS trg_leases_fence_insert BEFORE INSERT ON leases
    WHEN NEW.lease_rev = 0 AND EXISTS (SELECT 1 FROM engine_features WHERE name = '` + featureBusinessKey + `')
BEGIN SELECT RAISE(ABORT, '` + sqlPreM26LeaseWriterMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_wq_fence_leave_claimed BEFORE UPDATE OF state ON work_queue
    WHEN OLD.state = 'claimed' AND NEW.state <> OLD.state AND NEW.wq_rev = OLD.wq_rev
     AND EXISTS (SELECT 1 FROM engine_features WHERE name = '` + featureBusinessKey + `')
BEGIN SELECT RAISE(ABORT, '` + sqlPreM26LeaseWriterMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_leases_fence_update BEFORE UPDATE ON leases
    WHEN NEW.lease_rev = OLD.lease_rev AND EXISTS (SELECT 1 FROM engine_features WHERE name = '` + featureBusinessKey + `')
BEGIN SELECT RAISE(ABORT, '` + sqlPreM26LeaseWriterMsg + `'); END;`

// engineFeaturesSchema is created and checked BEFORE any other DDL in NewSQLiteStore, so a binary that is about
// to refuse a store never first rewrites that store's schema.
const engineFeaturesSchema = `CREATE TABLE IF NOT EXISTS engine_features (
    name       TEXT PRIMARY KEY,   -- a persisted-semantics feature some writer enabled (see knownEngineFeatures)
    enabled_at INTEGER NOT NULL    -- unix-nanos
)`

// sqlExecer is the ExecContext surface shared by *sql.DB and *sql.Tx.
type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// enableEngineFeature records that this store now relies on feature `name` (idempotent).
func enableEngineFeature(ctx context.Context, ex sqlExecer, name string) error {
	if _, err := ex.ExecContext(ctx,
		`INSERT INTO engine_features(name, enabled_at) VALUES (?, ?) ON CONFLICT(name) DO NOTHING`,
		name, unixNanoNow()); err != nil {
		return classifyTxErr("enable engine feature", err)
	}
	return nil
}

// checkEngineFeatures refuses a store that declares a feature this binary does not implement.
func checkEngineFeatures(ctx context.Context, db *sql.DB) error {
	// Read-only: a store without the table (pre-M26, or brand new) declares no features. Nothing is created here,
	// so a refused open leaves the store exactly as it was.
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND lower(name)='engine_features'`).Scan(&n); err != nil { // identifiers are case-insensitive
		return fmt.Errorf("%w: read engine features: %w", ErrIO, err)
	}
	if n == 0 {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM engine_features`)
	if err != nil {
		return fmt.Errorf("%w: read engine features: %w", ErrIO, err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	var unknown []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("%w: scan engine feature: %w", ErrCorruptData, err)
		}
		if !knownEngineFeatures[name] {
			unknown = append(unknown, name)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%w: iterate engine features: %w", ErrIO, err)
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("%w: %s", ErrStoreFeatureUnsupported, strings.Join(unknown, ", "))
	}
	return nil
}

// classifyAdmissionWriteErr is classifyTxErr for a work_queue/schedules insert: it maps the require-key
// trigger's abort to ErrBusinessKeyRequired (the database is the single source of truth for that rule).
func classifyAdmissionWriteErr(op string, err error) error {
	if strings.Contains(err.Error(), "conflicting queue ancestry") {
		return fmt.Errorf("%w: %s: %w", ErrValidation, op, err)
	}
	if strings.Contains(err.Error(), sqlKeyRequiredMsg) {
		return fmt.Errorf("%w: %s: %w", ErrBusinessKeyRequired, op, err)
	}
	return classifyTxErr(op, err)
}

func validateBusinessKey(key string) error {
	if key == "" || len(key) > MaxBusinessKeyLen {
		return fmt.Errorf("%w: business key must be 1..%d bytes (got %d)", ErrValidation, MaxBusinessKeyLen, len(key))
	}
	return nil
}

// admissionFingerprint identifies a request by (type, key, proposed workflow id, input), length-delimited and
// domain-separated so no two distinct requests can encode to the same bytes. nil and empty input differ.
func admissionFingerprint(a Admission) []byte {
	h := sha256.New()
	writeField := func(b []byte) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:]) //nolint:errcheck,gosec // hash.Hash.Write never fails
		h.Write(b)    //nolint:errcheck,gosec // hash.Hash.Write never fails
	}
	writeField([]byte("flow-orchestrator/admission/v1"))
	writeField([]byte(a.Type))
	writeField([]byte(a.BusinessKey))
	writeField([]byte(a.WorkflowID))
	if a.Input == nil {
		writeField([]byte{0})
	} else {
		writeField([]byte{1})
		writeField(a.Input)
	}
	return h.Sum(nil)
}

// activeKeyWinnerTx returns the workflow id holding `key` (a non-terminal row), or "" when the key is free.
func activeKeyWinnerTx(ctx context.Context, tx *sql.Tx, key []byte) (string, error) {
	var winner string
	err := tx.QueryRowContext(ctx,
		`SELECT workflow_id FROM work_queue WHERE business_key=? AND state IN ('pending','claimed')`, key).Scan(&winner)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", classifyTxErr("admission winner lookup", err)
	}
	return winner, nil
}

// EnqueueOrJoin atomically admits a keyed submission: in ONE immediate write transaction it
//
//  1. replays a known RequestID — the identical request returns its ORIGINAL decision with Replayed=true
//     (also after the winner finished); a different request under that id is ErrAdmissionRequestConflict;
//  2. refuses a proposed WorkflowID that belongs to an unrelated run (ErrAdmissionIDConflict);
//  3. JOINS the key's active (non-terminal) run if there is one — the winner, its input, priority and future
//     work are left unchanged, and no dispatch slot is consumed — or inserts ONE pending row holding the key;
//  4. records the decision as the request's receipt in the same commit, and returns only after commit.
//
// After an ambiguous error (e.g. ErrBusy/ErrIO with unknown commit outcome), retry with the SAME request; the
// receipt makes that safe. A join returns Created=false: the caller's input was not used. The key is held until
// the winner's COMMITTED terminal transition (done/failed/cancelled). Requires a multi-process store.
func (s *SQLiteStore) EnqueueOrJoin(ctx context.Context, a Admission) (AdmissionResult, error) {
	if !s.dur.mp {
		return AdmissionResult{}, fmt.Errorf("%w: EnqueueOrJoin requires a multi-process store (WithMultiProcess)", ErrValidation)
	}
	if a.RequestID == "" || len(a.RequestID) > MaxAdmissionRequestIDLen {
		return AdmissionResult{}, fmt.Errorf("%w: request id must be 1..%d bytes", ErrValidation, MaxAdmissionRequestIDLen)
	}
	if err := validateWorkflowID(a.WorkflowID); err != nil {
		return AdmissionResult{}, err
	}
	if a.Type == "" {
		return AdmissionResult{}, fmt.Errorf("%w: EnqueueOrJoin requires a non-empty type", ErrValidation)
	}
	if err := validateBusinessKey(a.BusinessKey); err != nil {
		return AdmissionResult{}, err
	}
	fp := admissionFingerprint(a)
	key := []byte(a.BusinessKey)

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil) // IMMEDIATE (mp DSN): the write lock spans lookup AND insert.
	if err != nil {
		return AdmissionResult{}, classifyTxErr("admission begin", err)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback() //nolint:errcheck,gosec // best-effort; the real error is already returned
		}
	}()

	// 1. Replay.
	var (
		gotFP      []byte
		gotWinner  string
		gotCreated int
	)
	err = tx.QueryRowContext(ctx,
		`SELECT fingerprint, workflow_id, created FROM admission_receipts WHERE request_id=?`, a.RequestID).
		Scan(&gotFP, &gotWinner, &gotCreated)
	switch {
	case err == nil:
		if !bytes.Equal(gotFP, fp) {
			return AdmissionResult{}, fmt.Errorf("%w: request %q", ErrAdmissionRequestConflict, a.RequestID)
		}
		return AdmissionResult{WorkflowID: gotWinner, Created: gotCreated == 1, Replayed: true}, nil
	case !errors.Is(err, sql.ErrNoRows):
		return AdmissionResult{}, classifyTxErr("admission receipt lookup", err)
	}

	if err := s.liveLocked(ctx, tx, a.WorkflowID, false); err != nil {
		return AdmissionResult{}, err
	}
	if err := refuseDirect(ctx, tx, a.WorkflowID); err != nil {
		return AdmissionResult{}, err
	}
	// 2. The key's active winner, if any.
	winner, err := activeKeyWinnerTx(ctx, tx, key)
	if err != nil {
		return AdmissionResult{}, err
	}

	if err := refuseDirect(ctx, tx, winner); err != nil {
		return AdmissionResult{}, err
	}
	// 3. Workflow-id collision: the proposed id may only already exist as THIS key's active winner.
	if a.WorkflowID != winner {
		var n int
		if qerr := tx.QueryRowContext(ctx,
			`SELECT (SELECT COUNT(*) FROM work_queue WHERE workflow_id=?) + (SELECT COUNT(*) FROM workflows WHERE id=?)`,
			a.WorkflowID, a.WorkflowID).Scan(&n); qerr != nil {
			return AdmissionResult{}, classifyTxErr("admission id collision check", qerr)
		}
		if n > 0 {
			return AdmissionResult{}, fmt.Errorf("%w: %q", ErrAdmissionIDConflict, a.WorkflowID)
		}
	}

	// 4. Join or create.
	res := AdmissionResult{WorkflowID: winner}
	if winner == "" {
		now := unixNanoNow()
		if _, ierr := tx.ExecContext(ctx,
			`INSERT INTO work_queue(workflow_id, type, input, enqueued_at, state, attempts, updated_at, business_key)
			 VALUES (?,?,?,?, 'pending', 0, ?, ?)`,
			a.WorkflowID, a.Type, a.Input, now, now, key); ierr != nil {
			return AdmissionResult{}, classifyAdmissionWriteErr("admission insert", ierr)
		}
		res = AdmissionResult{WorkflowID: a.WorkflowID, Created: true}
	}
	created := 0
	if res.Created {
		created = 1
	}
	if s.retention {
		if err := execOneRow(ctx, tx, "retained admission", `INSERT INTO admission_receipts(request_id, fingerprint, workflow_id, created, committed_at, proposed_id) VALUES (?,?,?,?,?,?)`, a.RequestID, fp, res.WorkflowID, created, unixNanoNow(), a.WorkflowID); err != nil {
			return AdmissionResult{}, err
		}
	} else if _, rerr := tx.ExecContext(ctx,
		`INSERT INTO admission_receipts(request_id, fingerprint, workflow_id, created, committed_at) VALUES (?,?,?,?,?)`,
		a.RequestID, fp, res.WorkflowID, created, unixNanoNow()); rerr != nil {
		return AdmissionResult{}, classifyTxErr("admission receipt", rerr)
	}
	if ferr := enableEngineFeature(ctx, tx, featureBusinessKey); ferr != nil {
		return AdmissionResult{}, ferr
	}
	if cerr := tx.Commit(); cerr != nil {
		return AdmissionResult{}, classifyTxErr("admission commit", cerr)
	}
	committed = true
	return res, nil
}

// RequireBusinessKey makes `typ` a keyed type in this store: from the commit on, NO unkeyed run of `typ` can be
// inserted by any writer (plain Enqueue, EnqueueForHost, sub-workflow children, schedule fires — including an
// older engine binary, because the database enforces it), and CreateSchedule refuses an unkeyed schedule for it.
// Submit keyed runs with EnqueueOrJoin and keyed schedules with ScheduleSpec.WithBusinessKey.
//
// It is a checked migration: it refuses with ErrBusinessKeyNotQuiescent while the type has non-terminal unkeyed
// work or any unkeyed schedule targeting it (drain/cancel the work, delete or re-create the schedules keyed,
// then retry). Idempotent. Requires a multi-process store.
func (s *SQLiteStore) RequireBusinessKey(ctx context.Context, typ string) error {
	if !s.dur.mp {
		return fmt.Errorf("%w: RequireBusinessKey requires a multi-process store (WithMultiProcess)", ErrValidation)
	}
	if typ == "" {
		return fmt.Errorf("%w: RequireBusinessKey requires a non-empty type", ErrValidation)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return classifyTxErr("require key begin", err)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback() //nolint:errcheck,gosec // best-effort; the real error is already returned
		}
	}()
	var unkeyedWork, unkeyedSchedules int
	if qerr := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM work_queue WHERE type=? AND business_key IS NULL AND state IN ('pending','claimed')`,
		typ).Scan(&unkeyedWork); qerr != nil {
		return classifyTxErr("require key work check", qerr)
	}
	if qerr := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schedules WHERE target_type=? AND business_key IS NULL`, typ).Scan(&unkeyedSchedules); qerr != nil {
		return classifyTxErr("require key schedule check", qerr)
	}
	if unkeyedWork > 0 || unkeyedSchedules > 0 {
		return fmt.Errorf("%w: type %q has %d unkeyed non-terminal run(s) and %d unkeyed schedule(s)",
			ErrBusinessKeyNotQuiescent, typ, unkeyedWork, unkeyedSchedules)
	}
	if _, xerr := tx.ExecContext(ctx,
		`INSERT INTO type_policies(type, require_business_key, updated_at) VALUES (?, 1, ?)
		 ON CONFLICT(type) DO UPDATE SET require_business_key=1, updated_at=excluded.updated_at`,
		typ, unixNanoNow()); xerr != nil {
		return classifyTxErr("require key policy", xerr)
	}
	if ferr := enableEngineFeature(ctx, tx, featureBusinessKey); ferr != nil {
		return ferr
	}
	if cerr := tx.Commit(); cerr != nil {
		return classifyTxErr("require key commit", cerr)
	}
	committed = true
	return nil
}
