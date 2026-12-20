package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// The durable attempt ledger (M26 R4a): per-node attempt state, an append-only attempt history, and the binding of
// each workflow that uses it.
//
// Writer protocol (anchor gap). A bound, active workflow's journal anchor (workflows.attempt_rev) equals its binding's
// committed_rev at rest. A writer that maintains the ledger checks that equality, advances the anchor by one first,
// writes ledger rows (whose triggers require that open gap of exactly one), then closes the gap with an exact-one-row
// update of committed_rev before COMMIT. A writer that does not maintain the ledger — a public Save, a checkpoint, a
// Delete, or an older engine — cannot advance attempt_rev, so the anchor triggers refuse its write of the anchor. The
// guarantee is anchor-scoped: every journal writer of this engine writes the anchor in its own transaction
// (journalRevSchema); the subordinate journal tables (nodes, data_kv, waits) are not guarded separately.

// featureAttemptLedger is enabled by the first binding. An M26 binary that does not know it refuses to open the store;
// an older binary is held off by the anchor triggers.
const featureAttemptLedger = "attempt_ledger.v1"

// sqlAttemptBoundMsg is the ledger triggers' refusal.
const sqlAttemptBoundMsg = "flow-orchestrator: this workflow is bound to a durable attempt ledger; only an engine that maintains it may write it"

// attemptLedgerMigrations add the anchor revision (existing anchors start at 0, unbound).
var attemptLedgerMigrations = []string{"workflows ADD COLUMN attempt_rev INTEGER NOT NULL DEFAULT 0"}

// attemptGapOpen is true while id's anchor is exactly one revision ahead of its binding: inside a ledger writer's
// transaction, between the anchor advance and the gap close.
func attemptGapOpen(id string) string {
	return `EXISTS (SELECT 1 FROM attempt_runs r JOIN workflows w ON w.id = r.workflow_id
	        WHERE r.workflow_id = ` + id + ` AND r.active = 1 AND w.attempt_rev = r.committed_rev + 1)`
}

