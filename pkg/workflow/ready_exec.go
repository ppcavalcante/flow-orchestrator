package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// M26 R3c: the ready-node executor. A DurableReadyNodes graph launches each node as soon as its dependencies are
// durably settled, instead of level by level. Each node runs on its own isolated copy of the committed state; its
// result is published by one checkpoint of its own (status, output, declared data keys, wait) and a confirmed sync,
// and only then do its dependents see it. A restart therefore resumes from exactly the committed nodes: a node whose
// completion was confirmed never runs again, and a node that had not committed runs again.

// ErrUndeclaredWrite fails a ready node that wrote a data key outside its declared write set (WritesKeys), or touched
// another node's state. The node's whole result is discarded: nothing it wrote is published.
var ErrUndeclaredWrite = fmt.Errorf("%w: undeclared write", ErrValidation)

var (
	// errNodeTimeout is the cause of a ready node's own timeout, telling it apart from the drive's cancellation.
	errNodeTimeout = errors.New("node timeout")
	// errFailFast cancels the running siblings of a node whose failure halted the run.
	errFailFast = errors.New("a sibling node failed")
	// errDriveFault cancels the running nodes of a drive stopped by a store fault.
	errDriveFault = errors.New("the drive stopped on a store fault")
)

// storeFaultError marks an error raised by the engine's own store access inside an action (a signal mailbox read),
// as opposed to an error of the action: a ready drive stops on it without recording a failure or compensating.
// Error and Unwrap are transparent, so a level drive reports the same error as before.
type storeFaultError struct{ err error }

func (e *storeFaultError) Error() string { return e.err.Error() }
func (e *storeFaultError) Unwrap() error { return e.err }

// storeFaultIn marks err as the store fault of the engine's mailbox action running under ctx, and records it on that
// attempt's collector: a ready attempt treats as the store's only the fault its own action recorded (M26 R3d-2b).
func storeFaultIn(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	sf := &storeFaultError{err: err}
	if c := consumedSignalsFrom(ctx); c != nil {
		c.mu.Lock()
		if c.fault == nil {
			c.fault = sf
		}
		c.mu.Unlock()
	}
	return sf
}

// ownStoreFault reports whether err carries the store fault this attempt's own mailbox action recorded on c — never
// one an action returned from another drive (a nested workflow's mailbox fault is that action's error).
func ownStoreFault(c *consumedSignals, err error) bool {
	if c == nil || err == nil {
		return false
	}
	c.mu.Lock()
	own := c.fault
	c.mu.Unlock()
	var sf *storeFaultError
	return own != nil && errors.As(err, &sf) && sf == own
}

type readyKind uint8

const (
	readyDone readyKind = iota
	readySuspended
	readyFailed
	readyInterrupted
	readyFault
)

type readyWrite struct {
	key     string
	value   interface{}
	deleted bool
}

// readyResult is a node attempt's outcome. It holds only canonical (immutable) values, frozen in the worker as soon
// as the action returned: nothing the action retained can change it afterwards.
type readyResult struct {
	node      *Node
	kind      readyKind
	err       error
	terminal  bool // a failure that a retry must not repeat (a seal violation, an undeclared write, a bad value)
	writes    []readyWrite
	output    interface{}
	hasOutput bool
	bypass    []string
	wait      int64
	waitSet   bool
	waitClear bool
	consumed  []string
	gated     bool // ended at its admission (M26 R3d-2b): user code never ran
	refused   bool // gated by a positive refusal: a queued durable run's committed cancellation (M26 R4d-3, C3)

	// M26 R4b-2, a durable node's attempt: its number, the classifier's verdict on a failure, how long it ran, and
	// its span, which the coordinator ends once the outcome is committed.
	attempt       currentAttempt
	interruptedBy InterruptReason
	retry         bool
	code          uint16
	elapsed       int64
	elapsedKnown  bool
	span          trace.Span
}

// readyDrive is one drive of a ready graph. Only the coordinator goroutine (run) touches base.
type readyDrive struct {
	direct  *directRun
	owner   *leaseOwnership // M26 R5a-1: the lease assurance of a claimed direct drive (nil: none)
	w       *Workflow
	base    *WorkflowData
	names   []string
	allowed map[string]map[string]bool
	maxConc int
	saga    bool
	commit  func() error // checkpoint the captured changes, then sync
	ack     func(ids []string) error
	save    func(*WorkflowData) error
	signals SignalStore
	// resumable is the ExecuteResumable call this drive serves (nil for Execute, Tick, DeliverAndResume): the end of
	// the host context is an interruption.
	resumable *resumableInvocation
	// qr is the queue drive this drive serves (M26 R3d-2b; nil otherwise): every attempt is admitted under its claim,
	// and each return site tags its result.
	qr *queueRun
	// ledger is the durable drive's attempt ledger (M26 R4b-2; nil for every other drive).
	ledger *durableLedger
}

// admitFn returns the queue drive's admission, or nil.
func (x *readyDrive) admitFn() func(context.Context) error {
	if x.direct != nil {
		return x.direct.forward
	}
	if x.qr == nil {
		if o := x.owner; o != nil { // M26 R5a-1: a claimed direct drive admits only while it has assurance of its lease
			return func(context.Context) error { return o.admit() }
		}
		return nil
	}
	if x.ledger != nil {
		return x.qr.admitForward // M26 R4d-3 (C3): a queued durable run also refuses after a cancellation
	}
	return x.qr.admit
}

// tagPark tags a park of the queue drive: a queued durable run's carries its wake proposal (M26 R4d-3) — the journal
// revision it read and whether a waiting node is external (anything but a timer or a deferred retry).
func (x *readyDrive) tagPark() {
	if x.direct != nil {
		x.direct.result = readyParked
	}
	if x.qr == nil {
		return
	}
	if x.ledger == nil {
		x.qr.tag(queueEndOutcome, readyParked, nil)
		return
	}
	external := false
	for _, name := range x.names {
		if st, _ := x.base.GetNodeStatus(name); st != Waiting {
			continue
		}
		if row, ok := x.ledger.rows[name]; ok && row.state == AttemptStateDeferred {
			continue
		}
		if _, timer := x.w.dag.nodes[name].action.(*timerAction); timer {
			continue
		}
		external = true
	}
	x.qr.tagParked(&parkWake{journalRev: x.ledger.rev, external: external})
}

