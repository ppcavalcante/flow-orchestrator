package workflow

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// M26 R3d-2b: the queue drive of a queued ready run — entry, validation, admission, the drive's tagged result and its
// settlement. Dispatch reaches it since R3d-2c (and, for queued ready children, R3d-2d): driveQueuedWith adds the
// seed, the start renewal, the heartbeat and the cancel watcher.
//
// The rules (design .planning/M26-R3D2-DESIGN.md, drafts 2 and 3):
//   - A drive enters in one of two validated modes. Forward runs the graph with resumable stop semantics (a host
//     shutdown is never a cancellation). Cancellation-only never launches a node: it confirms the cancellation marker
//     under the claim, then undoes. A run already rolling back resumes under its stored trigger in either mode.
//   - Every attempt of user code — forward or compensation — is admitted under the exact open claim immediately before
//     it runs; a failed or unverifiable admission latches the loss, and nothing more runs or is written.
//   - A rollback settles only with proof: this claim's own final save, committed, synced and followed by a confirmed
//     admission. Anything less leaves the claim recoverable.
//   - The drive's result is tagged where the engine produces it, never inferred from an error chain.

var (
	// errQueueUnsettled: a queue drive ended without settling its claim, which is still current (recovered by expiry).
	errQueueUnsettled = errors.New("queue drive unsettled")
	// errRollbackUnproven: a strict rollback pass stopped short of a provable final partition.
	errRollbackUnproven = errors.New("rollback not proven")
	// errClaimStillCurrent: a supersession probe found the claim still current; nothing was written.
	errClaimStillCurrent = errors.New("the claim is still current")
	// errQueueCancelObserved: the cancel watcher saw a requested cancellation and interrupted the forward drive; the
	// settlement (not the watcher) decides it (R3d-2c).
	errQueueCancelObserved = errors.New("queue drive: cancellation observed")
	// errQueueLeaseLost: the drive's heartbeat could not renew its claim's lease; the loss is latched.
	errQueueLeaseLost = errors.New("queue drive: lease renewal failed")
)

// queueEnd is how a queue drive ended, as the engine saw it.
type queueEnd uint8

const (
	queueEndNone      queueEnd = iota // no return site tagged it: settled as a fallback
	queueEndOutcome                   // outcome is set
	queueEndLost                      // the claim was lost or could not be verified: probe only
	queueEndCorrupt                   // durable facts no drive can have committed: no settlement
	queueEndRejected                  // refused before any effect (invalid definition or migration): poison
	queueEndTransient                 // a trusted engine fault with ownership still assumed: budgeted retry
)

// queueRun is one queue drive of a managed run.
type queueRun struct {
	s     *SQLiteStore
	id    string
	a     *queueAuthority
	fence driveFence
	// cancelOnly selects the cancellation-only mode (never forward).
	cancelOnly bool
	// executed: this drive entered a ready forward or rollback drive (R6's meaning; set once).
	executed atomic.Bool

	// M26 R4d-3: the forward drive's interruption, and a queued durable park's wake proposal (wake, below).
	interrupt context.CancelCauseFunc

	mu      sync.Mutex
	end     queueEnd
	outcome readyOutcome
	proof   *rollbackProof
	diag    error
	wake    *parkWake
}

// tagParked tags a park with the drive's wake proposal (nil: none, the settlement polls).
func (r *queueRun) tagParked(w *parkWake) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.end != queueEndNone {
		return
	}
	r.end, r.outcome, r.diag, r.wake = queueEndOutcome, readyParked, nil, w
}

// parkProposal returns the wake proposal of a tagged park.
func (r *queueRun) parkProposal() *parkWake {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.wake
}

// errAdmissionCancelled is a queued durable run's positive refusal of a reservation or an invocation: its
// cancellation is committed (M26 R4d-3, C3). It is neither a loss nor a timeout.
var errAdmissionCancelled = errors.New("queue admission: the run's cancellation is committed")

