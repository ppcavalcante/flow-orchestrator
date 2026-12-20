package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
)

// Disposition is what a dispatch did with the item it claimed (M26 R6). Every value but DispositionUnknown and
// DispositionNoWork is reported only from the fenced state change that made it, or from a consistent read that
// attributes the outcome to the same claim — never inferred from a nil action error, a checkpoint, the clock, or
// another worker's later completion. The numeric values are persisted in dispatch receipts: never renumber.
type Disposition uint8

const (
	// DispositionUnknown means the outcome could not be confirmed (an ambiguous commit), or — in a receipt — the claim is
	// still open. Reconcile with DispatchOutcome before retrying.
	DispositionUnknown Disposition = iota
	// DispositionNoWork means nothing was claimed (an empty registry or no eligible item).
	DispositionNoWork
	// DispositionDone means this claim recorded the item done.
	DispositionDone
	// DispositionFailed means this claim recorded the item failed (poison, an exhausted retry budget, a factory, seed or
	// pin failure, or a finished rollback).
	DispositionFailed
	// DispositionCancelled means this claim recorded the item cancelled (operator intent).
	DispositionCancelled
	// DispositionRequeued means this claim returned the item to pending for a retry.
	DispositionRequeued
	// DispositionParked means this claim recorded the item parked (a durable suspend awaiting a signal).
	DispositionParked
	// DispositionLeftClaimed means this claim made no terminal write and the item stays claimed for a successor (a
	// graceful drain, unknown cancel intent, an unfinished rollback, or a lapsed lease nobody has taken yet).
	DispositionLeftClaimed
	// DispositionSuperseded means this claim provably lost ownership — a newer claim of the same item exists.
	DispositionSuperseded
)

var dispositionNames = [...]string{"unknown", "no-work", "done", "failed", "cancelled", "requeued", "parked",
	"left-claimed", "superseded"}

func (d Disposition) String() string {
	if int(d) < len(dispositionNames) {
		return dispositionNames[d]
	}
	return fmt.Sprintf("Disposition(%d)", uint8(d))
}

// DispatchResult reports one dispatch: the item the claim returned and what this claim did with it.
type DispatchResult struct {
	WorkflowID, Type string
	// Claimed: a claim committed (false only with DispositionNoWork).
	Claimed bool
	// Executed: the drive entered Workflow.Execute. It does not assert that any action ran. In a receipt read back
	// from the store it is as recorded by the claim's own settlement (false for a claim its owner never settled, and
	// for one settled through MarkDone/MarkFailed/MarkForRetry, which do not know).
	Executed    bool
	Disposition Disposition
	// ClaimSequence identifies the claim incarnation: a store-issued sequence, unique across the store and never
	// reused, assigned when the claim commits (independent of retry counters). 0 when nothing was claimed.
	ClaimSequence uint64
}

// ErrDispositionUnknown matches a *DispositionUnknownError: a dispatch whose outcome could not be confirmed.
var ErrDispositionUnknown = errors.New("dispatch disposition unknown")

// DispositionUnknownError reports a claim whose settlement could not be confirmed: the store write that records it
// failed or its commit was ambiguous, or the item left the claimed state without a newer claim. The claim's
// identity is known; reconcile with DispatchOutcome(WorkflowID, ClaimSequence) before acting on it.
type DispositionUnknownError struct {
	WorkflowID    string
	ClaimSequence uint64
	// Cause is the settlement failure; ExecErr is the drive's own error (nil when the drive succeeded).
	Cause, ExecErr error
}

func (e *DispositionUnknownError) Error() string {
	msg := fmt.Sprintf("dispatch of %q (claim %d): disposition unknown: %v", e.WorkflowID, e.ClaimSequence, e.Cause)
	if e.ExecErr != nil {
		msg += fmt.Sprintf(" (execution: %v)", e.ExecErr)
	}
	return msg
}

// Is matches ErrDispositionUnknown.
func (e *DispositionUnknownError) Is(target error) bool { return target == ErrDispositionUnknown }

// Unwrap exposes both the settlement cause and the execution error to errors.Is / errors.As.
func (e *DispositionUnknownError) Unwrap() []error {
	errs := []error{e.Cause}
	if e.ExecErr != nil {
		errs = append(errs, e.ExecErr)
	}
	return errs
}

