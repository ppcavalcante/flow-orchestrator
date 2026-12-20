package workflow

// M17 ph81 — the dispatch mechanism: a type->DAG-factory Registry + RunNext, which turns a claimed
// WorkItem (ph80's ClaimNext) into an actual RUN. A worker Registers the workflow types it can build
// (actions stay CODE — the factory's closures — so only `type` + `input` are DATA; the moat holds),
// then RunNext claims the oldest pending item of a registered type, rebuilds its DAG, seeds its input,
// drives Execute, and terminalizes the queue row (MarkDone / MarkFailed). One worker, one item at a
// time; the worker POOL + retry + reclaim-after-death are ph82. DISP-01.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// DAGFactory builds the *DAG for a workflow type. It carries the CODE (actions as closures) — the
// registry maps a DATA `type` string to it. Input is seeded separately as KV (it is DATA the nodes
// read, not graph structure), so the factory takes no arguments. A type whose input SHAPES the graph
// (per-run concurrency/fan-out width, validated policy) uses the additive InputDAGFactory via
// RegisterWithInput instead — both forms share one dispatch lifecycle.
type DAGFactory func() (*DAG, error)

// InputDAGFactory builds the *DAG for a workflow type FROM the queued input, BEFORE graph construction.
// Register it via RegisterWithInput when one registered type must construct different, validated
// per-run graphs (e.g. per-run concurrency or fan-out width) without mutable closures, per-run type
// names, or an application copy of dispatch.
//
// Contract (the input stays opaque to the engine — the application decodes its own envelope):
//   - `input` is the ORIGINAL queued payload bytes. It is a DEFENSIVE COPY: mutating the slice cannot
//     alter the persisted input, the initial journal seed, or a child submission (C2).
//   - Return a FRESH graph and perform NO external effects. The factory MAY be invoked multiple times
//     (incl. while preparing a queued child before its own worker claims it), so it must be pure:
//     decode / validate / build locally only — no network, model calls, or long-running work. This is
//     an embedder contract, not a sandbox.
//   - It is TRUSTED application code (actions stay CODE — the moat holds), not user-supplied executable
//     payload; this adds no new arbitrary-callback panic-recovery policy.
type InputDAGFactory func(input []byte) (*DAG, error)

// registryEntry is one type's builder. Both Register and RegisterWithInput store exactly one entry with
// a SINGLE invocation path (build), so dispatch has ONE lifecycle regardless of the registration form
// (C1). wantsInput records the form for the static cycle helper (which cannot inspect an input-dependent
// factory — C11) and for tests; it never forks the dispatch path.
type registryEntry struct {
	build      func(input []byte) (*DAG, error)
	wantsInput bool
}

// Registry maps a workflow `type` to the builder that constructs it. Per-worker, in-process, explicit
// registration. A type with no registered entry is un-runnable by THIS worker (RunNext's type filter
// leaves it pending+visible in the queue rather than claim-fail-releasing it).
type Registry struct {
	mu      sync.RWMutex
	entries map[string]registryEntry
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry {
	return &Registry{entries: make(map[string]registryEntry)}
}

// Register maps `typ` to a zero-argument `factory` (input is seeded separately as KV — see seedInput).
// Returns an error on an empty type, a nil factory, or a duplicate registration — including a duplicate
// across RegisterWithInput (one namespace; a silent overwrite would make dispatch depend on
// registration order). Stored as an input-ignoring adapter so there is one invocation path.
func (r *Registry) Register(typ string, factory DAGFactory) error {
	if factory == nil {
		return fmt.Errorf("%w: Register requires a non-nil factory for type %q", ErrValidation, typ)
	}
	return r.register(typ, registryEntry{build: func(_ []byte) (*DAG, error) { return factory() }})
}

// RegisterWithInput maps `typ` to an INPUT-AWARE `factory` that receives the original queued payload
// before graph construction. Same namespace, claim filtering and dispatch lifecycle as Register; a
// duplicate across EITHER method is refused and does NOT replace the original registration. See
// InputDAGFactory for the constructor contract (fresh graph, no effects, defensive-copy input).
func (r *Registry) RegisterWithInput(typ string, factory InputDAGFactory) error {
	if factory == nil {
		return fmt.Errorf("%w: RegisterWithInput requires a non-nil factory for type %q", ErrValidation, typ)
	}
	// Defensive copy (C2), bounded and ONLY on the input-aware path: the constructor cannot retain a
	// reference that later mutates the persisted input, the initial journal seed, or a child submission.
	build := func(in []byte) (*DAG, error) {
		cp := append([]byte(nil), in...)
		return factory(cp)
	}
	return r.register(typ, registryEntry{build: build, wantsInput: true})
}

// register is the shared, locked insertion for both forms: empty-type + cross-method duplicate refusal.
func (r *Registry) register(typ string, e registryEntry) error {
	if typ == "" {
		return fmt.Errorf("%w: registration requires a non-empty type", ErrValidation)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.entries[typ]; dup {
		return fmt.Errorf("%w: type %q is already registered", ErrValidation, typ)
	}
	r.entries[typ] = e
	return nil
}

// lookup returns the entry for `typ` (ok=false if unregistered).
func (r *Registry) lookup(typ string) (registryEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[typ]
	return e, ok
}

// Types returns the registered type names — the ClaimNext type filter (DEC-M17-TYPEFILTER), so a
// worker claims only types it can build. Order is unspecified.
func (r *Registry) Types() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.entries))
	for t := range r.entries {
		out = append(out, t)
	}
	return out
}

// defaultMaxAttempts bounds the pool retry loop when RunNext is called standalone (the Pool overrides it
// via WithMaxAttempts). 3 matches the M12 compensation-retry cadence — a small, bounded budget so a
// transient-fault workflow gets a few tries before dead-lettering, never an infinite re-claim.
const defaultMaxAttempts = 3

// RunNext claims the oldest claimable work item of a REGISTERED type for ownerID, rebuilds its DAG, seeds
// its input (on a fresh run), drives Execute on the SAME store instance, and terminalizes the queue row.
// Returns ran=false (no error) when there is no claimable work (ErrNoWork), ran=true otherwise (execErr
// carries an Execute failure; the row is retried-or-dead-lettered per the DF-4 policy — see runNext).
// Standalone RunNext uses defaultMaxAttempts; the Pool drives runNext with its WithMaxAttempts budget.
//
// SAME-INSTANCE (C3, the M16 tokenState bridge — reviewer m16-ph76-F1): the *Workflow drives Execute on
// the IDENTICAL *SQLiteStore ClaimNext used, so the fencing token ClaimNext set (in this store's
// in-memory tokenState) is the one Execute's checkpoint CAS reads — a superseded worker's write is
// fenced. A different store instance would silently un-fence the drive.
func RunNext(ctx context.Context, store *SQLiteStore, reg *Registry, ownerID string) (ran bool, err error) {
	// AUD-031 / C-19: nil store or registry must be a typed error, not a nil-deref panic
	// inside runNext (reg.Types() / store.ClaimNext) that would crash the host. An empty
	// ownerID is already rejected downstream by ClaimNext (AUD-003).
	if store == nil {
		return false, fmt.Errorf("%w: RunNext requires a non-nil store", ErrValidation)
	}
	if reg == nil {
		return false, fmt.Errorf("%w: RunNext requires a non-nil registry", ErrValidation)
	}
	return runNext(ctx, store, reg, ownerID, "", "", defaultMaxAttempts)
}

// RunNextForHost is RunNext scoped to a DESIGNATED HOST (M25 §14.B2): it claims + drives ONLY runs bound to
// `host` (via EnqueueForHost), never generic or other-host work, so a host's own runner drives its designated
// runs and substitutes no other queued work. A generic RunNext/Pool can never claim host-bound work (the bind
// closes the theft window). Same shared caps, token-bound execution/checkpoints, cancellation, bounded retries
// and durable recovery as RunNext. `host` must be non-empty. This drives the host's OLDEST eligible run
// (host-scoped FIFO); to drive a SPECIFIC requested run use RunSpecificForHost.
func RunNextForHost(ctx context.Context, store *SQLiteStore, reg *Registry, ownerID, host string) (ran bool, err error) {
	if store == nil {
		return false, fmt.Errorf("%w: RunNextForHost requires a non-nil store", ErrValidation)
	}
	if reg == nil {
		return false, fmt.Errorf("%w: RunNextForHost requires a non-nil registry", ErrValidation)
	}
	if host == "" {
		return false, fmt.Errorf("%w: RunNextForHost requires a non-empty host (use RunNext for generic work)", ErrValidation)
	}
	return runNext(ctx, store, reg, ownerID, host, "", defaultMaxAttempts)
}

