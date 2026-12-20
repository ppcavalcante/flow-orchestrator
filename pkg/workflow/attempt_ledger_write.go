package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
)

// Ledger-bearing journal writes (M26 R4b-1). A durable drive's journal write of a run bound to the attempt ledger is
// one FULL transaction on the pinned connection (fullTxLocked): one checked anchor UPDATE opens the gap (it also
// advances the ordinary journal revision by exactly one), the subordinate rows follow, then the ledger operations,
// each an exact compare-and-swap whose resulting node shape is validated, and one closing write (the gap close, or the
// retirement). Any refused step rolls the whole transaction back. The protected path is chosen by the binding and the
// drive's authority, whatever the number of operations: a write with none is protected too. Nothing public calls this
// yet; the durable coordinator (R4b-2) is its consumer.

// ledgerAuthority is a durable direct drive's authority over its bound run: the binding it validated when it bound or
// reopened the run. Every ledger write re-checks it in its own transaction.
type ledgerAuthority struct {
	id         string
	generation uint64
	digest     string
	queued     bool // a queued durable run: its writes go under the queue claim (M26 R4d)
}

// attemptWrite is one ledger-bearing journal write: the authority, the revision of the journal snapshot the drive
// derived it from, its operations (single-use), and whether it retires the run. committedRev is set once it commits.
type attemptWrite struct {
	auth         *ledgerAuthority
	expectRev    int64
	ops          []ledgerOp
	retire       bool
	used         bool
	committedRev int64
	// requests, when not nil, is the pending resolution set the write was planned from (reconcile's): the write aborts
	// with errResolutionsChanged, before any effect commits, unless SQL still holds exactly that set (M26 R4b-3d).
	requests map[string]uint32
	// refusal (M26 R4d-3): a queued reservation the stop facts refuse, returned once the fence and revision held.
	refusal error
}

// errResolutionsChanged reports a reconcile planned from a pending resolution set that changed before it committed.
var errResolutionsChanged = fmt.Errorf("%w: its resolution requests changed", ErrJournalChanged)

// ledgerOpKind is what one ledger operation does to a node's attempt summary.
type ledgerOpKind uint8

const (
	opReserve       ledgerOpKind = iota + 1 // Never, or Deferred and due → Open: the next number, Started
	opClose                                 // Open → the state its closing event leads to
	opCloseDeferred                         // Deferred → Closed, no event: a durable stop clears a pending retry
	opRetain                                // IndeterminateBlocking → IndeterminateRetained, no event: a later stop
	opRebase                                // Deferred → Deferred from now, once per attempt, Rebased (M26 R4b-3c)
	opResolve                               // IndeterminateBlocking → ResolvedFailed, Resolved: a host request applied (M26 R4b-3d)
)

// attemptRow is a node's attempt summary as the drive read it: every operation compares all of it.
type attemptRow struct {
	state        AttemptState
	used         uint32
	reserved     uint32
	gen          int64
	maxAttempts  uint32
	nextEligible int64
	delay        int64  // Stored bounded delay for resuming a Deferred row.
	decidedAt    int64  // a Deferred row's decision instant (next_eligible = decided_at + delay); 0 otherwise
	rebasedFor   uint32 // the attempt a Deferred row was rebased for (once per attempt); 0 otherwise
}

// decodeAttemptRow checks a stored summary's columns at full width before narrowing them: the budget, a reservation
// exactly while Open (and equal to used), no attempt while Never, and a positive deadline with budget left while
// Deferred.
func decodeAttemptRow(maxA, used, reserved, state, next, gen int64) (attemptRow, bool) {
	if state < 1 || state > math.MaxUint8 || maxA < 1 || maxA > MaxDurableAttempts || used < 0 || used > maxA ||
		reserved < 0 || reserved > used || next < 0 || gen < 0 {
		return attemptRow{}, false
	}
	st := AttemptState(uint8(state)) //nolint:gosec // G115: bounded to 1..255 above
	if !st.valid() || (st == AttemptStateOpen) != (reserved != 0) || (st == AttemptStateOpen && reserved != used) ||
		(st == AttemptStateNever) != (used == 0) || (st == AttemptStateDeferred) != (next > 0) ||
		(st == AttemptStateDeferred && used >= maxA) ||
		((st == AttemptStateExhausted || st == AttemptStateIndeterminateBlocking || st == AttemptStateResolvedFailed) && used != maxA) {
		return attemptRow{}, false
	}
	//nolint:gosec // G115: 0 <= reserved <= used <= maxA <= MaxDurableAttempts, checked above
	return attemptRow{state: st, used: uint32(used), reserved: uint32(reserved), gen: gen, maxAttempts: uint32(maxA),
		nextEligible: next}, true
}

// ledgerOp is one operation on one durable node's attempt summary.
type ledgerOp struct {
	kind   ledgerOpKind
	node   string
	expect attemptRow
	at     int64 // UTC wall nanoseconds of the decision (positive): the event's time
	// dueAt, on a reservation of a deferred attempt, is the instant its due check uses when the drive's own clock says
	// it is due but the event time does not (Tick's host-supplied instant): 0 means at. The event keeps at.
	dueAt int64

	// opClose only.
	event        AttemptKind // Succeeded, Retrying, Failed, Exhausted, Interrupted or Abandoned
	reason       InterruptReason
	code         uint16
	next         AttemptState // the summary state after the close
	delay        int64        // a close into Deferred: the backoff, in nanoseconds
	elapsed      int64
	elapsedKnown bool
}

// errLedgerOp reports an operation that cannot apply to the summary it names. The transaction is rolled back.
func errLedgerOp(op ledgerOp, why string) error {
	return fmt.Errorf("%w: attempt ledger operation on node %q: %s", ErrCorruptData, op.node, why)
}