// dispatchReceiptSchema keeps one receipt per claim (M26 R6). Receipts are written by TRIGGERS on the queue's own state
// changes, so every binary's writes are recorded — including binaries that predate receipts:
//   - every claim path raises attempts on a claimed row → opens a receipt from the lease (owner, token);
//   - a token bump (any newer claim) marks older open receipts superseded;
//   - a transition out of claimed (done/failed/cancelled, or back to pending = requeued), or a park, closes the open
//     receipt of the claim that holds the live lease — the writer's own claim, since every such write is fenced.
//
// A closed receipt is never reopened or rewritten. AUTOINCREMENT: a claim sequence is never reused, even after
// receipts are pruned. Disposition numbers are the Disposition constants.
const dispatchReceiptSchema = `
CREATE TABLE IF NOT EXISTS dispatch_receipts (
    claim_seq   INTEGER PRIMARY KEY AUTOINCREMENT,
    workflow_id TEXT    NOT NULL,
    type        TEXT    NOT NULL,
    owner_id    TEXT    NOT NULL,
    token       INTEGER NOT NULL,
    executed    INTEGER NOT NULL DEFAULT 0,
    disposition INTEGER NOT NULL DEFAULT 0,
    claimed_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_dispatch_receipts_owner ON dispatch_receipts(owner_id, claim_seq);
CREATE INDEX IF NOT EXISTS idx_dispatch_receipts_item  ON dispatch_receipts(workflow_id, token);
CREATE TRIGGER IF NOT EXISTS trg_dispatch_receipt_open AFTER UPDATE OF attempts ON work_queue
    WHEN NEW.attempts > OLD.attempts AND NEW.state = 'claimed'
BEGIN
    INSERT INTO dispatch_receipts(workflow_id, type, owner_id, token, claimed_at)
    SELECT NEW.workflow_id, NEW.type, l.owner_id, l.fencing_token, NEW.updated_at FROM leases l
     WHERE l.workflow_id = NEW.workflow_id;
END;
CREATE TRIGGER IF NOT EXISTS trg_dispatch_receipt_supersede AFTER UPDATE OF fencing_token ON leases
    WHEN NEW.fencing_token > OLD.fencing_token
BEGIN
    UPDATE dispatch_receipts SET disposition = 8
     WHERE workflow_id = NEW.workflow_id AND token < NEW.fencing_token AND disposition = 0;
END;
CREATE TRIGGER IF NOT EXISTS trg_dispatch_receipt_settle AFTER UPDATE OF state ON work_queue
    WHEN OLD.state = 'claimed' AND NEW.state IN ('done', 'failed', 'cancelled', 'pending')
BEGIN
    UPDATE dispatch_receipts
       SET disposition = CASE NEW.state WHEN 'done' THEN 2 WHEN 'failed' THEN 3 WHEN 'cancelled' THEN 4 ELSE 5 END
     WHERE workflow_id = NEW.workflow_id AND disposition = 0
       AND token = (SELECT fencing_token FROM leases WHERE workflow_id = NEW.workflow_id AND owner_id <> '');
END;
CREATE TRIGGER IF NOT EXISTS trg_dispatch_receipt_park AFTER UPDATE OF parked ON work_queue
    WHEN NEW.parked IS NOT NULL AND NEW.state = 'claimed'
BEGIN
    UPDATE dispatch_receipts SET disposition = 6
     WHERE workflow_id = NEW.workflow_id AND disposition = 0
       AND token = (SELECT fencing_token FROM leases WHERE workflow_id = NEW.workflow_id AND owner_id <> '');
END;`

// errNotSettled: this claim is still the current one but the transition matched no row (for a requeue: the retry
// budget is spent; otherwise the item is no longer claimed). Nothing was written.
var errNotSettled = errors.New("the claimed item did not take the transition")

// claimRef names one claim incarnation: its fencing token and its receipt sequence. A settlement needs both: a handle
// that holds a token but recorded no queue claim (a direct Claim) settles nothing — a token alone could name another
// handle's claim, or a later one.
type claimRef struct {
	rollback     *legacyRollback // this dispatch alone can confirm its final save
	rollbackHold bool            // an observed failure, even if the marker itself did not land
	token        FencingToken
	seq          uint64
	// guard is the lease guard of this claim's drive on a store with one (M26 R5a-2; nil: none). Every settlement under
	// the claim is authorized by it, last, immediately before COMMIT.
	guard *leaseGuard
}

// handleClaim is this handle's current claim of workflowID: its token and, for a queue claim, its receipt sequence.
func (s *SQLiteStore) handleClaim(workflowID string) claimRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Do not downgrade a cached claim to an unfenced operation on I/O error.
	// The writer rechecks identity before it can commit.
	if err := s.liveLocked(context.Background(), s.db, workflowID, true); errors.Is(err, ErrFencedOut) {
		return claimRef{}
	}
	return claimRef{token: s.tokenState[workflowID], seq: s.claimSeqs[workflowID]}
}

// settleClaim makes claim c of workflowID take transition `want`, in one transaction (M26 R6). Inside it, c must be
// the exact current claim: its receipt the item's latest and its token the lease's. It returns want when the fenced
// transition happened and c's own receipt records it; DispositionSuperseded when a newer claim exists (nothing
// written but, at most, that c executed); errNotSettled when c is current but the transition matched no row; any
// other error when the outcome is not confirmed (the transaction failed, its commit was ambiguous, or the receipt did
// not record exactly this settlement — rolled back). DispositionLeftClaimed writes only the receipt. maxAttempts
// bounds DispositionRequeued. The receipt itself is closed by the state-change triggers (see dispatchReceiptSchema).
//
// A queued ready run is refused here (ErrReadyRunManaged): only settleReadyClaim settles one.
func (s *SQLiteStore) settleClaim(workflowID string, c claimRef, want Disposition, maxAttempts int, executed bool) (Disposition, error) {
	d, probed, err := s.settleClaimProbed(workflowID, c, want, maxAttempts, executed)
	if probed && err == nil && d == DispositionSuperseded {
		s.metrics.incSupersededAborts() // a confirmed abort; nil-safe
	}
	return d, err
}