const attemptLedgerSchema = `
CREATE TABLE IF NOT EXISTS attempt_runs (
    workflow_id     TEXT PRIMARY KEY,
    generation      INTEGER NOT NULL,
    queued          INTEGER NOT NULL,          -- 1: bound by a queue drive; 0: a direct drive
    digest          TEXT NOT NULL,             -- the definition identity the run is bound to
    active          INTEGER NOT NULL,          -- 1: active; 0: retired (history kept, id never reused)
    committed_rev   INTEGER NOT NULL,          -- = workflows.attempt_rev at rest
    removed_through INTEGER NOT NULL DEFAULT 0, -- the greatest removed event sequence of the run
    bound_at        INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS node_attempts (
    workflow_id     TEXT NOT NULL,
    node_name       TEXT NOT NULL,
    policy_version  TEXT NOT NULL,
    max_attempts    INTEGER NOT NULL,
    used            INTEGER NOT NULL DEFAULT 0,
    reserved        INTEGER NOT NULL DEFAULT 0,
    gen             INTEGER NOT NULL DEFAULT 0, -- bumped by every transition
    state           INTEGER NOT NULL,
    decided_at      INTEGER NOT NULL DEFAULT 0,
    delay           INTEGER NOT NULL DEFAULT 0,
    next_eligible   INTEGER NOT NULL DEFAULT 0,
    rebased_for     INTEGER NOT NULL DEFAULT 0,
    last_seq        INTEGER NOT NULL DEFAULT 0,
    removed_through INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (workflow_id, node_name)
);
CREATE INDEX IF NOT EXISTS idx_node_attempts_state ON node_attempts(workflow_id, state);
CREATE TABLE IF NOT EXISTS attempt_events (
    seq           INTEGER PRIMARY KEY AUTOINCREMENT,
    workflow_id   TEXT NOT NULL,
    node_name     TEXT NOT NULL,
    attempt       INTEGER NOT NULL,
    remaining     INTEGER NOT NULL,
    kind          INTEGER NOT NULL,
    reason        INTEGER NOT NULL DEFAULT 0,
    code          INTEGER NOT NULL DEFAULT 0,
    at            INTEGER NOT NULL,
    next_eligible INTEGER NOT NULL DEFAULT 0,
    elapsed       INTEGER NOT NULL DEFAULT 0,
    elapsed_known INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_attempt_events_node ON attempt_events(workflow_id, node_name, seq);
CREATE INDEX IF NOT EXISTS idx_attempt_events_run ON attempt_events(workflow_id, seq);
CREATE UNIQUE INDEX IF NOT EXISTS uq_attempt_started ON attempt_events(workflow_id, node_name, attempt) WHERE kind = 1;
CREATE UNIQUE INDEX IF NOT EXISTS uq_attempt_closing ON attempt_events(workflow_id, node_name, attempt) WHERE kind BETWEEN 2 AND 7;
CREATE TRIGGER IF NOT EXISTS trg_attempt_anchor_insert_v1 BEFORE INSERT ON workflows
    WHEN EXISTS (SELECT 1 FROM attempt_runs r WHERE r.workflow_id = NEW.id
                 AND (r.active = 0 OR NEW.attempt_rev IS NOT r.committed_rev + 1))
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_anchor_update_v1 BEFORE UPDATE ON workflows
    WHEN EXISTS (SELECT 1 FROM attempt_runs r WHERE r.workflow_id = OLD.id
                 AND (r.active = 0 OR NEW.id IS NOT OLD.id OR OLD.attempt_rev IS NOT r.committed_rev
                      OR NEW.attempt_rev IS NOT OLD.attempt_rev + 1))
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_anchor_delete_v1 BEFORE DELETE ON workflows
    WHEN EXISTS (SELECT 1 FROM attempt_runs r WHERE r.workflow_id = OLD.id AND r.active = 1)
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_runs_insert_v1 BEFORE INSERT ON attempt_runs
    WHEN EXISTS (SELECT 1 FROM attempt_runs r WHERE r.workflow_id = NEW.workflow_id)
      OR NEW.active IS NOT 1 OR NEW.removed_through IS NOT 0
      OR NEW.committed_rev IS NOT COALESCE((SELECT w.attempt_rev FROM workflows w WHERE w.id = NEW.workflow_id), 0)
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_runs_update_v1 BEFORE UPDATE ON attempt_runs
    WHEN NEW.workflow_id IS NOT OLD.workflow_id OR NEW.generation IS NOT OLD.generation OR NEW.queued IS NOT OLD.queued
      OR NEW.digest IS NOT OLD.digest OR NEW.bound_at IS NOT OLD.bound_at
      OR (NEW.active IS NOT OLD.active AND NOT (OLD.active = 1 AND NEW.active = 0))
      OR NEW.removed_through < OLD.removed_through
      OR (NEW.committed_rev IS NOT OLD.committed_rev
          AND (OLD.active = 0 OR NEW.committed_rev IS NOT OLD.committed_rev + 1
               OR NEW.committed_rev IS NOT (SELECT w.attempt_rev FROM workflows w WHERE w.id = OLD.workflow_id)))
      OR (NEW.active IS NOT OLD.active AND NEW.committed_rev IS NOT OLD.committed_rev + 1)
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_wq_insert_v1 BEFORE INSERT ON work_queue
    WHEN EXISTS (SELECT 1 FROM attempt_runs r WHERE r.workflow_id = NEW.workflow_id)
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_runs_delete_v1 BEFORE DELETE ON attempt_runs
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_node_attempts_insert_v1 BEFORE INSERT ON node_attempts
    WHEN NOT ` + "(" + `IFNULL(` + `(SELECT 1 WHERE ` + "%GAP_NEW%" + `), 0) = 1)
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_node_attempts_update_v1 BEFORE UPDATE ON node_attempts
    WHEN NEW.workflow_id IS NOT OLD.workflow_id OR NEW.node_name IS NOT OLD.node_name
      OR NEW.used < OLD.used OR NEW.removed_through < OLD.removed_through
      OR NOT (IFNULL((SELECT 1 WHERE ` + "%GAP_OLD%" + `), 0) = 1
              OR (NEW.removed_through > OLD.removed_through
                  AND NEW.policy_version IS OLD.policy_version AND NEW.max_attempts IS OLD.max_attempts
                  AND NEW.used IS OLD.used AND NEW.reserved IS OLD.reserved AND NEW.gen IS OLD.gen
                  AND NEW.state IS OLD.state AND NEW.decided_at IS OLD.decided_at AND NEW.delay IS OLD.delay
                  AND NEW.next_eligible IS OLD.next_eligible AND NEW.rebased_for IS OLD.rebased_for
                  AND NEW.last_seq IS OLD.last_seq
                  AND EXISTS (SELECT 1 FROM attempt_runs r WHERE r.workflow_id = OLD.workflow_id AND r.active = 0)))
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_node_attempts_delete_v1 BEFORE DELETE ON node_attempts
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_events_insert_v1 BEFORE INSERT ON attempt_events
    WHEN NOT (IFNULL((SELECT 1 WHERE ` + "%GAP_NEW%" + `), 0) = 1)
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_events_update_v1 BEFORE UPDATE ON attempt_events
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_events_delete_v1 BEFORE DELETE ON attempt_events
    WHEN NOT (IFNULL((SELECT 1 WHERE ` + "%GAP_OLD%" + `), 0) = 1
              OR EXISTS (SELECT 1 FROM attempt_runs r WHERE r.workflow_id = OLD.workflow_id AND r.active = 0))
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TABLE IF NOT EXISTS attempt_resolutions (
    workflow_id  TEXT NOT NULL,
    node_name    TEXT NOT NULL,
    attempt      INTEGER NOT NULL,
    generation   INTEGER NOT NULL,          -- the binding generation the request was made against
    decision     INTEGER NOT NULL,          -- AttemptResolution
    key          BLOB NOT NULL,             -- the host's idempotency key (1..128 bytes); never in telemetry
    requested_at INTEGER NOT NULL,
    state        INTEGER NOT NULL,          -- ResolutionState: 1 pending, 2 applied, 3 superseded
    applied_seq  INTEGER NOT NULL DEFAULT 0, -- the Resolved event's sequence once applied
    PRIMARY KEY (workflow_id, node_name, attempt)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_attempt_resolutions_state ON attempt_resolutions(workflow_id, state);
CREATE TRIGGER IF NOT EXISTS trg_attempt_resolutions_insert_v1 BEFORE INSERT ON attempt_resolutions
    WHEN NEW.state IS NOT 1 OR NEW.applied_seq IS NOT 0 OR NEW.decision IS NOT 1
      OR typeof(NEW.key) IS NOT 'blob' OR length(NEW.key) NOT BETWEEN 1 AND 128
      OR typeof(NEW.attempt) IS NOT 'integer' OR typeof(NEW.requested_at) IS NOT 'integer' OR NEW.requested_at <= 0
      OR NOT EXISTS (SELECT 1 FROM attempt_runs r JOIN workflows w ON w.id = r.workflow_id
                     WHERE r.workflow_id = NEW.workflow_id AND r.active = 1 AND r.generation IS NEW.generation
                       AND w.attempt_rev = r.committed_rev AND w.rolling_back = 0)
      OR NOT EXISTS (SELECT 1 FROM node_attempts a WHERE a.workflow_id = NEW.workflow_id
                     AND a.node_name = NEW.node_name AND a.state = 7 AND a.reserved = 0 AND a.used = NEW.attempt)
      OR EXISTS (SELECT 1 FROM attempt_resolutions q WHERE q.workflow_id = NEW.workflow_id
                 AND q.node_name = NEW.node_name AND q.attempt = NEW.attempt)
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_resolutions_update_v1 BEFORE UPDATE ON attempt_resolutions
    WHEN NEW.workflow_id IS NOT OLD.workflow_id OR NEW.node_name IS NOT OLD.node_name
      OR NEW.attempt IS NOT OLD.attempt OR NEW.generation IS NOT OLD.generation OR NEW.decision IS NOT OLD.decision
      OR NEW.key IS NOT OLD.key OR NEW.requested_at IS NOT OLD.requested_at
      OR OLD.state IS NOT 1 OR NEW.state NOT IN (2, 3)
      OR (NEW.state = 3 AND (NEW.applied_seq IS NOT 0 OR NOT EXISTS (SELECT 1 FROM node_attempts a
              WHERE a.workflow_id = OLD.workflow_id AND a.node_name = OLD.node_name AND a.state = 8)))
      OR (NEW.state = 2 AND NOT EXISTS (SELECT 1 FROM attempt_events e JOIN node_attempts a
              ON a.workflow_id = e.workflow_id AND a.node_name = e.node_name
              WHERE e.seq = NEW.applied_seq AND e.workflow_id = OLD.workflow_id AND e.node_name = OLD.node_name
                AND e.attempt = OLD.attempt AND e.kind = 9 AND a.state = 9 AND a.used = OLD.attempt
                AND a.last_seq = NEW.applied_seq))
      OR NOT (IFNULL((SELECT 1 WHERE ` + "%GAP_OLD%" + `), 0) = 1)
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_resolutions_delete_v1 BEFORE DELETE ON attempt_resolutions
BEGIN SELECT RAISE(ABORT, '` + sqlAttemptBoundMsg + `'); END;`

