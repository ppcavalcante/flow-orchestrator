package workflow

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/ppcavalcante/flow-orchestrator/pkg/workflow/metrics"
)

// Workflow represents a workflow execution.
// It combines a DAG with execution context like ID and persistence.
type Workflow struct {
	// dag is the directed acyclic graph representing the workflow structure. SEALED by
	// M23 SEAL-06 (BYPASS-10); read it with the DAG() accessor.
	//
	// UNEXPORTING THIS DID NOT CLOSE BYPASS-10, AND NOBODY SHOULD READ IT THAT WAY.
	// workflow_dispatch.go is IN THIS PACKAGE and still fills this field from a
	// consumer-supplied DAGFactory result (the `&Workflow{dag: dag, …}` literal in
	// runNext) — the rename is invisible to it. What
	// actually refuses an unvalidated graph on the M17 dispatch path is the BUILDER
	// TOKEN checked at drive time; the seal only stops an out-of-package caller from
	// assigning the field, which is a smaller and different property.
	//
	// The accessor alone would not have sufficed either: there are in-package WRITES to
	// this field, so exposing a read-only DAG() while leaving the field exported would
	// have left the write path open and merely looked closed.
	dag *DAG

	// WorkflowID uniquely identifies this workflow
	WorkflowID string

	// Store is used for persisting workflow state
	Store WorkflowStore

	// Registry maps a workflow TYPE (a data string) to its DAGFactory (M17). A queue-dispatched
	// sub-workflow node (M19 ph94, AddSubWorkflowQueued) reads it off ctx to resolve the child type
	// → DAG (for the coe-verdict on wake) + validate the type exists at enqueue. Nil when the
	// workflow uses no queue sub-workflows; a queue node reached with a nil Registry returns
	// ErrSubWorkflowRequiresRegistry. It is the EXECUTION-ENVIRONMENT's Registry (carries CODE),
	// injected at Execute — the DAG references only the type STRING (keeping the workflow pure DATA),
	// exactly as RunNext takes the Registry as a parameter, not baked into the workflow.
	//
	// SEALED by M23 SEAL-06. The census had this filed among the sanctioned config knobs;
	// the architect ruled it INTO the seal (R-03) and the doc comment above is the
	// argument: it CARRIES CODE and is read at execute time to resolve a child type to a
	// DAG. That makes it the same class as dag — a consumer re-points what code runs —
	// rather than a value knob like Clock or RollbackTimeout. Read it with Registry().
	registry *Registry

	// MaxSubWorkflowDepth bounds sub-workflow nesting (M19 ph95, the COMP-CLOSE DoS ceiling).
	// A sub-workflow spawn reached at nesting depth d >= this ceiling is refused with
	// ErrSubWorkflowMaxDepth (loud, never a park, never a silent cap). Zero => the package
	// default (defaultMaxSubWorkflowDepth = 8). Injected on ctx at executeLocked.
	//
	// SCOPE (F-P95-02): this override governs the INLINE path. On the QUEUE path a child runs in a
	// SEPARATE RunNext drive that does not carry this field — only the depth COUNT crosses the
	// dispatch — so a queue child enforces the package DEFAULT ceiling regardless of this override.
	// The unbounded-nesting DoS invariant holds on BOTH paths (the queue path is always bounded at
	// the default); only a non-default override is inline-only. Change the package default if you
	// need a uniform queue-path bound.
	MaxSubWorkflowDepth int

	// Clock is the source of "now" for durable timers (M10). When nil it defaults
	// to the system clock; tests inject a FakeClock to drive durable-time
	// scenarios deterministically and instantly. Execute injects this clock into
	// the context so TimerNode actions read time through it (never time.Now()
	// directly), and Tick overrides it per-invocation with the host-supplied now.
	Clock Clock

	// Locker serializes concurrent drives of this WorkflowID within the process
	// (M10 ph37, D37-07b). When nil it defaults to a process-wide in-process
	// per-WorkflowID lease, so two concurrent Execute/Tick/DeliverAndResume calls
	// for the same WorkflowID take turns (an event handler + a poller + a startup
	// re-arm cannot interleave a load→run→save). Set a shared Locker via WithLocker
	// to coordinate across *Workflow instances, or a future cross-process Locker
	// (SQLite claimed_at) for multi-process serialization.
	Locker Locker

	// RollbackTimeout bounds a saga rollback (M12 ph47, DEC-M12-P47-DEADLINE). When
	// zero it defaults to DefaultRollbackTimeout; a negative value makes the rollback
	// explicitly unbounded. The whole reverse compensation pass shares this deadline;
	// a compensation still blocked past it is recorded CompensationFailed so a hung
	// compensation never hangs the run. Set via WithRollbackTimeout.
	RollbackTimeout time.Duration

	// MetricsConfig opts this workflow's internally-built WorkflowData into metrics
	// collection (M14 ph60 / REM-02). When nil (the default) metrics stay disabled
	// — the frozen zero-tax hot path is unchanged. When set (e.g.
	// metrics.ProductionConfig() or metrics.NewConfig().WithEnabled(true)), the
	// WorkflowData created by Execute collects operation stats, readable after the
	// run via GetMetrics() and exportable through metrics.OTelBridge. Set this field
	// DIRECTLY on the *Workflow before Execute — there is no builder setter (AUD-042:
	// an earlier comment named a WithMetrics builder method that does not exist).
	//
	// CONCURRENCY (read-after-run): on the ENABLED path GetMetrics() reads stats
	// written during the drive WITHOUT synchronization, so reading metrics
	// concurrently with an in-flight Execute on the SAME *Workflow is a data race.
	// The intended contract is read-after-run: call GetMetrics() only once Execute
	// has returned. Note `go test` does not run `-race` by default, so a consumer's
	// own suite will not surface this. The nil default is race-free by construction
	// (the field is never written).
	MetricsConfig *metrics.Config

	// metrics retains the last run's collector so a caller reaching only the
	// Execute(ctx) API can read stats back via GetMetrics() after Execute. Written
	// once per drive at data construction; a nil MetricsConfig leaves it holding a
	// disabled collector (GetMetrics still returns non-nil, stats simply zero).
	metrics *metrics.MetricsCollector

	// migration, when set (via WithDefinitionMigration, AUD-070), is consulted on a
	// definition-digest mismatch on resume instead of the default hard reject: the
	// handler may accept the changed graph, transform the loaded state, or reject.
	migration DefinitionMigration
}

// ErrWorkflowNoDAG is returned when a *Workflow is driven with no graph at all.
// M23 SEAL-06 — but it guards the PARTIAL SEAL, not the token.
//
// T6 seals Workflow's graph handle; the seven config knobs beside it stay exported by
// deliberate disposition, so `&workflow.Workflow{WorkflowID: "x", Store: s}` remains
// legal from outside the package and yields a Workflow with a nil graph. Before this
// guard EVERY public drive entry panicked on that value with a nil pointer
// dereference — measured on all four, not argued. Sealing the graph handle without
// this would have removed the WORKING idiom and left the BROKEN one legal, which is
// the inverse of what the phase claims to do.
//
// Deliberately distinct from ErrDAGNotBuilt: "there is no graph" and "this graph did
// not come from Build" are different consumer mistakes, and a reader who gets the
// wrong one looks in the wrong place. The remedy happens to be the same — build with
// WorkflowBuilder and drive it via FromBuilder — so both messages say so.
var ErrWorkflowNoDAG = errors.New("workflow has no DAG (M23 SEAL-06: build one with WorkflowBuilder.Build and drive it via FromBuilder, rather than assembling a Workflow value directly)")