// settleClaimProbed is settleClaim without the metric, reporting whether the outcome came from a supersession probe.
// M26 R3d-2c: an item claimed while it was not a queued ready run can be bound to the queue meanwhile by a successor's
// first ready dispatch (this claim's lease lapsed). Its settlement is then refused as managed; this claim may learn
// only whether it was superseded — proven by its receipt, never assumed. A confirmed supersession can mark only this
// claim's own receipt as executed. A still-current claim keeps the original refusal (Unknown) and writes nothing.
func (s *SQLiteStore) settleClaimProbed(workflowID string, c claimRef, want Disposition, maxAttempts int, executed bool) (Disposition, bool, error) {
	d, err := s.settle(workflowID, c, want, maxAttempts, executed, nil)
	if !errors.Is(err, ErrReadyRunManaged) {
		return d, false, err
	}
	pd, perr := s.settle(workflowID, c, DispositionUnknown, 0, executed, &readySettle{probe: true})
	switch {
	case perr == nil:
		return pd, true, nil
	case errors.Is(perr, errClaimStillCurrent):
		return DispositionUnknown, false, err
	default:
		return DispositionUnknown, false, perr
	}
}

// settleReadyClaim settles a queued ready run (M26 R3d-2a) from its queue drive's typed outcome: the disposition is
// decided inside the settlement transaction (decideReady), from the run's durable facts and the cancel intent read
// there, so a cancellation committed before it always wins over success, park, retry or shutdown. c must be the run's
// exact current open claim. errSettleRedirectCancel reports that nothing was written; the drive runs the cancellation
// under the same claim and settles again. A run that owes work the outcome cannot discharge (decideReady's
// errSettleBlocked) is held in this transaction (R3d-2c) and reported as DispositionLeftClaimed. A confirmed
// supersession is reported as for settleClaim.
func (s *SQLiteStore) settleReadyClaim(workflowID string, c claimRef, rs readySettle, executed bool) (Disposition, error) {
	return s.settle(workflowID, c, DispositionUnknown, rs.maxAttempts, executed, &rs)
}