// validate checks an operation on its own: a legal transition with legal fields. The summary it expects is checked
// against the database by the operation's compare-and-swap.
func (op ledgerOp) validate() error {
	e := op.expect
	switch {
	case op.node == "":
		return errLedgerOp(op, "no node")
	case op.at <= 0:
		return errLedgerOp(op, "no decision time")
	case e.maxAttempts < 1 || e.maxAttempts > MaxDurableAttempts || e.used > e.maxAttempts:
		return errLedgerOp(op, "an impossible budget")
	}
	if _, ok := decodeAttemptRow(int64(e.maxAttempts), int64(e.used), int64(e.reserved), int64(e.state), e.nextEligible, e.gen); !ok || e.gen == math.MaxInt64 {
		return errLedgerOp(op, "invalid expected summary")
	}
	if op.dueAt < 0 || (op.dueAt != 0 && op.kind != opReserve) {
		return errLedgerOp(op, "a due instant on an operation other than a reservation")
	}
	if op.kind != opClose && (op.event != 0 || op.reason != 0 || op.code != 0 || op.next != 0 || op.delay != 0 || op.elapsed != 0 || op.elapsedKnown) {
		return errLedgerOp(op, "close fields present on a non-closing operation")
	}
	switch op.kind {
	case opReserve:
		if (e.state != AttemptStateNever && e.state != AttemptStateDeferred) || e.reserved != 0 || e.used >= e.maxAttempts {
			return errLedgerOp(op, "a reservation needs a never-run or deferred node with budget left")
		}
		if e.state == AttemptStateDeferred && e.nextEligible > op.due() {
			return errLedgerOp(op, "a reservation of a deferred attempt before it is due")
		}
	case opClose:
		if e.state != AttemptStateOpen || e.reserved == 0 || e.reserved != e.used {
			return errLedgerOp(op, "a close needs an open attempt")
		}
		return op.validateClose()
	case opCloseDeferred:
		if e.state != AttemptStateDeferred || e.reserved != 0 {
			return errLedgerOp(op, "only a deferred attempt closes without an event")
		}
	case opRetain:
		if e.state != AttemptStateIndeterminateBlocking || e.reserved != 0 {
			return errLedgerOp(op, "only a blocking unknown outcome is retained")
		}
	case opResolve:
		if e.state != AttemptStateIndeterminateBlocking || e.reserved != 0 || e.used != e.maxAttempts {
			return errLedgerOp(op, "only a blocking unknown outcome is resolved")
		}
	case opRebase:
		if e.state != AttemptStateDeferred || e.reserved != 0 || e.used == 0 || e.rebasedFor == e.used {
			return errLedgerOp(op, "a rebase needs a deferred attempt not yet rebased")
		}
		if e.delay < int64(MinDurableRetryDelay) || e.delay > int64(MaxDurableRetryDelay) || e.decidedAt <= 0 ||
			e.decidedAt > math.MaxInt64-e.delay || e.decidedAt+e.delay != e.nextEligible || op.at > math.MaxInt64-e.delay {
			return errLedgerOp(op, "a rebase of an inconsistent deferral")
		}
		if !deferralSuspect(e, op.at) {
			return errLedgerOp(op, "a rebase of a deferral the clock does not contradict")
		}
	default:
		return errLedgerOp(op, "an unknown operation")
	}
	return nil
}

// deferralSuspect reports whether the wall clock at now contradicts a Deferred row: now is before its decision, or its
// deadline is further away than its own delay (a regression since it was decided).
func deferralSuspect(r attemptRow, now int64) bool {
	return now < r.decidedAt || r.nextEligible-now > r.delay
}

// validateClose checks a close: the event, the state it leads to, and their fields agree. No refunds: the number is
// consumed whatever the outcome, and Deferred always has budget left.
func (op ledgerOp) validateClose() error {
	last := op.expect.used == op.expect.maxAttempts
	deferred := op.next == AttemptStateDeferred
	switch {
	case op.code > MaxPublicAttemptCode:
		return errLedgerOp(op, "a code above the public range")
	case (op.event == AttemptInterrupted) != (op.reason != InterruptNone) || op.reason > InterruptHalt:
		return errLedgerOp(op, "an interruption reason on the wrong event")
	case deferred && (last || op.delay < int64(MinDurableRetryDelay) || op.delay > int64(MaxDurableRetryDelay) ||
		op.at > math.MaxInt64-op.delay):
		return errLedgerOp(op, "a deferral without budget or with a delay out of range")
	case !deferred && op.delay != 0:
		return errLedgerOp(op, "a delay on a close that is not deferred")
	case op.elapsed < 0 || (!op.elapsedKnown && op.elapsed != 0):
		return errLedgerOp(op, "an invalid elapsed time")
	}
	ok := false
	switch op.event {
	case AttemptSucceeded:
		ok = op.next == AttemptStateSucceeded
	case AttemptRetrying:
		ok = deferred
	case AttemptFailed:
		ok = op.next == AttemptStateFailed
	case AttemptExhausted:
		ok = op.next == AttemptStateExhausted && last
	case AttemptInterrupted:
		ok = deferred || (op.next == AttemptStateIndeterminateBlocking && last) || op.next == AttemptStateIndeterminateRetained
	case AttemptAbandoned:
		ok = deferred || op.next == AttemptStateClosed
	}
	if !ok {
		return errLedgerOp(op, fmt.Sprintf("event %v cannot lead to state %v", op.event, op.next))
	}
	return nil
}

// due is the instant a reservation's due check uses.
func (op ledgerOp) due() int64 {
	if op.dueAt > op.at {
		return op.dueAt
	}
	return op.at
}

// result is the summary row a valid op leaves: what applyLedgerOpTx writes, and what a drive caches after the commit.
func (op ledgerOp) result() attemptRow {
	e := op.expect
	r := attemptRow{used: e.used, gen: e.gen + 1, maxAttempts: e.maxAttempts}
	switch op.kind {
	case opReserve:
		r.state, r.used, r.reserved = AttemptStateOpen, e.used+1, e.used+1
	case opClose:
		r.state = op.next
		if op.next == AttemptStateDeferred {
			r.nextEligible = op.at + op.delay
			r.delay = op.delay
			r.decidedAt = op.at
		}
	case opCloseDeferred:
		r.state = AttemptStateClosed
	case opRetain:
		r.state = AttemptStateIndeterminateRetained
	case opResolve:
		r.state = AttemptStateResolvedFailed
	case opRebase:
		r.state, r.delay, r.decidedAt, r.rebasedFor = AttemptStateDeferred, e.delay, op.at, e.used
		r.nextEligible = op.at + e.delay
	}
	return r
}

