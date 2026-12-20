package workflow

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// The durable direct drive (M26 R4b-2): a ready drive of a graph with durable nodes on a single-process *SQLiteStore.
// The run is bound to the attempt ledger, every journal write is ledger-bearing (attempt_ledger_write.go), each attempt
// is reserved and committed before its action runs, and its outcome commits with the node's transition. Public since
// M26 R4b-3e, with time repair (durable_time.go), resolution (attempt_resolution.go) and retirement. Top-level queue
// drives share this coordinator through durable_queue_drive.go (M26 R4d).

// ErrAttemptIndeterminate reports a durable node whose last attempt's outcome is unknown: the run cannot go on past it
// until a host resolves it.
var ErrAttemptIndeterminate = errors.New("a durable attempt's outcome is unknown")

// IndeterminateError lists the durable nodes whose last attempt's outcome is unknown. It matches
// ErrAttemptIndeterminate.
type IndeterminateError struct {
	WorkflowID string
	Nodes      []string // sorted
}

func (e *IndeterminateError) Error() string {
	return fmt.Sprintf("workflow %q: the outcome of the last attempt of %s is unknown", e.WorkflowID,
		strings.Join(e.Nodes, ", "))
}

// Is matches ErrAttemptIndeterminate.
func (e *IndeterminateError) Is(target error) bool { return target == ErrAttemptIndeterminate }

// hasDurableNodes reports whether d has a node with a durable retry policy.
func hasDurableNodes(d *DAG) bool {
	if d == nil {
		return false
	}
	for _, n := range d.nodes {
		if n.durableRetry != nil {
			return true
		}
	}
	return false
}

// durableDrive reports whether this workflow's drives take the durable path: a ready graph with a durable node.
func (w *Workflow) durableDrive() bool {
	return w.dag != nil && w.dag.mode == DurableReadyNodes && hasDurableNodes(w.dag)
}

// refuseDurableDrive is preflight's durable check: a direct drive of a graph with a durable forward node needs the
// single-process *SQLiteStore itself as Workflow.Store.
func (w *Workflow) refuseDurableDrive(queued bool) error {
	err := refuseDurableRetry(w.dag)
	if err == nil || !w.durableDrive() {
		return err
	}
	// M26 R4d-3: a queue drive of a top-level queued run may drive it on a multi-process store.
	if s, ok := w.Store.(*SQLiteStore); ok && s != nil && s.dur.mp && queued {
		return nil
	}
	if s, ok := w.Store.(*SQLiteStore); !ok || s == nil || s.dur.mp {
		return fmt.Errorf("%w: durable node retries need a single-process *SQLiteStore as Workflow.Store in this release",
			ErrValidation)
	}
	return nil
}

// durablePolicies lists the graph's durable nodes and their policies, sorted by name.
func durablePolicies(d *DAG) ([]attemptNodePolicy, map[string]*DurableRetryPolicy) {
	var list []attemptNodePolicy
	byName := make(map[string]*DurableRetryPolicy)
	for name, n := range d.nodes {
		if p := n.durableRetry; p != nil {
			list = append(list, attemptNodePolicy{node: name, policyVersion: p.PolicyVersion, maxAttempts: p.MaxAttempts})
			byName[name] = p
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].node < list[j].node })
	return list, byName
}

// durableBackoff is the delay after the used-th attempt failed: InitialDelay·Factor^(used-1), capped at MaxDelay,
// spread by ±Jitter of itself (one draw from rnd, in [0,1)), clamped to [MinDurableRetryDelay, MaxDelay], in whole
// nanoseconds.
func durableBackoff(p *DurableRetryPolicy, used uint32, rnd func() float64) int64 {
	maxD := float64(p.MaxDelay)
	d := float64(p.InitialDelay)
	if used > 1 {
		d *= math.Pow(p.Factor, float64(used-1))
	}
	if math.IsNaN(d) || d > maxD {
		d = maxD
	}
	if p.Jitter > 0 {
		d += d * p.Jitter * (2*rnd() - 1)
	}
	if math.IsNaN(d) || d < float64(MinDurableRetryDelay) {
		d = float64(MinDurableRetryDelay)
	}
	if d > maxD {
		d = maxD
	}
	return int64(d)
}

