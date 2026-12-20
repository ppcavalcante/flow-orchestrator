package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// M26 R3d-2a: storage and guards for ready-mode runs driven by the work queue.
//
// A queued ready run is MANAGED: it has a ready_runs row, created only under the exact claim (or, from R3d-2d, the
// exact enqueue) that will drive it. A managed run's queue row, lease and journal change only through the queue
// authority that holds its current claim. Everything else is refused: by this binary with ErrReadyRunManaged, and by
// SQLite triggers for any other writer, an already-open connection of an older binary included. The triggers key on
// a discriminator (work_queue.ready_rev, leases.ready_rev) that only authorized writes bump, by exactly one.
//
// The run's sticky facts — a compensable completion was committed, a hard halt was committed — are guards, never
// verdicts: a terminal disposition of a managed run is decided inside the settlement transaction from those facts,
// the journal's rollback marker, the durable cancel intent and the drive's typed outcome (decideReady).
//
// In R3d-2a nothing binds a run in production: dispatch still refuses ready graphs, and every claim path of this
// binary skips managed rows (its dispatch capability is zero). The guards are in place before anything can need them.

// ErrReadyRunManaged reports that an operation was refused because its workflow is a queued ready run: only the
// queue drive holding its current claim may claim, settle, renew, release, drive, checkpoint or delete it. Ask for
// cancellation with CancelRunning (it records intent; the queue drive acts on it). It wraps ErrValidation, so every
// refusal — a RunRefusedError reason included — also matches ErrValidation.
var ErrReadyRunManaged = fmt.Errorf("%w: workflow is a queued ready run, changed only by its queue drive", ErrValidation)

// featureReadyQueue is enabled with the first managed run. An M26 binary that does not know it refuses to open the
// store; an older connection that is already open is held off by the ready_rev triggers.
const featureReadyQueue = "ready_queue.v1"

// Ready dispatch capabilities: the work a worker can drive. A managed row records the capability it needs; a claim
// path passes the capability of its caller, and skips (or, for a specific request, refuses) a row that needs more.
const (
	readyCapNone  = 0 // raw public claims
	readyCapQueue = 1 // an ordinary or scheduled ready run (R3d-2c)
	readyCapChild = 2 // a queued ready child (R3d-2d)
)

// readyDispatchCapability is what this binary's dispatch can drive.
const readyDispatchCapability = readyCapChild

// sqlReadyRunManagedMsg is the RAISE text of every ready-run guard trigger; sqlReadyMarkerMsg is that of the rollback
// marker guard (a write that would clear or change a managed run's rollback marker — a caller error).
const (
	sqlReadyRunManagedMsg = "flow-orchestrator: this run is a queued ready run; only its queue drive may change it"
	sqlReadyMarkerMsg     = "flow-orchestrator: the rollback marker of a queued ready run cannot be cleared or changed"
)

// readyRunMigrations add the writer discriminators (the idempotent ADD COLUMN pattern).
var readyRunMigrations = []string{
	"work_queue ADD COLUMN ready_rev INTEGER NOT NULL DEFAULT 0",
	"leases ADD COLUMN ready_rev INTEGER NOT NULL DEFAULT 0",
}

// readyRunSchema is installed LAST in NewSQLiteStore, after every column migration and every other trigger.
//
//   - ready_runs rows are never deleted; capability and bound_at never change; compensable and halted only rise.
//     A row is inserted only for an active (pending or claimed) queue row.
//   - trg_wq_ready_writer: a change of state, attempts, parked or claim_rev of a managed row must bump ready_rev by
//     exactly one. It watches the same columns as the receipt triggers, so an older claim (which bumps attempts) or
//     settlement (state, parked) is refused before any receipt changes.
//   - trg_wq_ready_rev: ready_rev only ever stays or rises by one (an unmanaged row's writes add zero).
//   - leases: a managed lease is never inserted without a discriminator, never updated without the exact bump (a
//     same-owner expiry refresh included) and never deleted.
//   - workflows: the journal anchor of an active managed run is never deleted (a managed full save keeps it), and its
//     rollback marker, once set, is never cleared and its trigger never changed (the rollback must finish under its
//     original trigger, and its settlement needs the proof of that).
const readyRunSchema = `
CREATE TABLE IF NOT EXISTS ready_runs (
    workflow_id TEXT    PRIMARY KEY,
    capability  INTEGER NOT NULL CHECK (capability IN (1, 2)),
    compensable INTEGER NOT NULL DEFAULT 0 CHECK (compensable IN (0, 1)),
    halted      INTEGER NOT NULL DEFAULT 0 CHECK (halted IN (0, 1)),
    bound_at    INTEGER NOT NULL
);
CREATE TRIGGER IF NOT EXISTS trg_ready_runs_insert BEFORE INSERT ON ready_runs
    WHEN NOT EXISTS (SELECT 1 FROM work_queue q WHERE q.workflow_id = NEW.workflow_id AND q.state IN ('pending', 'claimed'))
BEGIN SELECT RAISE(ABORT, '` + sqlReadyRunManagedMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_ready_runs_sticky BEFORE UPDATE ON ready_runs
    WHEN NEW.workflow_id IS NOT OLD.workflow_id OR NEW.capability IS NOT OLD.capability OR NEW.bound_at IS NOT OLD.bound_at
      OR NEW.compensable < OLD.compensable OR NEW.halted < OLD.halted