// applyLedgerOpTx applies op in tx: one exact compare-and-swap of the node's summary (state, used, reserved and gen,
// plus the run's binding), its event when it has one, and the summary's last sequence. Caller has opened the gap.
func applyLedgerOpTx(ctx context.Context, tx directSQL, id string, op ledgerOp) error {
	if err := op.validate(); err != nil {
		return err
	}
	e := op.expect
	after := op.result()
	state, used, reserved, next := after.state, after.used, after.reserved, after.nextEligible
	var (
		event     AttemptKind
		number    uint32
		reason    InterruptReason
		eventNext int64
	)
	switch op.kind {
	case opReserve:
		event, number = AttemptStarted, used
	case opClose:
		event, number, reason = op.event, e.reserved, op.reason
		if op.next == AttemptStateDeferred {
			eventNext = next
		}
	case opRebase:
		event, number, eventNext = AttemptRebased, e.used, next // non-closing: the attempt it concerns
	case opResolve:
		event, number = AttemptResolved, e.used // non-closing: the unknown attempt it resolves
	}
	due := int64(math.MaxInt64) // only a reservation of a deferred attempt must be due
	if op.kind == opReserve {
		due = op.due()
	}
	if err := execOneRow(ctx, tx, "attempt ledger "+op.node, `UPDATE node_attempts SET state = ?, used = ?,
		reserved = ?, gen = gen + 1, decided_at = ?, delay = ?, next_eligible = ?, rebased_for = ?
		WHERE workflow_id = ? AND node_name = ? AND state = ? AND used = ? AND reserved = ? AND gen = ?
		  AND max_attempts = ? AND used <= max_attempts AND next_eligible = ? AND next_eligible <= ?
		  AND decided_at = ? AND delay = ? AND rebased_for = ?`,
		state, used, reserved, after.decidedAt, after.delay, next, after.rebasedFor,
		id, op.node, e.state, e.used, e.reserved, e.gen, e.maxAttempts, e.nextEligible, due,
		e.decidedAt, e.delay, e.rebasedFor); err != nil {
		return err
	}
	if op.kind == opRetain {
		return supersedeResolutionTx(ctx, tx, id, op.node, e.used)
	}
	if event == 0 {
		return nil
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO attempt_events (workflow_id, node_name, attempt, remaining, kind,
		reason, code, at, next_eligible, elapsed, elapsed_known) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, op.node, number, e.maxAttempts-used, event, reason, op.code, op.at, eventNext, op.elapsed,
		boolToInt(op.elapsedKnown))
	if err != nil {
		return attemptBoundErr("record an attempt event", classifyTxErr("attempt event", err))
	}
	if n, countErr := res.RowsAffected(); countErr != nil || n != 1 {
		return fmt.Errorf("%w: attempt event of node %q: insert did not affect one row", ErrCorruptData, op.node)
	}
	seq, err := res.LastInsertId()
	if err != nil || seq <= 0 {
		return fmt.Errorf("%w: attempt event of node %q: no sequence", ErrCorruptData, op.node)
	}
	if err := execOneRow(ctx, tx, "attempt ledger sequence "+op.node,
		`UPDATE node_attempts SET last_seq = ? WHERE workflow_id = ? AND node_name = ?`, seq, id, op.node); err != nil {
		return err
	}
	if op.kind != opResolve {
		return nil
	}
	// The host's request for exactly this attempt, pending, made against the binding this write holds.
	return execOneRow(ctx, tx, "apply the resolution request of "+op.node, `UPDATE attempt_resolutions
		SET state = ?, applied_seq = ? WHERE workflow_id = ? AND node_name = ? AND attempt = ? AND state = ?
		  AND decision = ? AND generation = (SELECT r.generation FROM attempt_runs r WHERE r.workflow_id = ?)`,
		ResolutionApplied, seq, id, op.node, e.used, ResolutionPending, ResolveFailed, id)
}