// admitForward checks the exact open claim and cancellation together for a queued durable run.
// A refusal interrupts the forward drive for its cancellation pass. An unreadable cancellation
// latches the loss, as an unverifiable claim does.
func (r *queueRun) admitForward(ctx context.Context) error {
	if h := queuedAdmitHookForTest; h != nil {
		h()
	}
	if !r.a.usable() {
		return fmt.Errorf("%w: %q: this drive lost its queue claim", ErrFencedOut, r.id)
	}
	cancelled, err := r.s.admitQueuedDurable(r.id, r.fence) // one observation: the exact claim and the cancellation
	if err != nil {
		return err // the store latched loss before releasing its lock
	}
	if !r.a.usable() { // a loss latched while the read blocked
		return fmt.Errorf("%w: %q: this drive lost its queue claim", ErrFencedOut, r.id)
	}
	if cancelled {
		r.interruptFor(errQueueCancelObserved)
		return errAdmissionCancelled
	}
	return ctx.Err()
}

// queuedAdmitHookForTest (tests only) runs at the start of each queued durable forward admission.
var queuedAdmitHookForTest func()

// interruptFor interrupts the forward drive (as the cancellation watcher does).
func (r *queueRun) interruptFor(cause error) {
	if r.interrupt != nil {
		r.interrupt(cause)
	}
}

// ackBound acknowledges consumed signals under the claim, as a queue drive's ack does: a failure is tolerated while
// the drive still owns the run.
func (r *queueRun) ackBound(ids []string) error {
	err := r.s.ackSignalsBound(r.id, ids, r.fence)
	if err == nil || errors.Is(err, ErrFencedOut) {
		return err
	}
	if verr := r.s.verifyOwnershipBound(r.id, r.fence); verr != nil {
		return fmt.Errorf("%w (acknowledging the consumed signals failed: %v)", verr, err) //nolint:errorlint // the ack error is diagnostic text only
	}
	return nil
}

// tag records the drive's end; the first tag wins (a return site tags once, and an outer site never overrides it).
func (r *queueRun) tag(end queueEnd, o readyOutcome, diag error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.end != queueEndNone {
		return
	}
	r.end, r.outcome, r.diag = end, o, diag
}

func (r *queueRun) result() (queueEnd, readyOutcome, *rollbackProof, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.end, r.outcome, r.proof, r.diag
}

// admit authorizes the next attempt of user code: the claim is this run's exact open claim now. A failure — the claim
// lost, or the read failing — latches the loss. The latch and ctx are rechecked after the (possibly blocking) read, so
// an attempt waiting on it while another one records a loss, or while the timeout fires, starts nothing.
func (r *queueRun) admit(ctx context.Context) error {
	if !r.a.usable() {
		return fmt.Errorf("%w: %q: this drive lost its queue claim", ErrFencedOut, r.id)
	}
	if err := r.s.verifyOwnershipBound(r.id, r.fence); err != nil {
		return r.fence.latchOnFail(err)
	}
	if !r.a.usable() {
		return fmt.Errorf("%w: %q: this drive lost its queue claim", ErrFencedOut, r.id)
	}
	return ctx.Err()
}

// latchOnFail latches the loss of a queue drive's claim when one of its ownership checks failed — fenced out or
// unreadable alike (round 1, F1): only a supersession probe may follow. A guarded direct drive also loses authority.
func (f driveFence) latchOnFail(err error) error {
	if err != nil && f.queue != nil {
		f.queue.lost.Store(true)
	}
	if err != nil && f.guard != nil {
		if errors.Is(err, ErrFencedOut) {
			return f.guard.lose(errLeaseSuperseded)
		}
		return f.guard.lose(fmt.Errorf("%w: %w", errLeaseUncertain, err))
	}
	return err
}

// tagQueue tags the queue drive f serves, if any, and returns err.
func tagQueue(f driveFence, end queueEnd, o readyOutcome, err error) error {
	if qr := queueRunOf(f); qr != nil {
		qr.tag(end, o, err)
	}
	return err
}

// queueRunOf returns the queue drive a fence serves, or nil.
func queueRunOf(f driveFence) *queueRun {
	if f.queue == nil {
		return nil
	}
	return f.queue.run
}

// readyFactsOf derives a run's sticky facts from a snapshot of its journal: a compensable completion is a node that
// declares a compensation and reached Completed (or was since compensated, or failed to be); a hard halt is a
// non-tolerated Failed node.
func readyFactsOf(d *DAG, data *WorkflowData) (compensable, halted bool) {
	for name, n := range d.nodes {
		if n.compensation == nil {
			continue
		}
		switch st, _ := data.GetNodeStatus(name); st {
		case Completed, Compensated, CompensationFailed:
			compensable = true
		}
	}
	return compensable, len(readyHardFailures(d, data)) > 0
}