// RunSpecificForHost claims and drives only the requested run bound to host. It never falls back to another run.
// An empty registry returns false, nil. With a matching host and registered type, a queued durable run parked
// until a future wake returns false and a *RunRefusedError matching ErrRunNotDue. Retry once it is due.
// Other refusal reasons include an absent or terminal run, a host mismatch, a live claim and an unregistered
// type. A run refused only by a shared cap returns a *CapacityError matching ErrAtCapacity.
// Both host and workflowID must be non-empty.
func RunSpecificForHost(ctx context.Context, store *SQLiteStore, reg *Registry, ownerID, host, workflowID string) (ran bool, err error) {
	if store == nil {
		return false, fmt.Errorf("%w: RunSpecificForHost requires a non-nil store", ErrValidation)
	}
	if reg == nil {
		return false, fmt.Errorf("%w: RunSpecificForHost requires a non-nil registry", ErrValidation)
	}
	if host == "" {
		return false, fmt.Errorf("%w: RunSpecificForHost requires a non-empty host", ErrValidation)
	}
	if workflowID == "" {
		return false, fmt.Errorf("%w: RunSpecificForHost requires a non-empty workflowID", ErrValidation)
	}
	return runNext(ctx, store, reg, ownerID, host, workflowID, defaultMaxAttempts)
}

// RunSpecific claims and drives only the requested generic (unbound) run. It never falls back to another run.
// An empty registry returns false, nil. With a matching host and registered type, a queued durable run parked
// until a future wake returns false and a *RunRefusedError matching ErrRunNotDue. Retry once it is due.
// Other refusal reasons include an absent or terminal run, a host mismatch, a live claim and an unregistered
// type. A run refused only by a shared cap returns a *CapacityError matching ErrAtCapacity.
// workflowID must be non-empty. Use RunSpecificForHost for host-bound runs.
func RunSpecific(ctx context.Context, store *SQLiteStore, reg *Registry, ownerID, workflowID string) (ran bool, err error) {
	if store == nil {
		return false, fmt.Errorf("%w: RunSpecific requires a non-nil store", ErrValidation)
	}
	if reg == nil {
		return false, fmt.Errorf("%w: RunSpecific requires a non-nil registry", ErrValidation)
	}
	if workflowID == "" {
		return false, fmt.Errorf("%w: RunSpecific requires a non-empty workflowID", ErrValidation)
	}
	return runNext(ctx, store, reg, ownerID, "", workflowID, defaultMaxAttempts)
}

// runNext is RunNext's body with an explicit maxAttempts retry budget (DF-4). Internal so RunNext's public
// signature stays frozen while the Pool injects its own budget. host=="" is a generic claim; host!="" scopes
// the claim to a designated host; wantID!="" narrows it to a specific requested run (§14.B2) — the ONLY
// difference is which claim predicate is used.
func runNext(ctx context.Context, store *SQLiteStore, reg *Registry, ownerID, host, wantID string, maxAttempts int) (ran bool, err error) {
	res, err := dispatch(ctx, store, reg, ownerID, host, wantID, maxAttempts)
	return res.Claimed, err
}

// RunNextResult is RunNext reporting what it did (M26 R6): the item the claim returned — on every path, including a
// factory, seed, cancellation or execution failure — and the disposition this claim recorded, confirmed by the
// fenced state change that made it. An empty registry or no eligible item is DispositionNoWork with no id; a claim
// error is an error. When the settlement cannot be confirmed the result carries the id, the claim sequence and
// DispositionUnknown, and the error is a *DispositionUnknownError (ErrDispositionUnknown) preserving both the
// settlement cause and the execution error: reconcile with DispatchOutcome before retrying. RunNext is the boolean
// adapter over the same path (ran = Claimed), as is every Pool worker.
func RunNextResult(ctx context.Context, store *SQLiteStore, reg *Registry, ownerID string) (DispatchResult, error) {
	if store == nil || reg == nil {
		return DispatchResult{}, fmt.Errorf("%w: RunNextResult requires a store and a registry", ErrValidation)
	}
	return dispatch(ctx, store, reg, ownerID, "", "", defaultMaxAttempts)
}

// settled turns a settlement into the dispatch result: the confirmed disposition with the drive's own error, or
// DispositionUnknown with a *DispositionUnknownError. A failed parent notification (notifyErr) is joined separately:
// it never changes the child's disposition.
func settled(res DispatchResult, d Disposition, serr, execErr, notifyErr error) (DispatchResult, error) {
	if serr != nil {
		res.Disposition = DispositionUnknown
		return res, errors.Join(&DispositionUnknownError{WorkflowID: res.WorkflowID, ClaimSequence: res.ClaimSequence,
			Cause: serr, ExecErr: execErr}, notifyErr)
	}
	res.Disposition = d
	return res, errors.Join(execErr, notifyErr)
}

// ErrParentNotification matches a dispatch whose child reached its recorded disposition but whose completion signal to
// the waiting parent could not be delivered (M26 R6). The child's disposition stands; re-driving the parent re-checks
// the child.
var ErrParentNotification = errors.New("sub-workflow completion not delivered to its parent")

// settleAndRelease settles the claim; a settlement that ends this claim's hold (done, failed, requeued) releases the
// lease in its own transaction (settleClaim).
func settleAndRelease(store *SQLiteStore, workflowID string, c claimRef, want Disposition, maxAttempts int, executed bool) (Disposition, error) {
	return store.settleClaim(workflowID, c, want, maxAttempts, executed)
}

// A level dispatch records confirmation only at its own successful final save.
// A nested Workflow may inherit the context. It cannot certify this drive.
type legacyRollbackKey struct{}
type legacyRollback struct {
	drive     *Workflow
	confirmed bool
}