// supersedeResolutionTx records any pending request of a node that a stop retains as superseded, including one that
// arrived after the drive read its snapshot. Zero rows is legal only when none is pending afterwards: a request left
// pending on a retained node (a skipped update) aborts the transaction.
func supersedeResolutionTx(ctx context.Context, tx directSQL, id, node string, attempt uint32) error {
	if _, err := tx.ExecContext(ctx, `UPDATE attempt_resolutions SET state = ? WHERE workflow_id = ? AND node_name = ?
		AND state = ? AND attempt = ? AND decision = ?
		AND generation = (SELECT r.generation FROM attempt_runs r WHERE r.workflow_id = ?)`,
		ResolutionSuperseded, id, node, ResolutionPending, attempt, ResolveFailed, id); err != nil {
		return attemptBoundErr("supersede a resolution request", classifyTxErr("resolution request", err))
	}
	var left int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM attempt_resolutions WHERE workflow_id = ? AND node_name = ?
		AND state = ?`, id, node, ResolutionPending).Scan(&left); err != nil {
		return classifyTxErr("resolution request", err)
	}
	if left != 0 {
		return fmt.Errorf("%w: node %q is retained with a resolution request still pending", ErrCorruptData, node)
	}
	return nil
}

// attemptNodeShapeOK reports whether a durable node's journal shape agrees with its attempt summary state. Every
// durable node transition commits with its ledger operation, so a mismatch is corruption. status is "" when the node
// has no status row; wait is its timer row, if any.
func attemptNodeShapeOK(state AttemptState, status NodeStatus, wait int64, hasWait bool, nextEligible int64) bool {
	if state == AttemptStateDeferred {
		return status == Waiting && hasWait && wait == nextEligible
	}
	if hasWait {
		return false
	}
	switch state {
	case AttemptStateNever, AttemptStateClosed:
		return status == "" || status == Pending || status == Skipped || status == Bypassed
	case AttemptStateOpen, AttemptStateIndeterminateBlocking, AttemptStateIndeterminateRetained:
		return status == Pending
	case AttemptStateSucceeded:
		return status == Completed || status == Compensated || status == CompensationFailed
	case AttemptStateFailed, AttemptStateExhausted, AttemptStateResolvedFailed:
		return status == Failed
	}
	return false
}

// checkNodeShapeTx validates, in tx, the journal shape of op's node against the state op left.
func checkNodeShapeTx(ctx context.Context, tx directSQL, id, node string) error {
	var (
		state     int64
		next      int64
		status    sql.NullString
		hasOutput int64
		wait      sql.NullInt64
	)
	if err := tx.QueryRowContext(ctx, `SELECT a.state, a.next_eligible,
		(SELECT n.status FROM nodes n WHERE n.workflow_id = a.workflow_id AND n.node_name = a.node_name),
		COALESCE((SELECT n.has_output FROM nodes n WHERE n.workflow_id = a.workflow_id AND n.node_name = a.node_name),0),
            (SELECT w.fire_at FROM waits w WHERE w.workflow_id = a.workflow_id AND w.node_name = a.node_name)
		FROM node_attempts a WHERE a.workflow_id = ? AND a.node_name = ?`, id, node).
		Scan(&state, &next, &status, &hasOutput, &wait); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil // an ordinary sibling: no ledger row
		}
		return classifyTxErr("attempt node shape", err)
	}
	if state < 1 || state > math.MaxUint8 || (hasOutput != 0 && state != int64(AttemptStateSucceeded)) ||
		!attemptNodeShapeOK(AttemptState(uint8(state)), NodeStatus(status.String), wait.Int64, wait.Valid, next) { //nolint:gosec // G115: bounded above
		return fmt.Errorf("%w: workflow %q node %q: its journal does not match its attempt state %d", ErrCorruptData, id,
			node, state)
	}
	return nil
}

// consume marks lw used under the store mutex, before any hydration, preflight or SQL, so a write that fails any
// check can never be retried later against a journal that moved under it.
func (lw *attemptWrite) consume(d *WorkflowData) error {
	if lw == nil || lw.used {
		return fmt.Errorf("%w: missing or repeated ledger write", ErrValidation)
	}
	lw.used = true
	if d == nil || lw.auth == nil || d.GetWorkflowID() != lw.auth.id {
		return fmt.Errorf("%w: a ledger write needs the data and authority of one run", ErrValidation)
	}
	return nil
}

// directLedgerFence admits a direct ledger write under f. Multi-process, the drive must hold a positive claim on id
// as its own last condition (the ordinary journal fence also admits unclaimed writes); every condition is then
// rechecked in tx. A queue claim never drives a direct ledger.
func (s *SQLiteStore) directLedgerFence(ctx context.Context, tx *sql.Tx, id string, f driveFence) error {
	if f.queue != nil {
		return fmt.Errorf("%w: a queue claim cannot drive a direct ledger", ErrValidation)
	}
	if s.dur.mp {
		if !f.bound || f.token <= 0 || len(f.conds) == 0 ||
			f.conds[len(f.conds)-1] != (fenceCond{id: id, token: f.token}) {
			return fmt.Errorf("%w: no direct ledger claim for %q", ErrFencedOut, id)
		}
	}
	return s.checkFencingLocked(ctx, tx, id, f)
}

// ledgerFence admits a ledger write under f: a queued durable run's write only under its exact current queue claim
// (which renews the lease and marks the run's sticky facts from d, as every queued journal write does), a direct run's
// under directLedgerFence.
func (s *SQLiteStore) ledgerFence(ctx context.Context, tx *sql.Tx, id string, f driveFence, a *ledgerAuthority,
	d *WorkflowData) error {
	if !a.queued {
		return s.directLedgerFence(ctx, tx, id, f)
	}
	if f.queue != nil && d != nil && f.queue.factsOf == nil {
		return fmt.Errorf("%w: a queued ledger checkpoint must derive ready facts", ErrValidation)
	}
	return s.checkQueueAuthorityLocked(ctx, tx, id, f, true, d)
}

// reserves reports whether lw reserves an attempt.
func (lw *attemptWrite) reserves() bool {
	for _, op := range lw.ops {
		if op.kind == opReserve {
			return true
		}
	}
	return false
}

// resolves reports whether lw applies a resolution request.
func (lw *attemptWrite) resolves() bool {
	for _, op := range lw.ops {
		if op.kind == opResolve {
			return true
		}
	}
	return false
}

// beginLedgerWriteTx checks, in tx, that lw may write: its authority's binding active, of the same mode,
// generation and definition, its anchor at rest, and the journal at the revision the drive read. It returns that
// revision. The caller then opens the gap with openLedgerAnchorTx.
func beginLedgerWriteTx(ctx context.Context, tx directSQL, lw *attemptWrite) (int64, error) {
	a := lw.auth
	var (
		gen, queued, active, committed, anchor int64
		digest                                 string
	)
	err := tx.QueryRowContext(ctx, `SELECT r.generation, r.queued, r.digest, r.active, r.committed_rev, w.attempt_rev
		FROM attempt_runs r JOIN workflows w ON w.id = r.workflow_id WHERE r.workflow_id = ?`, a.id).
		Scan(&gen, &queued, &digest, &active, &committed, &anchor)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: workflow %q has no bound anchor", ErrAttemptRunBound, a.id)
	}
	if err != nil {
		return 0, classifyTxErr("attempt ledger authority", err)
	}
	switch {
	case active != 1 || queued != int64(boolToInt(a.queued)) || gen < 1 || uint64(gen) != a.generation || digest != a.digest:
		return 0, fmt.Errorf("%w: workflow %q: this drive's attempt ledger authority is stale", ErrAttemptRunBound, a.id)
	case anchor <= 0 || anchor != committed:
		return 0, fmt.Errorf("%w: workflow %q: its anchor is not at rest", ErrCorruptData, a.id)
	}
	if a.queued && lw.retire {
		return 0, fmt.Errorf("%w: a queued attempt binding retires only in settlement", ErrValidation)
	}
	if a.queued {
		// Read the current discriminator and stop facts before marking any new facts from this write.
		var retry, stopped, cancelled bool
		if err := tx.QueryRowContext(ctx, `SELECT r.retry = 1 AND r.capability = ?2 AND q.parent_id IS NULL,
			r.halted != 0 OR q.cancel_requested IS NOT NULL OR w.rolling_back != 0, q.cancel_requested IS NOT NULL
			FROM ready_runs r JOIN work_queue q ON q.workflow_id = r.workflow_id
			JOIN workflows w ON w.id = r.workflow_id WHERE r.workflow_id = ?1`, a.id, readyCapQueue).
			Scan(&retry, &stopped, &cancelled); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, classifyTxErr("attempt ledger authority", err)
		}
		if !retry {
			return 0, fmt.Errorf("%w: %q is missing its queued retry binding", ErrCorruptData, a.id)
		}
		if stopped && lw.resolves() {
			return 0, errResolutionsChanged
		}
		// M26 R4d-3 (C3): no reservation once the run is stopped. Decided only after the exact claim and the revision
		// are verified (checkReserveAfterFence): a stale writer loses instead of reporting a refusal.
		switch {
		case stopped && cancelled && lw.reserves():
			lw.refusal = errAdmissionCancelled
		case stopped && lw.reserves():
			lw.refusal = fmt.Errorf("%w: workflow %q was halted or marked for rollback since this drive read it",
				ErrJournalChanged, a.id)
		}
	}
	pre, err := readJournalRev(ctx, tx, a.id)
	if err != nil {
		return 0, err
	}
	if pre <= 0 {
		return 0, fmt.Errorf("%w: bound workflow %q has no positive journal revision", ErrCorruptData, a.id)
	}
	if pre != lw.expectRev {
		return 0, fmt.Errorf("%w: workflow %q is at revision %d, this drive read %d", ErrJournalChanged, a.id, pre,
			lw.expectRev)
	}
	return pre, nil
}

// openLedgerAnchorTx is the one anchor write of a ledger write: the run-level scalars and attempt_rev + 1 together,
// on the anchor at rest. It opens the gap and must advance the ordinary journal revision from pre by exactly one.
func openLedgerAnchorTx(ctx context.Context, tx directSQL, id string, d *WorkflowData, pre int64) error {
	if err := execOneRow(ctx, tx, "ledger anchor", `UPDATE workflows SET rolling_back = ?, trigger_cause = ?,
		updated_at = ?, attempt_rev = attempt_rev + 1
		WHERE id = ? AND attempt_rev = (SELECT committed_rev FROM attempt_runs WHERE workflow_id = ? AND active = 1)`,
		boolToInt(d.IsRollingBack()), int64(d.TriggerCause()), unixNanoNow(), id, id); err != nil {
		return err
	}
	return checkAnchorRevLocked(ctx, tx, id, anchorRev{managed: true, pre: pre})
}

// checkLedgerDigest checks, in tx, that id's journal still carries the definition digest its binding names.
func checkLedgerDigest(ctx context.Context, tx rowQuerier, id, digest string) error {
	var ok int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM data_kv WHERE workflow_id=? AND key=? AND kind=? AND s_val=?)`, id, defDigestKey, kvString, digest).Scan(&ok); err != nil {
		return classifyTxErr("ledger identity", err)
	}
	if ok != 1 {
		return fmt.Errorf("%w: the journal of %q lost its bound digest", ErrCorruptData, id)
	}
	return nil
}