BEGIN SELECT RAISE(ABORT, '` + sqlReadyRunManagedMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_ready_runs_keep BEFORE DELETE ON ready_runs
BEGIN SELECT RAISE(ABORT, '` + sqlReadyRunManagedMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_wq_ready_writer BEFORE UPDATE OF state, attempts, parked, claim_rev ON work_queue
    WHEN EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = OLD.workflow_id) AND NEW.ready_rev IS NOT OLD.ready_rev + 1
BEGIN SELECT RAISE(ABORT, '` + sqlReadyRunManagedMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_wq_ready_rev BEFORE UPDATE OF ready_rev ON work_queue
    WHEN NEW.ready_rev IS NOT OLD.ready_rev AND NEW.ready_rev IS NOT OLD.ready_rev + 1
BEGIN SELECT RAISE(ABORT, '` + sqlReadyRunManagedMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_wq_ready_delete BEFORE DELETE ON work_queue
    WHEN EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = OLD.workflow_id)
BEGIN SELECT RAISE(ABORT, '` + sqlReadyRunManagedMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_leases_ready_insert BEFORE INSERT ON leases
    WHEN NEW.ready_rev = 0 AND EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = NEW.workflow_id)
BEGIN SELECT RAISE(ABORT, '` + sqlReadyRunManagedMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_leases_ready_update BEFORE UPDATE ON leases
    WHEN EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = OLD.workflow_id) AND NEW.ready_rev IS NOT OLD.ready_rev + 1
BEGIN SELECT RAISE(ABORT, '` + sqlReadyRunManagedMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_leases_ready_delete BEFORE DELETE ON leases
    WHEN EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = OLD.workflow_id)
BEGIN SELECT RAISE(ABORT, '` + sqlReadyRunManagedMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_workflows_ready_marker BEFORE UPDATE ON workflows
    WHEN OLD.rolling_back <> 0 AND (NEW.rolling_back = 0 OR NEW.trigger_cause IS NOT OLD.trigger_cause)
     AND EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = OLD.id)
BEGIN SELECT RAISE(ABORT, '` + sqlReadyMarkerMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_workflows_ready_delete BEFORE DELETE ON workflows
    WHEN EXISTS (SELECT 1 FROM ready_runs r JOIN work_queue q ON q.workflow_id = r.workflow_id
                  WHERE r.workflow_id = OLD.id AND q.state IN ('pending', 'claimed'))
BEGIN SELECT RAISE(ABORT, '` + sqlReadyRunManagedMsg + `'); END;`

// readyManagedError is the refusal of op on a managed workflow.
func readyManagedError(op, workflowID string) error {
	return fmt.Errorf("%w: %s %q", ErrReadyRunManaged, op, workflowID)
}

// isReadyManaged reports whether workflowID is a managed ready run, read through q (a transaction for a decision that
// must hold at its write). Membership never ends, so a "managed" answer stays true.
func isReadyManaged(ctx context.Context, q rowQuerier, workflowID string) (bool, error) {
	var n int
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM ready_runs WHERE workflow_id = ?)`, workflowID).Scan(&n); err != nil {
		return false, classifyTxErr("ready run check", err)
	}
	return n == 1, nil
}

// refuseReadyManaged returns the refusal of op when workflowID is managed, and fails closed on a read error.
func refuseReadyManaged(ctx context.Context, q rowQuerier, op, workflowID string) error {
	managed, err := isReadyManaged(ctx, q, workflowID)
	if err != nil {
		return err
	}
	if managed {
		return readyManagedError(op, workflowID)
	}
	return nil
}

// refuseReadyManagedNow is refuseReadyManaged for a public single-statement writer, read under s.mu. Membership never
// ends, so a run bound after this read is still refused by the triggers at the write itself.
func (s *SQLiteStore) refuseReadyManagedNow(op, workflowID string) error {
	return refuseReadyManaged(context.Background(), s.db, op, workflowID)
}

// queueAuthority is the authority of a queue drive over a managed run: its exact claim. A drive fence carrying one may
// write the run's journal; every write re-checks it in its own transaction (checkQueueAuthorityLocked).
type queueAuthority struct {
	claim claimRef
	// factsOf, when set, derives the sticky facts from the snapshot a journal write is writing; that write records
	// them in its own transaction (R3d-2b). It runs under the store lock and must not take mu.
	factsOf func(*WorkflowData) (compensable, halted bool)
	// durable: the drive of a queued durable run (M26 R4d-3): its run is bound to a queued attempt ledger, which its
	// ownership checks require instead of refusing.
	durable bool

	// lost latches the loss of the claim, or the inability to verify it (R3d-2b): once set, nothing is admitted and no
	// authorized write is made. It never clears.
	lost atomic.Bool
	// lastRev is the journal revision the latest committed journal write of this authority produced (set only after
	// its COMMIT). A caller proving a final save clears it first and reads it after that save.
	lastRev atomic.Int64

	// mu serializes settlement with renewal (the 2c heartbeat); closed is set when the drive's settlement is final.
	// Lock order: mu before the store's lock.
	mu     sync.Mutex
	closed bool

	// run is the queue drive this authority serves (nil for an authority made only to write, as tests do).
	run *queueRun

	// guard is the lease guard of the dispatch that owns this claim (M26 R5a-2; nil: none). Its loss makes the
	// authority unusable, exactly like the lost latch.
	guard *leaseGuard
}

// usable reports whether a write under a may still be made: the claim is not known lost and settlement is not final.
// Only the lost latch is read without mu; closed is read under it by the writers that take mu.
func (a *queueAuthority) usable() bool { return !a.lost.Load() && a.guard.check() == nil }

// checkExactClaimLocked refuses (ErrFencedOut) unless c is workflowID's current claim: the latest receipt, still
// open, under a lease at exactly c's token with an owner, on a claimed row. An expired lease that nobody has taken
// over keeps its token; a released one has no owner and no longer authorizes anything.
func checkExactClaimLocked(ctx context.Context, q rowQuerier, workflowID string, c claimRef) error {
	if c.token == 0 || c.seq == 0 {
		return fmt.Errorf("%w: %q: no queue claim", ErrFencedOut, workflowID)
	}
	var (
		latest, disp, leaseToken sql.NullInt64
		owner, state             sql.NullString
	)
	err := q.QueryRowContext(ctx, `SELECT
		(SELECT MAX(claim_seq) FROM dispatch_receipts WHERE workflow_id = ?1),
		(SELECT disposition FROM dispatch_receipts WHERE claim_seq = ?2 AND workflow_id = ?1 AND token = ?3),
		(SELECT fencing_token FROM leases WHERE workflow_id = ?1),
		(SELECT owner_id FROM leases WHERE workflow_id = ?1),
		(SELECT state FROM work_queue WHERE workflow_id = ?1)`,
		workflowID, int64(c.seq), int64(c.token)).Scan(&latest, &disp, &leaseToken, &owner, &state) //nolint:gosec // a claim sequence fits int64
	if err != nil {
		return classifyTxErr("ready claim check", err)
	}
	switch {
	case !latest.Valid || latest.Int64 != int64(c.seq), //nolint:gosec // a claim sequence fits int64
		!disp.Valid || disp.Int64 != int64(DispositionUnknown),
		!leaseToken.Valid || leaseToken.Int64 != int64(c.token),
		!owner.Valid || owner.String == "",
		c.guard != nil && (c.guard.owner != owner.String || c.guard.id != workflowID ||
			c.guard.token != c.token || c.guard.seq != c.seq),
		!state.Valid || state.String != wqClaimed:
		return fmt.Errorf("%w: %q: claim %d is not the current open claim", ErrFencedOut, workflowID, c.seq)
	}
	return nil
}

// checkQueueAuthorityLocked authorizes a journal write of a managed run (or refuses one that is not managed but
// carries an authority): the drive's own claim must be the current open claim, the inherited conditions must hold, and
// the lease is renewed under the discriminator in the same transaction.
//
// d is the snapshot a journal write is writing (nil otherwise); the facts recorded are derived from it.
func (s *SQLiteStore) checkQueueAuthorityLocked(ctx context.Context, tx *sql.Tx, workflowID string, f driveFence, managed bool, d *WorkflowData) error {
	switch {
	case !managed:
		return fmt.Errorf("%w: %q is not a queued ready run", ErrValidation, workflowID)
	case f.queue == nil:
		return readyManagedError("journal write", workflowID)
	case !f.bound || f.token != f.queue.claim.token:
		return fmt.Errorf("%w: %q: the drive is not bound to its queue claim", ErrValidation, workflowID)
	case !f.queue.usable():
		return fmt.Errorf("%w: %q: this drive lost its queue claim", ErrFencedOut, workflowID)
	}
	if n := len(f.conds); n > 0 && f.conds[n-1].id != workflowID {
		return fmt.Errorf("%w: a write of %q under the fence of the drive of %q", ErrValidation, workflowID, f.conds[n-1].id)
	}
	// R3d-2b: a write that cannot confirm the claim latches its loss — a drive learns it from its own write, never
	// from an error an action returned.
	err := s.checkLiveCondsLocked(ctx, tx, f.conds)
	if err == nil {
		err = checkExactClaimLocked(ctx, tx, workflowID, f.queue.claim)
	}
	if err != nil {
		// The guarded renewal has a local read budget. Its transaction
		// must roll back successfully before the renewer can retry.
		if f.guard != nil && ctx.Err() == context.DeadlineExceeded && errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return f.latchOnFail(err)
	}
	if g := f.queue.guard; g != nil {
		// M26 R5a-2: a guarded claim renews only under its exact owner, at a checked expiry; zero rows is decided by the
		// grant itself, never assumed a takeover.
		expiry, err := s.checkedExpiry(s.clock.Now())
		if err != nil {
			return g.lose(fmt.Errorf("%w: %w", errLeaseUncertain, err))
		}
		res, err := tx.ExecContext(ctx, `UPDATE leases SET expiry = ?, lease_rev = lease_rev + 1, ready_rev = ready_rev + 1
		WHERE workflow_id = ? AND fencing_token = ? AND owner_id = ?`, expiry, workflowID, int64(f.token), g.owner)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			f.queue.lost.Store(true)
			return g.lose(g.refusedGrant(tx))
		}
	} else if err := execOneRow(ctx, tx, "ready lease renewal", `UPDATE leases SET expiry = ?, lease_rev = lease_rev + 1, ready_rev = ready_rev + 1
		WHERE workflow_id = ? AND fencing_token = ? AND owner_id <> ''`,
		s.leaseExpiryNanos(), workflowID, int64(f.token)); err != nil {
		return err
	}
	if d != nil && f.queue.factsOf != nil {
		compensable, halted := f.queue.factsOf(d)
		return markReadyFacts(ctx, tx, workflowID, compensable, halted)
	}
	return nil
}