// classifyDurable runs the policy's classifier on a failed attempt's error. A nil classifier retries everything; a
// classifier that panics means Retry=false, code 0 (the panic value is never formatted).
func classifyDurable(p *DurableRetryPolicy, err error) (dec RetryDecision) {
	if p.Classify == nil {
		return RetryDecision{Retry: true}
	}
	defer func() {
		if recover() != nil {
			dec = RetryDecision{}
		}
	}()
	dec = p.Classify(err)
	dec.Code = publicAttemptCode(dec.Code)
	return dec
}

// durableLedger is a durable drive's view of its binding: its authority, the journal revision it last committed or
// read, each durable node's summary as of that revision, and the operations the next write carries.
type durableLedger struct {
	direct   *directRun
	s        *SQLiteStore
	auth     *ledgerAuthority
	rev      int64
	rows     map[string]attemptRow
	policies map[string]*DurableRetryPolicy
	pending  []ledgerOp
	requests map[string]uint32 // pending resolution requests at the snapshot: node → attempt (M26 R4b-3d)
	// checkRequests makes the next write compare the pending requests in SQL with requests (reconcile's plan).
	checkRequests bool
	live          Clock                // the workflow's own clock (a queued drive: the store's): every decision time after the drive's start
	deadlines     map[string]time.Time // This drive's current deferrals. Transitions replace or delete each entry.
	rnd           func() float64
	// M26 R4d-3: a queued durable drive writes under its queue claim (fence) and serves qr; a direct drive has the zero
	// fence and no qr. mono is the handle's monotonic source (the store's, which tests may pin); nil means the system's.
	fence driveFence
	qr    *queueRun
	mono  func() time.Time
	// fullNext makes the next commit a full save: a refused reservation drained captured changes it never wrote.
	fullNext bool
	// marked: reconcile wrote a rollback marker in this drive (a hard resolution or a cancellation), not yet confirmed.
	marked bool
}

// monoNow is the drive's monotonic instant: deferral deadlines are compared and recorded on it.
func (l *durableLedger) monoNow() time.Time {
	if l.mono != nil {
		return l.mono()
	}
	return SystemClock().Now()
}

func (l *durableLedger) now() int64 { return l.live.Now().UnixNano() }

// add queues op for the next write.
func (l *durableLedger) add(op ledgerOp) { l.pending = append(l.pending, op) }

// write runs one ledger-bearing write with the queued operations; on success the cached rows and revision advance.
// The queued operations are consumed either way: a failed write stops the drive, and the next one reloads.
func (l *durableLedger) write(fn func(*attemptWrite) error) error {
	lw := &attemptWrite{auth: l.auth, expectRev: l.rev, ops: l.pending}
	if l.checkRequests {
		lw.requests = l.requests
		if lw.requests == nil {
			lw.requests = map[string]uint32{}
		}
	}
	l.pending, l.checkRequests = nil, false
	// Charge commit time to the delay without polling the wall clock.
	decided := l.monoNow()
	err := fn(lw)
	if err != nil && !errors.Is(err, errFullTxCleanup) {
		return err
	}
	// The commit is confirmed even if restoring the connection failed.
	l.rev = lw.committedRev
	l.noteWritten(lw.ops, decided)
	if lw.retire {
		l.s.bounds.dropRun(l.auth.id)
		if p := l.fence.family; p != nil {
			p.revision = lw.committedRev
			p.outcome = "retired"
		}
	}
	if err != nil {
		return err
	}
	if l.qr != nil {
		// As every queue drive checkpoint: the claim can lapse after the fenced transaction committed; nothing may
		// build on a write taken over meanwhile.
		if err := l.s.verifyOwnershipBound(l.auth.id, l.fence); err != nil {
			return err
		}
	}
	for _, op := range lw.ops {
		l.rows[op.node] = op.result()
		switch {
		case op.kind == opRebase: // the deadline it had stays: a rebase never moves a live bound later
		case op.next == AttemptStateDeferred:
			l.deadlines[op.node], _ = l.s.bounds.bound(l.deferKey(op.node, op.expect.used))
		default:
			delete(l.deadlines, op.node)
		}
	}
	return nil
}

// commit checkpoints d's captured changes with the queued operations.
func (l *durableLedger) commit(d *WorkflowData) error {
	if l.fullNext {
		l.fullNext = false
		return l.save(d)
	}
	changed, _ := d.drainDeltaCapture()
	if l.direct != nil {
		return l.write(func(lw *attemptWrite) error { return l.direct.writeRetry(lw, d, directDelta, changed) })
	}
	return l.write(func(lw *attemptWrite) error { return l.s.saveDeltaLedger(changed, d, l.fence, lw) })
}