// DAG returns the graph this workflow drives, or nil if it has none. It replaces the
// exported field sealed by M23 SEAL-06 (BYPASS-10) and restores the only capability the
// field genuinely offered a consumer: inspecting the graph a Workflow was built from.
//
// "READ-ONLY" IS THE INTENT AND IT IS ALMOST TRUE — the exact residual, stated rather
// than glossed. What comes back is the live *DAG, not a copy, so the caller can reach
// every exported DAG method. After T6 those are Execute, GetLevels, GetNode, Name,
// TopologicalSort, Validate and the With* config setters. NONE of them writes topology
// — nodes, dependsOn and action have no exported writer left, and GetDependencies
// returns a defensive copy (BYPASS-05) — so the graph's SHAPE is not reachable through
// this. The With* setters do mutate execution CONFIG, and Execute drives the graph.
// Neither is new: both were already reachable by any holder of a *DAG, which is what
// Build() hands every consumer.
//
// So the honest claim is: an external caller cannot change what this workflow's graph
// IS. It is not that the returned pointer is inert.
//
// # F117-T6-03 — adding this method SILENTLY VOIDED an existing nil check
//
// Sealing a field while keeping an exported method of the SAME NAME does not break the
// old expression; it RETARGETS it. `w.DAG == nil` stopped comparing a pointer and began
// comparing a METHOD VALUE, which is never nil — always false, compiling clean. A test
// asserting "this Workflow has a graph" would have passed forever, on any Workflow, with
// or without one. The compiler had no objection; `go vet` is the only thing that caught
// it ("comparison of function DAG == nil is always false"), so vet is load-bearing for
// this class and not optional hygiene.
//
// THE HAZARD IS CONFINED TO NIL-COMPARABLE RETURNS, and that bound is measured, not
// assumed — an external probe compiled both shapes:
//
//	d.Name == ""   COMPILER ERROR: mismatched types func() string and untyped string
//	n.Name == ""   COMPILER ERROR: same
//	w.DAG == nil   COMPILES; vet-only
//
// So T1c's DAG.Name and T3's Node.Name accessors are the SAFE shape — a string
// comparison against a method value is a type error, loud and immediate. This one is not,
// because *DAG is nil-comparable. Every field-to-accessor seal that keeps the exported
// name owes the same audit, and only the pointer/interface/map/slice/func/chan returns
// need worry about it.
func (w *Workflow) DAG() *DAG { return w.dag }

// checkGraph refuses a drive on a Workflow whose graph is absent, so the public drive
// entries return a named error where they previously dereferenced nil.
//
// PLACEMENT IS AN ENUMERATION, NOT AN INSTINCT, and the obvious reading is wrong
// twice. "Guard the three public drive entries" (Execute, Tick, DeliverAndResume)
// misses that DueTimers is a FOURTH public entry which reaches the graph on its own
// via runHasHardFailure; and Tick reaches THAT deref BEFORE executeLocked, so a guard
// sited in the single funnel — the natural home, since every drive passes through it —
// leaves Tick panicking anyway. Both were established by driving the panic and reading
// the stack, not by reading the call graph.
//
// So the guard sits at the two sites that actually dereference — executeLocked and
// DueTimers — which is two statements covering all four public entries with no path
// left open. Guarding the entries as named would have been three statements covering
// three of four.
func (w *Workflow) checkGraph() error {
	if w.dag == nil {
		return fmt.Errorf("%w: workflow %q", ErrWorkflowNoDAG, w.WorkflowID)
	}
	return nil
}

// newWorkflow creates a new workflow with the given workflow store
func newWorkflow(store WorkflowStore) *Workflow {
	return &Workflow{
		dag:        newDAG("workflow"),
		WorkflowID: fmt.Sprintf("workflow-%d", time.Now().UnixNano()),
		Store:      store,
	}
}

// AddNode adds a node to the workflow.
// Returns an error if a node with the same name already exists.
func (w *Workflow) addNode(node *Node) error {
	return w.dag.addNode(node)
}

// addDependency adds a dependency between nodes. It was exported until SEAL-06
// unexported it; `go doc Workflow` reports no AddDependency.
// Returns an error if either node doesn't exist or if adding the dependency would create a cycle.
func (w *Workflow) addDependency(from, to string) error {
	return w.dag.addDependency(from, to)
}

// WithWorkflowID sets the workflow ID.
// Returns the workflow for method chaining.
func (w *Workflow) WithWorkflowID(id string) *Workflow {
	w.WorkflowID = id
	return w
}

// WithClock sets the clock used for durable timers (M10). Passing nil restores
// the default system clock. Tests inject a FakeClock to drive durable-time
// scenarios deterministically. Returns the workflow for method chaining.
func (w *Workflow) WithClock(c Clock) *Workflow {
	w.Clock = c
	return w
}

// WithLocker sets the per-WorkflowID drive lease (M10 ph37). Passing nil restores
// the process-wide default in-process locker. Share one Locker across *Workflow
// instances to serialize same-ID drives that span instances. Returns the workflow
// for method chaining.
func (w *Workflow) WithLocker(l Locker) *Workflow {
	w.Locker = l
	return w
}

// WithRollbackTimeout sets the scoped deadline for a saga rollback (M12 ph47). Zero
// restores DefaultRollbackTimeout; a negative duration makes the rollback explicitly
// unbounded. Returns the workflow for method chaining.
func (w *Workflow) WithRollbackTimeout(d time.Duration) *Workflow {
	w.RollbackTimeout = d
	return w
}

// finishRollback drives the compensation pass, persists the compensated state, and
// composes the honest outcome (M12 ph47/48). The rollback pass checkpoints after each
// reverse level (§1), so on a resume it re-runs only the still-Completed compensable
// nodes. The final partition is RECONSTRUCTED from DURABLE statuses (§2) — not just the
// nodes this drive processed — so a resumed rollback reports the whole run's honest
// partition and is NEVER nil (resolves ph47-F5). `cause` is the trigger failure on the
// fail path, or nil on a resume-into-rollback (then reconstructed from persisted Failed
// nodes). When >=1 compensation failed it returns a *SagaError enumerating the exact
// {compensated, failed, skipped} partition wrapping the cause (errors.As reaches both);
// otherwise it returns the (reconstructed) cause — never a false *SagaError, and never
// nil for a rolled-back run. A re-drive of a fully-rolled-back run is a no-op returning
// the reconstructed outcome (§3 rollback-complete = no Completed compensable remains).
//
// ctx is the drive's: only its lease guards are read from it (M26 R5a-1) — the pass itself runs on a fresh context.
func (w *Workflow) finishRollback(ctx context.Context, data *WorkflowData, cause error, save func(*WorkflowData) error) error {
	rb, _ := ctx.Value(legacyRollbackKey{}).(*legacyRollback) //nolint:errcheck // absent outside level dispatch
	return w.finishRollbackWith(data, cause, save, rollbackOpts{isolate: w.dag.mode == DurableReadyNodes,
		owner: leaseOwnershipOf(ctx), family: activeFamily(ctx, w), legacy: rb})
}