// noteQueueRev records, after a journal write's COMMIT, the revision it produced on the drive's authority.
func noteQueueRev(f driveFence, ar anchorRev) {
	if ar.managed && f.queue != nil {
		f.queue.lastRev.Store(ar.pre + 1)
	}
}

// markReadyFacts records a run's sticky facts in the transaction of the journal write that committed them. Exactly
// one row must change; anything else rolls the whole write back.
func markReadyFacts(ctx context.Context, tx *sql.Tx, workflowID string, compensable, halted bool) error {
	return execOneRow(ctx, tx, "ready run facts", `UPDATE ready_runs SET compensable = MAX(compensable, ?), halted = MAX(halted, ?) WHERE workflow_id = ?`,
		boolToInt(compensable), boolToInt(halted), workflowID)
}

// bindReadyRunClaimed makes workflowID a managed run needing capability, under c — which must be its current open
// claim — inside tx. The first binding refuses a run that already has journal progress (R3d-2 adopts nothing) and
// enables featureReadyQueue; both writes are read back. Binding again with the same capability is a no-op that keeps
// the run's facts and progress. The enqueue-time binding of a queued child is bindReadyChildLocked (R3d-2d).
func bindReadyRunClaimed(ctx context.Context, tx *sql.Tx, workflowID string, c claimRef, capability int) error {
	if capability != readyCapQueue && capability != readyCapChild {
		return fmt.Errorf("%w: bind %q: unsupported ready capability %d", ErrValidation, workflowID, capability)
	}
	if err := checkExactClaimLocked(ctx, tx, workflowID, c); err != nil {
		return err
	}
	var have sql.NullInt64
	switch err := tx.QueryRowContext(ctx, `SELECT capability FROM ready_runs WHERE workflow_id = ?`, workflowID).Scan(&have); {
	case err == nil:
		if have.Int64 != int64(capability) {
			return fmt.Errorf("%w: bind %q: bound with capability %d, not %d", ErrValidation, workflowID, have.Int64, capability)
		}
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return classifyTxErr("ready bind read", err)
	}
	return bindReadyRowLocked(ctx, tx, workflowID, capability)
}