// attemptLedgerDDL is attemptLedgerSchema with the gap predicate filled in for NEW and OLD rows.
var attemptLedgerDDL = strings.NewReplacer("%GAP_NEW%", attemptGapOpen("NEW.workflow_id"),
	"%GAP_OLD%", attemptGapOpen("OLD.workflow_id")).Replace(attemptLedgerSchema)

// isAttemptBoundErr reports whether err carries the ledger triggers' refusal.
func isAttemptBoundErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), sqlAttemptBoundMsg)
}

// attemptBoundErr maps a ledger trigger refusal to ErrAttemptRunBound (others unchanged).
func attemptBoundErr(op string, err error) error {
	if isAttemptBoundErr(err) {
		return fmt.Errorf("%w: %s", ErrAttemptRunBound, op)
	}
	return err
}

// errFullTxCleanup reports that a ledger transaction COMMITTED (durably, at FULL) but its connection's synchronous mode
// could not be restored afterwards. The connection stays at FULL — the safe direction: later commits on it are synced
// too — and the next ledger transaction sets the mode again. A caller treats it as a confirmed commit, never as a
// failed one, and never re-runs its callback.
var errFullTxCleanup = errors.New("attempt ledger: committed, but the connection's synchronous mode was not restored")

// fullTxRestoreHook, when set (tests only), replaces the restore of the configured synchronous mode.
var fullTxRestoreHook func(context.Context, *sql.Conn) error