// tag tags the queue drive's result at a return site (no-op for any other drive).
func (x *readyDrive) tag(end queueEnd, o readyOutcome, diag error) {
	if x.direct != nil {
		x.direct.result = o
	}
	if x.qr != nil {
		x.qr.tag(end, o, diag)
	}
}

// tagFault tags a drive stopped by a fault of the engine's own (a checkpoint, an acknowledgement, its own mailbox
// read, an admission): lost when the claim is, corrupt durable data, or a transient fault to retry.
func (x *readyDrive) tagFault(err error) {
	switch {
	case x.qr == nil:
	case !x.qr.a.usable():
		x.qr.tag(queueEndLost, readyFallback, err)
	case errors.Is(err, ErrCorruptData):
		x.qr.tag(queueEndCorrupt, readyFallback, err)
	default:
		x.qr.tag(queueEndTransient, readyRetry, err)
	}
}

// readyConsumesSignals reports whether the graph has a node that reads the signal mailbox.
func readyConsumesSignals(d *DAG) bool {
	for _, n := range d.nodes {
		switch n.action.(type) {
		case *waitForSignalAction, *waitForSignalOrTimeoutAction, *approvalAction:
			return true
		}
	}
	return false
}

// preflightReady refuses a ready drive its store cannot support, before the locker claims anything. Level graphs
// pass.
func (w *Workflow) preflightReady() error { return w.preflightReadyFor(false) }

// preflightReadyFor is preflightReady for a queue drive (queued: driveQueuedWith, or ExecuteResumable offered a queue
// drive's fence), which may drive a durable graph on a multi-process store (M26 R4d-3).
func (w *Workflow) preflightReadyFor(queued bool) error {
	if w.dag == nil || w.dag.mode != DurableReadyNodes {
		return nil
	}
	if err := w.refuseDurableDrive(queued); err != nil { // M26 R4a/R4b-2: before any claim, delivery, seed or action
		return err
	}
	if w.Store == nil || interfaceHoldsNil(w.Store) {
		return fmt.Errorf("%w: a DurableReadyNodes workflow needs a store", ErrValidation)
	}
	if _, ok := w.Store.(Checkpointer); !ok {
		return fmt.Errorf("%w: a DurableReadyNodes workflow needs a store that implements Checkpointer", ErrValidation)
	}
	if sq := backingSQLite(w.Store); sq != nil && sq.dur.mp {
		if _, direct := w.Store.(*SQLiteStore); !direct {
			return fmt.Errorf("%w: a DurableReadyNodes workflow on a multi-process SQLite store must use the *SQLiteStore "+
				"itself as Workflow.Store, so each node's checkpoint is fenced to the drive's claim", ErrValidation)
		}
	}
	if readyConsumesSignals(w.dag) {
		if _, ok := w.Store.(SignalStore); !ok {
			return fmt.Errorf("%w: a DurableReadyNodes workflow that waits for signals needs a store that implements SignalStore", ErrValidation)
		}
		// The keys a signal consumer writes depend on the workflow ID: check them against every other writer now.
		if err := checkWriteOverlap(w.dag, func(n *Node) []string { return readyKeys(n, w.WorkflowID) }); err != nil {
			return err
		}
	}
	return nil
}

// flushDeferredForReady writes out (syncs) whatever a store still holds unconfirmed — a FlatBuffers group-commit
// checkpoint, or any Syncer's — so the snapshot a ready drive loads is durable before anything acts on it. SQLite
// pays its own durability barrier at drive start (prepareDrive).
func (w *Workflow) flushDeferredForReady() error {
	if w.dag == nil || w.dag.mode != DurableReadyNodes {
		return nil
	}
	if _, concrete := w.Store.(*SQLiteStore); concrete {
		return nil // prepareDrive's barrier; a decorator's own Sync may defer writes, so it is called
	}
	if sy, ok := w.Store.(Syncer); ok {
		if err := sy.Sync(w.WorkflowID); err != nil {
			return fmt.Errorf("flush the deferred checkpoint of %q before loading it: %w", w.WorkflowID, err)
		}
	}
	return nil
}

// readyEngineKeys lists the data keys the engine's own signal actions write for a node (they depend on the workflow
// ID, so they are known only at drive time).
func readyEngineKeys(n *Node, workflowID string) []string {
	switch n.action.(type) {
	case *waitForSignalAction, *approvalAction:
		return []string{IdempotencyKey(NewWorkflowData(workflowID), n.name)}
	case *waitForSignalOrTimeoutAction:
		return []string{IdempotencyKey(NewWorkflowData(workflowID), n.name), timedOutKey(n.name)}
	}
	return nil
}

// readyKeys is everything a node may write: its declared write set and its engine keys.
func readyKeys(n *Node, workflowID string) []string {
	return append(slices.Clip(n.writeKeys), readyEngineKeys(n, workflowID)...)
}

// readyAllowedKeys is the set of data keys a node may write.
func readyAllowedKeys(n *Node, workflowID string) map[string]bool {
	m := make(map[string]bool, len(n.writeKeys)+2)
	for _, k := range readyKeys(n, workflowID) {
		m[k] = true
	}
	return m
}

// readyConsumesMailbox reports whether a node's action is one of the engine's signal consumers: only those see the
// signal store and a consumed-signal collector.
func readyConsumesMailbox(n *Node) bool {
	switch n.action.(type) {
	case *waitForSignalAction, *waitForSignalOrTimeoutAction, *approvalAction:
		return true
	}
	return false
}

// readyHardFailures lists the nodes whose persisted Failed status halts the run (tolerated failures excluded).
func readyHardFailures(d *DAG, data *WorkflowData) []NodeError {
	var out []NodeError
	for name, n := range d.nodes {
		if st, _ := data.GetNodeStatus(name); st == Failed && !n.continueOnError {
			out = append(out, NodeError{NodeName: name, Err: errRecoveredForwardFailure})
		}
	}
	return out
}