func dispatch(ctx context.Context, store *SQLiteStore, reg *Registry, ownerID, host, wantID string, maxAttempts int) (DispatchResult, error) {
	if err := store.rawEntry(ctx, wantID); err != nil {
		return DispatchResult{}, err
	}
	types := reg.Types()
	if len(types) == 0 {
		// EMPTY REGISTRY (review ph81-F1): an empty type filter would make ClaimNext claim ANY pending
		// type (buildTypeFilter emits no `type IN (…)` clause on an empty slice) — the exact opposite of
		// D3 ("claim ONLY registered types"). A worker with nothing registered has no runnable work, so
		// short-circuit to ErrNoWork's outcome BEFORE claiming — never steal + strand a peer's item.
		return DispatchResult{Disposition: DispositionNoWork}, nil
	}
	// claim ONLY registered types (D3), host-scoped if set, narrowed to wantID if a specific run was requested.
	item, err := claimForRun(store, ownerID, host, wantID, types)
	if err != nil {
		if errors.Is(err, ErrNoWork) {
			return DispatchResult{Disposition: DispositionNoWork}, nil // nothing claimable — the poller backs off (ph82).
		}
		return DispatchResult{}, err
	}
	res := DispatchResult{WorkflowID: item.WorkflowID, Type: item.Type, Claimed: true, ClaimSequence: item.claimSeq}
	claim := claimRef{token: item.Token, seq: item.claimSeq} // every settlement is THIS claim's, never the handle's latest
	// M26 R3d-2c: a queued ready run is its queue drive's from here on — never the level ladder below (its
	// cancellation, construction failures and every settlement are decided by the ready table).
	// M26 R5a-2: a drive on a guarded store keeps its claim under a lease guard from the grant to its settlement:
	// lookup, factory, bind, seed, the drive and every settlement are covered, and a loss cancels ctx. A managed run's
	// grant renews as a managed run's from the start; a first bind hands it over (handoff), and the queue drive's
	// authority takes it over once the drive starts (attachQueue).
	if store.guardEvery > 0 {
		gctx, g, gerr := store.startClaimGuard(ctx, item.WorkflowID, ownerID, claim, item.managed, item.guardAnchor)
		if gerr != nil { // nothing ran and nothing was written: the claim is left to lapse
			return settled(res, DispositionUnknown, gerr, nil, nil)
		}
		defer store.endClaimGuard(g)
		ctx, claim.guard = gctx, g
	}
	if item.managed {
		return dispatchReady(ctx, store, reg, res, item, claim, maxAttempts)
	}

	// POST-RECLAIM CANCEL RE-READ (M18 ph87, BLOCKER-2 defense-in-depth): ClaimNext's in-txn cancel-gate
	// terminalizes a LAPSED cancel-set row before offering it, but a cancel can land on a FRESH-pending
	// claim in the narrow window BETWEEN ClaimNext's scan and here. Re-check under this worker's own (just-
	// granted) token: if cancel was requested, terminalize `cancelled` NOW rather than running it. Fencing-
	// clean (we hold the current token → flipTerminalFenced lands). Cheap (one indexed read per claim).
	// A run whose journal is MID-ROLLBACK is the exception (M26 review): it is driven so the rollback finishes —
	// Execute resumes it via finishRollback and disposeExecErr settles the row exactly as for the original owner
	// (cancelled for a cancel-triggered rollback; a failure-triggered one stays failed). Terminalizing it here
	// would skip compensation.
	cancelled, cerr := store.isCancelRequested(ctx, item.WorkflowID)
	cancelled = cancelled && cerr == nil
	if cancelled && !store.mustFinishRollback(ctx, item.WorkflowID) {
		d, serr := store.settleClaim(item.WorkflowID, claim, DispositionCancelled, 0, false) // token-guarded
		// A cancelled child is TERMINAL → wake its parent so the parent renders the outcome (INV-01)
		// and does not park forever (F-P94-02). deliverSubWorkflowCompletion re-reads the now-cancelled
		// state + fires only for a sub-workflow child (ParentID != "").
		return settled(res, d, serr, nil, deliverSubWorkflowCompletion(store, item)) // did not Execute
	}

	entry, ok := reg.lookup(item.Type)
	if !ok {
		// Claimed a type with no factory. Given the len(types)>0 guard + the type filter, this is an
		// invariant violation (a registry mutated between Types() and lookup — a programmer error in the
		// single-worker model). TERMINALIZE the claimed row (review ph81-F1: do NOT leak it `claimed` —
		// every RunNext error path terminalizes so a live worker never strands a runnable item).
		return failClaimedItem(store, res, claim, item, fmt.Errorf("%w: claimed type %q is not registered (registry mutated mid-claim?)", ErrValidation, item.Type))
	}

	// Build from the DURABLE queued input. A legacy Register'd type ignores it (input-ignoring adapter);
	// an input-aware type constructs its per-run graph from it (a defensive copy — C2). Construction runs
	// here, AFTER the capped ClaimNext + cancel re-read and OUTSIDE any registry lock / claim txn (C3/C4);
	// on a re-claim the SAME durable input rebuilds an equivalent fresh graph (C5).
	dag, ferr := entry.build(item.Input)
	if ferr != nil {
		return failClaimedItem(store, res, claim, item, fmt.Errorf("%w: factory for type %q failed: %w", ErrValidation, item.Type, ferr))
	}
	if dag == nil {
		// A factory that returns (nil, nil) is a validation failure, caught BEFORE any action runs (C7) —
		// never a nil-DAG drive. Mirrors the queue path's nil-child guard.
		return failClaimedItem(store, res, claim, item, fmt.Errorf("%w: factory for type %q returned a nil DAG", ErrValidation, item.Type))
	}
	// M26 R8: a queued child pinned to a definition version runs only on that version, checked before any of its
	// actions. A worker whose registry builds another version fails the child loudly (its parent then renders
	// the failure) rather than run a definition its parent did not expect.
	// M26 R3d-2c: a ready graph runs as a queued ready run, bound to the queue under this claim on its first dispatch.
	// An UNMARKED queued child (the public EnqueueSubWorkflow, or one enqueued before R3d-2d bound ready children at
	// their enqueue) stays closed: refused before any bind, seed or drive, and left claimed (no terminal write, no
	// parent wake) for a worker that can run it, with its journal intact.
	if dag.mode == DurableReadyNodes {
		// M26 R4d-3: a top-level graph with durable retries is bound to its attempt ledger at this first dispatch and
		// driven by the queued durable coordinator. A child with durable retries stays refused like an unmarked ready
		// child: before any bind, seed or drive, left claimed with nothing executed (no terminal write, no parent wake).
		if rerr := refuseDurableRetry(dag); rerr != nil {
			if item.ParentID == "" {
				return dispatchFirstDurable(ctx, store, reg, res, item, claim, maxAttempts, dag)
			}
			d, serr := store.settleClaim(item.WorkflowID, claim, DispositionLeftClaimed, 0, false) // nothing executed
			return settled(res, d, serr, fmt.Errorf("queued run %q: %w", item.WorkflowID, rerr), nil)
		}
		if item.ParentID != "" {
			d, serr := store.settleClaim(item.WorkflowID, claim, DispositionLeftClaimed, 0, false) // nothing executed
			return settled(res, d, serr, refuseReadyExecution(dag), nil)
		}
		return dispatchFirstReady(ctx, store, reg, res, item, claim, maxAttempts, dag)
	}
	if item.childVersion != "" && dag.DefinitionVersion() != item.childVersion {
		return failClaimedItem(store, res, claim, item, &ChildVersionMismatchError{ChildID: item.WorkflowID, Type: item.Type,
			Expected: item.childVersion, Actual: dag.DefinitionVersion()})
	}

	// Seed the input as KV BEFORE Execute — but ONLY on a truly-FRESH run (no existing journal). The
	// data-only pre-Save mechanism (grounded in executeLocked's fresh-run init: there is no external hook
	// to the internally-created WorkflowData, so the input must reach the run through the durable journal).
	// A data-only WorkflowData (KV, NO node statuses) passes checkGraphIdentity (it checks node statuses
	// only), so Execute Loads it and the first node reads the seeded values. Skipped when there is no input.
	//
	// CONDITIONAL-ON-FRESH is LOAD-BEARING (architect-pinned; review ph81-F3): Store.Save is a BLIND
	// OVERWRITE of the row-set. If we re-seeded UNCONDITIONALLY, a RE-CLAIM of an item whose journal already
	// has partial/complete progress (the first worker seeded + ran, then died) would WIPE that journal → the
	// re-claimer re-runs everything → LOST WORK / double-apply, breaking at-least-once-from-committed-frontier
	// AND the BLOCKER-1 seam's no-op property (a re-claimed COMPLETE journal must NOT be re-run). So we seed
	// ONLY when Load finds no prior journal (ErrNotFound); on a re-claim we skip the seed and Execute resumes
	// from the committed frontier. (ph82's reclaim-after-death rides exactly this gate.)
	// M26 R3: every write of this run — the input seed and the whole drive — is fenced by exactly the claim taken
	// above; a re-claim of the same handle meanwhile (e.g. while the factory built the graph) fences it out.
	claimFence := claimedFence(item.WorkflowID, item.Token, nil)
	claimFence.guard = claim.guard // M26 R5a-2: the dispatcher owns this grant; the drive and its writes check it
	if len(item.Input) > 0 {
		if _, lerr := store.Load(item.WorkflowID); errors.Is(lerr, ErrNotFound) {
			// FRESH run — no prior journal → safe to seed the input.
			seed := NewWorkflowData(item.WorkflowID)
			if serr := seedInput(seed, item.Input); serr != nil {
				return failClaimedItem(store, res, claim, item, fmt.Errorf("%w: seed input for %q: %w", ErrValidation, item.WorkflowID, serr))
			}
			if sverr := store.saveBound(seed, claimFence); sverr != nil {
				// A transient seed-Save failure (ErrBusy/ErrIO under MP contention) must TERMINALIZE the row,
				// not leak it `claimed` (review ph81-F2 — consistent with every other error path; retry is ph82).
				return failClaimedItem(store, res, claim, item, fmt.Errorf("seed save for %q: %w", item.WorkflowID, sverr))
			}
		} else if lerr != nil && !errors.Is(lerr, ErrNotFound) {
			// A non-not-found Load error (corrupt/IO) is a terminal failure — don't seed over a bad read.
			return failClaimedItem(store, res, claim, item, fmt.Errorf("seed freshness-check load for %q: %w", item.WorkflowID, lerr))
		}
		// else: a prior journal EXISTS (re-claim) → do NOT re-seed; Execute resumes from the committed frontier.
	}

	// CANCEL DELIVERY (M18 ph87, DEC-M18-CANCEL-DELIVERY): a ctx-watcher observes an in-flight cancel and
	// cancels the Execute ctx, so a RUNNING workflow stops at its next level barrier (dag.go's existing
	// ctx.Err() guard — Execute/dag.go BYTE-UNCHANGED). We derive a cancellable child ctx, poll
	// cancel_requested every cancelPollInterval, and cancel() on observing SET. LEAK-FREE: the watcher
	// exits on EITHER the flag firing OR Execute returning (the `done` channel closed below) — no per-drive
	// goroutine leak in the Pool loop. Poll interval << lease TTL so cancel wins the reclaim race; the
	// watcher is dispatch-layer only (it calls the store flag-read + the ctx cancel, never into Execute/dag).
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	// The test-overridable intervals are read HERE, on the caller's goroutine, and passed in by value. The
	// goroutines below are not joined (they exit on `done`), so a read inside them had no happens-before edge
	// to a later test's override — a cross-test data race (CI -race, 2026-11-17, TestQueueSubWorkflow_
	// CancelPropagation vs a watcher left over from the previous test).
	pollEvery, heartbeatEvery := cancelPollIntervalForTest, leaseHeartbeatIntervalForTest
	if !cancelled {
		// A run cancelled at its claim needs no watcher (executeLocked stops it after its owed undo), and must not
		// have one: a watcher cancel would refuse the undo's own SQL (a retention store's liveEntry and pinFamily).
		go cancelWatcher(runCtx, cancel, done, store, item.WorkflowID, pollEvery)
	}
	// LEASE HEARTBEAT (2026-09-23 defect D2): leases otherwise renew only on a checkpoint, so ONE node running
	// longer than the TTL let its lease lapse and a second worker reclaim + re-run it while this one still ran
	// (fencing blocks the stale checkpoint, not the duplicate external call). Renew for as long as Execute runs;
	// on ErrFencedOut ownership is already lost, so cancel the drive (it stops at the next level barrier). The
	// heartbeat exits with Execute, so a PARKED row's lease still lapses to be reclaimed (unchanged).
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		if claim.guard != nil {
			return // M26 R5a-2: the claim's lease guard renews it
		}
		leaseHeartbeat(cancel, done, store, item.WorkflowID, item.Token, heartbeatEvery)
	}()

	// M19 ph95 (F-P94-04): a queue child runs in THIS worker — a separate drive from its parent, so the
	// parent's Registry + drive-stack ctx did NOT cross the dispatch. Thread both back: w.registry=reg so a
	// GRANDCHILD queue-spawn can resolve its type (else ErrSubWorkflowRequiresRegistry), and seed the drive
	// ctx to item.Depth so the child's own spawns see the accumulated nesting depth — a type-ref chain is
	// bounded by the ceiling across the dispatch, not reset to 0 at each worker. depth 0 (a plain M17
	// dispatch) seeds nothing → byte-unchanged.
	w := &Workflow{dag: dag, WorkflowID: item.WorkflowID, Store: store, registry: reg}
	res.Executed = true
	// M26 R2: the run's scheduled slot (or none — masking a slot inherited from an enclosing scheduled drive).
	execCtx := offerDriveFence(withDepthSeed(runCtx, item.Depth), w, claimFence)
	if item.slot != nil { // an unscheduled run passes nothing; executeLocked masks any slot inherited from ctx
		execCtx = offerScheduledSlot(execCtx, w, item.slot)
	}
	if cancelled {
		// Driven only to finish an owed rollback: the drive must not run forward, whether or not the watcher has
		// polled by then (executeLocked stops it after the undo; never cancel runCtx here, the undo needs it).
		execCtx = context.WithValue(execCtx, cancelledAtClaimKey{}, item.WorkflowID)
	}
	if w.hasCompensations() {
		claim.rollback = &legacyRollback{drive: w}
		execCtx = context.WithValue(execCtx, legacyRollbackKey{}, claim.rollback)
	}
	execErr := w.Execute(execCtx)
	close(done) // Execute returned → tell the watcher to exit (leak-free).
	// Join the heartbeat before settling: a renewal still in flight would otherwise land after this drive
	// returned — e.g. extending a parked row's lease by a full TTL and delaying its reclaim.
	<-heartbeatDone
	cancel() // release the child ctx (idempotent; harmless if the watcher already cancelled).

	// A PARK is not a disposition (M19 ph94 — a SUSPENDABLE dispatched workflow, e.g. a queue
	// sub-workflow child with its own ph90 approval). ErrSuspended means the child durably parked
	// (Waiting), NOT a failure — dead-lettering it (the disposeExecErr default) would terminalize a
	// child that is legitimately awaiting a signal and can never resume. Leave the queue row + the
	// lease intact: the child's own signal (e.g. its approval) + a re-drive (RunNext/reclaim-after-
	// lease-lapse) resumes it from the committed frontier, exactly the M10 durable-suspend contract.
	// No completion signal is delivered (the child is NOT terminal — the parent stays parked until the
	// child actually terminalizes). Release the drive lease so the reclaim scan can re-offer the row
	// after the TTL lapses (leave it to lapse rather than Release it, which would hand the row over at once).
	if errors.Is(execErr, ErrSuspended) {
		// A park is genuine DURABLE PROGRESS (the child reached a checkpoint-persisted suspend point),
		// not a failed attempt — so RESET attempts to 0 (F-P94-01). Otherwise each park-reclaim cycle
		// bumps attempts (ClaimNext's flip), and a long-parked approval child would silently spend its
		// transient-infra retry budget → a coincident ErrBusy/ErrIO on its eventual terminalizing drive
		// would wrongly dead-letter it instead of retrying. The retry budget is for FAILURES; a park
		// (like a successful checkpoint) is not one, so it does not consume it. Best-effort.
		// A failed mark only risks over-counting a slot, never a lost child; it is reported as an unknown disposition.
		d, serr := store.settleClaim(item.WorkflowID, claim, DispositionParked, 0, true)
		return settled(res, d, serr, nil, nil) // the row stays claimed; TTL-lapse → reclaim → resume.
	}

	if execErr != nil {
		d, serr, note := disposeExecErr(store, item.WorkflowID, claim, maxAttempts, execErr)
		// A sub-workflow child that reached a genuine TERMINAL disposition (done/failed/cancelled)
		// must wake its parent — including on FAILURE, so the parent renders the fail verdict and does
		// not park forever. A leave-claimed drain/reclaim does NOT fire (the child is not terminal; a
		// later reclaim re-runs it and fires then). Signal-after-terminal (F-92-04): the disposition is
		// durable before we deliver.
		if note != nil {
			execErr = errors.Join(execErr, note)
		}
		return settled(res, d, serr, execErr, deliverSubWorkflowCompletion(store, item))
	}
	// ph80 CAS flip claimed->done, with the claim's receipt (M26 R6). A failed or ambiguous flip is reported, never
	// assumed: the run succeeded but its settlement is unconfirmed.
	d, serr := settleAndRelease(store, item.WorkflowID, claim, DispositionDone, 0, true)
	// The child is durably `done` → deliver the completion signal to the parent (if a sub-workflow). It reads the row,
	// so it also fires after a committed settlement whose acknowledgement was lost.
	return settled(res, d, serr, nil, deliverSubWorkflowCompletion(store, item))
}