// bindReadyRowLocked is a first binding inside tx: it refuses a run that already has journal progress, records the
// marker and enables featureReadyQueue, and reads both back.
func bindReadyRowLocked(ctx context.Context, tx *sql.Tx, workflowID string, capability int) error {
	var progress int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM workflows WHERE id = ?)`, workflowID).Scan(&progress); err != nil {
		return classifyTxErr("ready bind journal", err)
	}
	if progress == 1 {
		return fmt.Errorf("%w: bind %q: the run already has journal progress", ErrValidation, workflowID)
	}
	if err := execOneRow(ctx, tx, "ready bind", `INSERT INTO ready_runs(workflow_id, capability, bound_at) VALUES (?, ?, ?) ON CONFLICT(workflow_id) DO NOTHING`,
		workflowID, capability, unixNanoNow()); err != nil {
		return err
	}
	if err := enableEngineFeature(ctx, tx, featureReadyQueue); err != nil {
		return err
	}
	var bound, enabled int
	if err := tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM ready_runs WHERE workflow_id = ? AND capability = ?),
		(SELECT COUNT(*) FROM engine_features WHERE name = ?)`, workflowID, capability, featureReadyQueue).Scan(&bound, &enabled); err != nil {
		return classifyTxErr("ready bind read-back", err)
	}
	if bound != 1 || enabled != 1 {
		return fmt.Errorf("%w: bind %q: binding not recorded", ErrCorruptData, workflowID)
	}
	return nil
}