// fullTxLocked runs fn in one transaction committed with synchronous=FULL and fullfsync=1 on a single pinned
// connection, so whatever it commits is power-loss durable before it returns. Both pragmas are set and read back on the
// pinned connection itself before BEGIN, in every durability mode (the pool may have replaced the connection the store
// configured at open). The FULL commit also syncs every earlier NORMAL commit in the WAL, so it pays any barrier this
// handle owed. Afterwards a Batched store's mode is restored on a context independent of the caller's; see
// errFullTxCleanup. A failed BEGIN, callback or COMMIT returns its error with the transaction rolled back (an error
// from COMMIT leaves the outcome to be read back, never retried blindly). Caller holds s.mu.
func (s *SQLiteStore) fullTxLocked(ctx context.Context, fn func(context.Context, *sql.Tx) error) (err error) {
	return s.fullTxAuthorizedLocked(ctx, fn, nil)
}

// fullTxGuardedLocked is fullTxAuthorizedLocked with the authorization first, so a call site's body stays last.
func (s *SQLiteStore) fullTxGuardedLocked(ctx context.Context, authorize func() error, fn func(context.Context, *sql.Tx) error) error {
	return s.fullTxAuthorizedLocked(ctx, fn, authorize)
}

// fullTxAuthorizedLocked is fullTxLocked with authorize, when set, as the last check before COMMIT: after the body
// and after any owed barrier (M26 R5a-2).
func (s *SQLiteStore) fullTxAuthorizedLocked(ctx context.Context, fn func(context.Context, *sql.Tx) error,
	authorize func() error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return classifyTxErr("attempt ledger", err)
	}
	defer conn.Close() //nolint:errcheck // returns the pinned connection to the pool, last
	if err := pinFullSync(ctx, conn); err != nil {
		return err
	}
	committed := false
	if !s.dur.strict {
		defer func() { // runs after the transaction has ended (deferred before it)
			restore := func(ctx context.Context, c *sql.Conn) error {
				_, err := c.ExecContext(ctx, "PRAGMA synchronous=NORMAL")
				return err
			}
			if fullTxRestoreHook != nil {
				restore = fullTxRestoreHook
			}
			if rerr := restore(context.Background(), conn); rerr != nil && err == nil && committed {
				err = fmt.Errorf("%w: %w", errFullTxCleanup, rerr)
			}
		}()
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return classifyTxErr("begin", err)
	}
	defer func() {
		if !committed {
			tx.Rollback() //nolint:errcheck,gosec // best-effort; the real error is already returned
		}
	}()
	if err := fn(ctx, tx); err != nil {
		return err
	}
	// Even an idempotent callback that only reads must not clear an owed
	// barrier without a real FULL write. See fullSyncBarrierLocked.
	if s.barrierOwed {
		if err := execOneRow(ctx, tx, "attempt ledger barrier",
			`INSERT INTO durability_barrier(id,n) VALUES (1,1) ON CONFLICT(id) DO UPDATE SET n=n+1`); err != nil {
			return err
		}
	}
	if authorize != nil {
		if err := authorize(); err != nil { // nothing between it and COMMIT
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return classifyTxErr("commit", err)
	}
	committed = true
	s.barrierOwed = false
	return nil
}

// pinFullSync sets synchronous=FULL and fullfsync=1 on conn and reads both back; nothing is written on a failure.
func pinFullSync(ctx context.Context, conn *sql.Conn) error {
	for _, p := range []string{"PRAGMA synchronous=FULL", "PRAGMA fullfsync=1"} {
		if _, err := conn.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("%w: attempt ledger: %s: %w", ErrIO, p, err)
		}
	}
	var syncMode, fullfsync int
	if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&syncMode); err != nil {
		return fmt.Errorf("%w: attempt ledger: read synchronous: %w", ErrIO, err)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA fullfsync").Scan(&fullfsync); err != nil {
		return fmt.Errorf("%w: attempt ledger: read fullfsync: %w", ErrIO, err)
	}
	if syncMode != 2 || fullfsync != 1 {
		return fmt.Errorf("%w: attempt ledger: the connection reports synchronous=%d fullfsync=%d, want 2 and 1", ErrIO,
			syncMode, fullfsync)
	}
	return nil
}

// openAttemptGap advances id's anchor by one for a ledger write in tx: the binding must be active and at rest, and the
// anchor write must advance the ordinary journal revision by exactly one (a skipped write is refused).
func openAttemptGap(ctx context.Context, tx directSQL, id string) error {
	var committed int64
	err := tx.QueryRowContext(ctx, `SELECT committed_rev FROM attempt_runs WHERE workflow_id = ? AND active = 1`, id).
		Scan(&committed)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: workflow %q has no active attempt ledger", ErrAttemptRunBound, id)
	}
	if err != nil {
		return classifyTxErr("attempt ledger", err)
	}
	pre, err := readJournalRev(ctx, tx, id)
	if err != nil {
		return err
	}
	if pre <= 0 {
		return fmt.Errorf("%w: bound workflow %q has no positive journal revision", ErrCorruptData, id)
	}
	if err := execOneRow(ctx, tx, "advance the attempt anchor",
		`UPDATE workflows SET attempt_rev = attempt_rev + 1 WHERE id = ? AND attempt_rev = ?`, id, committed); err != nil {
		return err
	}
	return checkAnchorRevLocked(ctx, tx, id, anchorRev{managed: true, pre: pre})
}