// claimForRun claims the next runnable item for ownerID among the registered types — generically (host=="")
// via the owner_host-IS-NULL scan, scoped to a designated host (host!=""), and narrowed to a specific requested
// run (wantID!="", §14.B2 B2-SEC-1). The single seam so runNext's body is identical for all three; a by-ID claim
// still respects the registered-type filter, so an unregistered-type requested row stays pending rather than
// being claimed-then-failed by a worker that cannot build it.
func claimForRun(store *SQLiteStore, ownerID, host, wantID string, types []string) (WorkItem, error) {
	return store.claimNext(ownerID, host, wantID, types, readyDispatchCapability)
}

// failClaimedItem terminalizes a claimed item as `failed`, then WAKES its parent (if it is a
// sub-workflow child), returning (ran=true, err). Every pre-Execute construction/seed failure routes
// through here so a waiting parent is never stranded parked on a child that failed BEFORE running
// (BUG-1): the old paths MarkFailed'd the row but never delivered the completion trigger, so the
// parent — parked on the child — was never woken to render the failure. deliverSubWorkflowCompletion
// is a no-op for a plain M17 dispatch (ParentID == ""); for a child it fires now that the row is
// terminal `failed`. Centralizing it means a NEW failure path cannot forget the wake.
func failClaimedItem(store *SQLiteStore, res DispatchResult, claim claimRef, item WorkItem, cause error) (DispatchResult, error) {
	d, serr := settleAndRelease(store, item.WorkflowID, claim, DispositionFailed, 0, false)
	if serr != nil {
		// The terminalize FAULTED or was not confirmed (§5A: never report an unconfirmed failure as recorded). A row
		// still claimed is reclaimed on lease lapse.
		serr = fmt.Errorf("failed to record terminal failure for %q: %w", item.WorkflowID, serr)
	}
	// Wake a waiting parent whenever the child IS terminal — even when the settlement's acknowledgement was lost (the
	// wake re-reads the row and fires only for a terminal child; idempotent).
	return settled(res, d, serr, cause, deliverSubWorkflowCompletion(store, item))
}