// finishRollbackWith is finishRollback with the pass's options (M26 R3d-2b). Under strict options a stopped pass, an
// incomplete partition or a failed level save returns before any final save (errRollbackUnproven), and the final save
// is opts.finalSave.
func (w *Workflow) finishRollbackWith(data *WorkflowData, cause error, save func(*WorkflowData) error, opts rollbackOpts) error {
	fresh := w.driveRollback(data, save, opts)
	if stopped := fresh.stoppedErr(); stopped != nil {
		return fmt.Errorf("rollback stopped: %w (rolling back after: %v)", stopped, cause) //nolint:errorlint // diagnostic text only
	}
	if opts.strict && fresh.fenced == nil && (fresh.saveErr != nil || w.hasPendingCompensation(data)) {
		why := errors.Join(fresh.saveErr, errors.New("a compensation owed is unsettled"))
		return fmt.Errorf("%w: %w (rolling back after: %v)", errRollbackUnproven, why, cause) //nolint:errorlint // diagnostic text only
	}
	if fresh.fenced != nil {
		// This drive lost its claim mid-rollback (or could not confirm it still holds it): its successor, or a re-drive,
		// owns the rollback. Write nothing more.
		return fmt.Errorf("rollback stopped: %w: %w (rolling back after: %v)", errRollbackUnproven, fresh.fenced, cause) //nolint:errorlint // the secondary error is diagnostic text only: it must not change how the result is classified
	}

	// Final authoritative Save (also the ph47-F2 partition-carrying persist). The final
	// Save persists the whole `data`, so a clean final Save subsumes any per-level
	// checkpoint error (fresh.saveErr) — a transient mid-pass checkpoint failure on a
	// fully-persisted run is NOT surfaced (review ph48-F3). Only when the final Save
	// ITSELF fails does the persist genuinely fail.
	if !w.hasPendingCompensation(data) {
		data.setSagaDebt(sagaDebtOwn, false) // M26 R5: the partition is complete; the final save confirms it
	}
	var saveErr error
	switch {
	case opts.strict:
		saveErr = opts.finalSave(data)
	case w.Store != nil:
		saveErr = save(data)
		if rb := opts.legacy; rb != nil && rb.drive == w && saveErr == nil && !w.hasPendingCompensation(data) {
			rb.confirmed = true
		}
	}
	if saveErr != nil {
		saveErr = fmt.Errorf("%w: %w", errRollbackUnproven, saveErr) // M26 R5 (P5): the partition is not durable; still owed
	}

	if opts.family != nil && saveErr == nil && fresh.saveErr == nil && !w.hasPendingCompensation(data) && data.sagaDebtBits() == 0 {
		opts.family.outcome = "rollback"
	}
	// §2 reconstruct the full partition + the forward cause from durable statuses.
	out := w.reconstructOutcome(data, fresh)
	effectiveCause := cause
	if effectiveCause == nil {
		effectiveCause = reconstructCause(data, w.dag) // resume path: cause was a prior run
	}
	// Never-nil floor (review ph48-F1): a rolled-back run whose trigger cause is not
	// reconstructable (a caller-cancel/deadline leaves no Failed node, and the trigger
	// cause is not journaled) still MUST NOT report success. finishRollback is only ever
	// reached for a rolled-back run, so a nil cause here means "rolled back, cause not
	// journaled" — surface the sentinel, never nil. (Faithful cancel-vs-fail cause
	// recovery across a crash needs a journaled trigger cause — ph48-F2, routed UP.)
	if effectiveCause == nil {
		effectiveCause = ErrRolledBack
	}

	// A partial rollback ALWAYS surfaces as a *SagaError so the operator-critical
	// partition survives — even when a persist fails (ph47-F2): the save error is
	// folded into Cause rather than replacing the partition.
	if len(out.failedToCompensate) > 0 {
		if saveErr != nil {
			effectiveCause = errors.Join(effectiveCause, fmt.Errorf("failed to save rollback state: %w", saveErr))
		}
		return &SagaError{
			Cause:              effectiveCause,
			Compensated:        out.compensated,
			FailedToCompensate: out.failedToCompensate,
			Skipped:            out.skipped,
		}
	}

	// Clean rollback (no compensation failed): mark the return so a caller can detect
	// "this run ROLLED BACK" from the error alone (REM-03 / DEC-M13-V1 Option C).
	// Wrap the reconstructed cause as `ErrRolledBack: cause` (Go 1.20 multi-%w) so
	// BOTH errors.Is(err, ErrRolledBack) AND errors.As(err, &ExecutionError) reach
	// through — a clean rollback with a real cause is no longer indistinguishable
	// from a plain failure. When the cause already IS ErrRolledBack (the un-journaled
	// path @ :155) there is nothing to wrap — it already satisfies Is. The never-nil
	// floor holds (effectiveCause is never nil here). The partial-rollback SagaError
	// path above is UNCHANGED (it carries its own Cause + partition).
	rolledBack := effectiveCause
	if !errors.Is(rolledBack, ErrRolledBack) {
		rolledBack = fmt.Errorf("%w: %w", ErrRolledBack, effectiveCause)
	}

	// A persist failure on the clean path still surfaces, folded into the rolled-back
	// error so Is(ErrRolledBack) AND the save error both remain reachable.
	if saveErr != nil {
		return fmt.Errorf("%w (additionally, failed to save rollback state: %w)", rolledBack, saveErr)
	}
	return rolledBack
}

// locker resolves the drive lease: the workflow's own Locker, or the process-wide
// default in-process locker when unset.
func (w *Workflow) locker() Locker {
	if w.Locker != nil {
		return w.Locker
	}
	return defaultLocker
}

// Execute runs the workflow.
// It loads any existing state, executes the DAG, and persists the final state.
// Returns an error if execution fails.
func (w *Workflow) Execute(ctx context.Context) (err error) {
	if err := w.preflightReady(); err != nil { // M26 R3: before the locker can claim anything
		return err
	}
	if err := w.reserveRawStart(ctx); err != nil {
		return err
	}
	// Single-writer lease (M10 ph37, D37-07b): serialize concurrent drives of this
	// WorkflowID for the WHOLE load→run→checkpoint→save→ack span. The lease is
	// acquired at every PUBLIC drive entry (Execute, Tick, DeliverAndResume), each
	// of which then delegates to the unexported, lease-free executeLocked — ONE
	// acquisition per drive, with NO reentrancy assumption (no public entry calls
	// another, so a non-reentrant mutex never double-acquires). Held until the drive
	// returns. (Discharges OBL-M10-P37-LEASE-F1.)
	ctx, release, err := w.acquireDrive(ctx)
	if err != nil {
		return err
	}
	defer finishDriveGrant(ctx, w, release, &err)
	return w.executeLocked(ctx)
}

// disabledMetricsSentinel is the non-nil, disabled collector GetMetrics returns
// when this workflow never enabled metrics (M14 ph61 F2). It is package-level and
// effectively immutable (a disabled collector's TrackOperation is a no-op and its
// stats read zero, so a caller cannot meaningfully mutate it), so sharing it is
// race-free and preserves GetMetrics's documented "non-nil, disabled, stats read
// zero" contract without the per-Execute field write that would race under
// lease-less concurrent Execute.
var disabledMetricsSentinel = metrics.NewMetricsCollectorWithConfig(
	metrics.NewConfig().WithEnabled(false).GetInternalConfig(),
)

// GetMetrics returns the metrics collector of the most recent Execute drive
// (REM-02). When MetricsConfig was set the collector holds real operation stats
// (readable via its GetAllOperationStats / exportable through metrics.OTelBridge).
// When MetricsConfig was nil (the default), it returns a NON-NIL disabled collector
// whose stats read zero — never nil — so a caller can always dereference it. Reading
// it after a run lets an Execute(ctx)-only consumer reach observability without
// touching the data layer.
//
// Call GetMetrics AFTER Execute returns. On the ENABLED path it reads a field
// written during the drive without synchronization, so calling it concurrently with
// an in-flight Execute on the same *Workflow is a data race; the intended contract
// is read-after-run. (The disabled default writes no field — race-free.)
func (w *Workflow) GetMetrics() *metrics.MetricsCollector {
	if w.metrics == nil {
		return disabledMetricsSentinel
	}
	return w.metrics
}