// readyClassify decides a not-yet-launched node from its dependencies' statuses: run it, derive Skipped or Bypassed,
// or wait. A success-only dependency is resolved only by Completed (a tolerated failure skips the node); an ordinary
// dependency follows the level rules.
func readyClassify(n *Node, data *WorkflowData) (run bool, derived NodeStatus) {
	role := dependentRole(n)
	var failCause, nonTerminal, bypassed, resolved bool
	for _, dep := range n.dependsOn {
		st, _ := data.GetNodeStatus(dep.name)
		success := n.successDeps[dep.name]
		switch {
		case success && st == Completed, !success && depResolved(dep, st, role):
			resolved = true
		case success && st == Failed, isSkipCause(st):
			failCause = true
		case st == Bypassed:
			bypassed = true
		default:
			nonTerminal = true
		}
	}
	switch {
	case failCause:
		return false, Skipped
	case nonTerminal:
		return false, ""
	case bypassed && resolved:
		return false, Skipped
	case bypassed:
		return false, Bypassed
	}
	if ma, isMerge := n.action.(*mergeAction); isMerge { // fires only when a From tail ran (as in level mode)
		taken := 0
		for _, dep := range n.dependsOn {
			if !slices.Contains(ma.tails, dep.name) {
				continue
			}
			if st, _ := data.GetNodeStatus(dep.name); depResolved(dep, st, andDependent) {
				taken++
			}
		}
		if taken == 0 {
			return false, Bypassed
		}
	}
	return true, ""
}

// executeReadyLocked wires the drive's store into a ready drive: each commit checkpoints the base's captured changes
// (one delta transaction on an incremental store, fenced to the claim when bound) and then syncs them; consumed
// signals are acknowledged only after that.
func (w *Workflow) executeReadyLocked(ctx context.Context, data *WorkflowData, binder *SQLiteStore, fence driveFence,
	isBound bool, save func(*WorkflowData) error, resumable *resumableInvocation) error {
	inc, isInc := w.Store.(IncrementalCheckpointer)
	cp, _ := w.Store.(Checkpointer) //nolint:errcheck // preflightReady required it
	sy, hasSync := w.Store.(Syncer)
	if isInc {
		data.beginDeltaCapture()
		defer data.endDeltaCapture()
	}
	commit := func() error {
		var err error
		switch {
		case isInc && isBound:
			changed, _ := data.drainDeltaCapture()
			err = binder.saveDeltaBound(changed, data, fence)
		case isInc:
			changed, _ := data.drainDeltaCapture()
			err = inc.SaveDeltaCheckpoint(changed, data)
		case isBound:
			err = binder.saveCheckpointBound(data, fence)
		default:
			err = cp.SaveCheckpoint(data)
		}
		if err != nil {
			return fmt.Errorf("checkpoint: %w", err)
		}
		if hasSync {
			if err := sy.Sync(w.WorkflowID); err != nil {
				return fmt.Errorf("sync: %w", err)
			}
		}
		// A resumable drive confirms it still owns the run once the checkpoint is synced: the claim can lapse to
		// another worker during the Sync (a barrier waiting on a pinned reader), after the fenced transaction
		// committed, and nothing (a launch, a compensation, an interruption report) may build on a checkpoint taken
		// over meanwhile.
		if isBound && resumable != nil {
			if err := binder.verifyOwnershipBound(w.WorkflowID, fence); err != nil {
				return err
			}
		}
		return nil
	}
	signals, _ := w.Store.(SignalStore) //nolint:errcheck // absent = no mailbox
	// ack acknowledges the signals a committed node consumed. An unacknowledged id stays inert in the mailbox (its
	// consumer is committed and never runs again), so an ack failure is tolerated while the drive still owns the
	// workflow; a lost claim stops the drive before it launches anything else.
	ack := func(ids []string) error {
		if signals == nil {
			return nil
		}
		if !isBound {
			signals.AckSignals(w.WorkflowID, ids) //nolint:errcheck,gosec // best-effort: an unacked id stays inert
			return nil
		}
		err := binder.ackSignalsBound(w.WorkflowID, ids, fence)
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrFencedOut) {
			return err
		}
		if verr := binder.verifyOwnershipBound(w.WorkflowID, fence); verr != nil {
			return fmt.Errorf("%w (acknowledging the consumed signals failed: %v)", verr, err) //nolint:errorlint // the ack error is diagnostic text only
		}
		return nil
	}
	return w.executeReady(ctx, data, commit, ack, save, signals, resumable, queueRunOf(fence), nil, nil)
}

// executeReady drives a ready graph from its loaded, identity-checked state. save is the drive's full save (fenced
// when the drive is bound); commit checkpoints the base's captured changes and syncs them.
func (w *Workflow) executeReady(ctx context.Context, data *WorkflowData, commit func() error, ack func([]string) error,
	save func(*WorkflowData) error, signals SignalStore, resumable *resumableInvocation, qr *queueRun,
	ledger *durableLedger, direct *directRun) error {
	d := w.dag
	// What an earlier drive committed but could not confirm was confirmed before this drive loaded it (the deferred
	// flush; SQLite's drive-start barrier), so a halt reported or a node launched here builds on durable state.
	// A persisted hard failure is the halt of a run that does not compensate: nothing runs again.
	if failures := readyHardFailures(d, data); len(failures) > 0 {
		return newExecutionError(failures)
	}
	d.mu.RLock()
	cfg := d.config
	d.mu.RUnlock()
	maxConc := cfg.MaxConcurrency
	if maxConc <= 0 {
		maxConc = DefaultMaxConcurrency
	}
	names := make([]string, 0, len(d.nodes))
	for name := range d.nodes {
		names = append(names, name)
	}
	sort.Strings(names)

	// The base was validated and normalized before the identity was persisted (executeLocked).
	for _, name := range names {
		if st, ok := data.GetNodeStatus(name); !ok || (!isTerminalStatus(st) && st != Waiting) {
			data.SetNodeStatus(name, Pending)
		}
	}
	allowed := make(map[string]map[string]bool, len(names))
	for _, name := range names {
		allowed[name] = readyAllowedKeys(d.nodes[name], w.WorkflowID)
	}
	x := &readyDrive{w: w, base: data, names: names, allowed: allowed, maxConc: maxConc, saga: w.hasCompensations(),
		commit: commit, ack: ack, save: save, signals: signals, resumable: resumable, qr: qr, ledger: ledger,
		owner: leaseOwnershipOf(ctx), direct: direct}
	if d.hasBoundaries { // the read model's boundary metadata, as a level drive projects it
		if err := d.projectBoundaries(data); err != nil {
			return err
		}
		if err := commit(); err != nil {
			x.tagFault(err)
			return fmt.Errorf("ready drive of %q stopped: %w", w.WorkflowID, err)
		}
	}

	tracer := resolveTracer(cfg.TracerProvider)
	spanCtx, span := tracer.Start(ctx, workflowSpanName)
	defer span.End()
	return x.run(ctx, spanCtx, tracer)
}