// deliverSubWorkflowCompletion delivers a bare completion trigger to a sub-workflow child's PARENT
// mailbox (M19 ph94, DEC-P94-PARENT-ADDRESS-COLUMN + DEC-P92-SIGNAL-IS-TRIGGER). It fires ONLY when:
//   - the item carries a parent address (item.ParentID != "" — the TRUSTED engine-set column, never the
//     input BLOB → attacker input cannot forge the target); AND
//   - the child is genuinely TERMINAL (state ∈ {done, failed, cancelled}) — a leave-claimed drain/reclaim
//     does not fire (the child will re-run + fire on the reclaim). Signal-after-terminal ordering (F-92-04):
//     called AFTER the terminal disposition is durable, so the woken parent reads a COMPLETE child journal.
//
// The signal is a bare trigger (no payload — the parent reads the child DATA key + childRunFailed verdict,
// the uniform contract). The sig.ID is deterministic (f(childID)) so a re-run RunNext / re-delivered signal
// is idempotent (one mailbox entry). Best-effort: a delivery error does not fail the (already-terminal)
// child — the parent can be re-driven and will re-check the child journal; a lost signal degrades to a
// host re-drive, not a lost result. The parent's ph92 journal-gate is the validation: it completes ONLY for
// ITS OWN deterministic child ID, so a misrouted/spurious signal → the parent re-parks, never a false wake.
func deliverSubWorkflowCompletion(store *SQLiteStore, item WorkItem) error {
	if item.ParentID == "" {
		return nil // a plain M17 dispatch (no parent) → no completion signal.
	}
	// Read the authoritative terminal state (the disposition may have left the row `claimed` on a
	// drain/reclaim — do NOT signal then).
	var state string
	if err := store.db.QueryRowContext(context.Background(),
		`SELECT state FROM work_queue WHERE workflow_id=?`, item.WorkflowID).Scan(&state); err != nil {
		return fmt.Errorf("%w: read child %q: %w", ErrParentNotification, item.WorkflowID, err)
	}
	if state != wqDone && state != wqFailed && state != wqCancelled {
		return nil // not terminal (leave-claimed) → a reclaim will re-run + fire.
	}
	// Even after a lost acknowledgement we can credit this claim's own
	// terminal receipt. A successor's terminal state cannot authorize a
	// late second notification from a guarded predecessor.
	if store.guardEvery > 0 {
		var mine bool
		if err := store.db.QueryRowContext(context.Background(), `SELECT EXISTS(
			SELECT 1 FROM dispatch_receipts WHERE workflow_id=? AND token=? AND claim_seq=?
			AND disposition IN (?,?,?))`, item.WorkflowID, item.Token, item.claimSeq,
			int(DispositionDone), int(DispositionFailed), int(DispositionCancelled)).Scan(&mine); err != nil {
			return fmt.Errorf("%w: read child receipt %q: %w", ErrParentNotification, item.WorkflowID, err)
		}
		if !mine {
			return nil
		}
	}
	sigID := "subworkflow-complete:" + item.WorkflowID // deterministic → idempotent by sig.ID
	if err := store.DeliverSignal(item.ParentID, Signal{ID: sigID, Name: item.ParentSignal}); err != nil {
		// The child's disposition stands; a lost signal degrades to a parent re-drive. Reported, not swallowed (M26 R6).
		return fmt.Errorf("%w: child %q to parent %q: %w", ErrParentNotification, item.WorkflowID, item.ParentID, err)
	}
	return nil
}

// cancelPollInterval is how often the ctx-watcher polls cancel_requested. 500ms: well under the default
// 30s lease TTL (so an operator cancel is observed + terminalized long before any reclaimer could take the
// row = cancel wins the reclaim race) and >> a single indexed SELECT (so the poll is negligible, off the
// hot Execute path). A long single node mid-level is NOT interrupted — cancel takes effect at the next
// level barrier + ≤ this interval (cooperative, rides dag.go's existing guard).
const cancelPollInterval = 500 * time.Millisecond

// cancelPollIntervalForTest is the poll interval the watcher actually uses; it defaults to
// cancelPollInterval and is overridden ONLY by tests (to avoid a 500ms wait). Read only by runNext on the
// caller's goroutine and passed to the watcher by value — never read from inside a detached goroutine.
var cancelPollIntervalForTest = cancelPollInterval

// cancelWatcher polls cancel_requested for workflowID and cancels the run ctx on observing SET. It exits
// on `done` (Execute returned) OR runCtx cancellation OR the flag firing — leak-free. A read error is
// ignored (best-effort; the next poll retries; the store is authoritative on the terminal disposition).
func cancelWatcher(runCtx context.Context, cancel context.CancelFunc, done <-chan struct{}, store *SQLiteStore, workflowID string, pollEvery time.Duration) {
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return // Execute finished — nothing to watch.
		case <-runCtx.Done():
			return // ctx already cancelled (by us or a parent) — done.
		case <-ticker.C:
			if cancelled, err := store.isCancelRequested(runCtx, workflowID); err == nil && cancelled {
				cancel() // operator asked to cancel → cancel the Execute ctx → it stops at the next level barrier.
				return
			}
		}
	}
}