// executeLocked is the drive body — load → run the DAG → checkpoint/save → ack —
// WITHOUT acquiring the lease. Callers (Execute, Tick, DeliverAndResume) hold the
// per-WorkflowID lease for its duration. It is the single funnel so the lease is
// acquired exactly once per drive (no reentrancy).
func (w *Workflow) executeLocked(ctx context.Context) error {
	// FIRST statement of the drive body, and the position is load-bearing. Three
	// separate sites below dereference the graph — checkGraphIdentity on the resume
	// path, Validate, and the `built` token check — and the token check is the LAST of
	// the three, so it could never have served as the nil guard: a nil graph panicked
	// ~60 lines before reaching it. Anything added ahead of this line must not touch
	// the graph.
	if err := w.checkGraph(); err != nil {
		return err
	}
	// M26 R2: a scheduled slot reaches only the drive dispatch offered it to (see scopeScheduledSlot).
	ctx = scopeScheduledSlot(ctx, w)
	ctx, resumable := scopeResumable(ctx, w) // M26 R3: only the drive ExecuteResumable started

	// CUR-002/AUD-031: a typed-nil Store (a non-nil interface wrapping a nil concrete pointer)
	// passes every `w.Store != nil` guard below but panics on the first call through it. Reject it
	// at the drive boundary with a typed error instead of crashing the host goroutine. A genuinely
	// nil Store is legitimate (a non-durable run), so ONLY the typed-nil case is rejected.
	if w.Store != nil && interfaceHoldsNil(w.Store) {
		return fmt.Errorf("%w: Workflow.Store holds a typed-nil store value", ErrValidation)
	}

	// M26 R3: bind every write of this drive to the claim it starts under (see driveFence): a later claim of the same
	// store handle then fences this drive out, instead of lending it the new token.
	ctx, binder, fence, isBound, err := resolveDriveFence(ctx, w)
	if err != nil {
		return err
	}
	if p := activeFamily(ctx, w); p != nil {
		fence.family = p
		p.dag = w.dag
		p.guard = fence.guard
		binder, isBound = p.s, true
	}
	if w.dag.mode == DurableReadyNodes {
		// M26 R3: each node's checkpoint is fenced to this drive's claim on a multi-process store; and a deferring
		// store writes out what it still holds before the drive loads it.
		if sq := backingSQLite(w.Store); sq != nil && sq.dur.mp && (!isBound || fence.token == 0) {
			return fmt.Errorf("%w: a DurableReadyNodes drive on a multi-process SQLite store needs a claim (use a claim locker)", ErrValidation)
		}
		if err := w.flushDeferredForReady(); err != nil {
			return err
		}
	}
	// The per-drive callbacks below are this drive's own: when a host action drives this workflow with its ctx, the
	// outer drive's checkpoint, sync and signal plumbing must not reach it (they write under the outer drive's fence).
	ctx = context.WithValue(ctx, checkpointCtxKey{}, (func(*WorkflowData) error)(nil))
	ctx = context.WithValue(ctx, syncCtxKey{}, (func() error)(nil))
	ctx = context.WithValue(ctx, signalStoreCtxKey{}, nil)
	ctx = context.WithValue(ctx, consumedSignalsCtxKey{}, (*consumedSignals)(nil))
	ctx = withoutCurrentAttempt(ctx) // M26 R4: an enclosing durable attempt is not this drive's
	save := func(d *WorkflowData) error {
		if isBound {
			return binder.saveBound(d, fence)
		}
		return w.Store.Save(d)
	}

	// Inject the durable-timer clock so TimerNode actions read "now" through it
	// (never time.Now() directly — the no-determinism-tax discipline, D36-07). A
	// clock already present in ctx (Tick pins one to the host-supplied now) is
	// left intact; otherwise the workflow's Clock is used, defaulting to the
	// system clock. This is the single injection point for the whole run.
	if _, ok := ctx.Value(clockCtxKey{}).(Clock); !ok {
		clock := w.Clock
		if clock == nil {
			clock = systemClock{}
		}
		ctx = withClock(ctx, clock)
	}

	// Inject the parent Store so a sub-workflow node (M19 ph91) can spawn its child under
	// the child's own ID + journal through the same store. Threaded on ctx exactly like the
	// clock — the action is handed only ctx + data, never the Store. A nil store is not
	// injected (subWorkflowAction then returns ErrSubWorkflowRequiresStore). M26 R3: always THIS drive's store, also
	// when ctx already carries one: an engine-started child is built on the store in ctx, so its own drive re-injects
	// that same store, while a separate workflow that a host action drives with the action's ctx must spawn its
	// children on its own store, not on the outer drive's.
	ctx = context.WithValue(ctx, parentStoreCtxKey{}, w.Store)

	// Inject the type→DAG Registry so a queue-dispatched sub-workflow node (M19 ph94) can resolve +
	// validate its child type. Threaded on ctx like the parent Store — the DAG carries only the type
	// STRING (data); the Registry (CODE) is the execution environment's. Nil is not injected (the
	// queue action then returns ErrSubWorkflowRequiresRegistry). Left intact if already present (a
	// nested child drive re-entering executeLocked shares the SAME root Registry).
	if w.registry != nil && registryFrom(ctx) == nil {
		ctx = withRegistry(ctx, w.registry)
	}

	// Inject the sub-workflow nesting ceiling (M19 ph95). Threaded on ctx like the Registry so both
	// spawn paths read one source of truth. Left intact if already present (a nested child drive
	// re-entering executeLocked inherits the ROOT ceiling — a child cannot widen its own ceiling).
	if maxSubWorkflowDepthFrom(ctx) == 0 {
		ctx = withMaxSubWorkflowDepth(ctx, w.MaxSubWorkflowDepth)
	}

	// M26 R4b-2: a durable graph's drive binds the run to its attempt ledger and owns every write of it.
	if w.durableDrive() {
		if qr := queueRunOf(fence); qr != nil { // M26 R4d-3: the queued durable drive, under its queue claim
			return w.executeQueuedDurableLocked(ctx, qr, fence, resumable)
		}
		return w.executeDurableLocked(ctx, resumable)
	}

	// Create workflow data. When MetricsConfig is set (REM-02 enable-hook), thread
	// it into the internally-built WorkflowData so an Execute(ctx)-only consumer can
	// enable metrics without reaching the data layer directly; retain the collector
	// on the Workflow so GetMetrics() reads real stats back after the run. A nil
	// MetricsConfig keeps the frozen disabled default (zero determinism tax).
	var data *WorkflowData
	if w.MetricsConfig != nil {
		data = NewWorkflowDataWithConfig(w.WorkflowID, DefaultWorkflowDataConfig().WithMetricsConfig(w.MetricsConfig))
	} else {
		data = NewWorkflowData(w.WorkflowID)
	}

	// Load existing state if available.
	//
	// A missing workflow (ErrNotFound) is the expected "no prior state" case —
	// resume simply starts fresh with the newly created data. Any OTHER error
	// (e.g. ErrCorruptData from a malformed/truncated persisted payload, or an
	// I/O failure) must NOT be swallowed: silently discarding it would start
	// fresh and overwrite the persisted state on the next Save, losing it.
	// Propagate it so a corrupt resume surfaces instead of masquerading as a
	// clean first run.
	// M26 R8: the journal revision, read BEFORE the load, so a write that lands after it — before or during the
	// load, or while a migration hook runs — makes the conditional identity write below refuse.
	var journalRev int64
	idSaver, conditionalIdentity := w.Store.(identitySaver)
	if conditionalIdentity {
		rev, rerr := idSaver.journalRevision(w.WorkflowID)
		if rerr != nil {
			return tagQueue(fence, queueEndTransient, readyRetry, fmt.Errorf("read the journal revision of %q: %w", w.WorkflowID, rerr))
		}
		journalRev = rev
	}
	// M26 R3: under Batched, settle an owed durability barrier and pass this drive's baseline before the journal is
	// loaded: everything committed up to the revision just read (its definition identity included) is then durable
	// before any action, and a commit after the barrier moves the revision, which the recheck below refuses. Any
	// SQLite-backed store, multi-process or not (fence is unbound for the latter).
	if sq := backingSQLite(w.Store); sq != nil {
		if err := sq.prepareDrive(w.WorkflowID, fence); err != nil {
			return tagQueue(fence, queueEndTransient, readyRetry, err) // a lost claim latched: the drive probes instead
		}
	}
	if w.Store != nil {
		existingData, err := w.Store.Load(w.WorkflowID)
		switch {
		case err == nil:
			// AUD-037 / P-06: a store must signal "no prior state" with ErrNotFound, never a
			// (nil, nil) return. Treating nil/nil as fresh would start the run over and
			// overwrite the real persisted state on the next Save. Reject it as a typed
			// store-contract violation rather than silently guessing it means "fresh".
			if existingData == nil {
				return tagQueue(fence, queueEndCorrupt, readyFallback, fmt.Errorf("%w: store returned (nil, nil) loading workflow %q — a store must return "+
					"ErrNotFound to signal fresh state, never a nil payload with a nil error", ErrCorruptData, w.WorkflowID))
			}
			data = existingData
			// Graph-identity guard (M9 crash-resume): the persisted state was
			// produced by SOME DAG under this WorkflowID; on resume it must be
			// consistent with the CURRENT DAG, or we would rehydrate node
			// statuses/outputs that no longer correspond to the graph and
			// silently mis-resume. Validate that every persisted node name
			// still exists in this DAG; reject loudly on a mismatch rather than
			// guessing. This is the tractable, node-identity analog of
			// Temporal's workflow-versioning problem (we check graph identity,
			// not code shape). (DEC-M9, chunk 2.)
			if err := w.checkGraphIdentity(data); err != nil {
				if qr := queueRunOf(fence); qr != nil {
					qr.tag(queueEndRejected, readyPoison, err)
				}
				return err
			}
		case errors.Is(err, ErrNotFound):
			// No prior state — start fresh with the new data.
		default:
			err = fmt.Errorf("failed to load workflow state: %w", err)
			if errors.Is(err, ErrCorruptData) { // M26 R3d-2b: a journal no drive can resume is never retried or failed
				return tagQueue(fence, queueEndCorrupt, readyFallback, err)
			}
			return tagQueue(fence, queueEndTransient, readyRetry, err)
		}

		// AUD-010 / C-07: definition-digest guard. The node-name check above rejects
		// a REMOVED node; the digest additionally rejects a resume onto a graph whose
		// topology, per-node retry/timeout/continue-on-error policy, compensation,
		// boundary, action KIND, or suspendability changed — any of which would
		// rehydrate state that no longer matches the graph. Additive and backward-
		// compatible: an old checkpoint carries no digest and keeps the node-name-only
		// behaviour. The current digest is stamped into the data so a future resume can
		// compare it (engine metadata under a reserved key, interim — AUD-018).
		// M26 R8: a queued child pinned to a definition version runs only on that version — on every drive
		// entry, not only RunNext's (a host may claim with ClaimNext and drive the workflow itself).
		if pr, ok := w.Store.(childPinReader); ok {
			pin, pinned, err := pr.pinnedChildVersion(w.WorkflowID)
			if err != nil {
				return fmt.Errorf("read the definition pin of %q: %w", w.WorkflowID, err)
			}
			if pinned && w.dag.DefinitionVersion() != pin {
				return tagQueue(fence, queueEndRejected, readyPoison,
					&ChildVersionMismatchError{ChildID: w.WorkflowID, Expected: pin, Actual: w.dag.DefinitionVersion()})
			}
		}
		// M26 R8: validate under the CURRENT owner. A handle whose claim was superseded (a reclaim while it was
		// building the graph or waiting for the drive lock) is refused here, before any action, compensation,
		// signal acknowledgement or identity write — not at its first checkpoint, after effects. A claim lost
		// after this point is caught at the next fenced write, as before.
		if ov, ok := w.Store.(ownershipVerifier); ok {
			verify := ov.verifyOwnership
			if isBound {
				verify = func(id string) error { return binder.verifyOwnershipBound(id, fence) }
			}
			if err := verify(w.WorkflowID); err != nil {
				return err
			}
		}
		// M26 R8: and the snapshot must still be the journal's current state — on EVERY resume, not only one that
		// writes an identity. Another drive (unclaimed, or one that claimed, migrated, finished and released since
		// this drive read the revision) may have moved it; acting on the old snapshot would repeat its actions and
		// write the old state back. A write after this point is still ordered only by a claim: hold one (RunNext,
		// WithMultiProcessLocker) to exclude concurrent drives.
		if conditionalIdentity {
			cur, rerr := idSaver.journalRevision(w.WorkflowID)
			if rerr != nil {
				return tagQueue(fence, queueEndTransient, readyRetry, fmt.Errorf("read the journal revision of %q: %w", w.WorkflowID, rerr))
			}
			if cur != journalRev {
				return tagQueue(fence, queueEndTransient, readyRetry,
					fmt.Errorf("%w: workflow %q; nothing ran — re-drive it", ErrJournalChanged, w.WorkflowID))
			}
		}
		// M26 R3d-2b: a queue drive reads the run's facts under its claim at this revision; they are checked against the
		// loaded snapshot before anything is written or run.
		qr := queueRunOf(fence)
		var qfacts readyFacts
		if qr != nil {
			f, err := qr.s.readQueuedFacts(w.WorkflowID, qr.a)
			if err != nil {
				if errors.Is(err, ErrCorruptData) {
					qr.tag(queueEndCorrupt, readyFallback, err)
				}
				return err // a failed claim check latched: the drive probes
			}
			if f.journalRev != journalRev {
				return tagQueue(fence, queueEndTransient, readyRetry,
					fmt.Errorf("%w: workflow %q; nothing ran — re-drive it", ErrJournalChanged, w.WorkflowID))
			}
			qfacts = f
			// The mode follows the facts read here, under the drive lock: a cancellation committed since the entry read
			// is honoured before anything runs (a later one is the settlement's). A redirected pass is already
			// cancellation-only; a halt or a rollback keeps its own precedence.
			if f.cancelRequested && !f.halted && !f.rollingBack {
				qr.cancelOnly = true
			}
			if qr.cancelOnly && !f.hasJournal {
				qr.tag(queueEndOutcome, readyCancelled, nil) // nothing ran, nothing is owed: no identity write
				return nil
			}
		}

		currentDigest := w.dag.DefinitionDigest()
		persistedDigest, hasDigest, mismatched := "", false, false
		if persisted, ok := data.Get(defDigestKey); ok {
			if ps, isStr := persisted.(string); isStr && ps != "" {
				hasDigest = true
				if ps != currentDigest {
					persistedDigest, mismatched = ps, true
				}
			}
		}
		versioned := w.dag.usesDefinitionIdentity()
		if versioned && !hasDigest && hasNodeProgress(data) {
			// M26 R8: a journal that made progress without a valid digest (none recorded, or a malformed one),
			// resumed onto a definition that opts into a definition version, is not adopted silently — the host
			// must accept it explicitly. A data-only seed (no node progress) is a fresh run, bound below.
			mismatched = true
		}
		migrated := false
		if mismatched {
			// AUD-070: a TYPED mismatch a host can classify, plus an opt-in migration
			// hook. With no handler the default is the same hard reject as before (now
			// carrying the digests); a handler may accept the change or transform the
			// loaded state in place before the drive begins.
			mm := DefinitionMismatch{WorkflowID: w.WorkflowID, PersistedDigest: persistedDigest, CurrentDigest: currentDigest,
				CurrentVersion: w.dag.DefinitionVersion()}
			if w.migration == nil {
				return tagQueue(fence, queueEndRejected, readyPoison, &DefinitionMismatchError{WorkflowID: w.WorkflowID,
					PersistedDigest: persistedDigest, CurrentDigest: currentDigest, CurrentVersion: w.dag.DefinitionVersion()})
			}
			// M26 R3d-2b: a migration that would run on a queued ready run with obligations is refused.
			if qr != nil && (qfacts.compensable || qfacts.halted || qfacts.rollingBack) {
				qr.tag(queueEndRejected, readyPoison, errQueueMigrationRefused)
				return errQueueMigrationRefused
			}
			if merr := w.migration(mm, data); merr != nil {
				if qr != nil {
					qr.tag(queueEndRejected, readyPoison, merr) // the host's refusal or its failed transform
				}
				return merr // host rejected, or the transform failed
			}
			// M26 R3d-2b (round 2, F1): a ready drive detaches the migrated state from the hook before checking or
			// using it. The hook may have kept its *WorkflowData, or stored a value whose encoding calls back into it:
			// the copy is taken as soon as the hook returns, before any user encoder runs, and only the copy — which no
			// callback can hold — is validated, normalized, persisted, run and rolled back. (Normalizing the copy runs
			// such an encoder, which can reach only the discarded original.) Clone keeps a nested nil map or slice nil,
			// so a JSON null survives the copy (round 3).
			if w.dag.mode == DurableReadyNodes {
				data = data.Clone()
			}
			// ... and the migrated state must be one a queue drive could have written, with no obligation: nodes of this
			// graph, known statuses, no hard halt, no compensable completion, no marker, no compensated node (round 1,
			// F4). Invalid hook output is the host's error (ErrValidation), refused before the identity write.
			if qr != nil {
				if err := checkMigratedQueued(w, data); err != nil {
					qr.tag(queueEndRejected, readyPoison, err)
					return err
				}
			}
			// accepted: fall through and re-stamp currentDigest below so the NEXT
			// resume matches the graph the state was just migrated onto.
			migrated = true
		}
		// M26 R3d-2b: with the graph identity confirmed, the queue drive's journal must agree with its facts.
		if qr != nil && !migrated {
			if err := checkReadyJournal(w.dag, w.hasCompensations(), data, qfacts); err != nil {
				qr.tag(queueEndCorrupt, readyFallback, err)
				return err
			}
		}
		// M26 R3: a ready drive's state (loaded or migrated) is validated and put in its one representation before the
		// identity is persisted or a rollback reads it: a rejected value leaves the old journal and digest intact.
		if w.dag.mode == DurableReadyNodes {
			if err := readyNormalizeBase(data); err != nil {
				if migrated {
					return tagQueue(fence, queueEndRejected, readyPoison, err) // the hook's output
				}
				return tagQueue(fence, queueEndCorrupt, readyFallback, err) // a value no ready drive can have committed
			}
		}
		data.setReserved(defDigestKey, currentDigest)
		if migrated || (versioned && !hasDigest) {
			// M26 R8: bind the identity durably BEFORE anything runs — an accepted migration together with its
			// state (a crash leaves the old pair or the migrated one), and a versioned definition's first drive
			// (else a crash before the first checkpoint would let another version start the same run afresh).
			// On a fenced store this write is fenced like any other. Unversioned drives keep their old cost.
			// Conditional where the store supports it: another drive (even an unclaimed one, which no fence
			// orders) may have bound or migrated this journal while this one ran the migration hook.
			var serr error
			if conditionalIdentity {
				if isBound {
					serr = binder.saveIfIdentityBound(data, journalRev, fence)
				} else {
					serr = idSaver.saveIfIdentity(data, journalRev)
				}
			} else {
				serr = save(data)
			}
			if serr != nil {
				serr = fmt.Errorf("persist definition identity for %q: %w", w.WorkflowID, serr)
				// M26 R3d-2b: the store's own refusal, classified at its call site (a lost claim latched and wins).
				switch {
				case errors.Is(serr, ErrCorruptData):
					return tagQueue(fence, queueEndCorrupt, readyFallback, serr)
				case errors.Is(serr, ErrValidation) && migrated:
					return tagQueue(fence, queueEndRejected, readyPoison, serr) // the hook's output
				case errors.Is(serr, ErrValidation):
					return tagQueue(fence, queueEndCorrupt, readyFallback, serr) // a loaded value no store keeps
				}
				return tagQueue(fence, queueEndTransient, readyRetry, serr) // busy, I/O, a concurrent journal write
			}
		}
	}

	// Retain the collector of the data actually driven this run (fresh OR loaded)
	// so GetMetrics() reads it back after Execute (REM-02). On the InMemoryStore
	// resume path the loaded data's collector is the Clone()-preserved one, so the
	// enabled STATE survives the checkpoint (the N1 invariant — the resumed run's
	// tracking is not silently skipped; stats are per-drive, not cumulative, since
	// Clone resets the counters). FB/JSON do not persist metrics, so a loaded run
	// there starts a fresh collector matching the loaded data's config.
	//
	// Guarded on MetricsConfig != nil: the retention is only meaningful when metrics
	// are enabled, and skipping the field write on the disabled default means two
	// deliberately-lease-less concurrent Execute (the adversarial double-apply tests)
	// do not write-race on w.metrics — the field is untouched unless the caller opted
	// into metrics (in which case GetMetrics-after-Execute is the documented,
	// non-concurrent contract). (M14 ph61: closes the ph60 F1 race on the default path.)
	if w.MetricsConfig != nil {
		// AUD-016 / P-05: re-attach the metrics collector from the Workflow's config.
		// On a fresh run `data` already carries it; on RESUME the loaded data carries a
		// DEFAULT (disabled) collector because JSON/FlatBuffers do not persist metrics
		// config, so without this an enabled workflow silently resumes with metrics
		// OFF. InMemory happened to preserve it through Clone; this makes every store
		// consistent. Then retain the collector so GetMetrics() reads stats back (REM-02).
		data.attachMetricsFromConfig(w.MetricsConfig)
		w.metrics = data.GetMetrics()
	}

	// Validate DAG
	if err := w.dag.Validate(); err != nil {
		return fmt.Errorf("workflow validation failed: %w", err)
	}

	// M12 saga forward-vs-rollback switch. A run persisted mid-rollback (its
	// rolling_back marker set by the trigger below) resumes into the ROLLBACK drive
	// instead of the forward DAG.Execute — the durable re-entry seam. In ph46/47 this
	// branch is exercised WITHOUT a crash (a direct "load a rolling_back snapshot ->
	// resume compensates, does NOT re-run forward" test); ph48 adds the crash points
	// that make a real resume land here. finishRollback runs the compensation pass,
	// persists the compensated state, and returns a *SagaError if any compensation
	// failed (nil cause — the original trigger failure was a prior run). Placed before
	// the forward-only checkpointer/signal wiring (a rollback neither per-level
	// checkpoints nor consumes signals).
	// M23 SEAL-06 — THE SECOND REQUIRED EXECUTION CHECK, and it is not a duplicate of the
	// one in (*DAG).Execute. The rollback arm below NEVER CALLS DAG.Execute: finishRollback
	// walks w.dag.nodes / GetLevels() directly and invokes consumer compensations via
	// n.compensation.Execute. So a token checked only at DAG.Execute is absent from exactly
	// this path, and the path is live — resume-into-rollback, i.e. a crash after the
	// rolling_back marker is durable but before the final Save (the ph48 scenario),
	// reachable through Tick, DeliverAndResume and dispatch reclaim alike.
	//
	// THE TRAP THIS DEFEATS, worth naming because the arm LOOKS guarded: w.dag.Validate()
	// runs ~10 lines above. It is cycle-detection only — it does not call
	// validateReconvergence, which runs from build() and nowhere else. Passing Validate
	// says nothing about having been built.
	//
	// PLACEMENT IS AN ENUMERATION, NOT AN INFERENCE. All 17 return statements in
	// executeLocked were enumerated: the `data.IsRollingBack()` arm just below this check is
	// the ONLY exit that runs consumer code without DAG.Execute. The other finishRollback
	// call sits INSIDE DAG.Execute's
	// error handling — post-Execute, so the token is already verified there, and a second
	// check at that site would be dead code that merely READS as thoroughness.
	//
	// M23 VB-01 — WHAT THE TOKEN CERTIFIES IS NOW TWO THINGS, AND THIS ARM COVERS BOTH.
	// build() validates the consumer-declared boundaries (validateBoundaries, between
	// validateReconvergence and the stamp), so a stamped graph is one whose declarations
	// were checked against the graph they were declared on. The token is never persisted;
	// a resume re-derives both by rebuilding, which is what keeps the validated set
	// run-constant rather than reloaded.
	//
	// The coverage here is TRANSITIVE, not a second check, and that is the point: this
	// one statement already refuses an unstamped graph, and an unstamped graph is exactly
	// one whose boundaries nobody validated. So the rollback drive — which runs consumer
	// COMPENSATIONS and never calls DAG.Execute — cannot run on a graph carrying an
	// unvalidated declaration. Pinned by boundary_rollback_drive_test.go through Tick and
	// DeliverAndResume, the two entries that reach here without passing public Execute,
	// with a declaration build() is shown to refuse.
	//
	// STATED NARROWLY ON PURPOSE (DEC-M23-NAMING): "the boundaries were validated at
	// build()" is NOT "the boundaries hold over this rollback". Compensations run from
	// saga_rollback.go, outside (*Node).Execute and outside executeNodesInLevel, and
	// whether compensation edges are inside the path universe the predicate quantifies
	// over is an OPEN DECISION (OB-118-MEDIATION-ARMS) — not one this comment may settle
	// by wording.
	if !w.dag.built {
		return fmt.Errorf("%w: workflow %q", ErrDAGNotBuilt, w.WorkflowID)
	}

	// M26 R3: a resumable drive on a claimed store confirms it still owns the run after everything it wrote before
	// driving (the identity save, a migration, their barriers), before it runs forward or rolls back: the claim can
	// lapse to another worker during such a write's post-commit barrier.
	if resumable != nil && isBound {
		if err := binder.verifyOwnershipBound(w.WorkflowID, fence); err != nil {
			return err
		}
	}
	if qr := queueRunOf(fence); qr != nil {
		return w.enterQueuedLocked(ctx, qr, data, binder, fence, isBound, save, resumable)
	}
	if data.sagaDebtBits()&sagaDebtChild != 0 {
		// M26 R5: an inline child owes its rollback: finish it (undo only) before this run moves either way.
		if err := w.dischargeChildDebt(ctx, data); err != nil {
			return err
		}
	}
	if ctx.Value(undoOnlyKey{}) != nil && !data.IsRollingBack() {
		// M26 R5: a parent's discharge drives this child only to finish owed undo. It has none of its own: persist
		// the discharged debt and stop; its node in the parent decides whether it ever runs forward.
		if w.Store != nil {
			if err := save(data); err != nil {
				return fmt.Errorf("%w: save discharged debt: %w", errRollbackUnproven, err)
			}
		}
		return nil
	}
	if data.IsRollingBack() {
		return owesChild(data, w.finishRollback(ctx, data, nil, save))
	}
	if id, _ := ctx.Value(cancelledAtClaimKey{}).(string); id == w.WorkflowID { //nolint:errcheck // absent unless dispatch set it
		// M26 R5: dispatch drove a run already cancelled at its claim only to finish owed undo (done above). Run
		// forward exactly as if the cancel watcher had fired now: the drive stops at level 0 and the cancel settles it.
		fwd, stop := context.WithCancel(ctx)
		stop()
		ctx = fwd
	}
	if w.dag.mode == DurableReadyNodes {
		err := w.executeReadyLocked(ctx, data, binder, fence, isBound, save, resumable)
		if err == nil && fence.family != nil {
			fence.family.outcome = "success"
		}
		return err
	}

	// Wire durable mid-run checkpointing when the Store supports it (M9). A Store
	// that implements Checkpointer gets a per-level checkpoint flush inside
	// DAG.Execute; a Store that does not is unaffected (no callback injected →
	// zero overhead, save-at-boundaries only). (DEC-M9, chunk 2.)
	//
	// M10-P37 T1 (MH37-5a): the callback is carried on the per-Execute ctx, NOT
	// written to the shared w.dag.config field. This makes two concurrent Execute
	// on one *Workflow memory-safe — each call has its own ctx-scoped callback, so
	// there is no shared-field write to race and no `defer …=nil` that one run
	// could use to nil out another run's callback. (DEC-M10-P37-LEASE(a).)
	//
	// M15 ph69: when the Store ALSO implements IncrementalCheckpointer, drive the fast
	// O(N) path — turn on per-Execute delta capture (the mutators then record touched keys
	// O(1); zero-alloc + no-op when off, so non-incremental runs and the hot path are
	// unaffected — det-tax stays exact), and the per-level callback drains the changed-set
	// and calls SaveDeltaCheckpoint. A level whose drain is inactive/first-warm falls back
	// to the full SaveCheckpoint (byte-identical), so correctness never rides the fast path
	// alone. Capture is disarmed when this drive returns. Forward-drive only: M12 rollback
	// (handled above via finishRollback→Save) never reaches here.
	if inc, ok := w.Store.(IncrementalCheckpointer); ok {
		data.beginDeltaCapture()
		defer data.endDeltaCapture()
		// AUD-025/AF1: re-stamp the definition digest INSIDE the delta-capture window.
		// It was stamped above (for the AUD-010 changed-graph guard) BEFORE capture was
		// armed, so recordDelta no-op'd it — on this incremental store a delta-only PARK
		// checkpoint (SaveDeltaCheckpoint persists only captured keys) would not carry the
		// digest. A parked SQLite workflow then resumed onto a CHANGED graph silently
		// re-parked instead of ErrValidation (the guard reads an absent digest), and a host
		// recomputing the approval nonce from a raw store.Load read an empty digest — an
		// engine/host nonce drift (AUD-025/AF2). Re-stamping here lands the digest in every
		// delta checkpoint too. Idempotent (identical value) and once per drive, off the
		// per-node hot path; only the incremental (durable) path pays it, so the det-tax
		// benchmark (store-less, no capture) is unaffected.
		data.setReserved(defDigestKey, w.dag.DefinitionDigest())
		cp, isCp := w.Store.(Checkpointer) // an IncrementalCheckpointer is expected to also be a Checkpointer (the fallback)
		ctx = withCheckpoint(ctx, func(d *WorkflowData) error {
			changed, active := d.drainDeltaCapture()
			if active {
				if isBound {
					return binder.saveDeltaBound(changed, d, fence)
				}
				return inc.SaveDeltaCheckpoint(changed, d)
			}
			if isBound {
				return binder.saveCheckpointBound(d, fence)
			}
			if isCp {
				return cp.SaveCheckpoint(d)
			}
			return nil
		})
	} else if cp, ok := w.Store.(Checkpointer); ok {
		ctx = withCheckpoint(ctx, func(d *WorkflowData) error {
			if isBound {
				return binder.saveCheckpointBound(d, fence)
			}
			return cp.SaveCheckpoint(d)
		})
	}

	// M14 ph61: inject the durability-floor callback when the Store is a Syncer
	// (group-commit). The park forces it so a suspended run is fsync-durable even
	// under Batched(K). A NON-Syncer store injects nothing (syncFrom → nil). A Strict
	// FlatBuffersStore IS a Syncer, so the callback IS injected — but its Sync()
	// no-ops (nothing is ever deferred under Strict), so the floor is preserved at
	// negligible cost. (Completion goes through Save, which is always fsync-durable.)
	if sy, ok := w.Store.(Syncer); ok {
		wfID := w.WorkflowID
		ctx = withSync(ctx, func() error { return sy.Sync(wfID) })
	}

	// Wire the durable signal mailbox when the Store supports it (M10 ph37). The
	// SignalStore is injected on ctx so a WaitForSignalNode can take its mailbox; a
	// fresh consumed-signals collector gathers the sig.IDs the run consumes so they
	// can be acked AFTER the consuming completion is durable — the
	// take→apply→Completed→checkpoint→ack ordering that IS the correctness core
	// (D37-04). A non-SignalStore Store injects neither (a WaitForSignalNode then
	// fails loudly with ErrWaitRequiresSignalStore rather than parking forever).
	var consumed *consumedSignals
	var signals SignalStore
	if ss, ok := w.Store.(SignalStore); ok {
		signals = ss
		consumed = &consumedSignals{}
		ctx = withSignalStore(ctx, ss)
		ctx = withConsumedSignals(ctx, consumed)
	}

	// ackConsumed drains the consumed collector and removes those signals from the
	// mailbox. Called ONLY after the consuming completion is durable (after the
	// final Save on success; after the executor's barrier checkpoint flush on
	// suspend). It is BEST-EFFORT: a failed ack leaves an INERT unacked signal —
	// the node is already Completed and durable, so it never re-consumes — so an ack
	// failure must never fail the run (D37-04). The stray entry is reclaimed by
	// Store.Delete(workflowID) (it removes the whole <id>.signals/ mailbox); there
	// is no background GC (ph37 F2).
	ackConsumed := func() {
		if signals == nil || consumed == nil {
			return
		}
		ids := consumed.drain()
		if len(ids) == 0 {
			return
		}
		if isBound { // only while this drive still holds its claim (a successor may have re-delivered the same id)
			binder.ackSignalsBound(w.WorkflowID, ids, fence) //nolint:errcheck,gosec // best-effort drain (D37-04)
			return
		}
		//nolint:errcheck,gosec // best-effort drain (D37-04): a failed ack leaves a harmless unacked signal
		signals.AckSignals(w.WorkflowID, ids)
	}

	// Execute DAG
	if err := w.dag.Execute(ctx, data); err != nil {
		// A park is a SUCCESS arm, not a failure: the executor has already
		// durably flushed the checkpoint at the level barrier before returning
		// ErrSuspended (MH-3, durable-flush-before-suspend), so there is no
		// "failed state" to save and the sentinel must reach the caller intact
		// for errors.Is(err, ErrSuspended). Short-circuit before the failure
		// save-and-wrap path. (M10 suspend-arm.)
		if errors.Is(err, ErrSuspended) {
			// Suspend arm: the executor already flushed the barrier checkpoint
			// (D-10), so any signal consumed this run has its Completed status
			// durable — ack now (after durable), then surface the sentinel intact.
			ackConsumed()
			return err
		}

		// M12 saga trigger (§4, red-team MAJOR-1). Rollback fires ONLY on a HARD
		// node failure — a *ExecutionError from fail-fast — OR a caller-cancel
		// (context.Canceled/DeadlineExceeded; a mid-level cancel surfaces a ctx
		// error, not an *ExecutionError — DEC-M12-TRIGGER). It deliberately does NOT
		// fire on: ErrSuspended (handled above — the run intends to resume); a
		// coe-only run (DAG.Execute returns nil, so we never reach this err block); a
		// checkpoint-flush error (a Save/IO error, not an *ExecutionError, so
		// errors.As misses it); a corrupt/IO load error or a validation error (both
		// return BEFORE DAG.Execute). "Execute returned non-nil" is NOT the trigger.
		// hasCompensations gate: a NON-saga DAG (no compensation declared anywhere)
		// takes exactly the pre-M12 failed-state path below — byte-for-byte, no
		// rolling_back marker, a single save (the moat: the machinery is inert unless
		// the workflow actually declares a saga).
		// M26 R5a-1: a drive that lost assurance of its lease writes nothing more and never starts a rollback — not
		// the rollback marker, not the failed state. The claim is left to lapse; its successor recovers the run.
		if loss := leaseLoss(ctx); loss != nil {
			return fmt.Errorf("%w (the drive stopped: %v)", loss, err) //nolint:errorlint // the drive's own error is diagnostic text: the loss classifies the result
		}
		var execErr *ExecutionError
		triggersRollback := errors.As(err, &execErr) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
		if triggersRollback && w.hasCompensations() {
			// Set + PERSIST the rolling_back marker BEFORE compensating, so a crash
			// between here and the rollback resumes into the rollback drive (ph48),
			// never re-runs forward. Then run the compensation pass and persist the
			// compensated state. The run still FAILED: return the original error
			// (ph47: finishRollback returns a typed *SagaError if any compensation
			// failed, else the original err — never a false-clean).
			return owesChild(data, w.rollBackAfter(ctx, data, err, triggerCauseOf(err, execErr != nil), save))
		}

		// Non-triggering failure (e.g. a checkpoint-flush error): save the failed
		// state, unchanged from the pre-M12 path. Do NOT ack here: the run failed, so
		// a consumed signal stays INERT in the mailbox (the node is Completed in the
		// saved state; a retry skips it — no re-consume, no double-apply). It is
		// reclaimed by Store.Delete (no background GC; ph37 F2).
		if w.Store != nil {
			if saveErr := save(data); saveErr != nil {
				return owesChild(data, fmt.Errorf("%w (additionally, failed to save state: %w)", err, saveErr))
			}
			if fence.family != nil && execErr != nil && ctx.Err() == nil && data.sagaDebtBits() == 0 {
				fence.family.outcome = "halt"
			}
		}
		return owesChild(data, err)
	}

	// Save final state
	if w.Store != nil {
		if err := save(data); err != nil {
			return fmt.Errorf("failed to save state: %w", err)
		}
	}

	// Ack consumed signals AFTER the final durable Save (take→apply→Completed→
	// checkpoint→ack, D37-04).
	ackConsumed()
	if fence.family != nil {
		fence.family.outcome = "success"
	}
	return nil
}