// derive settles every not-yet-launched node that its dependencies already decide (Skipped or Bypassed), to a fixed
// point. It reports whether anything changed.
func (x *readyDrive) derive(launched map[string]bool) bool {
	changed := false
	for again := true; again; {
		again = false
		for _, name := range x.names {
			if launched[name] || x.durableHeld(name) {
				continue
			}
			if st, _ := x.base.GetNodeStatus(name); st != Pending {
				continue
			}
			if _, status := readyClassify(x.w.dag.nodes[name], x.base); status != "" {
				x.base.SetNodeStatus(name, status)
				changed, again = true, true
			}
		}
	}
	return changed
}

func (x *readyDrive) run(hostCtx, ctx context.Context, tracer trace.Tracer) error {
	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	results := make(chan readyResult, len(x.names))
	launched := make(map[string]bool, len(x.names))
	interrupted := make(map[string]bool)
	running := 0
	halted := false
	var fault error
	var hard []NodeError
	stop := func(err error) {
		if fault == nil {
			fault = err
			cancelRun(errDriveFault)
		}
	}
	// hardFail records a hard failure; the first one halts the run.
	hardFail := func(r readyResult) {
		hard = append(hard, NodeError{NodeName: r.node.name, Err: r.err})
		if halted {
			return
		}
		halted = true
		cancelRun(errFailFast)
		// Everything that will not run now is settled in the halt's own checkpoint: a resumed drive returns the halt
		// without having to settle anything. A durable node's pending retry closes and a blocking unknown is retained
		// (M26 R4b-2); an in-flight attempt drains.
		x.stopDurable()
		for _, name := range x.names {
			if st, _ := x.base.GetNodeStatus(name); !launched[name] && st == Pending && !x.durableHeld(name) {
				x.base.SetNodeStatus(name, Skipped)
			}
		}
		if x.saga { // the halt and the rollback marker land in the same checkpoint
			x.base.SetRollingBack(true)
			x.base.SetTriggerCause(TriggerFailure)
			x.disarmWaits()
		}
	}

	for {
		if fault == nil && !halted && hostCtx.Err() == nil {
			if x.derive(launched) {
				if err := x.commit(); err != nil {
					stop(err)
				}
			}
			for _, name := range x.names {
				if fault != nil || running >= x.maxConc || hostCtx.Err() != nil { // a checkpoint may block: recheck
					break
				}
				n := x.w.dag.nodes[name]
				if launched[name] {
					continue
				}
				if launch, durable := x.durableLaunchable(name); durable {
					if !launch {
						continue
					}
					a, err := x.reserveDurable(name) // committed before anything runs
					if errors.Is(err, errAdmissionCancelled) {
						// M26 R4d-3 (C3): refused in its own transaction (nothing committed): the drive is interrupted
						// for its cancellation pass and keeps what is draining.
						if x.direct != nil {
							x.direct.interrupt(errAdmissionCancelled)
						} else {
							x.qr.interruptFor(errQueueCancelObserved)
						}
						break
					}
					if err != nil {
						stop(err)
						break
					}
					launched[name] = true
					running++
					snapshot := x.base.Clone()
					allowed := x.allowed[name]
					go func() { results <- x.executeDurable(runCtx, n, snapshot, allowed, tracer, a) }()
					continue
				}
				st, _ := x.base.GetNodeStatus(name)
				if st != Pending && st != Waiting {
					continue
				}
				if run, _ := readyClassify(n, x.base); !run {
					continue
				}
				launched[name] = true
				running++
				snapshot := x.base.Clone()
				allowed := x.allowed[name]
				var ss SignalStore
				if readyConsumesMailbox(n) {
					ss = x.signals
				}
				go func() { results <- x.execute(runCtx, n, snapshot, allowed, ss, tracer) }()
			}
		}
		if running == 0 {
			break
		}
		var r readyResult
		if wake, ok := x.retryWake(fault, halted, hostCtx, running, launched); ok {
			t := time.NewTimer(wake)
			select {
			case r = <-results:
				t.Stop()
			case <-t.C:
				continue // a pending retry is due: the launch pass reserves it if a slot is free
			}
		} else {
			r = <-results
		}
		running--
		if fault == nil && x.direct != nil && x.ledger != nil {
			if err := x.direct.check(); err != nil {
				stop(err)
			}
		}
		if fault == nil && x.qr != nil && !x.qr.a.usable() {
			stop(fmt.Errorf("%w: %q: this drive lost its queue claim", ErrFencedOut, x.w.WorkflowID)) // result acceptance
		}
		if fault != nil {
			endDurableSpan(r, 0, false)
			continue // a fault discards everything still draining
		}
		if x.ledger != nil && r.attempt.number != 0 && r.kind == readyFault {
			endDurableSpan(r, 0, false) // the reservation stays open: the next drive closes it Interrupted{crash}
		}
		if x.ledger != nil && r.attempt.number != 0 && r.kind != readyFault {
			kind, hard := x.acceptDurable(r, halted || (x.direct != nil && errors.Is(context.Cause(hostCtx), errAdmissionCancelled)))
			name := r.node.name
			if x.ledger.pending[len(x.ledger.pending)-1].next == AttemptStateDeferred {
				delete(launched, name) // it runs again once due
			}
			if r.kind == readyInterrupted {
				interrupted[name] = true
			}
			if hard {
				hardFail(r)
			}
			err := x.commit()
			endDurableSpan(r, kind, err == nil)
			if err != nil {
				stop(err)
				continue
			}
			if len(r.consumed) > 0 {
				if err := x.ack(r.consumed); err != nil {
					stop(err)
				}
			}
			continue
		}
		switch r.kind {
		case readyDone, readySuspended:
			if r.kind == readySuspended && x.base.IsRollingBack() {
				continue // a run that rolls back never parks again: the node's wait is not published
			}
			x.apply(r) // a completion never arms a wait, so a rollback checkpoint stays free of them
			if err := x.commit(); err != nil {
				stop(err)
				continue
			}
			if len(r.consumed) > 0 {
				if err := x.ack(r.consumed); err != nil {
					stop(err)
				}
			}
		case readyFailed:
			x.base.SetNodeStatus(r.node.name, Failed)
			if !r.node.continueOnError {
				hardFail(r)
			}
			if err := x.commit(); err != nil {
				stop(err)
			}
		case readyInterrupted:
			// Not published: the node stays Pending (or Waiting) and runs again on the next drive.
			interrupted[r.node.name] = true
		case readyFault:
			stop(r.err)
		}
	}

	// M26 R5a-1: a claimed direct drive that lost assurance of its lease ends here, whatever the drain shows: no
	// rollback, no checkpoint, no settlement. The drive's own guard decides, never an action's error.
	if o := x.owner; o != nil {
		if err := o.check(); err != nil {
			return fmt.Errorf("ready drive of %q stopped: %w", x.w.WorkflowID, err)
		}
	}
	if fault != nil {
		x.tagFault(fault)
		return fmt.Errorf("ready drive of %q stopped: %w", x.w.WorkflowID, fault)
	}
	if halted {
		x.derive(launched)
		if err := x.commit(); err != nil {
			x.tagFault(err)
			return fmt.Errorf("ready drive of %q stopped: %w", x.w.WorkflowID, err)
		}
		execErr := newExecutionError(hard)
		if x.direct != nil {
			// The prepared driver confirms the durable first stop before undo.
			x.direct.result = readyHalted
			return execErr
		}
		if x.saga {
			if x.qr != nil {
				return x.w.queueRollback(x.qr, x.base, execErr, x.save)
			}
			if x.ledger != nil {
				return x.w.finishDurableRollback(x.base, execErr, x.ledger)
			}
			return x.w.finishRollback(hostCtx, x.base, execErr, x.save)
		}
		if x.ledger != nil && x.qr == nil {
			return x.ledger.retireHalt(x.base, execErr)
		}
		if p := activeFamily(hostCtx, x.w); p != nil {
			p.outcome = "halt"
		}
		x.tag(queueEndOutcome, readyHalted, execErr) // a queued durable run retires in its settlement
		return execErr
	}
	if err := hostCtx.Err(); err != nil && x.resumable != nil {
		// A host interruption (ExecuteResumable). Every result that came back was committed as it arrived and a node
		// stopped by the request was not published; what the drained results settle without running anything
		// (skips, bypasses) is added, and the whole state (the drive's own Pending resets included) is checkpointed
		// and synced before the interruption is reported; on a claimed store the commit confirms ownership after its
		// Sync, so a claim lost meanwhile is ErrFencedOut. A drain that left no work it prevented reports the run's own
		// outcome below.
		x.derive(launched)
		if err := x.commit(); err != nil {
			x.tagFault(err)
			return fmt.Errorf("ready drive of %q stopped: %w", x.w.WorkflowID, err)
		}
		if x.prevented(launched, interrupted) {
			ierr := interruptedError(hostCtx, x.resumable)
			x.tag(queueEndOutcome, readyShutdown, ierr)
			return ierr
		}
	} else if err != nil {
		cause := fmt.Errorf("workflow cancelled: %w", err)
		x.tag(queueEndOutcome, readyFallback, cause) // a queue drive is always resumable: not reached by it
		if x.saga {
			// Compensate only once the rollback marker is confirmed: a marker that may be lost would let a later drive
			// run forward over compensated steps. An unconfirmed marker is a store fault; the next drive resumes it.
			x.base.SetRollingBack(true)
			x.base.SetTriggerCause(triggerCauseOf(cause, false))
			x.stopDurable() // the marker's write closes pending retries and retains unknowns (M26 R4b-2)
			x.disarmWaits()
			if cerr := x.commit(); cerr != nil {
				return fmt.Errorf("ready drive of %q stopped: %w (rolling back after: %v)", x.w.WorkflowID, cerr, cause) //nolint:errorlint // the cause is diagnostic text only
			}
			if x.ledger != nil {
				return x.w.finishDurableRollback(x.base, cause, x.ledger)
			}
			return x.w.finishRollback(hostCtx, x.base, cause, x.save)
		}
		return cause
	}
	// Nothing is runnable: the run is done, or parked on a waiting node (its dependents stay Pending behind it). A
	// durable node whose last attempt's outcome is unknown holds its dependents: reported with any park (M26 R4b-2).
	if ierr := x.indeterminate(); ierr != nil {
		x.tagPark() // a queued durable run parks on its blocking unknowns too (M26 R4d-3)
		for _, name := range x.names {
			if st, _ := x.base.GetNodeStatus(name); st == Waiting {
				return errors.Join(ErrSuspended, ierr)
			}
		}
		return ierr
	}
	stalled := ""
	for _, name := range x.names {
		st, _ := x.base.GetNodeStatus(name)
		if st == Waiting {
			x.tagPark()
			return ErrSuspended
		}
		if !isTerminalStatus(st) && stalled == "" {
			stalled = name
		}
	}
	if stalled != "" {
		err := fmt.Errorf("%w: ready drive of %q ended with node %q unsettled and nothing waiting", ErrCorruptData, x.w.WorkflowID, stalled)
		x.tag(queueEndCorrupt, readyFallback, err)
		return err
	}
	x.tag(queueEndOutcome, readySucceeded, nil)
	return nil
}