// disposeExecErr applies the DF-4 retry policy to a failed Execute: RETRY a transient infra fault (bounded
// by maxAttempts) or DEAD-LETTER a poison/permanent failure. It always returns execErr (the caller surfaces
// the run's failure regardless of disposition — retry is a queue-state decision, not a suppressed error).
//
// Classification (fail-CLOSED — anything not provably transient is dead-lettered, so no error class can
// spin a hot re-claim loop):
//   - RETRYABLE = a transient INFRA fault: ErrBusy (write-lock contention) or ErrIO (a transient store
//     fault). MarkForRetry requeues claimed→pending IFF attempts<maxAttempts (the attempts bumped on the
//     next claim bounds the loop); if the budget is spent it returns requeued=false → we dead-letter.
//   - POISON = an *ExecutionError (a node's action logic failed). Re-running the same DAG on the same input
//     re-fails — retrying is pointless. Dead-letter immediately.
//   - DRIFT = ErrValidation from checkGraphIdentity (topology-drift, [red-team MAJOR-3]). NOT an
//     *ExecutionError, so it would fall through to the default; we dead-letter it EXPLICITLY (a drifted DAG
//     always re-drifts; under DEC-M17-VERSIONSKEW all live workers share the factory version). Attempt-
//     consuming: MarkFailed, never requeued. (If version-skew ever comes in-scope this flips to
//     release-and-retry-elsewhere — documented for the record.)
//   - DEFAULT = any UNCLASSIFIED error → dead-letter (fail-closed). Never route an unknown error to retry.
//
// It returns the confirmed disposition, the settlement error (non-nil = unconfirmed), and a note to join to the drive's
// error (a requeue that failed before a confirmed dead-letter).
func disposeExecErr(store *SQLiteStore, workflowID string, claim claimRef, maxAttempts int, execErr error) (d Disposition, settleErr, note error) {
	leaveClaimed := func() (Disposition, error, error) { // no terminal write; the receipt says so (superseded if a newer claim exists)
		d, err := store.settleClaim(workflowID, claim, DispositionLeftClaimed, 0, true)
		return d, err, nil
	}
	abortSuperseded := func() (Disposition, error, error) { // counted here, once (never again by a probe)
		d, _, err := store.settleClaimProbed(workflowID, claim, DispositionLeftClaimed, 0, true)
		return d, err, nil
	}
	deadLetter := func() (Disposition, error, error) {
		d, err := settleAndRelease(store, workflowID, claim, DispositionFailed, 0, true)
		if err == nil && d == DispositionFailed {
			store.metrics.incDeadLetters() // only a flip that happened is a dead-letter (round-7 review)
		}
		return d, err, nil
	}
	// SUPERSEDED (ErrFencedOut) TAKES ABSOLUTE PRECEDENCE — abort SILENTLY, touch NO queue state (review
	// ph82-F1). A fenced worker has LOST this workflow to a re-claimer B (D1's reclaim-broadening: A stalled
	// past TTL, B reclaimed under a bumped token, the row stays `claimed` under B). A's checkpoint returned
	// ErrFencedOut (the journal write was correctly rejected). If A now MarkFailed'd (the fail-closed default
	// below), it would flip B's LIVE `claimed` row to `failed` — and B's later MarkDone would be a 0-row
	// no-op, so a workflow B completed correctly is durably reported `failed`. A superseded worker MUST NOT
	// terminalize OR requeue: B owns the row and will terminalize it under its own token. (The token-guard on
	// the flips themselves — flipTerminalAndRelease / MarkForRetry, ph82-F1 structural — is the belt to this
	// suspenders: even a mis-routed terminal write can't clobber a higher-token owner's row.)
	if isSupersededError(execErr) {
		store.metrics.incSupersededAborts() // OBS-MET-02 (nil-safe: no-op when metrics unset)
		return abortSuperseded()            // lost the workflow to a re-claim → abort, leave the queue row to the live owner.
	}
	// Do not terminalize an unresolved rollback on this claim, even with a spent budget.
	// Only a persisted marker can route the successor back into compensation.
	// Keep the business key, but let other work use the slot while this lease lapses.
	if rollbackUnsettled(execErr) {
		claim.rollbackHold = true
		return leaveClaimed()
	}
	// GRACEFUL SHUTDOWN / DEADLINE is NOT a failure (review ph82-AF1, HIGH — data loss on the normal drain
	// path). Pool.Run's drain cancels the ctx handed to the in-flight runNext → when the PARENT ctx is
	// cancelled DAG.Execute returns a %w-wrapped bare context.Canceled (dag.go drops the *ExecutionError on
	// the parent-cancel path). Without this guard that cancel falls to the fail-closed MarkFailed below →
	// healthy in-flight work is dead-lettered and never re-scanned (C2) → the moat's "at-least-once
	// INVOCATION from the committed frontier" is violated on ordinary shutdown. Instead: leave the row
	// `claimed`, touch NO queue state, and do NOT Release the lease. (Before M26 a Release DELETED the lease row,
	// which fell OUT of the reclaim scan — `EXISTS(leases.expiry < now)` needs the row — stranding the item
	// `claimed` forever. Since M26 a release only expires the row, so that hazard is gone; the drain still leaves
	// the lease alone and lets the TTL decide when a successor may take over.) Leaving the lease intact lets it lapse on TTL →
	// D1's reclaim-broadening discovers it → RunNext resumes from the committed frontier (F3 skips re-seed) —
	// the same C3-proven reclaim-after-death path. (A drain is indistinguishable from a crash at the queue
	// layer, by design — lapsed≠dead, DEC-M16-D3; the eventual reclaim consuming an attempt is the existing,
	// C4-verified reclaim semantics, not new here.)
	//
	// POISON TAKES PRECEDENCE (review ph82-AF1-TAIL-F1, HIGH — mirrors isRetryableInfra's errors.As-FIRST
	// discipline): the errors.As(*ExecutionError) gate is LOAD-BEARING. A node action that returns
	// context.Canceled/DeadlineExceeded from its OWN internal timeout while the PARENT ctx stays LIVE yields
	// an *ExecutionError (dag.go's cancel-drop only fires when the parent ctx.Err()!=nil), and
	// ExecutionError.Unwrap() exposes the node cause to errors.Is → a bare errors.Is here would TRUE-positive
	// on that poison and wrongly leave it `claimed` → an UNBOUNDED TTL-reclaim loop (the reclaim-of-claimed
	// path has no maxAttempts ceiling). So we treat cancel/deadline as shutdown ONLY when it is NOT wrapped
	// in an *ExecutionError (a genuine parent-ctx shutdown, dag.go returns a bare *fmt.wrapError). Node-logic
	// poison — even a node that failed via a deadline — stays poison → dead-lettered below.
	var xe *ExecutionError
	if !errors.As(execErr, &xe) &&
		(errors.Is(execErr, context.Canceled) || errors.Is(execErr, context.DeadlineExceeded)) {
		// DISPOSITION GATE (M18 ph87, BLOCKER-1): a bare parent-ctx cancel is EITHER an operator-cancel
		// (terminalize `cancelled`, never resume) OR an AF1 graceful-drain/crash (leave `claimed`, resume
		// later) — byte-identical context.Canceled here. The durable `cancel_requested` INTENT flag is what
		// splits them. Read it FIRST (ordered BEFORE the leave-claimed return): SET → the operator asked to
		// cancel → terminalize `cancelled` via the token-guarded flip (flipTerminalFenced — under the owner's
		// live token; a superseded worker's cancel-terminalize is a 0-row no-op, fencing-safe). UNSET → fall
		// through to the existing AF1 leave-claimed. (Reads the FLAG, not the error type — so a genuine
		// operator-cancel of a poison-flavored run still terminalizes cancelled, while an unset-flag poison
		// stays poison → dead-lettered below, since poison is caught by the errors.As gate above this block.)
		// Did THIS drive finish a rollback? finishRollback returns ErrRolledBack for a clean pass and a *SagaError
		// (deliberately not ErrRolledBack) when a compensation failed — both are complete: nothing is left to
		// compensate, and re-driving only reconstructs the same result from the journal (round-6 review).
		var partial *SagaError
		finishedRollback := errors.Is(execErr, ErrRolledBack) || errors.As(execErr, &partial)
		cancelled, cerr := store.isCancelRequested(context.Background(), workflowID)
		if cerr != nil {
			return leaveClaimed() // intent unknown → settle nothing; leave claimed, a reclaim re-derives the outcome (round-7 review)
		}
		if cancelled {
			// A run whose journal is in rollback is settled only by the drive that FINISHED that rollback. One that
			// never got there — cancelled while waiting for the drive lock held by an owner still compensating, or
			// by a parent shutdown — must not settle it: that would free its business key while compensation is
			// still running (round-5 review). Leave it claimed; a reclaim resumes and finishes the rollback. (The
			// journal keeps rolling_back=1 after a COMPLETED rollback, so the flag alone cannot tell finished from
			// unfinished — this drive's own result can.)
			if !finishedRollback {
				if rb, rerr := rollingBack(context.Background(), store.db, workflowID); rerr != nil || rb {
					return leaveClaimed()
				}
			}
			// operator-cancel → terminal cancelled (NOT a dead-letter; a distinct terminal disposition); a superseded
			// flip is a fencing-safe 0-row no-op, reported as superseded.
			d, err := store.settleClaim(workflowID, claim, DispositionCancelled, 0, true)
			return d, err, nil
		}
		if finishedRollback {
			// A shutdown/deadline triggered the saga and the rollback COMPLETED: there is nothing left to resume, so
			// leaving it claimed would re-drive it forever (each reclaim reconstructs the same result) and hold its
			// business key (round-6 review). It is settled `failed` — an undone run nobody cancelled, the same
			// disposition as a rollback a node failure triggers; `cancelled` stays reserved for operator intent.
			return deadLetter() // token-guarded; a superseded flip is a 0-row no-op
		}
		return leaveClaimed() // no cancel intent → parent shutdown/deadline (AF1) → leave claimed for TTL-reclaim; no Release.
	}
	if isRetryableInfra(execErr) {
		d, rerr := settleAndRelease(store, workflowID, claim, DispositionRequeued, maxAttempts, true)
		switch {
		case rerr == nil: // requeued, or superseded
			if d == DispositionRequeued {
				store.metrics.incRetriesAttempted() // OBS-MET-03 retry event (nil-safe)
			}
			return d, nil, nil // back to pending under budget — a sibling (or this worker) re-claims + retries.
		case !errors.Is(rerr, errNotSettled):
			// The requeue's outcome is unknown. A fenced dead-letter that lands proves the requeue did not (the row
			// was still claimed under this claim) and stops the row stranding `claimed`; otherwise it stays unknown.
			// Either way the requeue failure stays in the error chain.
			// Only a CONFIRMED fallback resolves it. A dead-letter that lands proves the requeue did not (the row was
			// still claimed by this claim). A confirmed supersession does too: settleClaim confirms it from this claim's
			// own receipt, which a committed requeue would have closed as requeued in its own transaction. A receipt
			// that says requeued (the requeue committed; its reply was lost) settles nothing: the outcome stays
			// unknown, to be reconciled from the receipt.
			d, ferr, note := deadLetter()
			if ferr == nil {
				return d, nil, errors.Join(fmt.Errorf("requeue failed: %w", rerr), note)
			}
			return DispositionUnknown, errors.Join(rerr, ferr), note
		}
		// budget exhausted → fall through to dead-letter.
	}
	return deadLetter() // poison / drift / unclassified / budget-spent
}