// checkReadyJournal is the graph-aware check of a loaded journal against the facts read under the claim, made once
// the graph identity is confirmed and before anything is written or run. Each flag must agree both ways with the
// snapshot; a saga hard halt always carries its failure marker; a compensated node (or one that failed to be) needs a
// declared compensation and a rollback marker.
func checkReadyJournal(d *DAG, saga bool, data *WorkflowData, f readyFacts) error {
	corrupt := func(why string) error {
		return fmt.Errorf("%w: ready run %q: %s", ErrCorruptData, data.GetWorkflowID(), why)
	}
	compensable, halted := readyFactsOf(d, data)
	switch {
	case compensable != f.compensable:
		return corrupt("the compensable flag disagrees with the journal")
	case halted != f.halted:
		return corrupt("the halt flag disagrees with the journal")
	case data.IsRollingBack() != f.rollingBack || data.TriggerCause() != f.trigger:
		return corrupt("the rollback marker disagrees with the journal")
	case saga && halted && !f.rollingBack:
		return corrupt("a saga halt without its failure marker")
	}
	for name, n := range d.nodes {
		switch st, _ := data.GetNodeStatus(name); st {
		case Compensated, CompensationFailed:
			if n.compensation == nil {
				return corrupt(fmt.Sprintf("node %q is %s but declares no compensation", name, st))
			}
			if !f.rollingBack {
				return corrupt(fmt.Sprintf("node %q is %s with no rollback marker", name, st))
			}
		}
	}
	return nil
}

// readQueuedFacts reads, under c, the facts of the managed run the queue drive is about to enter, and refuses what
// the drive cannot serve: not managed, a capability this binary does not drive (above readyDispatchCapability), facts no
// drive can have committed.
// The claim check failing (lost, or unreadable) latches the authority's loss.
func (s *SQLiteStore) readQueuedFacts(workflowID string, a *queueAuthority) (readyFacts, error) {
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return readyFacts{}, (driveFence{queue: a, guard: a.guard}).latchOnFail(classifyTxErr("queue drive facts begin", err))
	}
	defer tx.Rollback() //nolint:errcheck // read-only
	if err := checkExactClaimLocked(ctx, tx, workflowID, a.claim); err != nil {
		return readyFacts{}, (driveFence{queue: a, guard: a.guard}).latchOnFail(err)
	}
	f, ok, err := readReadyFacts(ctx, tx, workflowID)
	switch {
	case err != nil:
		return readyFacts{}, err
	case !ok:
		return readyFacts{}, fmt.Errorf("%w: %q is not a queued ready run", ErrValidation, workflowID)
	case f.capability != readyCapQueue && f.capability != readyCapChild, f.capability > readyDispatchCapability:
		return readyFacts{}, fmt.Errorf("%w: %q needs ready capability %d, which this binary does not drive", ErrValidation, workflowID, f.capability)
	}
	if err := checkReadyConsistent(f); err != nil {
		return readyFacts{}, err
	}
	return f, nil
}

// renewQueued renews the lease of a queue drive's claim (the drive's start renewal and its heartbeat). It is
// refused once the authority is closed or its claim lost; a renewal that cannot verify the claim latches the loss
// before it releases the authority.
func (s *SQLiteStore) renewQueued(a *queueAuthority, f driveFence) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return fmt.Errorf("%w: renew after the queue drive's settlement", ErrFencedOut)
	}
	if !a.usable() {
		return fmt.Errorf("%w: renew after the queue claim was lost", ErrFencedOut)
	}
	ctx := context.Background()
	id := f.conds[len(f.conds)-1].id
	s.mu.Lock()
	defer s.mu.Unlock()
	err := func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return classifyTxErr("queue renew begin", err)
		}
		defer tx.Rollback() //nolint:errcheck // a no-op after Commit
		if err := s.checkFencingLocked(ctx, tx, id, f); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return classifyTxErr("queue renew commit", err)
		}
		return nil
	}()
	if err != nil {
		a.lost.Store(true)
	}
	return err
}

// queueDriveResult is what a queue drive reports: the disposition it settled (DispositionUnknown when nothing was
// settled), whether it entered execution, and the drive's own diagnostic.
type queueDriveResult struct {
	Disposition Disposition
	Executed    bool
	Err         error
}