// prevented reports whether the interruption kept work from running: a node it stopped, or a node this drive did
// not get to that is ready now (a Pending node whose dependencies are resolved, or a wait whose wake this drive
// never evaluated). A node blocked behind a wait is not prevented work.
func (x *readyDrive) prevented(launched, interrupted map[string]bool) bool {
	for _, name := range x.names {
		if interrupted[name] {
			return true
		}
		if launched[name] {
			continue
		}
		if launch, durable := x.durableLaunchable(name); durable {
			if launch {
				return true
			}
			continue
		}
		if st, _ := x.base.GetNodeStatus(name); st == Pending || st == Waiting {
			if run, _ := readyClassify(x.w.dag.nodes[name], x.base); run {
				return true
			}
		}
	}
	return false
}

// disarmWaits clears every armed wait with the rollback marker: a run that rolls back never moves forward again, so
// no timer of it may stay due.
func (x *readyDrive) disarmWaits() {
	var armed []string
	x.base.ForEachWait(func(name string, _ int64) { armed = append(armed, name) })
	for _, name := range armed {
		x.base.ClearWait(name)
	}
}

// apply publishes a completed or suspended attempt into the base.
func (x *readyDrive) apply(r readyResult) {
	for _, wr := range r.writes {
		if wr.deleted {
			x.base.Delete(wr.key)
		} else {
			x.base.setValue(wr.key, wr.value)
		}
	}
	if r.hasOutput {
		x.base.SetOutput(r.node.name, r.output)
	}
	for _, t := range r.bypass {
		x.base.SetNodeStatus(t, Bypassed)
	}
	switch {
	case r.waitSet:
		x.base.SetWait(r.node.name, r.wait)
	case r.waitClear:
		x.base.ClearWait(r.node.name)
	}
	if r.kind == readySuspended {
		x.base.SetNodeStatus(r.node.name, Waiting)
	} else {
		x.base.SetNodeStatus(r.node.name, Completed)
	}
}