// rollbackUnsettled reports whether a level drive's result says ITS OWN rollback is owed and not durably settled
// (errRollbackUnproven: the marker or the final rollback state was not persisted, or the pass stopped). A node's
// failure (inside an *ExecutionError, e.g. an inline child's unsettled rollback) is that node's outcome, not this
// run's, so it is never read through.
func rollbackUnsettled(err error) bool {
	for err != nil {
		if err == errRollbackUnproven { //nolint:errorlint // the walk is the unwrapping
			return true
		}
		switch e := err.(type) { //nolint:errorlint // the walk is the unwrapping
		case *ExecutionError:
			return false
		case interface{ Unwrap() []error }:
			for _, x := range e.Unwrap() {
				if rollbackUnsettled(x) {
					return true
				}
			}
			return false
		}
		err = errors.Unwrap(err)
	}
	return false
}

// isRetryableInfra reports whether an Execute failure is a TRANSIENT INFRASTRUCTURE fault worth retrying
// (ErrBusy or ErrIO) — as opposed to a poison logic failure (*ExecutionError), a topology drift
// (ErrValidation), or an unknown error. Fail-closed: only ErrBusy/ErrIO are retryable.
//
// POISON TAKES PRECEDENCE (load-bearing): an *ExecutionError is checked FIRST and is NEVER retryable, even
// if a failed node's cause wraps ErrIO/ErrBusy. ExecutionError.Unwrap() exposes per-node causes to
// errors.Is, so a node failing with an IO-flavored cause would otherwise LOOK retryable — but a node's
// action failing is POISON (re-running the same DAG on the same input re-fails). Pool-level retry is for
// infra faults OUTSIDE node logic (the checkpoint store write, the claim txn), which surface as a BARE
// ErrBusy/ErrIO, not wrapped in an *ExecutionError.
func isRetryableInfra(err error) bool {
	if errors.Is(err, ErrCorruptData) {
		return false // corruption is never retried, whatever else failed with it
	}
	var execErr *ExecutionError
	if errors.As(err, &execErr) {
		return false // poison — a node's logic failed; do not retry regardless of the node's cause.
	}
	return errors.Is(err, ErrBusy) || errors.Is(err, ErrIO)
}

// seedInput decodes item.Input (a JSON object) into KV Sets on data. A non-object / malformed payload
// is an error (a terminal failure, surfaced by RunNext), never a panic — the input is untrusted data.
//
// FIDELITY (review ph81-F4): the node reads the CODEC-RELOADED value (Execute Loads the seed through the
// store's typed columns), NOT the in-memory decode. So the round trip is SCALAR-faithful only: a JSON
// string→string, number→float64, bool→bool. A nested object/array → a JSON STRING (the store's kvString
// fallback), and JSON null → the string "null". A caller passing structured input should expect the
// node to Get a JSON string / a float64, not a map/slice/int — flatten to scalars or decode the string.
func seedInput(data *WorkflowData, input []byte) error {
	kv, err := decodeInputObject(input)
	if err != nil {
		return err
	}
	for k, v := range kv {
		data.Set(k, v)
	}
	return nil
}

// decodeInputObject decodes queued input as a JSON object. A top-level JSON null decodes to a nil map without error
// (the level path's long-standing behaviour: empty input); the ready seed refuses it (seedQueued).
func decodeInputObject(input []byte) (map[string]interface{}, error) {
	var kv map[string]interface{}
	if err := json.Unmarshal(input, &kv); err != nil {
		return nil, fmt.Errorf("%w: input is not a JSON object: %w", ErrValidation, err)
	}
	return kv, nil
}

// leaseHeartbeatIntervalForTest overrides the lease heartbeat period (0 = leaseTTL/3). Tests only. Read only by
// runNext on the caller's goroutine and passed to leaseHeartbeat by value (see cancelPollIntervalForTest).
var leaseHeartbeatIntervalForTest time.Duration

// leaseHeartbeat renews workflowID's lease under token every leaseTTL/3 until `done` closes (the drive returned)
// or the lease is lost. It deliberately does NOT stop when runCtx is cancelled (M26 review): an operator cancel
// cancels runCtx, but saga compensation then runs on its own context and can outlive it — stopping here let the
// lease lapse mid-rollback and another worker reclaim a run that was still compensating. cancel stops the drive
// on a lost lease.
// ErrFencedOut (a re-claim superseded us) cancels the drive; any other renew error (e.g. ErrBusy) is transient
// and retried on the next tick while the lease is still live.
func leaseHeartbeat(cancel context.CancelFunc, done <-chan struct{}, store *SQLiteStore, workflowID string, token FencingToken, interval time.Duration) {
	if interval <= 0 {
		interval = store.leaseTTL / 3
	}
	if interval <= 0 || token == 0 {
		return // no lease to keep (non-claimed drive)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			select {
			case <-done: // the drive returned while a tick was pending: never renew after it
				return
			default:
			}
			if err := store.Renew(workflowID, token); errors.Is(err, ErrFencedOut) {
				cancel() // lost ownership → stop driving; the successor owns the row.
				return
			}
		}
	}
}

// mustFinishRollback reports whether a cancel-requested run must still be driven because its journal is
// mid-rollback. An unreadable journal flag counts as "must drive": a lost cancel is recoverable, skipped
// compensation is not.
func (s *SQLiteStore) mustFinishRollback(ctx context.Context, workflowID string) bool {
	rb, err := rollingBack(ctx, s.db, workflowID)
	return err != nil || rb
}

// dispatchFirstReady binds an unmanaged run whose definition is a ready graph to the queue under its claim (its first
// ready dispatch, M26 R3d-2c), then drives it. A run that already has journal progress is not adopted: it is left
// claimed (ErrValidation), recoverable by a worker running its old definition — an unfinished level rollback
// included. A claim lost meanwhile learns only whether it was superseded (a successor may have bound the run since);
// a bind whose outcome is unknown seeds and drives nothing and reports the settlement as unknown.
func dispatchFirstReady(ctx context.Context, store *SQLiteStore, reg *Registry, res DispatchResult, item WorkItem,
	claim claimRef, maxAttempts int, dag *DAG) (DispatchResult, error) {
	err := claim.guard.handoff(func() error { return store.bindReadyForDispatch(item.WorkflowID, claim) })
	switch {
	case err == nil:
		if h := readyBoundHookForTest; h != nil {
			h()
		}
		return driveReadyDispatch(ctx, store, reg, res, item, claim, maxAttempts, dag)
	case errors.Is(err, ErrValidation):
		d, serr := store.settleClaim(item.WorkflowID, claim, DispositionLeftClaimed, 0, false)
		return settled(res, d, serr, fmt.Errorf("run %q cannot become a queued ready run: %w", item.WorkflowID, err), nil)
	case errors.Is(err, ErrFencedOut):
		d, perr := store.settleReadyClaim(item.WorkflowID, claim, readySettle{probe: true}, false)
		if errors.Is(perr, errClaimStillCurrent) {
			perr = fmt.Errorf("%w: %q: the bind could not confirm its claim", errQueueUnsettled, item.WorkflowID)
		}
		if perr == nil {
			readyDispatchMetrics(store, d)
		}
		return settled(res, d, perr, fmt.Errorf("bind %q: %w", item.WorkflowID, err), nil)
	default:
		return settled(res, DispositionUnknown, fmt.Errorf("%w: bind %q: %w", errQueueUnsettled, item.WorkflowID, err), nil, nil)
	}
}

// readyBoundHookForTest (tests only) runs after a first ready dispatch's bind is confirmed, before its drive.
var readyBoundHookForTest func()