// settle is settleClaim; with rs, the settlement of a queued ready run.
func (s *SQLiteStore) settle(workflowID string, c claimRef, want Disposition, maxAttempts int, executed bool, rs *readySettle) (Disposition, error) {
	ctx := context.Background()
	if c.token == 0 {
		return DispositionUnknown, fmt.Errorf("%w: settle %q: no claim", ErrValidation, workflowID)
	}
	if c.seq == 0 {
		return DispositionUnknown, errNotSettled // a token with no recorded queue claim names no claim of this handle
	}
	if f := s.settleFaultForTest; f != nil {
		if err := f("begin"); err != nil {
			return DispositionUnknown, err
		}
	}
	if g := c.guard; g != nil && rs == nil {
		// M26 R5a-2: a level settlement ends the drive's renewal first, outside the locks; its cutoff still holds.
		g.stopAndJoin()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := c.guard.check(); err != nil {
		// A lost claim writes nothing. Only a read-only observation of its own receipt can prove a supersession.
		return s.observeLostClaimLocked(ctx, workflowID, c, err)
	}
	// M26 R4d (S6): a queued durable run settles in one FULL transaction (its terminal settlement retires the binding).
	// The pre-read picks the runner; the body rechecks it in its own transaction.
	full := rs != nil && !rs.probe && s.retryRunLocked(ctx, workflowID)
	var (
		got     Disposition
		release bool
	)
	run := func(ctx context.Context, tx *sql.Tx) error {
		var err error
		got, release, err = s.settleTx(ctx, tx, workflowID, c, want, maxAttempts, executed, rs, full)
		if err == nil {
			if f := s.settleFaultForTest; f != nil {
				err = f("commit") // a failed write: rolled back, nothing recorded
			}
		}
		return err
	}
	authorize := c.guard.check // nil-safe: no guard authorizes everything
	err := s.settleRunLocked(ctx, full, run, authorize)
	if errors.Is(err, errSettleNeedsFull) && !full {
		full = true
		err = s.settleRunLocked(ctx, full, run, authorize)
	}
	if err != nil {
		if errors.Is(err, errLeaseAssuranceLost) {
			return s.observeLostClaimLocked(ctx, workflowID, c, err)
		}
		return DispositionUnknown, err
	}
	// A confirmed disposition ends this grant even if the lease is left to lapse.
	c.guard.close()
	if rs != nil && got == DispositionParked && !rs.pollDeadline.IsZero() {
		s.bounds.note(pollKey(workflowID, int64(c.token)), rs.pollDeadline)
	}
	if release && s.tokenState[workflowID] == c.token {
		delete(s.tokenState, workflowID)
		delete(s.claimSeqs, workflowID)
	}
	if f := s.settleFaultForTest; f != nil {
		if err := f("ack"); err != nil {
			return DispositionUnknown, err // a lost acknowledgement: recorded, but the caller cannot know
		}
	}
	return got, nil
}

// errSettleNeedsFull: the run became a queued durable run after the runner was chosen; settle again at FULL.
var errSettleNeedsFull = errors.New("settle: a queued durable run settles at FULL")

// retryRunLocked reports whether workflowID is a queued durable run (the discriminator only ever rises).
func (s *SQLiteStore) retryRunLocked(ctx context.Context, workflowID string) bool {
	var retry int
	_ = s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT retry FROM ready_runs WHERE workflow_id = ?), 0)`, workflowID).Scan(&retry) //nolint:errcheck // a failed read picks the plain runner; the body rechecks
	return retry == 1
}

// settleRunLocked runs one settlement transaction: FULL (pinned, synchronous FULL; a commit whose mode restore failed
// is still a confirmed commit) or plain. authorize is the last check before COMMIT (M26 R5a-2).
func (s *SQLiteStore) settleRunLocked(ctx context.Context, full bool, fn func(context.Context, *sql.Tx) error,
	authorize func() error) error {
	if full {
		err := s.fullTxAuthorizedLocked(ctx, fn, authorize)
		if errors.Is(err, errFullTxCleanup) {
			return nil // committed and confirmed; the next FULL transaction sets the mode again
		}
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return classifyTxErr("settle begin", err)
	}
	defer tx.Rollback() //nolint:errcheck,gosec // also releases the transaction on panic, harmless after commit
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := authorize(); err != nil { // nothing between it and COMMIT
		return err
	}
	if err := tx.Commit(); err != nil {
		return classifyTxErr("settle commit", err)
	}
	return nil
}

// observeLostClaimLocked reports the settlement of a claim whose drive lost assurance of its lease (M26 R5a-2). Nothing
// is written: only c's own receipt, read in a read-only transaction, can prove that a newer claim superseded it.
// Anything else is unknown, with the loss as its diagnostic. Caller holds mu.
func (s *SQLiteStore) observeLostClaimLocked(ctx context.Context, workflowID string, c claimRef, loss error) (Disposition, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return DispositionUnknown, loss
	}
	defer tx.Rollback() //nolint:errcheck // read-only
	var disp int
	if err := tx.QueryRowContext(ctx, `SELECT disposition FROM dispatch_receipts WHERE claim_seq = ? AND workflow_id = ? AND token = ?`,
		int64(c.seq), workflowID, int64(c.token)).Scan(&disp); err != nil { //nolint:gosec // a claim sequence fits int64
		return DispositionUnknown, loss
	}
	if disp == int(DispositionSuperseded) {
		return DispositionSuperseded, nil
	}
	return DispositionUnknown, loss
}

// settleTx is settle's transaction body: it returns the settled disposition and whether the claim's lease was
// released. Any error leaves the transaction to be rolled back.
func (s *SQLiteStore) settleTx(ctx context.Context, tx *sql.Tx, workflowID string, c claimRef, want Disposition,
	maxAttempts int, executed bool, rs *readySettle, full bool) (Disposition, bool, error) {
	if err := s.liveLocked(ctx, tx, workflowID, true); err != nil {
		return DispositionUnknown, false, err
	}

	// A takeover may first be visible here, after the drive's final check.
	// Refuse before the legacy superseded executed mark or released-owner
	// fallback. settle rolls back, then reads only this receipt.
	if g := c.guard; g != nil {
		if err := checkExactClaimLocked(ctx, tx, workflowID, c); err != nil {
			if errors.Is(err, ErrFencedOut) {
				return DispositionUnknown, false, g.lose(g.refusedGrant(tx))
			}
			return DispositionUnknown, false, g.lose(fmt.Errorf("%w: %w", errLeaseUncertain, err))
		}
	}

	// M26 R3d-2a: a queued ready run settles only through its queue drive's settleReadyClaim, and only it. Read in
	// this transaction, before anything is written.
	managed, err := isReadyManaged(ctx, tx, workflowID)
	if err != nil {
		return DispositionUnknown, false, err
	}
	switch {
	case managed && rs == nil:
		return DispositionUnknown, false, readyManagedError("settle", workflowID)
	case !managed && rs != nil && !rs.probe: // a probe asks about supersession only (R3d-2c: a first bind's takeover)
		return DispositionUnknown, false, fmt.Errorf("%w: a ready settlement of %q, which is not a queued ready run", ErrValidation, workflowID)
	}
	readyBump := boolToInt(managed) // every authorized change of a managed row bumps its discriminator by one
	// c must name a claim of THIS workflow: its receipt carries the workflow and the token (M26 R3d-2a review — a
	// claim of another workflow must never read, report or mark that workflow's receipt).
	var mine int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM dispatch_receipts WHERE claim_seq = ? AND workflow_id = ? AND token = ?)`,
		int64(c.seq), workflowID, int64(c.token)).Scan(&mine); err != nil { //nolint:gosec // a claim sequence fits int64
		return DispositionUnknown, false, classifyTxErr("settle claim receipt", err)
	}
	if mine != 1 {
		return DispositionUnknown, false, fmt.Errorf("%w: settle %q: claim %d is not a claim of this workflow", ErrValidation, workflowID, c.seq)
	}

	var (
		seq        = int64(c.seq) //nolint:gosec // a claim sequence fits int64
		latest     sql.NullInt64
		leaseToken sql.NullInt64
	)
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT MAX(claim_seq) FROM dispatch_receipts WHERE workflow_id=?),
		(SELECT fencing_token FROM leases WHERE workflow_id=?)`, workflowID, workflowID).Scan(&latest, &leaseToken); err != nil {
		return DispositionUnknown, false, classifyTxErr("settle current claim", err)
	}
	if leaseToken.Int64 > int64(c.token) || latest.Int64 > seq {
		// A newer claim exists: proven loss of ownership — confirmed from c's own receipt, which the newer claim's token
		// bump closed (trg_dispatch_receipt_supersede). An open one means that write did not happen: unconfirmed. One
		// closed otherwise was already settled by c (a stale repeat): nothing to do.
		var disp int
		if err := tx.QueryRowContext(ctx, `SELECT disposition FROM dispatch_receipts WHERE claim_seq=?`, seq).Scan(&disp); err != nil {
			return DispositionUnknown, false, classifyTxErr("settle superseded receipt", err)
		}
		switch {
		case !validReceiptDisposition(disp):
			return DispositionUnknown, false, fmt.Errorf("%w: receipt %d has invalid disposition %d", ErrCorruptData, seq, disp)
		case disp == int(DispositionSuperseded):
		case disp == int(DispositionUnknown):
			return DispositionUnknown, false, fmt.Errorf("%w: receipt %d of %q is open behind a newer claim", ErrCorruptData, seq, workflowID)
		default:
			return DispositionUnknown, false, errNotSettled
		}
		if executed { // at most record that c executed (never lowered)
			if err := execOne(ctx, tx, `UPDATE dispatch_receipts SET executed=1 WHERE claim_seq=?`, seq); err != nil {
				return DispositionUnknown, false, err
			}
		}
		if s.metrics != nil {
			var st string
			if tx.QueryRowContext(ctx, `SELECT state FROM work_queue WHERE workflow_id=?`, workflowID).Scan(&st) == nil && st == wqClaimed {
				s.metrics.incFenceRejections()
			}
		}
		return DispositionSuperseded, false, nil
	}

	if rs != nil && rs.probe {
		// M26 R3d-2b: a drive that lost (or could not verify) its claim only learns whether it was superseded; a claim
		// still current here keeps its open receipt and lease — nothing is written (the deferred rollback).
		return DispositionUnknown, false, errClaimStillCurrent
	}

	// A claim settles once: one whose receipt is already closed (e.g. parked) settles nothing more.
	var open int
	if err := tx.QueryRowContext(ctx, `SELECT disposition FROM dispatch_receipts WHERE claim_seq=?`, seq).Scan(&open); err != nil {
		return DispositionUnknown, false, classifyTxErr("settle receipt", err)
	}
	if open != int(DispositionUnknown) {
		return DispositionUnknown, false, errNotSettled
	}
	hold, retire := false, false
	if rs == nil {
		hold = c.rollbackHold
		// Construction, load and preflight can fail on the next reclaim. Neither
		// the error class nor a spent budget can discharge a persisted rollback.
		// M26 R5: committed saga debt (an unconfirmed rollback, an inline child's) holds too, whoever settles.
		// A requeue stays allowed: the next claim resumes the journal (its rollback), never forward.
		// The rolling_back arm deliberately holds a run whose rollback finished (debt 0) unless this drive confirmed
		// it: a factory failure or a changed graph cannot prove the undo, and only a drive can. Such a run is never
		// dead-lettered by dispatch; an operator's MarkFailed, which debt 0 does not refuse, is its exit.
		if want == DispositionFailed || want == DispositionCancelled || (want == DispositionDone && !executed) {
			rb, debt, rerr := sagaJournalState(ctx, tx, workflowID)
			if rerr != nil {
				return DispositionUnknown, false, rerr
			}
			hold = hold || debt != 0 || (rb && (c.rollback == nil || !c.rollback.confirmed))
		}
		if hold {
			want = DispositionLeftClaimed
		}
	}
	if rs != nil {
		var durable bool
		want, durable, err = decideReadyLocked(ctx, tx, workflowID, c, rs)
		if durable && !full {
			return DispositionUnknown, false, errSettleNeedsFull
		}
		retire = durable
		if errors.Is(err, errSettleBlocked) {
			// M26 R3d-2c: a run that owes work no outcome here can discharge is HELD: left claimed, parked off the
			// running slot, its lease given a fresh expiry (written below, receipt first).
			want, hold, err = DispositionLeftClaimed, true, nil
		}
		if err != nil {
			return DispositionUnknown, false, err // nothing written: a redirect, a lost claim or inconsistent state
		}
	}
	// M26 R4d-2: a queued durable run's park is timed: it records its wakes and releases its lease (P1).
	timed := retire && want == DispositionParked
	const fence = ` AND EXISTS (SELECT 1 FROM leases l WHERE l.workflow_id=work_queue.workflow_id AND l.fencing_token = ?)`
	now := unixNanoNow()
	var res sql.Result
	switch want {
	case DispositionDone, DispositionFailed, DispositionCancelled:
		to := map[Disposition]string{DispositionDone: wqDone, DispositionFailed: wqFailed, DispositionCancelled: wqCancelled}[want]
		res, err = tx.ExecContext(ctx, `UPDATE work_queue SET state=?, updated_at=?, wq_rev=wq_rev+1, ready_rev=ready_rev+?, `+retryRevBump+`, `+clearWake+`
			 WHERE workflow_id=? AND state='claimed'`+fence, to, now, readyBump, workflowID, int64(c.token))
	case DispositionRequeued:
		res, err = tx.ExecContext(ctx, `UPDATE work_queue SET state='pending', updated_at=?, wq_rev=wq_rev+1, ready_rev=ready_rev+?, `+retryRevBump+`, `+clearWake+`
			 WHERE workflow_id=? AND state='claimed' AND attempts < ?`+fence, now, readyBump, workflowID, maxAttempts, int64(c.token))
	case DispositionParked:
		if !timed {
			res, err = tx.ExecContext(ctx, `UPDATE work_queue SET attempts=0, parked=?, updated_at=?, ready_rev=ready_rev+?, `+retryRevBump+`, `+clearWake+`
				 WHERE workflow_id=? AND state='claimed'`+fence, now, now, readyBump, workflowID, int64(c.token))
			break
		}
		// M26 R4d-2 (P3): a queued durable run's timed park records its wakes in the same write.
		var (
			ob attemptObligations
			pc parkColumns
		)
		if ob, err = readAttemptObligationsTx(ctx, tx, workflowID); err != nil {
			return DispositionUnknown, false, err
		}
		pollStart := s.monoNow()
		if pc, err = timedParkTx(ctx, tx, workflowID, ob, rs.wake, s.nowNanos(), s.leaseTTL.Nanoseconds()); err != nil {
			return DispositionUnknown, false, err
		}
		if pc.pollAt.Valid {
			rs.pollDeadline = pollStart.Add(s.leaseTTL)
		}
		res, err = tx.ExecContext(ctx, `UPDATE work_queue SET attempts=0, parked=?, updated_at=?, ready_rev=ready_rev+?, `+retryRevBump+`,
			wake_at=?, decided_max=?, poll_at=?, poll_base=?, park_reason=?
			 WHERE workflow_id=? AND state='claimed'`+fence, now, now, readyBump, pc.wakeAt, pc.decidedMax, pc.pollAt, pc.pollBase,
			pc.reason, workflowID, int64(c.token))
	case DispositionLeftClaimed:
		res, err = tx.ExecContext(ctx, `UPDATE dispatch_receipts SET disposition=? WHERE claim_seq=? AND disposition=0
			 AND EXISTS (SELECT 1 FROM work_queue WHERE workflow_id=? AND state='claimed')`,
			int(DispositionLeftClaimed), seq, workflowID)
	default:
		return DispositionUnknown, false, fmt.Errorf("%w: settle %q: %v is not a settlement", ErrValidation, workflowID, want)
	}
	if err != nil {
		return DispositionUnknown, false, classifyTxErr("settle "+want.String(), err)
	}
	if n, _ := res.RowsAffected(); n == 0 { //nolint:errcheck // modernc always returns it
		return DispositionUnknown, false, errNotSettled
	}
	if hold {
		// The receipt is already closed LeftClaimed, so the park trigger finds no open receipt to close as Parked.
		// The row stops holding a running slot (a reclaim of a claimed∧parked row is cap-gated, like a re-driving
		// parked child); attempts, state, key and lease owner are kept; the lease expiry restarts from now, so the
		// held run is not immediately reclaimable ahead of other work. Each write changes exactly this claim's row.
		if err := execOneRow(ctx, tx, "settle hold park", `UPDATE work_queue SET parked=?, updated_at=?, ready_rev=ready_rev+?, `+retryRevBump+`, `+clearWake+`
			 WHERE workflow_id=? AND state='claimed'`+fence, now, now, readyBump, workflowID, int64(c.token)); err != nil {
			return DispositionUnknown, false, err
		}
		expiry, err := s.checkedExpiry(s.clock.Now())
		if err != nil {
			if c.guard != nil {
				err = c.guard.lose(fmt.Errorf("%w: %w", errLeaseUncertain, err))
			}
			return DispositionUnknown, false, err
		}
		if err := execOneRow(ctx, tx, "settle hold lease", `UPDATE leases SET expiry=?, lease_rev=lease_rev+1, ready_rev=ready_rev+?
			 WHERE workflow_id=? AND fencing_token=? AND owner_id<>''`, expiry, readyBump, workflowID, int64(c.token)); err != nil {
			return DispositionUnknown, false, err
		}
	}
	// A released lease (an older binary's release, which expires it and keeps the token) no longer names its holder, so
	// the triggers do not close a receipt under it — a write by a handle with no claim must not be credited to the
	// released claim. Only this fenced path, which knows the exact claim, closes that claim's receipt here.
	if want != DispositionLeftClaimed && !timed { // P1 requires the trigger to close under the current owner.
		if _, err := tx.ExecContext(ctx, `UPDATE dispatch_receipts SET disposition=?
			 WHERE workflow_id=? AND claim_seq=? AND token=? AND disposition=0
			   AND EXISTS (SELECT 1 FROM leases l WHERE l.workflow_id=dispatch_receipts.workflow_id
			                AND l.fencing_token=dispatch_receipts.token AND l.owner_id='')`,
			int(want), workflowID, seq, int64(c.token)); err != nil {
			return DispositionUnknown, false, classifyTxErr("settle released receipt", err)
		}
	}
	// c's own receipt must now record exactly this settlement (closed by the trigger, or above for left-claimed). A
	// receipt that did not — a skipped write — makes the outcome unconfirmed: roll back.
	var got int
	if err := tx.QueryRowContext(ctx, `SELECT disposition FROM dispatch_receipts WHERE claim_seq=?`, seq).Scan(&got); err != nil {
		return DispositionUnknown, false, classifyTxErr("settle receipt check", err)
	}
	if got != int(want) {
		return DispositionUnknown, false, fmt.Errorf("%w: receipt %d of %q records %d, want %v", ErrCorruptData, seq, workflowID, got, want)
	}
	if executed {
		if err := execOne(ctx, tx, `UPDATE dispatch_receipts SET executed=1 WHERE claim_seq=?`, seq); err != nil {
			return DispositionUnknown, false, err
		}
	}
	// A settlement that ends the claim's hold releases its lease IN this transaction, guarded by its token: no window
	// in which the claim's release could hit a later claim.
	// A timed park releases its lease here too, after its Parked receipt closed under the present owner (P1): the
	// token is kept, and only the claim scan's due branch reclaims it.
	// An enrolled, drained ready cancellation can also relinquish its
	// exact grant. A claim-time or legacy cancellation has no such proof.
	releaseCancel := false
	if s.retention && want == DispositionCancelled && rs != nil && (rs.outcome == readyCancelled || rs.proof != nil) {
		releaseCancel, err = mayReleaseCancel(ctx, tx, workflowID, seq)
		if err != nil {
			return DispositionUnknown, false, err
		}
	}
	release := want == DispositionDone || want == DispositionFailed || want == DispositionRequeued || timed || releaseCancel
	retire = retire && (want == DispositionDone || want == DispositionFailed || want == DispositionCancelled)
	if release {
		// Exactly one lease row: a release that changed nothing would confirm a settlement whose lease still blocks the
		// next claim (M26 R3d-2a review).
		if err := execOneRow(ctx, tx, "settle release", `UPDATE leases SET owner_id='', expiry=0, lease_rev = lease_rev + 1, ready_rev = ready_rev + ?
			 WHERE workflow_id=? AND fencing_token=?
			   AND (?=0 OR (owner_id<>'' AND owner_id=(SELECT owner_id FROM dispatch_receipts WHERE claim_seq=?)))`,
			readyBump, workflowID, int64(c.token), boolToInt(timed || releaseCancel), seq); err != nil {
			return DispositionUnknown, false, err
		}
	}
	if retire {
		// M26 R4d (S6): a confirmed terminal settlement of a queued durable run retires its binding in the same FULL
		// transaction — after the proof (if any) was matched against the pre-retirement journal revision, and only if
		// the ledger, read again here independently of the decision, owes nothing.
		ob, err := readAttemptObligationsTx(ctx, tx, workflowID)
		if err != nil {
			return DispositionUnknown, false, err
		}
		if !ob.bound || ob.retired || ob.any() {
			return DispositionUnknown, false, fmt.Errorf("%w: %q: a terminal settlement with attempt obligations", ErrCorruptData, workflowID)
		}
		if err := retireAttemptRunTx(ctx, tx, workflowID); err != nil {
			return DispositionUnknown, false, err
		}
		// Retirement must be the sole revision bump since the proven save.
		// The gap helper checks only the bump relative to its own entry.
		if rs.proof != nil {
			if err := checkAnchorRevLocked(ctx, tx, workflowID, anchorRev{managed: true, pre: rs.proof.journalRev}); err != nil {
				return DispositionUnknown, false, err
			}
		}
	}
	if s.retention && (want == DispositionDone || want == DispositionFailed || want == DispositionCancelled) {
		outcome := map[Disposition]string{DispositionDone: wqDone, DispositionFailed: wqFailed, DispositionCancelled: wqCancelled}[want]
		var dag *DAG
		if rs != nil && rs.proof != nil {
			dag = rs.proof.dag
		}
		if err := publishMember(ctx, tx, workflowID, terminalProof{store: s, dag: dag, authority: "settlement", outcome: outcome, epoch: seq, token: int64(c.token), receipt: seq, rollback: rs != nil && rs.proof != nil}, s.clock.Now()); err != nil {
			return DispositionUnknown, false, err
		}
	}
	return want, release, nil
}

// execOne runs a write that must change exactly one row (a skipped write is an unconfirmed settlement).
func execOne(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return classifyTxErr("settle receipt", err)
	}
	if n, _ := res.RowsAffected(); n != 1 { //nolint:errcheck // modernc always returns it
		return fmt.Errorf("%w: settlement receipt write changed %d rows", ErrCorruptData, n)
	}
	return nil
}

// DispatchOutcome reads the durable receipt of claim `claim` of workflowID (M26 R6): what that claim recorded, so a
// caller that lost a dispatch reply can reconcile it. A claim still open (or never settled by its owner) reads
// DispositionUnknown; one a newer claim superseded reads DispositionSuperseded. ErrNotFound if no such claim.
func (s *SQLiteStore) DispatchOutcome(ctx context.Context, workflowID string, claim uint64) (DispatchResult, error) {
	if err := validateWorkflowID(workflowID); err != nil {
		return DispatchResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT claim_seq, workflow_id, type, executed, disposition FROM dispatch_receipts
		 WHERE claim_seq=? AND workflow_id=?`, int64(claim), workflowID) //nolint:gosec // a claim sequence fits int64
	if err != nil {
		return DispatchResult{}, classifyTxErr("dispatch outcome", err)
	}
	out, err := scanReceipts(rows)
	if err != nil {
		return DispatchResult{}, err
	}
	if len(out) == 0 {
		return DispatchResult{}, fmt.Errorf("%w: no claim %d of workflow %q", ErrNotFound, claim, workflowID)
	}
	return out[0], nil
}