// triggerCauseOf names why a run that stopped with err rolls back: a node failure, or the drive's cancellation.
func triggerCauseOf(err error, failure bool) TriggerCause {
	switch {
	case failure:
		return TriggerFailure
	case errors.Is(err, context.Canceled):
		return TriggerCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return TriggerDeadlineExceeded
	}
	return TriggerNone
}

// rollBackAfter sets and persists the rolling_back marker of a run that stopped with err, then runs its rollback
// (level and ready drives).
func (w *Workflow) rollBackAfter(ctx context.Context, data *WorkflowData, err error, cause TriggerCause, save func(*WorkflowData) error) error {
	// Set + PERSIST the rolling_back marker BEFORE compensating, so a crash
	// between here and the rollback resumes into the rollback drive (ph48),
	// never re-runs forward. Then run the compensation pass and persist the
	// compensated state. The run still FAILED: return the original error
	// (ph47: finishRollback returns a typed *SagaError if any compensation
	// failed, else the original err — never a false-clean).
	data.SetRollingBack(true)
	data.setSagaDebt(sagaDebtOwn, true) // M26 R5 (level path only): committed with the marker; cleared by the confirmed final save
	// M12 ph49: journal WHY we are rolling back, in the SAME snapshot as the
	// marker (resolves ph48-F2). On resume, reconstructCause reads this to return the TRUE cause (a cancel as a
	// cancel), not a node-failure inferred from an incidental Failed node.
	if cause != TriggerNone {
		data.SetTriggerCause(cause)
	}
	if w.Store != nil {
		// A save that committed but could not confirm its durability (errCommittedNotDurable) did persist
		// the marker: compensate, as for any committed marker; the barrier stays owed and the next save pays it.
		// Unless the drive could not confirm it still holds its claim: the marker is in the journal, so stop
		// as a lost claim does mid-rollback (the retry, or the successor, resumes the rollback from it).
		saveErr := save(data)
		switch {
		case saveErr == nil:
		// M26 R5 (P5): a marker that is not known durable leaves the rollback owed (errRollbackUnproven): dispatch
		// never settles such a run terminal, and a reclaim resumes it from whatever the journal holds.
		case errors.Is(saveErr, errCommittedNotDurable) && errors.Is(saveErr, errClaimUnverified):
			return fmt.Errorf("rollback stopped: %w: %w (rolling back after: %v)", errRollbackUnproven, saveErr, err) //nolint:errorlint // the secondary error is diagnostic text only: it must not change how the result is classified
		case errors.Is(saveErr, errCommittedNotDurable):
		default:
			return fmt.Errorf("%w (additionally, failed to persist rollback marker: %w: %w)", err, errRollbackUnproven, saveErr)
		}
	}
	// finishRollback drives best-effort compensation, persists the compensated
	// state, and composes the honest outcome: a *SagaError enumerating the exact
	// {compensated, failed, skipped} partition when >=1 compensation failed, or
	// the original err (`cause`) on a fully-clean rollback.
	return w.finishRollback(ctx, data, err, save)
}