// dispatchFirstDurable binds a top-level queued run whose graph has durable nodes to the queue and its attempt ledger
// under its claim, with its input as the seed, then drives it (M26 R4d-3). Bad input or a preflight failure
// fails the unmanaged run. A bind refusal leaves the claim in place. Loss allows only a probe, and an
// unknown bind outcome drives nothing.
func dispatchFirstDurable(ctx context.Context, store *SQLiteStore, reg *Registry, res DispatchResult, item WorkItem,
	claim claimRef, maxAttempts int, dag *DAG) (DispatchResult, error) {
	err := claim.guard.handoff(func() error { return prepareQueuedDurable(store, dag, item.WorkflowID, claim, item.Input) })
	switch {
	case err == nil:
		return driveReadyDispatch(ctx, store, reg, res, item, claim, maxAttempts, dag)
	case errors.Is(err, errBadQueuedInput), errors.Is(err, errBadQueuedDefinition):
		return failClaimedItem(store, res, claim, item, err)
	case errors.Is(err, ErrFencedOut):
		d, perr := store.settleReadyClaim(item.WorkflowID, claim, readySettle{probe: true}, false)
		if errors.Is(perr, errClaimStillCurrent) {
			perr = fmt.Errorf("%w: %q: the bind could not confirm its claim", errQueueUnsettled, item.WorkflowID)
		}
		if perr == nil {
			readyDispatchMetrics(store, d)
		}
		return settled(res, d, perr, fmt.Errorf("bind %q: %w", item.WorkflowID, err), nil)
	case errors.Is(err, ErrValidation), errors.Is(err, ErrDefinitionChanged), errors.Is(err, ErrAttemptRunBound),
		errors.Is(err, ErrDAGNotBuilt), errors.Is(err, ErrCorruptData):
		d, serr := store.settleClaim(item.WorkflowID, claim, DispositionLeftClaimed, 0, false) // nothing executed
		return settled(res, d, serr, fmt.Errorf("run %q cannot become a queued durable run: %w", item.WorkflowID, err), nil)
	default:
		return settled(res, DispositionUnknown, fmt.Errorf("%w: bind %q: %w", errQueueUnsettled, item.WorkflowID, err), nil, nil)
	}
}

// dispatchReady dispatches a claimed queued ready run (M26 R3d-2c): it builds the run's definition and drives it. A
// definition that cannot be built — an unregistered type, a failed factory, a nil graph, a graph that is not a ready
// graph — runs nothing: the ready table decides from the durable facts (readyUnavailable).
func dispatchReady(ctx context.Context, store *SQLiteStore, reg *Registry, res DispatchResult, item WorkItem,
	claim claimRef, maxAttempts int) (DispatchResult, error) {
	entry, ok := reg.lookup(item.Type)
	if !ok {
		return settleReadyUnavailable(store, res, item, claim, maxAttempts,
			fmt.Errorf("%w: claimed type %q is not registered", ErrValidation, item.Type))
	}
	dag, ferr := entry.build(item.Input)
	// M26 R4d-3: a queued durable run (its retry row) runs only a definition with durable nodes, and only it does.
	retryRow, rerr := store.queuedRetryRow(item.WorkflowID)
	if rerr != nil {
		return settled(res, DispositionUnknown, fmt.Errorf("%w: %q: %w", errQueueUnsettled, item.WorkflowID, rerr), nil, nil)
	}
	switch {
	case ferr != nil:
		return settleReadyUnavailable(store, res, item, claim, maxAttempts,
			fmt.Errorf("%w: factory for type %q failed: %w", ErrValidation, item.Type, ferr))
	case dag == nil:
		return settleReadyUnavailable(store, res, item, claim, maxAttempts,
			fmt.Errorf("%w: factory for type %q returned a nil DAG", ErrValidation, item.Type))
	case item.childVersion != "" && dag.DefinitionVersion() != item.childVersion:
		// M26 R3d-2d: a pinned child whose registry builds another version runs nothing (whatever its mode).
		return settleReadyUnavailable(store, res, item, claim, maxAttempts, &ChildVersionMismatchError{ChildID: item.WorkflowID,
			Type: item.Type, Expected: item.childVersion, Actual: dag.DefinitionVersion()})
	case retryRow && (refuseDurableRetry(dag) == nil || item.ParentID != ""):
		// M26 R4d-3: a queued durable run whose factory no longer builds durable nodes (or a child, which cannot be
		// one) runs nothing: the ready table decides, never the ordinary path.
		return settleReadyUnavailable(store, res, item, claim, maxAttempts,
			fmt.Errorf("%w: queued durable run %q: %w", ErrValidation, item.WorkflowID, errDurableRetryUnavailable))
	case !retryRow && refuseDurableRetry(dag) != nil:
		// M26 R4a: a managed run whose factory now builds durable retries runs nothing: the ready table decides.
		return settleReadyUnavailable(store, res, item, claim, maxAttempts,
			fmt.Errorf("queued ready run %q: %w", item.WorkflowID, refuseDurableRetry(dag)))
	case dag.mode != DurableReadyNodes || !dag.built:
		return settleReadyUnavailable(store, res, item, claim, maxAttempts,
			fmt.Errorf("%w: factory for type %q did not build a DurableReadyNodes graph for queued ready run %q",
				ErrValidation, item.Type, item.WorkflowID))
	}
	return driveReadyDispatch(ctx, store, reg, res, item, claim, maxAttempts, dag)
}

// settleReadyUnavailable settles a queued ready run that has no runnable definition, without running anything.
func settleReadyUnavailable(store *SQLiteStore, res DispatchResult, item WorkItem, claim claimRef, maxAttempts int,
	cause error) (DispatchResult, error) {
	claim.guard.pauseRenewal()
	d, err := store.settleReadyClaim(item.WorkflowID, claim, readySettle{outcome: readyUnavailable, maxAttempts: maxAttempts}, false)
	if errors.Is(err, ErrFencedOut) {
		d, err = store.settleReadyClaim(item.WorkflowID, claim, readySettle{probe: true}, false)
		if errors.Is(err, errClaimStillCurrent) {
			err = fmt.Errorf("%w: %q: the claim could not be confirmed", errQueueUnsettled, item.WorkflowID)
		}
	}
	readyDispatchMetrics(store, d)
	return settled(res, d, err, cause, notifyReadyParent(store, item, d, err))
}

// driveReadyDispatch drives a bound queued ready run under its claim with the dispatch context (registry, nesting
// depth, the run's scheduled slot) and maps the drive's settlement onto the dispatch result.
func driveReadyDispatch(ctx context.Context, store *SQLiteStore, reg *Registry, res DispatchResult, item WorkItem,
	claim claimRef, maxAttempts int, dag *DAG) (DispatchResult, error) {
	w := &Workflow{dag: dag, WorkflowID: item.WorkflowID, Store: store, registry: reg}
	dctx := withDepthSeed(ctx, item.Depth)
	if item.slot != nil {
		dctx = offerScheduledSlot(dctx, w, item.slot)
	}
	qres, serr := w.driveQueuedWith(dctx, store, claim, maxAttempts, item.Input)
	res.Executed = qres.Executed
	readyDispatchMetrics(store, qres.Disposition)
	return settled(res, qres.Disposition, serr, qres.Err, notifyReadyParent(store, item, qres.Disposition, serr))
}

// notifyReadyParent is the one wake tail of a queued ready child (M26 R3d-2d): only a settlement this claim
// confirmed as terminal (Done, Failed, Cancelled) sends the best-effort completion signal to the parent. A hold,
// park, retry or shutdown is not terminal; an Unknown settlement and a superseded claim (even one whose successor
// finished) send nothing. The signal is a hint: the parked parent re-reads the child's queue state whenever it is
// re-driven. Its failure is ErrParentNotification, joined to the result; the disposition stands.
func notifyReadyParent(store *SQLiteStore, item WorkItem, d Disposition, settleErr error) error {
	if item.ParentID == "" || settleErr != nil {
		return nil
	}
	switch d {
	case DispositionDone, DispositionFailed, DispositionCancelled:
		return deliverSubWorkflowCompletion(store, item)
	}
	return nil
}

// readyDispatchMetrics counts a ready settlement like the level ladder counts its own (nil-safe).
func readyDispatchMetrics(store *SQLiteStore, d Disposition) {
	switch d {
	case DispositionRequeued:
		store.metrics.incRetriesAttempted()
	case DispositionFailed:
		store.metrics.incDeadLetters()
	case DispositionSuperseded:
		store.metrics.incSupersededAborts()
	}
}