// driveQueued drives the managed run w.WorkflowID under c — its exact open claim on s — and settles it
// (M26 R3d-2b). maxAttempts is the run's attempt budget (≥1).
func (w *Workflow) driveQueued(ctx context.Context, s *SQLiteStore, c claimRef, maxAttempts int) (queueDriveResult, error) {
	return w.driveQueuedWith(ctx, s, c, maxAttempts, nil)
}

// driveQueuedWith is driveQueued with the run's queued input (R3d-2c): a run with no journal that is not
// cancellation-only is seeded with it under the queue fence before its first drive.
//
// The drive owns its lease for its whole life (R3d-2c): it verifies and renews the claim at once (a slow build may
// have used most of the lease), then a heartbeat renews it under the authority until the final settlement; a renewal
// that fails latches the loss and interrupts the forward drive. A watcher interrupts the forward drive when a
// cancellation is requested — prompt diversion only: the settlement, run with the host's ctx, decides it (a live
// drive can launch nodes until it sees the interruption). Both stop, and are joined, once the authority is closed.
func (w *Workflow) driveQueuedWith(ctx context.Context, s *SQLiteStore, c claimRef, maxAttempts int, input []byte) (queueDriveResult, error) {
	ctx = clearPreparedGate(ctx)
	switch {
	case maxAttempts < 1:
		return queueDriveResult{}, fmt.Errorf("%w: a queue drive needs an attempt budget of at least 1", ErrValidation)
	case s == nil || !s.dur.mp:
		return queueDriveResult{}, fmt.Errorf("%w: a queue drive needs a multi-process *SQLiteStore", ErrValidation)
	case !isStore(w.Store, s):
		return queueDriveResult{}, fmt.Errorf("%w: a queue drive needs the claiming *SQLiteStore itself as Workflow.Store", ErrValidation)
	}
	if err := w.checkGraph(); err != nil {
		return queueDriveResult{}, err
	}
	if w.dag.mode != DurableReadyNodes || !w.dag.built {
		return queueDriveResult{}, fmt.Errorf("%w: a queue drive runs a built DurableReadyNodes graph", ErrValidation)
	}
	id := w.WorkflowID
	f := claimedFence(id, c.token, nil)
	a := &queueAuthority{claim: c, factsOf: func(d *WorkflowData) (bool, bool) { return readyFactsOf(w.dag, d) },
		durable: w.durableDrive()}
	f.queue = a
	if g := c.guard; g != nil { // M26 R5a-2: the dispatch's lease guard covers this drive and renews under a
		a.guard, f.guard = g, g
	}
	run := &queueRun{s: s, id: id, a: a, fence: f}
	a.run = run
	if g := c.guard; g != nil {
		g.attachQueue(a, f)
	}
	runCtx, interrupt := context.WithCancelCause(ctx) // the forward drive's context only
	run.interrupt = interrupt
	stop := make(chan struct{})
	var helpers sync.WaitGroup
	defer func() { // every exit is final: closed (under the authority's mutex), then the helpers stopped and joined
		a.mu.Lock()
		a.closed = true
		a.mu.Unlock()
		close(stop)
		helpers.Wait()
		interrupt(nil)
	}()
	if a.guard == nil { // a guarded drive's grant has been renewed since its claim; its guard renews it
		if err := s.renewQueued(a, f); err != nil {
			if !a.usable() {
				return w.probeQueued(run, err)
			}
			return queueDriveResult{Err: err}, err
		}
	}
	hbEvery, pollEvery := leaseHeartbeatIntervalForTest, cancelPollIntervalForTest // read on this goroutine
	if hbEvery <= 0 {
		hbEvery = s.leaseTTL / 3
	}
	if hbEvery > 0 && a.guard == nil { // a lease too short to divide has no heartbeat; every fenced write still renews it
		helpers.Add(1)
		go func() {
			defer helpers.Done()
			queueHeartbeat(s, a, f, stop, hbEvery, interrupt)
		}()
	}
	if pollEvery > 0 {
		helpers.Add(1)
		go func() {
			defer helpers.Done()
			queueCancelWatcher(s, id, stop, pollEvery, interrupt)
		}()
	}

	facts, err := s.readQueuedFacts(id, a)
	if err != nil {
		if !a.usable() {
			return w.probeQueued(run, err)
		}
		return queueDriveResult{Err: err}, err
	}
	run.cancelOnly = facts.cancelRequested && !facts.halted && !facts.rollingBack
	switch perr := w.preflightReadyFor(true); {
	case perr != nil:
		// A definition the drive can never run here (a signal key colliding with a declared write): poison, before
		// anything is claimed or run. The settlement table keeps the claim when the run owes anything.
		run.tag(queueEndRejected, readyPoison, perr)
	case run.cancelOnly && !facts.hasJournal:
		// Nothing ran and nothing is owed: settle the cancellation without a drive (and without an identity write).
		run.tag(queueEndOutcome, readyCancelled, nil)
	case !w.durableDrive() && !facts.hasJournal && len(input) > 0 && !w.seedQueued(run, input):
		// (a durable run's input was bound with its binding at its first dispatch: prepareQueuedDurable, M26 R4d-3)
		// the seed failed; its result is tagged
	default:
		w.runQueuedDrive(runCtx, run)
	}
	return w.settleQueued(ctx, run, maxAttempts)
}