// cancelledAtClaimKey carries the ID of a run dispatch drove although its cancel was already requested at the claim
// (it owed a rollback): executeLocked never runs that run forward (M26 R5).
type cancelledAtClaimKey struct{}

// undoOnlyKey marks a child drive started by dischargeChildDebt: it may finish owed undo, never run forward (M26 R5).
type undoOnlyKey struct{}

// owesChild marks a level drive's failed result unsettled while an inline child of this run owes its rollback (M26
// R5): the queue then holds the run, never terminalizes it, and the next drive discharges the child first.
func owesChild(data *WorkflowData, err error) error {
	if err == nil || data.sagaDebtBits()&sagaDebtChild == 0 || rollbackUnsettled(err) {
		return err
	}
	return fmt.Errorf("%w: an inline sub-workflow still owes its rollback: %w", errRollbackUnproven, err)
}

// dischargeChildDebt finishes the rollback of every inline child that may owe one (M26 R5): the children of this
// run's non-terminal inline sub-workflow nodes whose journal is rolling back or owes debt. Each is driven undo-only
// under this drive's inherited fences: a rolling-back journal resumes its rollback (executeLocked routes it to
// finishRollback); one that owes only its own child's debt (bit 2 at depth >= 2) discharges that recursively and
// stops, never running forward. The debt is cleared — durable with this run's next write — only when every such
// child settled and its reloaded journal owes nothing.
func (w *Workflow) dischargeChildDebt(ctx context.Context, data *WorkflowData) error {
	ctx = context.WithValue(ctx, undoOnlyKey{}, true)
	for name, n := range w.dag.nodes {
		a, ok := n.action.(*subWorkflowAction)
		if !ok {
			continue
		}
		if st, _ := data.GetNodeStatus(name); isTerminalStatus(st) {
			continue // never terminal while owing (node.execute)
		}
		childID := SubWorkflowChildID(w.WorkflowID, name)
		existing, err := w.Store.Load(childID)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("%w: load inline child %q: %w", errRollbackUnproven, childID, err)
		}
		if !existing.IsRollingBack() && existing.sagaDebtBits() == 0 {
			continue // no committed marker: the child replays from its frontier when its node runs again
		}
		child := &Workflow{dag: a.child, WorkflowID: childID, Store: w.Store}
		cerr := child.Execute(asEngineChild(withDriveID(ctx, childID)))
		var se *SagaError
		if cerr != nil && !errors.Is(cerr, ErrRolledBack) && !errors.As(cerr, &se) {
			if rollbackUnsettled(cerr) {
				return cerr
			}
			return fmt.Errorf("%w: inline child %q: %w", errRollbackUnproven, childID, cerr)
		}
		if after, err := w.Store.Load(childID); err != nil || after.sagaDebtBits() != 0 {
			return fmt.Errorf("%w: inline child %q still owes its rollback (reload: %v)", errRollbackUnproven, childID, err) //nolint:errorlint // the reload error is diagnostic: the debt classifies the result
		}
	}
	data.setSagaDebt(sagaDebtChild, false)
	return nil
}