// checkLedgerChanges validates, in tx, the node shape of every durable node a write may have changed: the operations'
// nodes, plus the delta's changed nodes and waits (an ordinary sibling has no ledger row and is skipped), or, for a
// full replacement or a retirement, every durable node. It also checks each requested delta deletion left no row.
func checkLedgerChanges(ctx context.Context, tx directSQL, id string, seen map[string]bool, changes []shadowEdit, all bool) error {
	if all {
		rows, err := tx.QueryContext(ctx, `SELECT node_name FROM node_attempts WHERE workflow_id=?`, id)
		if err != nil {
			return classifyTxErr("ledger node names", err)
		}
		defer rows.Close() //nolint:errcheck // read-only cursor
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return classifyTxErr("ledger node name", err)
			}
			seen[name] = true
		}
		if err := rows.Err(); err != nil {
			return classifyTxErr("ledger node names", err)
		}
	}
	for _, change := range changes {
		if change.dom == deltaNode || change.dom == deltaWait {
			seen[change.key] = true
		}
		if !change.del {
			continue
		}
		var query string
		switch change.dom {
		case deltaNode:
			query = `SELECT EXISTS(SELECT 1 FROM nodes WHERE workflow_id=? AND node_name=?)`
		case deltaData:
			query = `SELECT EXISTS(SELECT 1 FROM data_kv WHERE workflow_id=? AND key=?)`
		case deltaWait:
			query = `SELECT EXISTS(SELECT 1 FROM waits WHERE workflow_id=? AND node_name=?)`
		}
		var left int
		if err := tx.QueryRowContext(ctx, query, id, change.key).Scan(&left); err != nil {
			return classifyTxErr("ledger delete", err)
		}
		if left != 0 {
			return fmt.Errorf("%w: skipped ledger checkpoint deletion for %q", ErrCorruptData, id)
		}
	}
	for name := range seen {
		if err := checkNodeShapeTx(ctx, tx, id, name); err != nil {
			return err
		}
	}
	return nil
}