// save writes d whole with the queued operations (rollback level saves and the final save).
func (l *durableLedger) save(d *WorkflowData) error {
	d.drainDeltaCapture() //nolint:errcheck,gosec // a full save writes everything; the captured set is obsolete
	if l.direct != nil {
		return l.write(func(lw *attemptWrite) error { return l.direct.writeRetry(lw, d, directFull, ChangeSet{}) })
	}
	return l.write(func(lw *attemptWrite) error { return l.s.saveLedger(d, l.fence, lw) })
}

// Eligibility is fixed when the deferral is created or loaded. Once running,
// sibling saves and wall-clock jumps must not move this deadline.
func (l *durableLedger) isDue(node string, row attemptRow) bool {
	deadline, ok := l.deadlines[node]
	return ok && row.state == AttemptStateDeferred && !deadline.After(l.monoNow())
}

// executeDurableLocked is the durable direct drive (see the file comment): bind or reopen the run, read its validated
// snapshot, reconcile, then drive forward or roll back. Caller holds the drive's locker; ctx carries the drive clock.
func (w *Workflow) executeDurableLocked(ctx context.Context, resumable *resumableInvocation) error {
	var tick Clock
	if c, ok := clockFrom(ctx).(durableTickClock); ok && c.w == w {
		// Consume this Tick's admission offer before the action context can
		// reach a later drive, even on the same Workflow. Timers still see
		// the pinned instant for this invocation.
		tick = c.fixedClock
		ctx = withClock(ctx, c.fixedClock)
	}
	o, err := w.openDurable(tick)
	if err != nil {
		return err
	}
	defer o.data.endDeltaCapture()
	o.l.fence.family = activeFamily(ctx, w)
	if p := o.l.fence.family; p != nil {
		p.dag = w.dag
	}
	return w.driveDurable(ctx, o, resumable)
}

// openedDurable is a bound run ready to reconcile: its normalized snapshot (capturing changes), its ledger, and the
// deferrals the clock contradicts.
type openedDurable struct {
	data   *WorkflowData
	l      *durableLedger
	rebase map[string]bool
}

// openDurable binds or reopens the run and reads its validated snapshot. Caller holds the drive's locker and ends the
// returned data's delta capture.
func (w *Workflow) openDurable(tick Clock) (*openedDurable, error) {
	s, auth, err := w.bindDurable()
	if err != nil {
		return nil, err
	}
	id := w.WorkflowID
	policies, byName := durablePolicies(w.dag)
	digest := w.dag.DefinitionDigest()
	snap, err := s.readLedgerSnapshot(id, digest, policies)
	if err != nil {
		return nil, fmt.Errorf("read the attempt ledger of %q: %w", id, err)
	}
	if *snap.auth != *auth {
		return nil, fmt.Errorf("%w: workflow %q was rebound during its drive", ErrJournalChanged, id)
	}
	data := snap.data
	if err := w.checkGraphIdentity(data); err != nil {
		return nil, err
	}
	if err := readyNormalizeBase(data); err != nil {
		return nil, err
	}
	if w.MetricsConfig != nil {
		data.attachMetricsFromConfig(w.MetricsConfig)
		w.metrics = data.GetMetrics()
	}
	live := w.Clock
	if live == nil {
		live = systemClock{}
	}
	l := &durableLedger{s: s, auth: auth, rev: snap.rev, rows: snap.attempts, requests: snap.requests, policies: byName, live: live,
		deadlines: make(map[string]time.Time), rnd: rand.Float64}
	now := l.now()
	start := now
	if tick != nil {
		start = tick.Now().UnixNano()
	}
	rebase := l.observeDeferrals(start, now, SystemClock().Now())
	data.beginDeltaCapture()
	return &openedDurable{data: data, l: l, rebase: rebase}, nil
}