// execute runs one launched node: its attempts (with the node's retries and timeout), each on a fresh copy of the
// launch snapshot.
func (x *readyDrive) execute(runCtx context.Context, n *Node, snapshot *WorkflowData, allowed map[string]bool,
	ss SignalStore, tracer trace.Tracer) readyResult {
	spanCtx, span := tracer.Start(runCtx, n.name)
	defer span.End()
	var nested preparedGate
	if x.direct != nil {
		nested = x.direct.forward
	}
	res := readyAttempts(spanCtx, n, snapshot, allowed, ss, x.resumable != nil, nested, x.admitFn())
	if res.kind == readyFailed {
		span.RecordError(res.err)
		span.SetStatus(codes.Error, "node execution failed")
	}
	return res
}

func readyAttempts(ctx context.Context, n *Node, snapshot *WorkflowData, allowed map[string]bool, ss SignalStore,
	resumable bool, nested preparedGate, admit func(context.Context) error) readyResult {
	interrupted := func() readyResult { return readyResult{node: n, kind: readyInterrupted, err: context.Cause(ctx)} }
	// own is this node's timeout, a value of its own: a timeout inherited from an enclosing scope (an outer node
	// driving this workflow) carries another cause, and is the drive's interruption, not this node's failure.
	var own error
	// M26 R3d-2b: a queue drive admits each attempt under its claim at the invocation itself — after any retry delay
	// and once the attempt's isolated copy is prepared (gate). A refusal is the engine's own fault, never this node's
	// failure; one caused by the drive's end is an interruption. Past the admission the attempt's own context decides:
	// the node's own timeout already expired is this node's failure, an inherited stop an interruption.
	var gate func(nctx context.Context) (readyResult, bool)
	if admit != nil {
		gate = func(nctx context.Context) (readyResult, bool) {
			err := admit(ctx)
			switch {
			case own != nil && context.Cause(nctx) == own && errors.Is(err, errAdmissionCancelled): //nolint:errorlint // identity of this scope's marker
				// The node's own timeout won its context before the cancellation was seen: its failure stands.
				return readyResult{node: n, kind: readyFailed, err: fmt.Errorf("node %s execution failed: %w", n.name, own)}, true
			case errors.Is(err, errAdmissionCancelled) || err == errDirectStopped: //nolint:errorlint // exact prepared halt
				// A positive refusal (M26 R4d-3, C3): the run's cancellation, not a loss, timeout or interruption.
				return readyResult{node: n, kind: readyInterrupted, refused: true, err: fmt.Errorf("node %s: %w", n.name, err)}, true
			case err != nil && ctx.Err() == nil: // a genuine loss or an unverifiable claim
				return readyResult{node: n, kind: readyFault, err: fmt.Errorf("node %s: %w", n.name, err)}, true
			case own != nil && context.Cause(nctx) == own: //nolint:errorlint // identity of this scope's marker
				// The node's own timeout ended first (nctx keeps its first cause): its failure, even if the drive's
				// context ended during the read.
				return readyResult{node: n, kind: readyFailed, err: fmt.Errorf("node %s execution failed: %w", n.name, own)}, true
			case err != nil || nctx.Err() != nil:
				return interrupted(), true
			default:
				return readyResult{}, false
			}
		}
	}
	if n.suspendable { // a suspension node has no retry and no timeout (as in level mode)
		if ctx.Err() != nil {
			return interrupted()
		}
		return readyAttempt(ctx, n, snapshot, allowed, ss, nil, resumable, nested, gate)
	}
	nodeCtx := ctx
	if n.timeout > 0 {
		var cancel context.CancelFunc
		own = fmt.Errorf("%w: node %s after %v", errNodeTimeout, n.name, n.timeout)
		nodeCtx, cancel = context.WithTimeoutCause(ctx, n.timeout, own)
		defer cancel()
	}
	delay := time.Second
	var res readyResult
	for attempt := 0; ; attempt++ {
		// Identity, not errors.Is: a host cause's own Is method could claim to match this scope's marker.
		if attempt > 0 && resumable && own != nil && context.Cause(nodeCtx) == own { //nolint:errorlint // identity of this scope's marker
			return res // the node's own timeout ended its retries: the last failure stands, whatever happened since
		}
		switch {
		case ctx.Err() != nil:
			// The watcher can win between Started and the first instruction of the worker.
			// Confirm cancellation under this claim before recording non-invocation.
			if n.durableRetry != nil && gate != nil && (context.Cause(ctx) == errQueueCancelObserved || context.Cause(ctx) == errAdmissionCancelled || (nested != nil && context.Cause(ctx) == errFailFast)) { //nolint:errorlint // exact engine cause
				if r, stop := gate(nodeCtx); stop {
					r.gated = true
					return r
				}
			}
			return interrupted()
		case attempt > 0 && nodeCtx.Err() != nil: // the node's own timeout ended its retries: the last failure stands
			return res
		}
		res = readyAttempt(nodeCtx, n, snapshot, allowed, ss, own, resumable, nested, gate)
		if res.gated {
			return res // refused, interrupted or timed out at its admission: nothing ran
		}
		if res.kind != readyFailed || res.terminal || attempt >= n.retryCount {
			return res
		}
		select {
		case <-nodeCtx.Done():
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// readyAttempt runs the action once on a fresh copy of the snapshot and freezes what it wrote. Only the engine's
// signal consumers see the mailbox (ss) and a consumed-signal collector.
// gate, when set, admits the attempt right before user code runs; a stop it returns is the attempt's result (gated).
func readyAttempt(ctx context.Context, n *Node, snapshot *WorkflowData, allowed map[string]bool, ss SignalStore,
	own error, resumable bool, nested preparedGate, gate func(context.Context) (readyResult, bool)) readyResult {
	admitted := func() (readyResult, bool) {
		if gate == nil {
			return readyResult{}, false
		}
		r, stop := gate(ctx)
		r.gated = stop
		return r, stop
	}
	d := snapshot.Clone()
	d.beginDeltaCapture()
	var consumed *consumedSignals
	if ss != nil {
		consumed = &consumedSignals{}
	}
	actx := withSignalStore(withConsumedSignals(ctx, consumed), ss)
	// Only this attempt's callbacks need the prepared admission. Keep
	// the drive, spans and retry loop free of the capability.
	if nested != nil {
		actx = context.WithValue(actx, preparedGateKey{}, nested)
	}
	failed := func(terminal bool, err error) readyResult {
		return readyResult{node: n, kind: readyFailed, terminal: terminal, err: fmt.Errorf("node %s execution failed: %w", n.name, err)}
	}
	if c, ok := n.action.(*choiceAction); ok {
		if r, stop := admitted(); stop {
			return r
		}
		return readyChoose(actx, n, c, d, failed)
	}
	view := d
	if !isEngineTrusted(n.action) {
		view = acquireSealedView(d, n.name)
		defer releaseSealedView(view)
	}
	if r, stop := admitted(); stop {
		return r
	}
	err := n.action.Execute(actx, view)
	cause := context.Cause(ctx) // captured at the action's return, inside the node's timeout scope
	if v := view.sealFault(); v != nil {
		return failed(true, v)
	}
	if ownStoreFault(consumed, err) { // the store's origin wins over any sentinel it carries
		return readyResult{node: n, kind: readyFault, err: fmt.Errorf("node %s: %w", n.name, err)}
	}
	// What the attempt wrote is checked whatever it returned: a violation is terminal, never retried or deferred.
	kind := readyDone
	if err != nil && errors.Is(err, ErrSuspended) && n.suspendable {
		kind = readySuspended
	}
	res, verr := freezeReadyResult(n, d, kind, allowed)
	if verr != nil {
		return failed(true, verr)
	}
	// A cancellation the drive asked for: the context ended for a cause other than this node's own timeout, and the
	// action returned that cancellation. For durable attempts and resumable drives, only this invocation's
	// timeout counts as its failure. Legacy Execute keeps the broader timeout match.
	exactTimeout := resumable || n.durableRetry != nil
	ownTimeout := (exactTimeout && own != nil && cause == own) || //nolint:errorlint // identity of this scope's marker
		(!exactTimeout && errors.Is(cause, errNodeTimeout))
	cancelled := cause != nil && !ownTimeout &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || echoesCause(err, cause))
	switch {
	case err == nil, kind == readySuspended:
	case resumable && cancelled:
		// Under ExecuteResumable a cancellation is an interruption even when it also carries ErrSuspended (a cause
		// wrapping it); Execute keeps treating that return as an illegal suspension.
		return readyResult{node: n, kind: readyInterrupted, err: err}
	case errors.Is(err, ErrSuspended):
		return readyResult{node: n, kind: readyFailed, terminal: true,
			err: fmt.Errorf("node %s returned ErrSuspended but is not a declared suspension node", n.name)}
	case cancelled:
		return readyResult{node: n, kind: readyInterrupted, err: err}
	default:
		return failed(false, err)
	}
	if consumed != nil {
		res.consumed = consumed.drain()
	}
	return res
}

// echoesCause reports whether err carries the cause. errors.Is compares with ==, which panics on a comparable type
// holding a non-comparable value (an interface field holding a slice), so the cause is matched only when its value
// compares safely; otherwise an action must return ctx.Err() to be recognized as cancelled.
func echoesCause(err, cause error) bool {
	if !reflect.ValueOf(cause).Comparable() {
		return false
	}
	return errors.Is(err, cause)
}

// readyChoose selects a choice's branch. The engine evaluates the predicates itself, on a sealed copy (a predicate
// can neither change node state nor write data), and bypasses every target but the selected one.
func readyChoose(ctx context.Context, n *Node, c *choiceAction, d *WorkflowData, failed func(bool, error) readyResult) readyResult {
	view := acquireSealedView(d, n.name)
	defer releaseSealedView(view)
	taken, ok := "", false
	for _, br := range c.branches {
		if err := admitPrepared(ctx); err != nil {
			return readyResult{node: n, kind: readyInterrupted, err: err, gated: true}
		}
		if br.predicate(view) {
			taken, ok = br.target, true
			break
		}
	}
	if !ok && c.hasDefault {
		taken, ok = c.defaultTarget, true
	}
	if v := view.sealFault(); v != nil {
		return failed(true, v)
	}
	// A predicate only reads: any write it made (data, its own output, any node's state or wait) fails the choice.
	if cs, _ := d.drainDeltaCapture(); len(cs.DataKeys)+len(cs.Nodes)+len(cs.WaitKeys) > 0 {
		return failed(true, fmt.Errorf("%w: a choice predicate wrote %v", ErrUndeclaredWrite, cs))
	}
	res := readyResult{node: n, kind: readyDone}
	if !ok {
		return failed(true, fmt.Errorf("%w: choice %q had no matching branch and no Otherwise", ErrNoBranchMatched, c.nodeName))
	}
	seen := map[string]bool{taken: true, "": true}
	targets := make([]string, 0, len(c.branches)+1)
	for _, br := range c.branches {
		targets = append(targets, br.target)
	}
	if c.hasDefault {
		targets = append(targets, c.defaultTarget)
	}
	for _, t := range targets {
		if !seen[t] {
			seen[t] = true
			res.bypass = append(res.bypass, t)
		}
	}
	return res
}

// readyEncode is a ready drive's one encoder for a non-scalar value: it bounds the value's depth, encodes it exactly
// once and publishes those bytes; a value it cannot encode (a NaN or infinity inside, a channel, a failing
// MarshalJSON) is refused, never replaced with a placeholder as the level encoder does.
func readyEncode(subject string, v interface{}) (string, error) {
	if err := checkValueDepth(v, subject); err != nil {
		return "", err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("%w: %s cannot be encoded: %w", ErrValidation, subject, err)
	}
	if err := checkJSONDepth(b, subject); err != nil {
		return "", err
	}
	if !utf8.Valid(b) { // a json.RawMessage (or a MarshalJSON) can carry raw bytes a store would rewrite
		return "", fmt.Errorf("%w: %s encodes to bytes that are not valid UTF-8", ErrValidation, subject)
	}
	return string(b), nil
}

// readyCanonicalOutput is the representation a ready drive keeps for a node's output: a valid UTF-8 string as it is,
// anything else as its JSON text (readyEncode).
func readyCanonicalOutput(node string, v interface{}) (interface{}, error) {
	subject := fmt.Sprintf("the output of node %q", node)
	if str, ok := v.(string); ok {
		if !utf8.ValidString(str) {
			return nil, fmt.Errorf("%w: %s is a string that is not valid UTF-8", ErrValidation, subject)
		}
		return str, nil
	}
	return readyEncode(subject, v)
}

// readyCanonicalData is the single representation a ready drive keeps for a data value: what every store returns
// after a reload. Scalars keep their type (integers and integral floats in the int64 range as int64, other finite
// floats as float64); a NaN, an infinity or a string that is not valid UTF-8 is refused (a JSON store would rewrite
// it); any other value is kept as its JSON text (readyEncode). A key that is not valid UTF-8 is refused.
func readyCanonicalData(key string, v interface{}) (interface{}, error) {
	if !utf8.ValidString(key) {
		return nil, fmt.Errorf("%w: data key %q is not valid UTF-8", ErrValidation, key)
	}
	subject := fmt.Sprintf("data key %q", key)
	switch x := v.(type) {
	case int, int32, int64, bool, float32, float64, json.Number:
	case string:
		if !utf8.ValidString(x) {
			return nil, fmt.Errorf("%w: %s is a string that is not valid UTF-8", ErrValidation, subject)
		}
		return x, nil
	default:
		return readyEncode(subject, v)
	}
	cv, err := canonicalDataValue(key, v) // a scalar: converted, never encoded
	if err != nil {
		return nil, err
	}
	switch f := cv.(type) {
	case float64:
		switch {
		case math.IsNaN(f) || math.IsInf(f, 0):
			return nil, fmt.Errorf("%w: %s holds %v, which no store keeps", ErrValidation, subject, f)
		case f == math.Trunc(f) && f >= -9223372036854775808.0 && f < 9223372036854775808.0:
			return int64(f), nil
		}
	case string: // a json.Number that is neither an int64 nor a float64
		if !utf8.ValidString(f) {
			return nil, fmt.Errorf("%w: %s is a string that is not valid UTF-8", ErrValidation, subject)
		}
	}
	return cv, nil
}

// readyNormalizeBase puts the loaded (or migrated) state into the ready drive's representation before anything reads
// it.
func readyNormalizeBase(data *WorkflowData) error {
	// Node-indexed entries (a migration can write any name): a name a JSON store would rewrite could alias another
	// node across a restart.
	var named []string
	data.ForEachNodeStatus(func(name string, _ NodeStatus) { named = append(named, name) })
	data.ForEachOutput(func(name string, _ interface{}) { named = append(named, name) })
	data.ForEachWait(func(name string, _ int64) { named = append(named, name) })
	for _, name := range named {
		if !utf8.ValidString(name) {
			return fmt.Errorf("%w: the state names node %q, which is not valid UTF-8", ErrValidation, name)
		}
	}
	for _, k := range data.Keys() {
		v, _ := data.Get(k)
		cv, err := readyCanonicalData(k, v)
		if err != nil {
			return err
		}
		if cv != v {
			data.setValue(k, cv)
		}
	}
	var outs []string
	data.ForEachOutput(func(name string, _ interface{}) { outs = append(outs, name) })
	for _, name := range outs {
		v, _ := data.GetOutput(name)
		cv, err := readyCanonicalOutput(name, v)
		if err != nil {
			return err
		}
		if cv != v {
			data.SetOutput(name, cv)
		}
	}
	return nil
}

// freezeReadyResult reads what the attempt changed in its copy, checks it against what the node may write, and
// copies it out as canonical values.
func freezeReadyResult(n *Node, d *WorkflowData, kind readyKind, allowed map[string]bool) (readyResult, error) {
	cs, _ := d.drainDeltaCapture()
	res := readyResult{node: n, kind: kind}
	sort.Strings(cs.DataKeys)
	for _, k := range cs.DataKeys {
		if !allowed[k] {
			return res, fmt.Errorf("%w: data key %q is not in the node's write set", ErrUndeclaredWrite, k)
		}
		v, ok := d.Get(k)
		if !ok {
			res.writes = append(res.writes, readyWrite{key: k, deleted: true})
			continue
		}
		cv, err := readyCanonicalData(k, v)
		if err != nil {
			return res, err
		}
		res.writes = append(res.writes, readyWrite{key: k, value: cv})
	}
	sort.Strings(cs.Nodes)
	for _, name := range cs.Nodes {
		if name == n.name {
			if out, ok := d.GetOutput(name); ok {
				cv, err := readyCanonicalOutput(name, out)
				if err != nil {
					return res, err
				}
				res.output, res.hasOutput = cv, true
			}
			if st, ok := d.GetNodeStatus(name); ok && st != Pending && st != Waiting {
				return res, fmt.Errorf("%w: the node set its own status to %s", ErrUndeclaredWrite, st)
			}
			continue
		}
		return res, fmt.Errorf("%w: the state of node %q", ErrUndeclaredWrite, name)
	}
	for _, k := range cs.WaitKeys {
		if k != n.name {
			return res, fmt.Errorf("%w: the wait of node %q", ErrUndeclaredWrite, k)
		}
		if at, ok := d.GetWait(k); ok {
			res.wait, res.waitSet = at, true
		} else {
			res.waitClear = true
		}
	}
	return res, nil
}