// closeAttemptGap ends a ledger write of id in tx: the binding catches up with the anchor (exactly one row).
func closeAttemptGap(ctx context.Context, tx directSQL, id string) error {
	return execOneRow(ctx, tx, "close the attempt anchor gap", `UPDATE attempt_runs SET committed_rev = committed_rev + 1
		WHERE workflow_id = ? AND active = 1
		  AND committed_rev + 1 = (SELECT attempt_rev FROM workflows WHERE id = ?)`, id, id)
}

// refuseAttemptBoundTx refuses, in tx, a write of id by a writer that does not maintain the attempt ledger: any write
// of a bound id (active or retired), or — deleting — of an active one. The anchor triggers refuse the same writes from
// an older engine; this check gives this engine's writers a clean ErrAttemptRunBound before they write anything.
func refuseAttemptBoundTx(ctx context.Context, tx *sql.Tx, id string, deleting bool) error {
	var active int64
	err := tx.QueryRowContext(ctx, `SELECT active FROM attempt_runs WHERE workflow_id = ?`, id).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return classifyTxErr("attempt ledger", err)
	}
	switch {
	case active == 1:
		return attemptBoundError("write", id)
	case !deleting:
		return fmt.Errorf("%w: workflow %q is retired: start new work under a fresh id", ErrAttemptRunBound, id)
	}
	return nil
}

// attemptBoundError is the refusal of op on id, which is bound to an attempt ledger.
func attemptBoundError(op, id string) error {
	return fmt.Errorf("%w: %s of workflow %q: it is driven with durable retries, and only its drive may run or write it",
		ErrAttemptRunBound, op, id)
}