// checkGraphIdentity verifies that the persisted state being resumed is
// consistent with the current DAG: every node name carrying a persisted status
// must still exist in this DAG. A persisted status for a node the DAG no longer
// has means the graph changed between the original run and this resume, so the
// rehydrated statuses/outputs cannot be trusted — we return an error instead of
// silently mis-resuming. (DEC-M9, chunk 2; the node-identity analog of workflow
// versioning.) Only node IDENTITY is checked, not action/code shape.
func (w *Workflow) checkGraphIdentity(data *WorkflowData) error {
	var unknown []string
	// Trusted internal read-only scan (collect-then-report; GetNode touches the DAG, not
	// this WorkflowData) — use the non-allocating locked iterator.
	data.forEachNodeStatusLocked(func(nodeName string, _ NodeStatus) {
		if _, exists := w.dag.GetNode(nodeName); !exists {
			unknown = append(unknown, nodeName)
		}
	})
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("%w: cannot resume workflow %q: persisted state references node(s) %v not present in the current DAG (the graph changed since the checkpoint)",
			ErrValidation, w.WorkflowID, unknown)
	}
	return nil
}

// FromBuilder creates a workflow from a builder.
// Returns an error if the workflow definition is invalid.
func FromBuilder(builder *WorkflowBuilder) (*Workflow, error) {
	// AUD-031 / C-19: a nil builder must be a typed error, not a nil-deref panic inside
	// build() that would take the host process down.
	if builder == nil {
		return nil, fmt.Errorf("%w: FromBuilder requires a non-nil builder", ErrValidation)
	}
	// Use the guard-free build(): FromBuilder carries builder.store forward onto the
	// *Workflow below, so the store is NOT lost here — the public Build()'s
	// store-set guard (REM-04) would be wrong on this path. (M14 ph62.)
	dag, err := builder.build()
	if err != nil {
		return nil, err
	}

	return &Workflow{
		dag:        dag,
		WorkflowID: builder.workflowID,
		Store:      builder.store,
		Clock:      builder.clock,
	}, nil
}