// finishLedgerWriteTx applies lw's operations, validates all touched durable nodes, and closes the
// gap — or, retiring, retires the run in the same compare-and-swap. A run retires only with no attempt open, deferred or
// blocking.
func finishLedgerWriteTx(ctx context.Context, tx directSQL, id string, lw *attemptWrite, changes []shadowEdit, full bool) error {
	if lw.requests != nil || (lw.auth.queued && lw.resolves()) {
		now, err := pendingResolutionsTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if !sameResolutions(now, lw.requests) {
			return errResolutionsChanged
		}
	}
	seen := make(map[string]bool, len(lw.ops))
	for _, op := range lw.ops {
		if seen[op.node] {
			return errLedgerOp(op, "two operations on one node in one write")
		}
		seen[op.node] = true
		if err := applyLedgerOpTx(ctx, tx, id, op); err != nil {
			return err
		}
	}
	if err := checkLedgerChanges(ctx, tx, id, seen, changes, full || lw.retire); err != nil {
		return err
	}
	if err := checkLedgerDigest(ctx, tx, id, lw.auth.digest); err != nil {
		return err
	}
	if !lw.retire {
		return closeAttemptGap(ctx, tx, id)
	}
	var unfinished int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM node_attempts WHERE workflow_id = ? AND state IN (?, ?, ?)`,
		id, AttemptStateOpen, AttemptStateDeferred, AttemptStateIndeterminateBlocking).Scan(&unfinished); err != nil {
		return classifyTxErr("attempt ledger retirement", err)
	}
	if unfinished != 0 {
		return fmt.Errorf("%w: workflow %q retires with %d unfinished attempts", ErrValidation, id, unfinished)
	}
	var requested int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM attempt_resolutions WHERE workflow_id = ? AND state = ?`,
		id, ResolutionPending).Scan(&requested); err != nil {
		return classifyTxErr("attempt ledger retirement", err)
	}
	if requested != 0 {
		return fmt.Errorf("%w: workflow %q retires with %d pending resolution requests", ErrValidation, id, requested)
	}
	return execOneRow(ctx, tx, "retire the attempt ledger", `UPDATE attempt_runs SET active = 0,
		committed_rev = committed_rev + 1
		WHERE workflow_id = ? AND active = 1 AND committed_rev + 1 = (SELECT attempt_rev FROM workflows WHERE id = ?)`,
		id, id)
}

// saveDeltaLedger is the ledger-bearing delta checkpoint (see the file comment): changed's rows, lw's operations, one
// FULL transaction. A foreign write is never retried against a refreshed baseline (ErrJournalChanged). On any error the
// cached shadow is dropped, so the next write hydrates from the committed frontier; errFullTxCleanup reports a write
// that committed (the shadow and revision are advanced first), and the drive must stop and reload before any effect.
func (s *SQLiteStore) saveDeltaLedger(changed ChangeSet, d *WorkflowData, f driveFence, lw *attemptWrite) error {
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := lw.consume(d); err != nil {
		return err
	}
	id := lw.auth.id
	base, baseRev, cached := s.cachedShadowLocked(id)
	if !cached || baseRev != lw.expectRev {
		// The revision before the rows: a write in between shows as a revision change. The transaction checks it again.
		rev, err := readJournalRev(ctx, s.db, id)
		if err != nil {
			return err
		}
		if rev != lw.expectRev {
			return fmt.Errorf("%w: workflow %q is at revision %d, this drive read %d", ErrJournalChanged, id, rev,
				lw.expectRev)
		}
		hydrated, err := s.hydrateShadowFromDB(ctx, id)
		if err != nil {
			return err
		}
		if hydrated == nil {
			return fmt.Errorf("%w: bound workflow %q has no journal", ErrCorruptData, id)
		}
		base = hydrated
	}
	var (
		pending []shadowEdit
		rev     int64
	)
	err := s.fullTxGuardedLocked(ctx, f.checkGuards, func(ctx context.Context, tx *sql.Tx) error { // M26 R5a-2: authorized last
		pre, err := beginLedgerWriteTx(ctx, tx, lw)
		if err != nil {
			return err
		}
		if err := s.ledgerFence(ctx, tx, id, f, lw.auth, d); err != nil {
			return err
		}
		if lw.refusal != nil {
			return lw.refusal
		}
		if err := openLedgerAnchorTx(ctx, tx, id, d, pre); err != nil {
			return err
		}
		if pending, err = writeDeltaRowsTx(ctx, tx, id, changed, d); err != nil {
			return err
		}
		if err := finishLedgerWriteTx(ctx, tx, id, lw, pending, false); err != nil {
			return err
		}
		rev = pre + 1
		return nil
	})
	if err != nil && !errors.Is(err, errFullTxCleanup) {
		delete(s.shadow, id)
		delete(s.shadowRev, id)
		return err
	}
	lw.committedRev = rev
	s.noteOwnRevLocked(id, rev)
	if lw.auth.queued {
		noteQueueRev(f, anchorRev{managed: true, pre: rev - 1})
	}
	for _, e := range pending {
		e.applyTo(base)
	}
	base.rollingBack = d.IsRollingBack()
	base.triggerCause = int64(d.TriggerCause())
	s.setShadowLocked(id, base, rev)
	s.ledgerCommittedLocked(id, f)
	return err
}