// isAttemptBound reports whether id was ever bound to an attempt ledger (membership never ends: a retired id stays
// reserved). Fails closed on a read error.
func isAttemptBound(ctx context.Context, q rowQuerier, id string) (bool, error) {
	var bound int
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM attempt_runs WHERE workflow_id = ?)`, id).
		Scan(&bound); err != nil {
		return false, classifyTxErr("attempt ledger", err)
	}
	return bound == 1, nil
}

// refuseAttemptBoundNow refuses op on id when it is bound to an attempt ledger: every drive of R4a, before it runs,
// delivers, reads timers or claims anything. Membership never ends, so a later bind is still refused by the next
// journal write. (No drive holds ledger authority in R4a; R4b's durable drive offers its own.)
func (s *SQLiteStore) refuseAttemptBoundNow(op, id string) error {
	bound, err := isAttemptBound(context.Background(), s.db, id)
	if err != nil {
		return err
	}
	if bound {
		return attemptBoundError(op, id)
	}
	return nil
}

// attemptLedgerWriteTx runs fn as a ledger write of id in tx: the anchor gap is opened before fn and closed after it.
func attemptLedgerWriteTx(ctx context.Context, tx *sql.Tx, id string, fn func() error) error {
	if err := openAttemptGap(ctx, tx, id); err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	return closeAttemptGap(ctx, tx, id)
}

// retireAttemptRunTx retires id's binding in tx (a confirmed terminal transition): its history is kept, its anchor
// and ledger become read-only, and the id is never bound again.
func retireAttemptRunTx(ctx context.Context, tx *sql.Tx, id string) error {
	if err := openAttemptGap(ctx, tx, id); err != nil {
		return err
	}
	return execOneRow(ctx, tx, "retire the attempt ledger", `UPDATE attempt_runs SET active = 0, committed_rev = committed_rev + 1
		WHERE workflow_id = ? AND active = 1 AND committed_rev + 1 = (SELECT attempt_rev FROM workflows WHERE id = ?)`, id, id)
}

// attemptNodePolicy is one durable node bound into a run's ledger.
type attemptNodePolicy struct {
	node          string
	policyVersion string
	maxAttempts   uint32
}

// bindAttemptRunTx binds id to the ledger for a direct drive, in tx: its binding row, the definition identity, the
// anchor (created when absent, advanced otherwise), a Never row per durable node, and the feature flag — all or
// nothing, before any effect. Every write is read back or counted. Refused: an id ever bound (active: already bound;
// retired: never reused), an id a queue owns (a work_queue row or a ready run), a journal with progress (only a fresh
// or data-only seed is adopted), a journal of another definition, and an existing anchor with no journal revision (a
// journal from before M26, which cannot prove one write).
//
// queued (M26 R4d): the queued durable run's first binding, called by bindQueuedDurable after it verified the claim
// and bound the ready row. The queue row is expected, the journal must not exist at all, and seed (the run's validated
// queued input, or nil) is written in the same gap as the anchor, so a kill after binding keeps the input.
//
// Mixed versions: a handle of a binary from before R4a does not check attempt membership before it runs actions; the
// anchor triggers refuse its journal writes, but not the action it already ran. Quiesce such drivers of an id before
// binding it.
func bindAttemptRunTx(ctx context.Context, tx directSQL, id string, queued bool, digest string, nodes []attemptNodePolicy,
	seed *WorkflowData, now int64) error {
	if seed != nil && !queued {
		return fmt.Errorf("%w: only a queued binding writes its seed", ErrValidation)
	}
	if err := validateWorkflowID(id); err != nil {
		return err
	}
	if digest == "" || len(nodes) == 0 {
		return fmt.Errorf("%w: an attempt ledger binds a definition with at least one durable node", ErrValidation)
	}
	seen := make(map[string]bool, len(nodes))
	for _, p := range nodes {
		if p.node == "" || seen[p.node] || p.maxAttempts < 1 || p.maxAttempts > MaxDurableAttempts ||
			validatePolicyVersion(p.policyVersion) != nil {
			return fmt.Errorf("%w: an invalid durable node %q in an attempt ledger binding", ErrValidation, p.node)
		}
		seen[p.node] = true
	}
	var bound, queuedRow, progress, journal int
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM attempt_runs WHERE workflow_id = ?1),
		EXISTS (SELECT 1 FROM work_queue WHERE workflow_id = ?1) OR EXISTS (SELECT 1 FROM ready_runs WHERE workflow_id = ?1),
		EXISTS (SELECT 1 FROM workflows WHERE id = ?1 AND (rolling_back != 0 OR trigger_cause != 0))
		  OR EXISTS (SELECT 1 FROM nodes WHERE workflow_id = ?1 AND (status NOT IN ('pending', '') OR has_output != 0))
		  OR EXISTS (SELECT 1 FROM waits WHERE workflow_id = ?1),
		EXISTS (SELECT 1 FROM workflows WHERE id = ?1) OR EXISTS (SELECT 1 FROM nodes WHERE workflow_id = ?1)
		  OR EXISTS (SELECT 1 FROM data_kv WHERE workflow_id = ?1) OR EXISTS (SELECT 1 FROM waits WHERE workflow_id = ?1)`,
		id).Scan(&bound, &queuedRow, &progress, &journal); err != nil {
		return classifyTxErr("attempt ledger binding", err)
	}
	switch {
	case bound != 0:
		return fmt.Errorf("%w: workflow %q is already bound (or retired)", ErrAttemptRunBound, id)
	case queuedRow != 0 && !queued:
		return fmt.Errorf("%w: workflow %q is a queued run; a direct drive cannot bind it", ErrValidation, id)
	case queued && journal != 0:
		return fmt.Errorf("%w: queued run %q already has a journal; only a fresh queued run is bound", ErrValidation, id)
	case progress != 0:
		return fmt.Errorf("%w: workflow %q has already started; only a fresh or data-only seed can be bound", ErrValidation, id)
	}
	if err := enableEngineFeature(ctx, tx, featureAttemptLedger); err != nil {
		return err
	}
	var enabled int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM engine_features WHERE name = ?)`, featureAttemptLedger).
		Scan(&enabled); err != nil {
		return classifyTxErr("attempt ledger feature", err)
	}
	if enabled != 1 {
		return fmt.Errorf("%w: the attempt ledger feature was not recorded", ErrCorruptData)
	}
	var (
		kind     sql.NullInt64
		recorded sql.NullString
	)
	err := tx.QueryRowContext(ctx, `SELECT kind, s_val FROM data_kv WHERE workflow_id = ? AND key = ?`, id, defDigestKey).
		Scan(&kind, &recorded)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if err := execOneRow(ctx, tx, "record the definition identity", `INSERT INTO data_kv (workflow_id, key, kind, s_val)
			VALUES (?, ?, ?, ?)`, id, defDigestKey, kvString, digest); err != nil {
			return err
		}
	case err != nil:
		return classifyTxErr("attempt ledger binding", err)
	case kind.Int64 != kvString || recorded.String != digest:
		return fmt.Errorf("%w: workflow %q was seeded for another definition", ErrDefinitionChanged, id)
	}
	pre, err := readJournalRev(ctx, tx, id)
	if err != nil {
		return err
	}
	var rev int64
	anchored := true
	err = tx.QueryRowContext(ctx, `SELECT attempt_rev FROM workflows WHERE id = ?`, id).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		anchored = false
	} else if err != nil {
		return classifyTxErr("attempt ledger binding", err)
	}
	if pre < 0 || (anchored && pre == 0) {
		return fmt.Errorf("%w: workflow %q has a journal without a revision (written before M26); re-save it first",
			ErrValidation, id)
	}
	if err := execOneRow(ctx, tx, "bind the attempt ledger", `INSERT INTO attempt_runs (workflow_id, generation, queued,
		digest, active, committed_rev, bound_at, node_count, manifest) VALUES (?, 1, ?, ?, 1, ?, ?, ?, ?)`,
		id, boolToInt(queued), digest, rev, now, len(nodes), attemptManifest(nodes)); err != nil {
		return attemptBoundErr("bind the attempt ledger", err)
	}
	if anchored {
		if err := openAttemptGap(ctx, tx, id); err != nil {
			return err
		}
	} else {
		if err := journalWrite(ctx, tx, `INSERT INTO workflows (id, rolling_back, trigger_cause, updated_at, attempt_rev)
			VALUES (?, 0, 0, ?, 1)`, id, now); err != nil {
			return attemptBoundErr("create the anchor", err)
		}
		if err := checkAnchorRevLocked(ctx, tx, id, anchorRev{managed: true, pre: pre}); err != nil {
			return err
		}
	}
	if seed != nil {
		if err := writeFullRowsTx(ctx, tx, id, seed); err != nil {
			return attemptBoundErr("write the queued seed", err)
		}
	}
	for _, p := range nodes {
		if err := execOneRow(ctx, tx, "bind a durable node", `INSERT INTO node_attempts (workflow_id, node_name,
			policy_version, max_attempts, state) VALUES (?, ?, ?, ?, ?)`, id, p.node, p.policyVersion, p.maxAttempts,
			AttemptStateNever); err != nil {
			return err
		}
	}
	return closeAttemptGap(ctx, tx, id)
}

// AttemptSummary returns node's durable attempt state in workflow id. ErrNotFound: id has no attempt ledger, or node
// is not one of its durable nodes.
func (s *SQLiteStore) AttemptSummary(ctx context.Context, id, node string) (AttemptSummary, error) {
	if err := validateWorkflowID(id); err != nil {
		return AttemptSummary{}, err
	}
	if node == "" {
		return AttemptSummary{}, fmt.Errorf("%w: AttemptSummary needs a node name", ErrValidation)
	}
	var (
		sum                                 AttemptSummary
		version                             string
		maxA, used, reserved, last, removed int64
		state                               int64
		next                                int64
	)
	err := s.db.QueryRowContext(ctx, `SELECT policy_version, max_attempts, used, reserved, state, next_eligible, last_seq,
		removed_through FROM node_attempts WHERE workflow_id = ? AND node_name = ?`, id, node).
		Scan(&version, &maxA, &used, &reserved, &state, &next, &last, &removed)
	if errors.Is(err, sql.ErrNoRows) {
		return AttemptSummary{}, fmt.Errorf("%w: workflow %q has no durable attempt state for node %q", ErrNotFound, id, node)
	}
	if err != nil {
		return AttemptSummary{}, classifyTxErr("attempt summary", err)
	}
	row, ok := decodeAttemptRow(maxA, used, reserved, state, next, 0)
	if !ok || last < 0 || removed < 0 {
		return AttemptSummary{}, fmt.Errorf("%w: workflow %q node %q: an inconsistent attempt summary", ErrCorruptData, id, node)
	}
	sum = AttemptSummary{WorkflowID: id, Node: node, PolicyVersion: version, MaxAttempts: row.maxAttempts,
		Used: row.used, State: row.state, Reserved: row.reserved, LastSequence: uint64(last), RemovedThrough: uint64(removed)}
	if sum.Used < sum.MaxAttempts {
		sum.Remaining = sum.MaxAttempts - sum.Used
	}
	if sum.State == AttemptStateDeferred {
		sum.NextEligible = time.Unix(0, next).UTC()
	}
	return sum, nil
}

// AttemptEvents returns up to limit (1..1000) attempt events of workflow id after sequence after, in sequence order:
// node's events, or every node's when node is "". Truncated reports that events after the cursor have been removed.
// ErrNotFound: id has no attempt ledger (or node is not one of its durable nodes).
func (s *SQLiteStore) AttemptEvents(ctx context.Context, id, node string, after uint64, limit int) (AttemptPage, error) {
	if err := validateWorkflowID(id); err != nil {
		return AttemptPage{}, err
	}
	if limit < 1 || limit > maxAttemptEventsPerPage {
		return AttemptPage{}, fmt.Errorf("%w: AttemptEvents limit %d is outside 1..%d", ErrValidation, limit,
			maxAttemptEventsPerPage)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return AttemptPage{}, classifyTxErr("attempt events", err)
	}
	defer tx.Rollback() //nolint:errcheck // read-only
	var removed int64
	if node == "" {
		err = tx.QueryRowContext(ctx, `SELECT removed_through FROM attempt_runs WHERE workflow_id = ?`, id).Scan(&removed)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT removed_through FROM node_attempts WHERE workflow_id = ? AND node_name = ?`,
			id, node).Scan(&removed)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return AttemptPage{}, fmt.Errorf("%w: workflow %q has no durable attempt history for %q", ErrNotFound, id, node)
	}
	if err != nil {
		return AttemptPage{}, classifyTxErr("attempt events", err)
	}
	if removed < 0 {
		return AttemptPage{}, fmt.Errorf("%w: workflow %q: a negative removed sequence", ErrCorruptData, id)
	}
	page := AttemptPage{Truncated: uint64(removed) > after}
	if after >= math.MaxInt64 {
		return page, nil
	}
	q := `SELECT seq, node_name, attempt, remaining, kind, reason, code, at, next_eligible, elapsed, elapsed_known
		FROM attempt_events WHERE workflow_id = ? AND seq > ? ORDER BY seq LIMIT ?`
	args := []any{id, int64(after), limit}
	if node != "" {
		q = `SELECT seq, node_name, attempt, remaining, kind, reason, code, at, next_eligible, elapsed, elapsed_known
		FROM attempt_events WHERE workflow_id = ? AND node_name = ? AND seq > ? ORDER BY seq LIMIT ?`
		args = []any{id, node, int64(after), limit}
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return AttemptPage{}, classifyTxErr("attempt events", err)
	}
	defer rows.Close() //nolint:errcheck // read-only
	for rows.Next() {
		var (
			ev                                                        AttemptEvent
			seq, attempt, remaining, kind, reason, code, at, next, el int64
			known                                                     int64
		)
		if err := rows.Scan(&seq, &ev.Node, &attempt, &remaining, &kind, &reason, &code, &at, &next, &el, &known); err != nil {
			return AttemptPage{}, fmt.Errorf("%w: attempt event: %w", ErrCorruptData, err)
		}
		if seq <= 0 || attempt < 1 || attempt > MaxDurableAttempts || remaining < 0 || remaining > MaxDurableAttempts-attempt ||
			(kind == int64(AttemptInterrupted)) != (reason != 0) || next < 0 ||
			kind < 1 || kind > int64(AttemptResolved) || reason < 0 || reason > int64(InterruptHalt) ||
			code < 0 || code > MaxPublicAttemptCode || el < 0 || (known != 0 && known != 1) {
			return AttemptPage{}, fmt.Errorf("%w: workflow %q: an inconsistent attempt event %d", ErrCorruptData, id, seq)
		}
		ev.Sequence, ev.WorkflowID = uint64(seq), id
		ev.Attempt, ev.Remaining = uint32(attempt), uint32(remaining)
		ev.Kind, ev.Reason, ev.Code = AttemptKind(kind), InterruptReason(reason), uint16(code)
		ev.At = time.Unix(0, at).UTC()
		if next > 0 {
			ev.NextEligible = time.Unix(0, next).UTC()
		}
		ev.Elapsed, ev.ElapsedKnown = time.Duration(el), known == 1
		page.Events = append(page.Events, ev)
	}
	if err := rows.Err(); err != nil {
		return AttemptPage{}, classifyTxErr("attempt events", err)
	}
	return page, nil
}