// bindReadyChildLocked binds a queued child whose type builds a ready graph at its enqueue (M26 R3d-2d), inside the
// enqueue transaction and only for the row that transaction inserted: a child id that already has a journal (an
// earlier direct child, say) is refused, so the enqueue rolls back whole. A pinned child also needs
// featureChildVersion, which the enqueue enabled; it is read back here.
func bindReadyChildLocked(ctx context.Context, tx *sql.Tx, childID string, pinned bool) error {
	if err := bindReadyRowLocked(ctx, tx, childID, readyCapChild); err != nil {
		return err
	}
	if !pinned {
		return nil
	}
	var enabled int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM engine_features WHERE name = ?`, featureChildVersion).Scan(&enabled); err != nil {
		return classifyTxErr("ready child pin read-back", err)
	}
	if enabled != 1 {
		return fmt.Errorf("%w: bind %q: the child version feature is not recorded", ErrCorruptData, childID)
	}
	return nil
}

// bindReadyForDispatch binds workflowID, claimed under c, as a queued ready run on its first dispatch (R3d-2c), in its
// own transaction. ErrValidation: the run already has journal progress (nothing adopted) or another capability;
// ErrFencedOut: c is not the current open claim; any other error leaves the bind's outcome unknown.
func (s *SQLiteStore) bindReadyForDispatch(workflowID string, c claimRef) error {
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return classifyTxErr("ready dispatch bind begin", err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	if err := bindReadyRunClaimed(ctx, tx, workflowID, c, readyCapQueue); err != nil {
		return err
	}
	if err := c.guard.check(); err != nil { // M26 R5a-2: the last authorization before COMMIT
		return err
	}
	if err := tx.Commit(); err != nil {
		return classifyTxErr("ready dispatch bind commit", err)
	}
	return nil
}

// readyFacts is the durable state a managed run's settlement decides from, read in the settlement transaction.
type readyFacts struct {
	capability      int
	compensable     bool // a compensable completion was committed (sticky)
	halted          bool // a hard halt was committed (sticky)
	hasJournal      bool
	rollingBack     bool
	trigger         TriggerCause
	journalRev      int64
	cancelRequested bool
	attempts        int
}

// checkReadyConsistent refuses facts no drive can have committed (ErrCorruptData). It needs no graph, so settlement,
// the queue drive's entry and its redirect share it (R3d-2b); the graph-aware checks run at load (checkReadyJournal).
func checkReadyConsistent(f readyFacts) error {
	var why string
	switch {
	case f.rollingBack && f.trigger != TriggerFailure && f.trigger != TriggerCanceled:
		why = "rollback with no ready trigger"
	case !f.rollingBack && f.trigger != TriggerNone:
		why = "a trigger without a rollback"
	case f.rollingBack && f.trigger == TriggerFailure && !f.halted:
		why = "a failure rollback without a committed halt"
	case f.rollingBack && f.trigger == TriggerCanceled && f.halted:
		why = "a cancellation rollback after a committed halt"
	case f.rollingBack && f.trigger == TriggerCanceled && !f.cancelRequested:
		why = "a cancellation rollback without a committed cancellation request"
	case f.halted && f.compensable && !f.rollingBack:
		why = "a halted run with compensable work and no rollback"
	case (f.rollingBack || f.halted || f.compensable) && !f.hasJournal:
		why = "run facts with no journal"
	default:
		return nil
	}
	return fmt.Errorf("%w: ready settlement: %s", ErrCorruptData, why)
}

// readReadyFacts reads the facts of a managed run (ok=false: not managed).
func readReadyFacts(ctx context.Context, q rowQuerier, workflowID string) (f readyFacts, ok bool, err error) {
	var (
		journal          int
		rollingBack, trg sql.NullInt64
		cancel           sql.NullInt64
		attempts         sql.NullInt64
		state            sql.NullString
	)
	err = q.QueryRowContext(ctx, `SELECT r.capability, r.compensable, r.halted,
		       w.id IS NOT NULL, w.rolling_back, w.trigger_cause,
		       COALESCE((SELECT rev FROM journal_revs j WHERE j.workflow_id = r.workflow_id), 0),
		       q.cancel_requested, q.attempts, q.state
		  FROM ready_runs r
		  LEFT JOIN work_queue q ON q.workflow_id = r.workflow_id
		  LEFT JOIN workflows w ON w.id = r.workflow_id
		 WHERE r.workflow_id = ?`, workflowID).Scan(&f.capability, &f.compensable, &f.halted,
		&journal, &rollingBack, &trg, &f.journalRev, &cancel, &attempts, &state)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return readyFacts{}, false, nil
	case err != nil:
		return readyFacts{}, false, classifyTxErr("ready facts", err)
	case !state.Valid || !attempts.Valid:
		return readyFacts{}, false, fmt.Errorf("%w: ready run %q has no queue row", ErrCorruptData, workflowID)
	}
	f.hasJournal = journal == 1
	switch {
	case f.hasJournal && (rollingBack.Int64 < 0 || rollingBack.Int64 > 1):
		return readyFacts{}, false, fmt.Errorf("%w: ready run %q: rolling_back %d", ErrCorruptData, workflowID, rollingBack.Int64)
	case f.hasJournal && (trg.Int64 < int64(TriggerNone) || trg.Int64 > int64(TriggerDeadlineExceeded)):
		return readyFacts{}, false, fmt.Errorf("%w: ready run %q: trigger cause %d", ErrCorruptData, workflowID, trg.Int64)
	case f.hasJournal && f.journalRev <= 0:
		return readyFacts{}, false, fmt.Errorf("%w: ready run %q has a journal with no revision", ErrCorruptData, workflowID)
	}
	f.rollingBack = rollingBack.Int64 == 1
	f.trigger = TriggerCause(trg.Int64) //nolint:gosec // range-checked above
	f.cancelRequested = cancel.Valid
	f.attempts = int(attempts.Int64)
	return f, true, nil
}

// readyOutcome is the typed result a queue drive settles a managed run with — what this invocation established, never
// an error matched by errors.Is.
type readyOutcome uint8

const (
	readySucceeded  readyOutcome = iota + 1 // every node settled, validated
	readyParked                             // a genuine wait (signal, timer, approval, child)
	readyRetry                              // a transient infrastructure fault
	readyShutdown                           // this invocation's own interruption, no cancellation acted on
	readyFallback                           // recovery cannot proceed now: leave the open claim for a later owner
	readyPoison                             // a failure with no committed halt (factory, seed, identity, ...)
	readyHalted                             // a hard halt this drive committed
	readyCancelled                          // a validated cancellation with nothing to compensate
	readyRolledBack                         // a finished rollback; needs the drive's proof
	// readyUnavailable: no runnable definition for this run (its factory failed, built nothing or not a ready graph,
	// or the definition was rejected during a cancellation pass) — M26 R3d-2c. Decided without running anything.
	readyUnavailable
)

// rollbackProof is the evidence that a rollback finished: built only by the drive that confirmed the final save of
// that rollback (R3d-2b), for its own claim, the stored trigger and the journal revision that save produced.
type rollbackProof struct {
	dag        *DAG
	claim      claimRef
	trigger    TriggerCause
	journalRev int64
}

// readySettle is the authority to settle a managed run: the drive's typed outcome and, for a finished rollback, its
// proof.
type readySettle struct {
	outcome     readyOutcome
	proof       *rollbackProof
	maxAttempts int
	// wake is a queued durable drive's proposed wake information for a forward park (M26 R4d-2, P3).
	wake *parkWake
	// Set inside a timed settlement and published on this handle only after commit.
	pollDeadline time.Time
	// probe asks only whether the claim was superseded (R3d-2b): a superseded claim's own receipt gets at most its
	// executed mark; a current claim gets errClaimStillCurrent and nothing is written.
	probe bool
}

var (
	// errSettleRedirectCancel: a cancellation was requested before this settlement; nothing was written. The drive
	// runs the cancellation under the same claim and settles again.
	errSettleRedirectCancel = errors.New("ready settlement: cancellation requested; run the cancellation first")
	// errSettleBlocked: the run owes work that this outcome cannot discharge (an unproven rollback, compensable work
	// that may not be abandoned). decideReady returns it; settlement turns it into a HOLD in the same transaction
	// (R3d-2c): the receipt closes LeftClaimed, the row parks off the running slot and its lease gets a fresh expiry.
	errSettleBlocked = errors.New("ready settlement: the run owes a rollback or compensation; left for recovery")
)

// decideReady is the disposition a managed run may be settled with, by precedence: a rollback in progress keeps its
// trigger and settles only with proof; a committed halt is final (even after a late cancel); a requested cancellation
// takes over every outcome but its own; otherwise the outcome decides, and compensable work is never abandoned.
// proven says p was validated against the claim, the stored trigger and the journal revision.
func decideReady(f readyFacts, o readyOutcome, proven bool, maxAttempts int) (Disposition, error) {
	corrupt := func(why string) (Disposition, error) {
		return DispositionUnknown, fmt.Errorf("%w: ready settlement: %s", ErrCorruptData, why)
	}
	if err := checkReadyConsistent(f); err != nil {
		return DispositionUnknown, err
	}
	if o == readyFallback {
		return DispositionLeftClaimed, nil
	}
	if o == readyUnavailable { // R3d-2c: nothing can run; decide from the durable facts alone
		switch {
		case f.rollingBack:
			return DispositionUnknown, errSettleBlocked // a capable definition must prove the rollback
		case f.halted:
			return DispositionFailed, nil
		case f.cancelRequested && !f.hasJournal:
			return DispositionCancelled, nil
		case f.cancelRequested, f.compensable:
			return DispositionUnknown, errSettleBlocked // the cancellation (or the debt) needs a validated definition
		default:
			return DispositionFailed, nil
		}
	}
	needsJournal := o == readySucceeded || o == readyParked || o == readyHalted || o == readyRolledBack
	if needsJournal && !f.hasJournal {
		return corrupt("an outcome with no journal")
	}
	retry := func(abandon bool) (Disposition, error) {
		if f.attempts < maxAttempts {
			return DispositionRequeued, nil
		}
		if abandon {
			return DispositionFailed, nil
		}
		return DispositionUnknown, errSettleBlocked
	}
	switch {
	case f.rollingBack:
		switch o {
		case readyRolledBack:
			if !proven {
				return DispositionUnknown, errSettleBlocked
			}
			if f.trigger == TriggerFailure {
				return DispositionFailed, nil
			}
			return DispositionCancelled, nil
		case readyShutdown:
			return DispositionLeftClaimed, nil
		case readyRetry:
			return retry(false)
		case readyPoison, readyHalted:
			return DispositionUnknown, errSettleBlocked
		default:
			return corrupt("an outcome that ignores the rollback in progress")
		}
	case f.halted:
		switch o {
		case readyShutdown:
			return DispositionLeftClaimed, nil
		case readyRetry, readyPoison, readyHalted, readyCancelled:
			return DispositionFailed, nil
		default:
			return corrupt("an outcome that ignores the committed halt")
		}
	case f.cancelRequested:
		switch o {
		case readyCancelled:
			if f.compensable {
				return DispositionUnknown, errSettleRedirectCancel // compensable work needs the rollback marker first
			}
			return DispositionCancelled, nil
		case readyHalted, readyRolledBack:
			return corrupt("an outcome with no durable halt or rollback")
		default:
			return DispositionUnknown, errSettleRedirectCancel
		}
	default:
		switch o {
		case readySucceeded:
			return DispositionDone, nil
		case readyParked:
			return DispositionParked, nil
		case readyRetry:
			return retry(!f.compensable)
		case readyShutdown:
			return DispositionLeftClaimed, nil
		case readyPoison:
			if f.compensable {
				return DispositionUnknown, errSettleBlocked
			}
			return DispositionFailed, nil
		default:
			return corrupt("an outcome with no durable halt, rollback or cancellation")
		}
	}
}

// decideReadyDurable is decideReady with a queued durable run's obligations (M26 R4d, S5), in order: unreadable or
// inconsistent claim facts write nothing; with the exact claim, an inconsistent ledger or an Open reservation is a
// protected hold; the R3 halt, rollback and cancellation precedence (a cancellation beats a forward park), proof match
// and one-pass redirect are kept; a forward park keeps every wake (deferred, blocking and late pending requests alone
// never force a hold); and no other disposition (terminal, requeued, or a plain left-claimed shutdown or fallback) is
// allowed while anything is owed: those are held.
// A run without obligations (ob.bound false, or nothing owed) is decided exactly as decideReady.
func decideReadyDurable(f readyFacts, o readyOutcome, proven bool, maxAttempts int, ob attemptObligations,
	obErr error) (Disposition, error) {
	if err := checkReadyConsistent(f); err != nil {
		return DispositionUnknown, err
	}
	switch {
	case obErr != nil: // ErrCorruptData: the ledger, not the claim, is inconsistent
		return DispositionUnknown, errSettleBlocked
	case ob.retired: // an exact open claim cannot coexist with an already retired binding
		return DispositionUnknown, errSettleBlocked
	case ob.open > 0:
		return DispositionUnknown, errSettleBlocked
	}
	d, err := decideReady(f, o, proven, maxAttempts) // halt, rollback and cancellation precedence; the one-pass redirect
	if err != nil {
		return d, err
	}
	switch d {
	case DispositionDone, DispositionFailed, DispositionCancelled, DispositionLeftClaimed, DispositionRequeued:
		if ob.any() { // only a park keeps its obligations as wakes
			return DispositionUnknown, errSettleBlocked
		}
	}
	return d, nil
}

// decideReadyLocked decides a managed run's settlement inside the settlement transaction: c must be the exact open
// claim, a proof must match c, the stored trigger and the current journal revision.
func decideReadyLocked(ctx context.Context, tx *sql.Tx, workflowID string, c claimRef, rs *readySettle) (Disposition, bool, error) {
	if err := checkExactClaimLocked(ctx, tx, workflowID, c); err != nil {
		return DispositionUnknown, false, err
	}
	f, ok, err := readReadyFacts(ctx, tx, workflowID)
	if err != nil {
		return DispositionUnknown, false, err
	}
	if !ok {
		return DispositionUnknown, false, fmt.Errorf("%w: %q is not a queued ready run", ErrValidation, workflowID)
	}
	proven := false
	if p := rs.proof; p != nil {
		if rs.outcome != readyRolledBack {
			return DispositionUnknown, false, fmt.Errorf("%w: ready settlement of %q: a proof without a rollback outcome", ErrValidation, workflowID)
		}
		if p.claim != c || p.trigger != f.trigger || !f.rollingBack || p.journalRev != f.journalRev {
			return DispositionUnknown, false, fmt.Errorf("%w: ready settlement of %q: the rollback proof does not match the run", ErrCorruptData, workflowID)
		}
		proven = true
	}
	// M26 R4d (S5): a queued durable run's obligations, read in this transaction from its ledger.
	ob, obErr := readAttemptObligationsTx(ctx, tx, workflowID)
	if obErr != nil && !errors.Is(obErr, ErrCorruptData) {
		return DispositionUnknown, false, obErr // unreadable: no write
	}
	d, err := decideReadyDurable(f, rs.outcome, proven, rs.maxAttempts, ob, obErr)
	// Corruption can leave the reader unable to return a binding. The hold
	// still belongs to the FULL runner, even when its pre-read missed the row.
	return d, ob.bound || obErr != nil, err
}