// saveLedger is the ledger-bearing full save: the anchor is kept and updated in place, the subordinate rows replaced,
// then lw's operations, one FULL transaction. Used for the binding drive's rollback saves and the final save.
func (s *SQLiteStore) saveLedger(d *WorkflowData, f driveFence, lw *attemptWrite) error {
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := lw.consume(d); err != nil {
		return err
	}
	id := lw.auth.id
	var rev int64
	err := s.fullTxGuardedLocked(ctx, f.checkGuards, func(ctx context.Context, tx *sql.Tx) error { // M26 R5a-2: authorized last
		pre, err := beginLedgerWriteTx(ctx, tx, lw)
		if err != nil {
			return err
		}
		if err := s.ledgerFence(ctx, tx, id, f, lw.auth, d); err != nil {
			return err
		}
		if lw.refusal != nil {
			return lw.refusal
		}
		if err := openLedgerAnchorTx(ctx, tx, id, d, pre); err != nil {
			return err
		}
		for _, tbl := range []string{"nodes", "data_kv", "waits"} {
			//nolint:gosec // G202: table/id-col are hardcoded literals, not user input; the only user value is the ?-bound id
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl+" WHERE "+idCol(tbl)+" = ?", id); err != nil {
				return fmt.Errorf("%w: clear %s: %w", ErrIO, tbl, err)
			}
		}
		var left int
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM nodes WHERE workflow_id=?1)
            OR EXISTS(SELECT 1 FROM data_kv WHERE workflow_id=?1)
            OR EXISTS(SELECT 1 FROM waits WHERE workflow_id=?1)`, id).Scan(&left); err != nil {
			return classifyTxErr("ledger full clear", err)
		}
		if left != 0 {
			return fmt.Errorf("%w: incomplete journal replacement for %q", ErrCorruptData, id)
		}
		if err := writeFullRowsTx(ctx, tx, id, d); err != nil {
			return err
		}
		if err := finishLedgerWriteTx(ctx, tx, id, lw, nil, true); err != nil {
			return err
		}
		rev = pre + 1
		return nil
	})
	if err != nil && !errors.Is(err, errFullTxCleanup) {
		delete(s.shadow, id)
		delete(s.shadowRev, id)
		return err
	}
	lw.committedRev = rev
	s.noteOwnRevLocked(id, rev)
	if lw.auth.queued {
		noteQueueRev(f, anchorRev{managed: true, pre: rev - 1})
	}
	if sh, serr := shadowFromData(d); serr == nil {
		s.setShadowLocked(id, sh, rev)
	} else {
		delete(s.shadow, id)
		delete(s.shadowRev, id)
	}
	s.ledgerCommittedLocked(id, f)
	return err
}

// ledgerCommittedLocked records a committed ledger write in the Batched bookkeeping: it was a FULL commit, which
// syncs the whole log, so everything up to it is durable — a baseline, as after a full save's barrier. That is also
// why the ledger writes run no barrier before their transaction (fullTxLocked pays an owed one inside it).
func (s *SQLiteStore) ledgerCommittedLocked(id string, f driveFence) {
	if s.dur.strict {
		return
	}
	s.barrierGen[id] = s.commitGenLocked(id, f)
	s.ckptCount[id] = 0
}

// bindLedgerRun binds id to the attempt ledger for a direct durable drive — a standalone first FULL commit, under the
// drive's fence and the journal revision it loaded (0: no journal yet) — or, when id is already bound, validates that
// binding for a reopen and writes nothing to the journal or the ledger (a multi-process fence check may still renew
// the drive's lease). Multi-process, the drive must hold its own positive claim (directLedgerFence). It returns the
// drive's authority.
func (s *SQLiteStore) bindLedgerRun(f driveFence, id string, expectRev int64, digest string,
	nodes []attemptNodePolicy) (*ledgerAuthority, error) {
	ctx := context.Background()
	if err := validateWorkflowID(id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		auth  *ledgerAuthority
		wrote bool
		rev   int64
	)
	err := s.fullTxGuardedLocked(ctx, f.checkGuards, func(ctx context.Context, tx *sql.Tx) error { // M26 R5a-2: authorized last
		if err := s.directLedgerFence(ctx, tx, id, f); err != nil {
			return err
		}
		pre, err := readJournalRev(ctx, tx, id)
		if err != nil {
			return err
		}
		if pre != expectRev {
			return fmt.Errorf("%w: workflow %q is at revision %d, this drive loaded %d", ErrJournalChanged, id, pre,
				expectRev)
		}
		bound, err := isAttemptBound(ctx, tx, id)
		if err != nil {
			return err
		}
		if bound {
			// A retired binding is refused first, before its anchor is required: an explicit Delete may have removed it.
			auth, err = validateLedgerBindingTx(ctx, tx, id, digest, nodes, false)
			if err == nil && pre <= 0 {
				return fmt.Errorf("%w: missing ledger revision for %q", ErrCorruptData, id)
			}
			return err
		}
		if err := bindAttemptRunTx(ctx, tx, id, false, digest, nodes, nil, unixNanoNow()); err != nil {
			return err
		}
		if rev, err = readJournalRev(ctx, tx, id); err != nil {
			return err
		}
		if rev != pre+1 {
			return fmt.Errorf("%w: the journal revision of %q moved from %d to %d on its binding", ErrCorruptData, id,
				pre, rev)
		}
		wrote, auth = true, &ledgerAuthority{id: id, generation: 1, digest: digest}
		return nil
	})
	if err != nil && !errors.Is(err, errFullTxCleanup) {
		delete(s.shadow, id)
		delete(s.shadowRev, id)
		delete(s.ownRev, id)
		delete(s.barrierGen, id)
		return nil, err
	}
	if wrote {
		s.noteOwnRevLocked(id, rev)
		delete(s.shadow, id) // the binding wrote the anchor: the next write hydrates
		delete(s.shadowRev, id)
		s.ledgerCommittedLocked(id, f)
	}
	if err != nil {
		return nil, err
	}
	return auth, nil
}

// validateLedgerBindingTx checks, in tx, that id's binding can be reopened by a direct drive of this definition:
// active, direct, the same definition, its anchor at rest, and exactly the durable nodes and policies given.
func validateLedgerBindingTx(ctx context.Context, tx directSQL, id, digest string,
	nodes []attemptNodePolicy, wantQueued bool) (*ledgerAuthority, error) {
	var (
		gen, queued, active, committed, anchor int64
		bdigest                                string
	)
	var hasAnchor int64
	if err := tx.QueryRowContext(ctx, `SELECT r.generation, r.queued, r.digest, r.active, r.committed_rev,
		COALESCE(w.attempt_rev, 0), w.id IS NOT NULL FROM attempt_runs r LEFT JOIN workflows w ON w.id = r.workflow_id
		WHERE r.workflow_id = ?`, id).
		Scan(&gen, &queued, &bdigest, &active, &committed, &anchor, &hasAnchor); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: workflow %q has no attempt ledger binding", ErrCorruptData, id)
		}
		return nil, classifyTxErr("attempt ledger binding", err)
	}
	switch {
	case active != 1:
		return nil, fmt.Errorf("%w: workflow %q is retired: start new work under a fresh id", ErrAttemptRunBound, id)
	case hasAnchor != 1:
		return nil, fmt.Errorf("%w: bound workflow %q has no anchor", ErrCorruptData, id)
	case queued != 0 && !wantQueued:
		return nil, fmt.Errorf("%w: workflow %q is bound by a queue drive", ErrAttemptRunBound, id)
	case queued == 0 && wantQueued:
		return nil, fmt.Errorf("%w: workflow %q is bound to a direct drive", ErrAttemptRunBound, id)
	case bdigest != digest:
		return nil, fmt.Errorf("%w: workflow %q is bound to another definition", ErrDefinitionChanged, id)
	case gen < 1 || anchor <= 0 || anchor != committed:
		return nil, fmt.Errorf("%w: workflow %q: an inconsistent attempt ledger binding", ErrCorruptData, id)
	}
	if err := checkLedgerDigest(ctx, tx, id, digest); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT node_name, policy_version, max_attempts FROM node_attempts
		WHERE workflow_id = ?`, id)
	if err != nil {
		return nil, classifyTxErr("attempt ledger binding", err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	want := make(map[string]attemptNodePolicy, len(nodes))
	for _, p := range nodes {
		want[p.node] = p
	}
	n := 0
	for rows.Next() {
		var (
			name, version string
			maxA          int64
		)
		if err := rows.Scan(&name, &version, &maxA); err != nil {
			return nil, classifyTxErr("attempt ledger binding", err)
		}
		p, ok := want[name]
		if !ok || p.policyVersion != version || int64(p.maxAttempts) != maxA {
			return nil, fmt.Errorf("%w: workflow %q: its durable node %q does not match its definition", ErrCorruptData,
				id, name)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return nil, classifyTxErr("attempt ledger binding", err)
	}
	if n != len(want) {
		return nil, fmt.Errorf("%w: workflow %q: its durable node set does not match its definition", ErrCorruptData, id)
	}
	return &ledgerAuthority{id: id, generation: uint64(gen), digest: digest, queued: queued != 0}, nil
}

// ledgerSnapshot is a bound run as one read transaction saw it: its journal and revision, and each durable node's
// attempt summary, all validated against one another.
type ledgerSnapshot struct {
	data     *WorkflowData
	rev      int64
	auth     *ledgerAuthority
	attempts map[string]attemptRow
	requests map[string]uint32 // pending resolution requests: node → attempt
}

// readLedgerSnapshot reads id's journal, binding and attempt ledger in one read transaction and validates them
// together: the binding as validateLedgerBindingTx does, every durable node's summary, and each node's journal shape
// against its state (ErrCorruptData on any mismatch). It rebuilds the write shadow from the journal, as Load does.
func (s *SQLiteStore) readLedgerSnapshot(id, digest string, nodes []attemptNodePolicy) (*ledgerSnapshot, error) {
	return s.readLedgerSnapshotOf(id, digest, nodes, false)
}

// readLedgerSnapshotOf is readLedgerSnapshot of a direct (queued false) or a queued durable binding (M26 R4d-3).
func (s *SQLiteStore) readLedgerSnapshotOf(id, digest string, nodes []attemptNodePolicy, queued bool) (*ledgerSnapshot, error) {
	ctx := context.Background()
	if err := validateWorkflowID(id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, classifyTxErr("begin attempt ledger read", err)
	}
	defer tx.Rollback() //nolint:errcheck // close the snapshot on every failure
	auth, err := validateLedgerBindingTx(ctx, tx, id, digest, nodes, queued)
	if err != nil {
		return nil, err
	}
	rev, err := readJournalRev(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if rev <= 0 {
		return nil, fmt.Errorf("%w: missing ledger revision for %q", ErrCorruptData, id)
	}
	data, err := loadSQLiteWorkflow(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	attempts, err := readAttemptRowsTx(ctx, tx, id, data)
	if err != nil {
		return nil, err
	}
	requests, err := pendingResolutionsTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	for node, attempt := range requests {
		// A pending request exists only for a blocking attempt: the request requires it, and both ways out of it
		// (resolve, retain) settle the request in the same transaction.
		if row, ok := attempts[node]; !ok || row.state != AttemptStateIndeterminateBlocking || row.used != attempt {
			return nil, fmt.Errorf("%w: a pending resolution request of node %q does not match its attempt state",
				ErrCorruptData, node)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, classifyTxErr("finish attempt ledger read", err)
	}
	if sh, serr := shadowFromData(data); serr == nil {
		s.setShadowLocked(id, sh, rev)
	}
	return &ledgerSnapshot{data: data, rev: rev, auth: auth, attempts: attempts, requests: requests}, nil
}

// readAttemptRowsTx reads every durable node's summary of id and checks each against data's journal shape.
func readAttemptRowsTx(ctx context.Context, tx directSQL, id string, data *WorkflowData) (map[string]attemptRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT node_name, max_attempts, used, reserved, state, next_eligible, gen, decided_at, delay, rebased_for
		FROM node_attempts WHERE workflow_id = ?`, id)
	if err != nil {
		return nil, classifyTxErr("attempt ledger read", err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	out := make(map[string]attemptRow)
	for rows.Next() {
		var (
			name                                                           string
			maxA, used, reserved, state, next, gn, decided, delay, rebased int64
		)
		if err := rows.Scan(&name, &maxA, &used, &reserved, &state, &next, &gn, &decided, &delay, &rebased); err != nil {
			return nil, classifyTxErr("attempt ledger read", err)
		}
		row, ok := decodeTimedAttemptRow(maxA, used, reserved, state, next, gn, decided, delay, rebased)
		status, _ := data.GetNodeStatus(name)
		wait, hasWait := data.GetWait(name)
		_, hasOutput := data.GetOutput(name)
		if !ok || (hasOutput && row.state != AttemptStateSucceeded) || !attemptNodeShapeOK(row.state, status, wait, hasWait, row.nextEligible) {
			return nil, fmt.Errorf("%w: workflow %q node %q: its journal does not match its attempt state", ErrCorruptData,
				id, name)
		}
		out[name] = row
	}
	if err := rows.Err(); err != nil {
		return nil, classifyTxErr("attempt ledger read", err)
	}
	return out, nil
}

// decodeTimedAttemptRow applies the same timing and rebase checks on reopen and in factory-free settlement.
func decodeTimedAttemptRow(maxA, used, reserved, state, next, gen, decided, delay, rebased int64) (attemptRow, bool) {
	row, ok := decodeAttemptRow(maxA, used, reserved, state, next, gen)
	if !ok || row.state != AttemptStateDeferred {
		return row, ok && decided == 0 && delay == 0 && rebased == 0
	}
	if decided <= 0 || delay < int64(MinDurableRetryDelay) || delay > int64(MaxDurableRetryDelay) ||
		decided > math.MaxInt64-delay || decided+delay != next || (rebased != 0 && rebased != used) {
		return attemptRow{}, false
	}
	row.delay, row.decidedAt = delay, decided
	if rebased != 0 {
		row.rebasedFor = row.used
	}
	return row, true
}