// AttemptRuns returns up to limit (1..1000) active direct bindings of the attempt ledger, in id order after the id
// after ("" = from the start): the runs a host drives after a process restart to recover their attempts. Retired runs
// and queued runs (recovered by their queue) are not listed. Prepared IDs belong to the host work
// list. Restore those with PrepareDrive and call ExecuteDrive.
func (s *SQLiteStore) AttemptRuns(ctx context.Context, after string, limit int) ([]AttemptRun, error) {
	if limit < 1 || limit > maxAttemptEventsPerPage {
		return nil, fmt.Errorf("%w: AttemptRuns limit %d is outside 1..%d", ErrValidation, limit, maxAttemptEventsPerPage)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT workflow_id, generation FROM attempt_runs
		WHERE workflow_id > ? AND active = 1 AND queued = 0
 AND CASE WHEN workflow_id GLOB 'wf-drive-*' THEN NOT EXISTS(
 SELECT 1 FROM drive_namespace n WHERE n.workflow_id=attempt_runs.workflow_id AND n.kind=2) ELSE 1 END
 ORDER BY workflow_id LIMIT ?`, after, limit)
	if err != nil {
		return nil, classifyTxErr("attempt runs", err)
	}
	defer rows.Close() //nolint:errcheck // read-only
	var out []AttemptRun
	for rows.Next() {
		var (
			r   AttemptRun
			gen int64
		)
		if err := rows.Scan(&r.WorkflowID, &gen); err != nil {
			return nil, fmt.Errorf("%w: attempt run: %w", ErrCorruptData, err)
		}
		if gen < 1 {
			return nil, fmt.Errorf("%w: attempt run %q is inconsistent", ErrCorruptData, r.WorkflowID)
		}
		r.Generation = uint64(gen)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, classifyTxErr("attempt runs", err)
	}
	return out, nil
}