// MaxDispatchHistory bounds one DispatchHistory page.
const MaxDispatchHistory = 1000

// DispatchHistory lists ownerID's claims with a sequence after `after`, oldest first, at most limit (1 to
// MaxDispatchHistory) — open claims included, so a worker that lost whole replies can enumerate its recent receipts.
func (s *SQLiteStore) DispatchHistory(ctx context.Context, ownerID string, after uint64, limit int) ([]DispatchResult, error) {
	if ownerID == "" {
		return nil, fmt.Errorf("%w: DispatchHistory requires a non-empty owner", ErrValidation)
	}
	if limit < 1 || limit > MaxDispatchHistory {
		return nil, fmt.Errorf("%w: DispatchHistory limit %d is outside 1..%d", ErrValidation, limit, MaxDispatchHistory)
	}
	if after >= math.MaxInt64 {
		return nil, nil // no sequence is issued past int64
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT claim_seq, workflow_id, type, executed, disposition FROM dispatch_receipts
		 WHERE owner_id=? AND claim_seq>? ORDER BY claim_seq LIMIT ?`, ownerID, int64(after), limit) //nolint:gosec // a claim sequence fits int64
	if err != nil {
		return nil, classifyTxErr("dispatch history", err)
	}
	return scanReceipts(rows)
}

// Only a real claim has a receipt. Check the stored integer before narrowing it to Disposition.
func validReceiptDisposition(d int) bool {
	return d == int(DispositionUnknown) || (d >= int(DispositionDone) && d <= int(DispositionSuperseded))
}

func scanReceipts(rows *sql.Rows) ([]DispatchResult, error) {
	defer rows.Close() //nolint:errcheck // read-only
	var out []DispatchResult
	for rows.Next() {
		var (
			seq        int64
			r          DispatchResult
			exec, disp int
		)
		if err := rows.Scan(&seq, &r.WorkflowID, &r.Type, &exec, &disp); err != nil {
			return nil, fmt.Errorf("%w: scan dispatch receipt: %w", ErrCorruptData, err)
		}
		if !validReceiptDisposition(disp) {
			return nil, fmt.Errorf("%w: receipt %d has invalid disposition %d", ErrCorruptData, seq, disp)
		}
		r.ClaimSequence, r.Claimed, r.Executed, r.Disposition = uint64(seq), true, exec != 0, Disposition(disp) //nolint:gosec // AUTOINCREMENT is positive; disposition is a stored enum
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, classifyTxErr("dispatch receipts", err)
	}
	return out, nil
}

// readClaimSeq returns the receipt the claim just made in tx opened (trg_dispatch_receipt_open): it must be newer than
// every receipt before the claim (prev) and carry this claim's owner and token, open — else the claim is refused.
func readClaimSeq(ctx context.Context, tx *sql.Tx, workflowID, ownerID string, token FencingToken, prev int64) (uint64, error) {
	var (
		seq   int64
		owner string
		tok   int64
		disp  int
	)
	err := tx.QueryRowContext(ctx, `SELECT claim_seq, owner_id, token, disposition FROM dispatch_receipts
		 WHERE workflow_id=? ORDER BY claim_seq DESC LIMIT 1`, workflowID).Scan(&seq, &owner, &tok, &disp)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, classifyTxErr("claim sequence", err)
	}
	if err != nil || seq <= prev || owner != ownerID || tok != int64(token) || disp != 0 {
		return 0, fmt.Errorf("%w: claim of %q opened no dispatch receipt of its own", ErrCorruptData, workflowID)
	}
	var older int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM dispatch_receipts WHERE workflow_id=? AND disposition=0 AND claim_seq<>?`,
		workflowID, seq).Scan(&older); err != nil {
		return 0, classifyTxErr("claim older receipts", err)
	}
	if older != 0 {
		return 0, fmt.Errorf("%w: claim of %q would leave %d older dispatch receipt(s) open", ErrCorruptData, workflowID, older)
	}
	return uint64(seq), nil //nolint:gosec // AUTOINCREMENT is positive
}

// maxClaimSeq is the item's latest receipt sequence (0 = none), read before a claim.
func maxClaimSeq(ctx context.Context, tx *sql.Tx, workflowID string) (int64, error) {
	var seq sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(claim_seq) FROM dispatch_receipts WHERE workflow_id=?`, workflowID).Scan(&seq); err != nil {
		return 0, classifyTxErr("claim sequence", err)
	}
	return seq.Int64, nil
}