// queueHeartbeat renews a queue drive's lease every interval until stop closes. A renewal that fails while the
// authority is open has latched the loss (renewQueued): it interrupts the forward drive and ends.
func queueHeartbeat(s *SQLiteStore, a *queueAuthority, f driveFence, stop <-chan struct{}, every time.Duration,
	interrupt context.CancelCauseFunc) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		if err := s.renewQueued(a, f); err != nil {
			a.mu.Lock()
			closed := a.closed
			a.mu.Unlock()
			if !closed {
				interrupt(fmt.Errorf("%w: %w", errQueueLeaseLost, err))
			}
			return
		}
	}
}

// queueCancelWatcher interrupts the forward drive once a cancellation is requested. A failed read never grants one.
func queueCancelWatcher(s *SQLiteStore, id string, stop <-chan struct{}, every time.Duration, interrupt context.CancelCauseFunc) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		if cancelled, err := s.isCancelRequested(context.Background(), id); err == nil && cancelled {
			interrupt(errQueueCancelObserved)
			return
		}
	}
}

// seedQueued writes the run's queued input as its first, data-only journal under the queue fence (R3d-2c). It runs
// only after the entry facts showed no journal and no cancellation-only entry, and after the preflight; the drive's
// locked re-read and revision-checked load follow it, so a cancellation during the seed is still honoured. Reserved
// engine keys are refused: input data must not pose as engine state (a definition identity). Reports whether the
// seed landed; otherwise the result is tagged — a lost claim, corrupt state (no settlement), invalid input (poison)
// or a trusted store fault (a budgeted retry).
func (w *Workflow) seedQueued(run *queueRun, input []byte) bool {
	d, err := queuedSeedData(run.id, input)
	if err != nil {
		run.tag(queueEndRejected, readyPoison, err)
		return false
	}
	err = run.s.saveBound(d, run.fence)
	switch {
	case err == nil:
		return true
	case !run.a.usable():
		run.forceLost(err)
	case errors.Is(err, ErrCorruptData):
		run.tag(queueEndCorrupt, readyFallback, err)
	case errors.Is(err, ErrValidation):
		run.tag(queueEndRejected, readyPoison, err)
	default:
		run.tag(queueEndTransient, readyRetry, err)
	}
	return false
}

// queuedSeedData decodes a queued run's input into its data-only seed: a JSON object with no reserved engine key.
func queuedSeedData(id string, input []byte) (*WorkflowData, error) {
	kv, err := decodeInputObject(input)
	if err == nil && kv == nil {
		err = fmt.Errorf("%w: input is JSON null, not an object", ErrValidation)
	}
	if err != nil {
		return nil, err
	}
	d := NewWorkflowData(id)
	for k, v := range kv {
		if isReservedKey(k) {
			return nil, fmt.Errorf("%w: input key %q is reserved for the engine", ErrValidation, k)
		}
		d.Set(k, v)
	}
	return d, nil
}