// bindDurable binds w's run to its attempt ledger, or validates the binding it has (a binding is permanent, so a
// pre-existing unbound seed is checked first), and returns the store and the run's authority. Caller holds the drive's
// locker.
func (w *Workflow) bindDurable() (*SQLiteStore, *ledgerAuthority, error) {
	s, ok := w.Store.(*SQLiteStore)
	if !ok || s == nil || s.dur.mp {
		return nil, nil, fmt.Errorf("%w: durable node retries need a single-process *SQLiteStore in this release", ErrValidation)
	}
	if !w.dag.built {
		return nil, nil, fmt.Errorf("%w: workflow %q", ErrDAGNotBuilt, w.WorkflowID)
	}
	if err := w.dag.Validate(); err != nil {
		return nil, nil, fmt.Errorf("workflow validation failed: %w", err)
	}
	id := w.WorkflowID
	rev, err := s.journalRevision(id)
	if err != nil {
		return nil, nil, fmt.Errorf("read the journal revision of %q: %w", id, err)
	}
	if err := s.prepareDrive(id, driveFence{}); err != nil {
		return nil, nil, err
	}
	// A binding is permanent. Validate a pre-existing, unbound seed first.
	// bindLedgerRun checks the revision from before the load in its own transaction.
	if rev > 0 {
		bound, err := isAttemptBound(context.Background(), s.db, id)
		if err != nil {
			return nil, nil, err
		}
		if !bound {
			seed, err := s.Load(id)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return nil, nil, err
			}
			if err == nil {
				if err := w.checkGraphIdentity(seed); err != nil {
					return nil, nil, err
				}
				if err := readyNormalizeBase(seed); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	policies, _ := durablePolicies(w.dag)
	digest := w.dag.DefinitionDigest()
	auth, err := s.bindLedgerRun(driveFence{}, id, rev, digest, policies)
	if err != nil {
		return nil, nil, fmt.Errorf("bind %q to its attempt ledger: %w", id, err)
	}
	return s, auth, nil
}

// driveDurable reconciles an opened run, then drives it forward or rolls it back, retiring it at a final exit.
func (w *Workflow) driveDurable(ctx context.Context, o *openedDurable, resumable *resumableInvocation) error {
	id, data, l := w.WorkflowID, o.data, o.l
	if err := w.reconcileDurable(data, l, o.rebase); err != nil {
		if l.qr != nil {
			tagQueuedFault(l.qr, err)
		}
		return fmt.Errorf("reconcile the attempts of %q: %w", id, err)
	}
	if l.qr != nil {
		return w.driveQueuedDurable(ctx, data, l, resumable)
	}
	if data.IsRollingBack() {
		return w.finishDurableRollback(data, nil, l)
	}
	// The last node may have committed just before a crash. Recover that outcome
	// before a new caller's cancellation could arm a rollback on a finished run.
	if failures := readyHardFailures(w.dag, data); len(failures) != 0 {
		if w.hasCompensations() {
			return fmt.Errorf("%w: hard saga failure without a rollback marker", ErrCorruptData)
		}
		return l.retireHalt(data, newExecutionError(failures))
	}
	for name := range w.dag.nodes {
		if st, _ := data.GetNodeStatus(name); !isTerminalStatus(st) {
			// A halt or rollback retires at its own exit. Only success falls through.
			if err := w.executeReadyDurable(ctx, data, l, resumable); err != nil {
				return err
			}
			break
		}
	}
	return l.retire(data)
}

// retireHalt runs after the non-saga halt drained, or on recovery of that halt.
// Interrupted siblings may still be Pending or Waiting, but cannot run again.
func (l *durableLedger) retireHalt(d *WorkflowData, result *ExecutionError) error {
	var armed []string
	d.ForEachWait(func(name string, _ int64) { armed = append(armed, name) })
	for _, name := range armed {
		d.ClearWait(name)
	}
	if err := l.retire(d); err != nil {
		return errors.Join(result, err)
	}
	return result
}

// retire is called only from a confirmed forward terminal exit or as the
// authoritative final rollback save. The retirement CAS also checks all
// durable node shapes and refuses any outstanding ledger work.
func (l *durableLedger) retire(d *WorkflowData) error {
	if l.qr != nil {
		return fmt.Errorf("%w: a queued attempt binding retires only in settlement", ErrValidation)
	}
	if len(l.pending) != 0 {
		return fmt.Errorf("%w: retirement with uncommitted attempt operations", ErrCorruptData)
	}
	changed, _ := d.drainDeltaCapture()
	err := l.write(func(lw *attemptWrite) error {
		lw.retire = true
		if d.IsRollingBack() {
			return l.s.saveLedger(d, l.fence, lw)
		}
		return l.s.saveDeltaLedger(changed, d, l.fence, lw)
	})
	if err == nil || errors.Is(err, errFullTxCleanup) {
		if d.IsRollingBack() && l.fence.family != nil {
			l.fence.family.outcome = "rollback"
		}
		return nil
	}
	return fmt.Errorf("retire the attempt ledger of %q: %w", l.auth.id, err)
}

// stopping reports whether d is under a durable stopping decision: a committed hard failure, or the rollback marker.
func (w *Workflow) stoppingDurable(d *WorkflowData) bool {
	return d.IsRollingBack() || len(readyHardFailures(w.dag, d)) > 0
}

// reconcileDurable closes, before anything else is decided, every reservation a previous drive left open
// (Interrupted{crash}), and under a stopping decision clears pending retries and retains blocking unknowns. One write.
func (w *Workflow) reconcileDurable(d *WorkflowData, l *durableLedger, rebase map[string]bool) error {
	stopping := w.stoppingDurable(d)
	// M26 R4d-3 (C1, C2): a queued run's committed cancellation, with no halt or marker before it, is a stop of its
	// own: it supersedes every unapplied request, closes deferred work and retains unknowns, even with nothing to
	// compensate; compensation owed is armed in this same write (the marker), undone only once it is confirmed.
	cancel := !stopping && ((l.qr != nil && l.qr.cancelOnly) || (l.direct != nil && l.direct.status.StopTrigger == directStopCancel))
	stopping = stopping || cancel
	names := make([]string, 0, len(l.rows))
	for name := range l.rows {
		names = append(names, name)
	}
	sort.Strings(names)
	// M26 R4b-3d: plan the host's resolution requests before any operation. A stop already committed wins: every
	// request is superseded by the retain below. Otherwise tolerated requests apply in node order through the first
	// hard one, which is applied too and stops the run: every later request is superseded, and the whole stop commits
	// in this one write.
	resolve := make(map[string]bool, len(l.requests))
	newStop := false
	if !stopping {
		for _, name := range names {
			if _, ok := l.requests[name]; !ok {
				continue
			}
			resolve[name] = true
			if n := w.dag.nodes[name]; n == nil || !n.continueOnError {
				newStop = true
				break
			}
		}
		stopping = newStop
	}
	l.checkRequests = true // the plan holds only if the pending set in SQL is still the one read
	now := l.now()
	for _, name := range names {
		row := l.rows[name]
		switch row.state {
		case AttemptStateOpen:
			op := ledgerOp{kind: opClose, node: name, expect: row, at: now, event: AttemptInterrupted,
				reason: InterruptCrash}
			switch {
			case stopping:
				op.next = AttemptStateIndeterminateRetained
			case row.used < row.maxAttempts:
				op.next, op.delay = AttemptStateDeferred, durableBackoff(l.policies[name], row.used, l.rnd)
				d.SetNodeStatus(name, Waiting)
				d.SetWait(name, now+op.delay)
			default:
				op.next = AttemptStateIndeterminateBlocking
			}
			l.add(op)
		case AttemptStateDeferred:
			switch {
			case stopping:
				w.closeDeferredDurable(d, l, name, row, now)
			case rebase[name] && deferralSuspect(row, now):
				// The wall clock went back since this attempt was deferred: rebase it once, from now (Rebased). The
				// handle's monotonic bound set at entry is kept.
				l.add(ledgerOp{kind: opRebase, node: name, expect: row, at: now})
				d.SetWait(name, now+row.delay)
			}
		case AttemptStateIndeterminateBlocking:
			switch {
			case resolve[name]:
				l.add(ledgerOp{kind: opResolve, node: name, expect: row, at: now})
				d.SetNodeStatus(name, Failed)
			case stopping:
				l.add(ledgerOp{kind: opRetain, node: name, expect: row, at: now})
			}
		}
	}
	if newStop {
		// As a live halt does (readyDrive's hardFail): what will not run now is settled in the stop's own write.
		for name := range w.dag.nodes {
			if st, _ := d.GetNodeStatus(name); st == Pending && !l.heldAfterPlan(name) {
				d.SetNodeStatus(name, Skipped)
			}
		}
		if w.hasCompensations() { // the hard failure and the rollback marker land in the same write
			l.marked = true
			d.SetRollingBack(true)
			d.SetTriggerCause(TriggerFailure)
			var armed []string
			d.ForEachWait(func(name string, _ int64) { armed = append(armed, name) })
			for _, name := range armed {
				d.ClearWait(name)
			}
		}
	}
	marker := false
	if cancel {
		if compensable, _ := readyFactsOf(w.dag, d); compensable {
			d.SetRollingBack(true)
			d.SetTriggerCause(TriggerCanceled)
			var armed []string
			d.ForEachWait(func(name string, _ int64) { armed = append(armed, name) })
			for _, name := range armed {
				d.ClearWait(name)
			}
			marker = true
			l.marked = true
		}
	}
	if len(l.pending) == 0 && !marker {
		l.checkRequests = false
		return nil
	}
	return l.commit(d)
}

// heldAfterPlan reports whether a durable node stays held at Pending by the operations planned so far: an attempt
// retained or still blocking.
func (l *durableLedger) heldAfterPlan(name string) bool {
	row, ok := l.rows[name]
	if !ok {
		return false
	}
	state := row.state
	for _, op := range l.pending {
		if op.node == name {
			state = op.result().state
		}
	}
	return state == AttemptStateIndeterminateBlocking || state == AttemptStateIndeterminateRetained ||
		state == AttemptStateOpen
}

// closeDeferredDurable clears a pending retry under a stopping decision: the deferral closes, its wait goes, and the
// node is Skipped (it will not run again).
func (w *Workflow) closeDeferredDurable(d *WorkflowData, l *durableLedger, name string, row attemptRow, now int64) {
	l.add(ledgerOp{kind: opCloseDeferred, node: name, expect: row, at: now})
	d.ClearWait(name)
	d.SetNodeStatus(name, Skipped)
}

// stopDurable applies a stopping decision (a hard halt or the rollback marker) to every durable node not in
// flight: a pending retry closes, a blocking unknown is retained. Its operations join the decision's own write.
func (x *readyDrive) stopDurable() {
	l := x.ledger
	if l == nil {
		return
	}
	now := l.now()
	for _, name := range x.names {
		row, ok := l.rows[name]
		if !ok {
			continue
		}
		switch row.state {
		case AttemptStateDeferred:
			x.w.closeDeferredDurable(x.base, l, name, row, now)
		case AttemptStateIndeterminateBlocking:
			l.add(ledgerOp{kind: opRetain, node: name, expect: row, at: now})
		}
	}
}

// durableHeld reports whether a durable node is held at Pending by its ledger state (an unknown outcome, blocking or
// retained): no skip, derive or forward pass may rewrite or launch it.
func (x *readyDrive) durableHeld(name string) bool {
	if x.ledger == nil {
		return false
	}
	row, ok := x.ledger.rows[name]
	return ok && (row.state == AttemptStateIndeterminateBlocking || row.state == AttemptStateIndeterminateRetained ||
		row.state == AttemptStateOpen)
}

// durableLaunchable reports, for a durable node not in flight, whether this pass may reserve it: never attempted and
// dependency-ready, or deferred, due and dependency-ready. ok is false for a node that is not durable.
func (x *readyDrive) durableLaunchable(name string) (launch, ok bool) {
	if x.ledger == nil {
		return false, false
	}
	row, durable := x.ledger.rows[name]
	if !durable {
		return false, false
	}
	st, _ := x.base.GetNodeStatus(name)
	switch {
	case row.state == AttemptStateNever && st == Pending:
	case row.state == AttemptStateDeferred && st == Waiting && x.ledger.isDue(name, row):
	default:
		return false, true
	}
	run, _ := readyClassify(x.w.dag.nodes[name], x.base)
	return run, true
}

// reserveDurable reserves node's next attempt and commits it before anything is launched. It returns the attempt's
// number and the attempts left after it.
func (x *readyDrive) reserveDurable(name string) (currentAttempt, error) {
	l := x.ledger
	row := l.rows[name]
	op := ledgerOp{kind: opReserve, node: name, expect: row, at: l.now()}
	if row.state == AttemptStateDeferred {
		if !l.isDue(name, row) {
			return currentAttempt{}, fmt.Errorf("%w: retry deadline has not matured", ErrValidation)
		}
		// This exact generation matured on the drive's monotonic clock or was due at Tick.
		// Keep the real event time, even if the wall clock is now behind.
		op.dueAt = row.nextEligible
	}
	l.add(op)
	prevWait, waited := x.base.GetWait(name)
	x.base.SetNodeStatus(name, Pending)
	x.base.ClearWait(name)
	if h := queuedReserveHookForTest; h != nil && x.qr != nil {
		h()
	}
	if err := x.commit(); err != nil {
		if errors.Is(err, errAdmissionCancelled) {
			// Refused in its own transaction (M26 R4d-3, C3): nothing committed. The node keeps its stored shape for
			// the drain's checkpoint and the cancellation pass, which writes the whole state (the refused commit
			// drained the captured changes).
			// A reservation starts only from Never (Pending) or a due Deferred (Waiting, its wait armed).
			if row.state == AttemptStateDeferred {
				x.base.SetNodeStatus(name, Waiting)
			} else {
				x.base.SetNodeStatus(name, Pending)
			}
			if waited {
				x.base.SetWait(name, prevWait)
			}
			l.fullNext = true
		}
		return currentAttempt{}, err
	}
	n := row.used + 1
	return currentAttempt{number: n, remaining: row.maxAttempts - n}, nil
}

// queuedReserveHookForTest (tests only) runs right before a queued durable reservation commits.
var queuedReserveHookForTest func()

// nextDurableWake returns the remaining monotonic time to the first pending retry.
func (x *readyDrive) nextDurableWake(inFlight map[string]bool) (time.Duration, bool) {
	var best time.Time
	for name, deadline := range x.ledger.deadlines {
		if !inFlight[name] && (best.IsZero() || deadline.Before(best)) {
			best = deadline
		}
	}
	if best.IsZero() {
		return 0, false
	}
	return max(0, best.Sub(x.ledger.monoNow())), true
}

// acceptDurable records a durable node's outcome with its node transition (the D2 table). halted is the coordinator's
// current halt; the caller commits. It returns the closing event (for telemetry) and whether the node is now a hard
// failure.
func (x *readyDrive) acceptDurable(r readyResult, halted bool) (AttemptKind, bool) {
	l := x.ledger
	name := r.node.name
	row := l.rows[name]
	p := l.policies[name]
	now := l.now()
	stopping := halted || x.base.IsRollingBack()
	op := ledgerOp{kind: opClose, node: name, expect: row, at: now, elapsed: r.elapsed, elapsedKnown: r.elapsedKnown}
	last := row.used >= row.maxAttempts
	deferTo := func() {
		op.next, op.delay = AttemptStateDeferred, durableBackoff(p, row.used, l.rnd)
		x.base.SetNodeStatus(name, Waiting)
		x.base.SetWait(name, now+op.delay)
	}
	hard := false
	if r.refused {
		// Positively refused at its admission (M26 R4d-3, C3): never invoked, its number consumed; the cancellation
		// that refused it will not run it again.
		op.event, op.next = AttemptAbandoned, AttemptStateClosed
		x.base.SetNodeStatus(name, Skipped)
		l.add(op)
		return op.event, false
	}
	switch r.kind {
	case readyDone:
		x.apply(r)
		op.event, op.next = AttemptSucceeded, AttemptStateSucceeded
	case readyInterrupted:
		op.event, op.reason = AttemptInterrupted, r.interruptedBy
		switch {
		case stopping:
			op.next = AttemptStateIndeterminateRetained
		case !last:
			deferTo()
		default:
			op.next = AttemptStateIndeterminateBlocking
		}
	default: // readyFailed (a suspension is impossible: a durable node is never suspendable)
		op.code = r.code
		switch {
		case r.terminal || !r.retry:
			op.event, op.next = AttemptFailed, AttemptStateFailed
		case last:
			op.event, op.next = AttemptExhausted, AttemptStateExhausted
		case stopping:
			op.event, op.next = AttemptFailed, AttemptStateFailed
		default:
			op.event = AttemptRetrying
			deferTo()
		}
		if op.next != AttemptStateDeferred {
			x.base.SetNodeStatus(name, Failed)
			hard = !r.node.continueOnError
		}
	}
	l.add(op)
	return op.event, hard
}

// executeReadyDurable drives a durable run forward through the ready coordinator, every write ledger-bearing.
func (w *Workflow) executeReadyDurable(ctx context.Context, data *WorkflowData, l *durableLedger,
	resumable *resumableInvocation) error {
	signals, _ := w.Store.(SignalStore) //nolint:errcheck // absent = no mailbox
	ack := func(ids []string) error {
		if l.qr != nil {
			return l.qr.ackBound(ids)
		}
		if signals != nil {
			signals.AckSignals(w.WorkflowID, ids) //nolint:errcheck,gosec // best-effort: an unacked id stays inert
		}
		return nil
	}
	commit := func() error {
		err := l.commit(data)
		if l.qr != nil && errors.Is(err, ErrCorruptData) {
			// Tag the failed checkpoint at its origin, before the generic fault exit.
			tagQueuedFault(l.qr, err)
		}
		return err
	}
	return w.executeReady(ctx, data, commit, ack, l.save, signals, resumable, l.qr, l, nil)
}

// finishDurableRollback rolls a durable run back strictly: a failed level save stops the pass before any further
// undo or final save, and every save is ledger-bearing.
func (w *Workflow) finishDurableRollback(data *WorkflowData, cause error, l *durableLedger) error {
	return w.finishRollbackWith(data, cause, l.save, rollbackOpts{
		isolate: true, strict: true, finalSave: l.retire,
		// Even in SP, a deadline before admission leaves the undo pending.
		admit: func(ctx context.Context) error { return ctx.Err() },
	})
}

// executeDurable runs one reserved attempt of a durable node: one invocation (the ledger owns retries), the node's
// timeout for it, CurrentAttempt on its context, a last local check right before the action, and the classifier's
// verdict on a failure. The span stays open for the coordinator, which records the committed outcome on it.
func (x *readyDrive) executeDurable(runCtx context.Context, n *Node, snapshot *WorkflowData, allowed map[string]bool,
	tracer trace.Tracer, a currentAttempt) readyResult {
	spanCtx, span := tracer.Start(runCtx, n.name)
	actx := context.WithValue(spanCtx, currentAttemptKey{}, a)
	start := time.Now()
	admit := func(context.Context) error { return nil } // a direct drive: its final local check only
	if x.qr != nil {
		admit = x.qr.admitForward // M26 R4d-3 (C3): the exact claim and no committed cancellation, in one read
	}
	var nested preparedGate
	if x.direct != nil {
		nested = x.direct.forward
		admit = func(ctx context.Context) error { return x.direct.admitAttempt(ctx, n.name, a.number) }
	}
	res := readyAttempts(actx, n, snapshot, allowed, nil, x.resumable != nil, nested, admit)
	if !res.gated {
		res.elapsed, res.elapsedKnown = int64(time.Since(start)), true
	}
	if res.kind == readyFailed && !res.terminal {
		dec := classifyDurable(n.durableRetry, res.err)
		res.retry, res.code = dec.Retry, dec.Code
	}
	if res.kind == readyInterrupted {
		// The first cause survives a later halt while a result is draining.
		switch {
		case context.Cause(runCtx) == errFailFast: //nolint:errorlint // the coordinator's own cancellation marker
			res.interruptedBy = InterruptHalt
		case context.Cause(runCtx) == errQueueCancelObserved || context.Cause(runCtx) == errAdmissionCancelled: //nolint:errorlint // the queue drive's own marker
			res.interruptedBy = InterruptCancel // M26 R4d-3: the operator's cancellation, not a host shutdown
		case x.resumable != nil:
			res.interruptedBy = InterruptHost
		default:
			res.interruptedBy = InterruptCancel
		}
	}
	res.attempt, res.span = a, span
	return res
}

// endDurableSpan ends a durable attempt's span. Accepted, it carries only the attempt's number, the attempts left, the
// closing kind and the public code, with a static status: never error text.
func endDurableSpan(r readyResult, kind AttemptKind, accepted bool) {
	if r.span == nil {
		return
	}
	if accepted {
		r.span.SetAttributes(attribute.Int64("attempt", int64(r.attempt.number)),
			attribute.Int64("remaining", int64(r.attempt.remaining)), attribute.Int64("kind", int64(kind)),
			attribute.Int64("code", int64(r.code)))
		switch kind {
		case AttemptFailed, AttemptExhausted:
			r.span.SetStatus(codes.Error, "durable attempt failed")
		case AttemptRetrying, AttemptInterrupted:
			r.span.SetStatus(codes.Error, "durable attempt not completed")
		}
	}
	r.span.End()
}

// retryWake reports how long the coordinator may wait for a result before a pending retry falls due: only while the
// drive goes forward with a free slot.
func (x *readyDrive) retryWake(fault error, halted bool, hostCtx context.Context, running int,
	launched map[string]bool) (time.Duration, bool) {
	if x.ledger == nil || fault != nil || halted || hostCtx.Err() != nil || running >= x.maxConc ||
		x.base.IsRollingBack() {
		return 0, false
	}
	return x.nextDurableWake(launched)
}

// indeterminate returns the drive's blocking unknown outcomes, or nil.
func (x *readyDrive) indeterminate() error {
	if x.ledger == nil {
		return nil
	}
	var nodes []string
	for name, row := range x.ledger.rows {
		if row.state == AttemptStateIndeterminateBlocking {
			nodes = append(nodes, name)
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	sort.Strings(nodes)
	return &IndeterminateError{WorkflowID: x.w.WorkflowID, Nodes: nodes}
}