// runQueuedDrive runs one drive of the run in its mode, through the ordinary drive path with the queue fence offered.
func (w *Workflow) runQueuedDrive(ctx context.Context, run *queueRun) {
	if perr := w.preflightReadyFor(true); perr != nil {
		run.tag(queueEndRejected, readyPoison, perr) // before any lock or claim: the definition cannot run here
		return
	}
	err := w.ExecuteResumable(offerDriveFence(ctx, w, run.fence))
	// The loss is learned only from the engine's own checks (the latch), never from an error an action returned; it
	// overrides any tag — a drive that cannot vouch for its claim settles nothing.
	if !run.a.usable() {
		run.forceLost(err)
		return
	}
	// The engine tags its own results where it produces them: a corrupt load, a trusted store fault (a budgeted retry),
	// a definition rejection. What remains is classified only by its origin in this call: an interruption of this
	// ExecuteResumable call (it shields any other), or — anything else, a host Locker's error included — a fallback that
	// keeps the claim recoverable. An error an action or a host component returned never selects a retry or a failure.
	switch {
	case err == nil:
	case errors.Is(err, ErrInterrupted):
		run.tag(queueEndOutcome, readyShutdown, err)
	default:
		run.tag(queueEndOutcome, readyFallback, err)
	}
}

// queueFinalSaveFaultForTest (tests only) runs after a queue rollback's final save commits, before it is synced and
// confirmed; an error leaves that save landed but unproven.
var queueFinalSaveFaultForTest func() error

// errQueueMigrationRefused: a migration of a queued ready run that has obligations, or that would create one.
var errQueueMigrationRefused = fmt.Errorf("%w: a queued ready run's migration may not change its obligations", ErrValidation)

// probeQueued is the exit of a drive that lost (or could not verify) its claim: learn whether it was superseded,
// write at most this claim's own executed mark, and otherwise report Unknown.
func (w *Workflow) probeQueued(run *queueRun, diag error) (queueDriveResult, error) {
	if g := run.a.guard; g != nil {
		// M26 R5a-2: a guarded drive that lost its claim writes nothing more, not even its executed mark: its probe is a
		// read-only observation of its own receipt.
		_ = g.lose(fmt.Errorf("%w: the queue claim was lost", errLeaseUncertain)) //nolint:errcheck // recorded on the guard
	}
	executed := run.executed.Load()
	d, err := run.s.settleReadyClaim(run.id, run.a.claim, readySettle{probe: true}, executed)
	if err != nil {
		if errors.Is(err, errClaimStillCurrent) {
			// Nothing was settled and the receipt stays open: the caller gets a settlement cause (Unknown is never
			// silent) and the ownership diagnostic.
			return queueDriveResult{Executed: executed, Err: diag}, fmt.Errorf("%w: %q: this drive could not "+
				"confirm its claim, which is still current; nothing was settled (%w)", errQueueUnsettled, run.id, err)
		}
		return queueDriveResult{Executed: executed, Err: diag}, err
	}
	return queueDriveResult{Disposition: d, Executed: executed, Err: diag}, nil
}

// settleQueued settles the drive's tagged result under the claim (I3/I4): a redirect to cancellation runs one
// cancellation pass and settles that; anything else unsettled is Unknown. (A run that owes work its outcome cannot
// discharge is held by the store in the settlement's own transaction — R3d-2c — and reported as LeftClaimed.)
func (w *Workflow) settleQueued(ctx context.Context, run *queueRun, maxAttempts int) (queueDriveResult, error) {
	redirected := false
	for {
		end, outcome, proof, diag := run.result()
		switch end {
		case queueEndLost:
			return w.probeQueued(run, orErr(diag, errLostClaim(run)))
		case queueEndCorrupt:
			return queueDriveResult{Executed: run.executed.Load(), Err: diag}, diag
		case queueEndNone:
			outcome = readyFallback
		}
		if run.cancelOnly && outcome == readyPoison {
			// A cancellation pass whose definition was rejected cannot validate the cancellation: the definition is
			// unavailable to it, which the table decides from the durable facts (R3d-2c).
			outcome = readyUnavailable
		}
		rs := readySettle{outcome: outcome, proof: proof, maxAttempts: maxAttempts}
		if outcome == readyParked {
			rs.wake = run.parkProposal() // M26 R4d-3: a queued durable park's wake proposal (nil polls)
		}
		d, err := w.settleUnder(run, rs)
		switch {
		case err == nil:
			return queueDriveResult{Disposition: d, Executed: run.executed.Load(), Err: diag}, nil
		case errors.Is(err, ErrFencedOut):
			run.a.lost.Store(true)
			return w.probeQueued(run, orErr(diag, err))
		case errors.Is(err, errSettleRedirectCancel):
			if redirected {
				run.retag(readyFallback, diag) // a second redirect: keep the claim, recoverable
				continue
			}
			redirected = true
			if err := run.a.guard.resumeRenewal(); err != nil {
				return w.probeQueued(run, err)
			}
			// One cancellation pass under the same claim and latch, from a fresh durable load.
			run.reset(true)
			w.runQueuedDrive(ctx, run)
		default:
			return queueDriveResult{Executed: run.executed.Load(), Err: diag}, err
		}
	}
}

// settleUnder settles under the authority's mutex: a lost claim is rechecked first; a redirect leaves the authority
// open (the cancellation still needs renewals).
// Every other result is final, so the authority is closed before the mutex is released: a heartbeat waiting on it
// cannot renew after a settlement attempt (one that failed to commit included).
func (w *Workflow) settleUnder(run *queueRun, rs readySettle) (Disposition, error) {
	run.a.guard.pauseRenewal()
	run.a.mu.Lock()
	defer run.a.mu.Unlock()
	if !run.a.usable() {
		run.a.closed = true
		return DispositionUnknown, errLostClaim(run)
	}
	d, err := run.s.settleReadyClaim(run.id, run.a.claim, rs, run.executed.Load())
	if !errors.Is(err, errSettleRedirectCancel) { // a redirect keeps it open: the cancellation still needs renewals
		run.a.closed = true
	}
	return d, err
}

func errLostClaim(run *queueRun) error {
	return fmt.Errorf("%w: %q: this drive lost its queue claim", ErrFencedOut, run.id)
}

// orErr returns diag, or err when there is no diagnostic.
func orErr(diag, err error) error {
	if diag != nil {
		return diag
	}
	return err
}

// forceLost records the loss of the claim over any earlier tag, keeping that tag's diagnostic when there is one.
func (r *queueRun) forceLost(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.end, r.outcome, r.proof, r.diag = queueEndLost, readyFallback, nil, orErr(r.diag, err)
}

// checkMigratedQueued checks a migration hook's output for a queued ready run (see executeLocked).
func checkMigratedQueued(w *Workflow, data *WorkflowData) error {
	refuse := func(err error) error { return fmt.Errorf("%w: %v", errQueueMigrationRefused, err) } //nolint:errorlint // the host's output is invalid, not corrupt
	if err := w.checkGraphIdentity(data); err != nil {
		return refuse(err)
	}
	var bad error
	data.ForEachNodeStatus(func(name string, st NodeStatus) {
		if bad == nil && !isKnownStatus(st) {
			bad = fmt.Errorf("node %q has the unknown status %q", name, st)
		}
	})
	if bad != nil {
		return refuse(bad)
	}
	if err := checkReadyJournal(w.dag, w.hasCompensations(), data, readyFacts{}); err != nil {
		return refuse(err)
	}
	return nil
}

// retag replaces the drive's outcome with o (a settlement-protocol fallback), keeping its diagnostic.
func (r *queueRun) retag(o readyOutcome, diag error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.end, r.outcome, r.proof, r.diag = queueEndOutcome, o, nil, diag
}

// reset prepares the run for its redirected pass: a fresh tag, no proof, the cancellation-only mode.
func (r *queueRun) reset(cancelOnly bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.end, r.outcome, r.proof, r.diag, r.wake = queueEndNone, 0, nil, nil, nil
	r.cancelOnly = cancelOnly
}

// isStore reports whether v is exactly the store s (not a store embedding it).
func isStore(v any, s *SQLiteStore) bool {
	got, ok := v.(*SQLiteStore)
	return ok && got == s
}

// enterQueuedLocked chooses and runs the queue drive's mode on its validated, loaded journal (draft 2, B1'):
// a rollback resumes under its stored trigger; a committed non-saga halt runs nothing; a cancellation owes undo only
// for committed compensable work; otherwise the run goes forward.
func (w *Workflow) enterQueuedLocked(ctx context.Context, qr *queueRun, data *WorkflowData, binder *SQLiteStore,
	fence driveFence, isBound bool, save func(*WorkflowData) error, resumable *resumableInvocation) error {
	saga := w.hasCompensations()
	switch {
	case data.IsRollingBack():
		qr.executed.Store(true)
		return w.queueRollback(qr, data, nil, save)
	case !saga && len(readyHardFailures(w.dag, data)) > 0:
		err := newExecutionError(readyHardFailures(w.dag, data))
		qr.tag(queueEndOutcome, readyHalted, err)
		return err
	case qr.cancelOnly:
		if compensable, _ := readyFactsOf(w.dag, data); !compensable {
			qr.tag(queueEndOutcome, readyCancelled, nil) // nothing owed: no drive is entered
			return nil
		}
		qr.executed.Store(true)
		// The cancellation marker is confirmed under the claim before any compensation: written, synced and followed
		// by a confirmed admission. Waits are disarmed in the same write (a rolled-back run never parks).
		var armed []string
		data.ForEachWait(func(name string, _ int64) { armed = append(armed, name) })
		for _, name := range armed {
			data.ClearWait(name)
		}
		data.SetRollingBack(true)
		data.SetTriggerCause(TriggerCanceled)
		cause := fmt.Errorf("%w: cancellation requested", context.Canceled)
		if err := w.confirmQueued(qr, data, save); err != nil {
			qr.tagStop(err)
			return fmt.Errorf("ready drive of %q stopped: %w (rolling back after: %v)", w.WorkflowID, err, cause) //nolint:errorlint // diagnostic text only
		}
		return w.queueRollback(qr, data, cause, save)
	default:
		qr.executed.Store(true)
		return w.executeReadyLocked(ctx, data, binder, fence, isBound, save, resumable)
	}
}

// confirmQueued saves data under the claim, makes it durable and confirms the claim afterwards.
func (w *Workflow) confirmQueued(qr *queueRun, data *WorkflowData, save func(*WorkflowData) error) error {
	if err := save(data); err != nil {
		return err
	}
	if err := qr.s.Sync(qr.id); err != nil {
		return err
	}
	return qr.admit(context.Background())
}

// tagStop tags a drive stopped by a failed engine write: lost when the claim is (latched), a fallback otherwise —
// the claim stays recoverable (draft 3: a marker that cannot be established, a rollback without proof).
func (r *queueRun) tagStop(err error) {
	if !r.a.usable() {
		r.tag(queueEndLost, readyFallback, err)
		return
	}
	r.tag(queueEndOutcome, readyFallback, err)
}

// queueRollback runs the strict reverse pass of a queue drive: every compensation attempt admitted, each attempt on
// its own clone, any failed level save stopping the pass, and the final partition proven by this claim's own final
// save (committed, synced, then admitted). cause is nil when resuming a stored rollback.
func (w *Workflow) queueRollback(qr *queueRun, data *WorkflowData, cause error, save func(*WorkflowData) error) error {
	opts := rollbackOpts{isolate: true, admit: qr.admit, strict: true, finalSave: func(d *WorkflowData) error {
		qr.a.lastRev.Store(0) // only this save's revision can prove
		if err := save(d); err != nil {
			return err
		}
		if f := queueFinalSaveFaultForTest; f != nil {
			if err := f(); err != nil {
				return err // a final save that landed but was never confirmed
			}
		}
		if err := qr.s.Sync(qr.id); err != nil {
			return err
		}
		if err := qr.admit(context.Background()); err != nil {
			return err
		}
		rev := qr.a.lastRev.Load()
		if rev <= 0 {
			return errRollbackUnproven
		}
		qr.mu.Lock()
		qr.proof = &rollbackProof{dag: w.dag, claim: qr.a.claim, trigger: d.TriggerCause(), journalRev: rev}
		qr.mu.Unlock()
		return nil
	}}
	// Compensation gets a fresh context. Keep it independent of the forward
	// cancellation, but propagate loss to running undo, retries and child work.
	// qr.admit still verifies the exact open receipt before each invocation.
	if g := qr.a.guard; g != nil {
		opts.owner = &leaseOwnership{
			scope: &driveScope{store: qr.s, conds: qr.fence.conds, guards: []*leaseGuard{g}},
			admit: g.check, check: g.check, lost: g.lostCh,
		}
	}
	err := w.finishRollbackWith(data, cause, save, opts)
	qr.mu.Lock()
	proven := qr.proof != nil
	qr.mu.Unlock()
	if proven {
		qr.tag(queueEndOutcome, readyRolledBack, err)
	} else {
		qr.tagStop(err)
	}
	return err
}
