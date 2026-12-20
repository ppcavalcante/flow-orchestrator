# Changelog

All notable changes to Flow Orchestrator will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

**M24 — deliberate pre-1.0 surface work (NOT a 1.0 commitment).** Landing the breaking decisions that
must be settled before any frozen 1.0, letting them soak across alphas; 1.0 is a later ratification.

**Changed:**
- **A finished durable run is retired** (M26 R4b-3b). When a run with a durable node finishes (success, a halt, or a
  finished rollback), its final write retires it. Raw direct drives then return `ErrAttemptRunBound` instead of `nil`,
  because a finished durable run may have failed. Start new work under a fresh ID; the journal, `AttemptSummary`,
  `AttemptEvents` and resolution replay stay readable. `DeliverSignal` refuses a retired run. `DeliverAndResume` of
  a durable graph binds first and writes the mailbox only for that exact binding.
- **`DurableReadyNodes` compensations are isolated** (M26 R3d-2b). Each compensation attempt — each retry too — runs
  on its own copy of the workflow state, and what it writes there (data keys, outputs, waits, any node's status) is
  discarded; only the engine records the node as `Compensated` or `CompensationFailed`, as ready mode already did for
  actions. Before, a ready-mode compensation could change another node's status and so skip that node's undo.
  Likewise, a definition migration's output is copied once the hook returns: a hook that keeps the `*WorkflowData`
  it was given can no longer reach the state the drive runs. `LevelExecution` is unchanged.

**Fixed:**
- **SQLite connection settings hold on every connection** (M26). `NewSQLiteStore` configured `busy_timeout`,
  `synchronous` and `fullfsync` only on its first connection; one the pool opened later (after a driver error) ran at
  SQLite's defaults — on darwin without `fullfsync`, so without the power-loss guarantee. The settings now apply to
  every connection. A path may still carry SQLite URI options, but a `_pragma` option is refused (`ErrValidation`), as
  is a `_txlock` other than `immediate` with `WithMultiProcess`; an empty path remains a temporary database.
- **`WorkflowData.Clone` keeps a nested nil map or slice nil** (M26 R3d-2b). It used to copy one as an empty
  collection, so a value holding a JSON null came back from a copy (and from an `InMemoryStore` snapshot) as `{}` or
  `[]`. Empty collections are still copied as empty.

**Added:**
- **Prepared drives support durable node retries on single-process SQLite.**
  `DriveStatus` reports `NextWake` and `Indeterminate`. Use `RequestDriveAttemptResolution`
  for a prepared reference. The [direct-drive guide](docs/guides/direct-drive.md#durable-node-retries)
  covers the one-way writer upgrade, cancellation and recovery.
- **Opt-in SQLite family retention** (M26 R7). After a one-way offline cutover and clock
  attestation, use `PruneTerminal` and `ExpireReceipts` for separate bounded maintenance
  passes. The minimum replay window is 24 hours. Retired IDs stay unavailable.
  Opted-in stores run extra per-write guards; local measurements could not isolate their cost. See the
  [retention guide](docs/guides/retention.md)
  for the drain procedure, clock recovery, measurement limits and retained data.
- **Durable cancellation for unqueued SQLite workflows** (M26 R5b). Use `SQLiteStore.PrepareDrive`
  and `Workflow.ExecuteDrive` with a `DurableReadyNodes` graph. `RequestCancel` records the first
  reason and `DriveStatus` reports settlement, drain and uncertainty about earlier owners.
  The first preparation adds row triggers
  that affect every write to the guarded engine tables on that store, including claims, heartbeat
  renewals, queue and signal writes. Only delta checkpoints were measured. A local arm64 interleaved
  A/B run of `BenchmarkSQLiteDeepDurable_Delta/delta-batched-wal/depth=1000` took 345 ms before
  preparation and 420 ms after (about 20% longer).
  See [Cancelling a direct workflow](docs/guides/direct-drive.md) before upgrading.
- **Opt-in lease heartbeat for long actions** (M26 R5a). On a `WithMultiProcess()` SQLite store,
  `WithLeaseHeartbeat(0)` renews every third of the lease duration and adds a monotonic cutoff to
  dispatch and direct drives using `WithMultiProcessLocker`. Loss of ownership or an unconfirmed
  renewal at the cutoff cancels the drive and stops new admissions and owner writes. An admitted
  action or authorized commit can still finish. Omit the option to keep existing behavior.
  See [Long actions and lease renewal](docs/guides/dispatch.md#long-actions-and-lease-renewal).
- **Durable node retries run from the queue** (M26 R4d). Top-level `DurableReadyNodes` runs with
  `WithDurableRetry` require a `*SQLiteStore` opened with `WithMultiProcess()`. A parked run releases its
  slot and lease until a retry, timer or external poll is due, a cancellation is recorded or a resolution
  request is pending. Reclaim respects host binding, type registration and caps. `RunSpecific` and
  `RunSpecificForHost` report `ErrRunNotDue` for matching parked runs awaiting a wake. Node budgets survive
  reclaims. A new handle starts its own monotonic deadline, so a clock regression can extend a wait.
  **Upgrade all workers before enqueueing durable graphs.** Older engines that check features and lack
  `attempt_queue.v1` refuse to reopen the store once the first queued durable binding records it.
  See `docs/guides/durable-retries.md`.
- **Durable node retries run on direct drives** (M26 R4b). A `DurableReadyNodes` graph with `WithDurableRetry` nodes
  now runs on a single-process `*SQLiteStore` through `Execute`, `ExecuteResumable`, `Tick` and `DeliverAndResume`.
  Each attempt is recorded before its action runs, and its outcome commits with the node's transition. Siblings
  can proceed during backoff. The run parks when only waits remain. A lost attempt consumes its number. On forward
  recovery the node retries with remaining budget or waits for resolution on the last attempt
  (`*IndeterminateError`, `ErrAttemptIndeterminate`). Keep external effect keys stable across attempts.
  Queued children and direct multi-process drives still refuse such graphs. See
  `docs/guides/durable-retries.md`, which includes the host loop.
- **Time repair with `Workflow.RepairDeferred` and a durable `Tick`** (M26 R4b-3c). If the wall clock reads
  before the retry decision, reconciliation can rebase a future retry once per attempt (a `Rebased` event).
  Each store handle keeps a monotonic deadline. `RepairDeferred` also reconciles open reservations and pending
  resolution requests without invoking actions or compensations. A durable `Tick` validates the run's binding before
  reporting that nothing is due. It fires on a due retry, a pending resolution request or a due timer.
- **`SQLiteStore.RequestAttemptResolution`** (M26 R4b-3d). It records a host's `ResolveFailed` decision about an
  attempt whose outcome is unknown, idempotent by key (`ResolutionRecord`; a different key or decision is
  `ErrConflict`). The next drive applies it in the same transaction as the rest of its reconciliation. A stop that
  committed first supersedes it.
- **Compensation retries run** (M26 R4b-3a). `WithCompensationRetries` applies to every `DurableReadyNodes` graph,
  queued ones included. A durable node's compensation without it is tried once.
- **Durable retry options and the attempt ledger's storage** (M26 R4a). `NodeBuilder.WithDurableRetry`
  takes a `DurableRetryPolicy` (attempt budget, bounded exponential backoff with jitter, an optional `Classify`, and a
  `PolicyVersion`), and `WithCompensationRetries` sets a compensation's retry count. Both are `DurableReadyNodes` only,
  validated at `Build`, and part of the definition identity (a graph without them keeps its digest). A durable node
  cannot also use a positive `WithRetries` count or a `RetryableAction`, nor be a wait, a control-flow node, a fan-out or a
  sub-workflow. A new queued child with durable forward retries is refused before enqueue. An unmarked queued child
  with that option is left claimed without running. A managed run whose factory changes to this definition follows
  its unavailable-definition settlement rules. On `SQLiteStore`, the ledger records per-node attempt state and
  an append-only attempt history. The readers `AttemptSummary`, `AttemptEvents` (paged, reporting removed history as `Truncated`) and `AttemptRuns` (the
  active direct runs a host drives after a restart) are available. On a ledger-bound ID the engine refuses other drives,
  public saves and checkpoints, deletion before retirement, generic claims and ordinary combined delivery.
  Quiesce older writers before binding. Journal triggers cannot prevent an old worker from invoking actions.
  Upgrade all workers before enqueueing compensation-only policies. Inside a durable action, `CurrentAttempt(ctx)`
  reports the attempt number and the attempts left.
- **Formal models of queued ready-run settlement** (M26 R3e-2). `specs/M26ReadyQueue.tla` checks the settlement
  table against adversarial drive outcomes and forged proofs, with two workers, takeovers, holds, the proving save
  and its confirmation, probes and the cancellation redirect. Its invariants: cancellation beats success, a halt is
  final, every terminal state has its cause, compensable work is never abandoned, a rollback settles only with a
  valid proof from its own claim, the row and receipt match each settlement, stale claims never write, no forward
  work after the marker, callers report only their own transition, and holds free their slot.
  `specs/M26ReadyParent.tla` checks that a parent completes only with its own Done child's final result.
  Eighteen seeded breaks and nine witnesses run in CI.
- **Formal model of durable ready-node execution** (M26 R3e-1). A new TLA+ module, `specs/M26ReadyNodes.tla`, with
  eight graph fixtures. Fourteen configurations check sixteen invariants. These include: no publication of an
  in-flight status or data write; no launch after a durable halt; launch only on durable prerequisites; bounded
  concurrency; no second run of a confirmed completion; acknowledgement only after confirmation; compensation only
  for a durable genuine failure under a confirmed marker, in reverse dependency order, with an honest saved
  outcome; and executed-dependency closure. The model covers process kills during and between drives, power loss
  of an unsynced tail, failed syncs (the final checkpoint's included), and strict, batched and deferred stores.
  Fourteen seeded breaks and fifteen reachability witnesses run in CI (`scripts/formal/run_tlc.sh`). The existing
  models and their invariants are unchanged. The SIGKILL test now kills the process only after B and C are both
  committed.
- **Queued ready children** (M26 R3d-2d). A level parent's `AddSubWorkflowQueued` child whose type builds a
  `DurableReadyNodes` graph is now enqueued as a queued ready child, bound in the same transaction as its enqueue (a
  child id that already has a journal is refused and the enqueue rolls back), and run by queue dispatch like a ready
  run. The parent's verdict is the child's queue state, read before its journal: it parks while the child is pending
  or claimed (a held child included), fails when it fails or is cancelled, and reads its result only once it is done.
  A re-polled parent identifies an existing ready child from its durable row — type, pin, exact input bytes, parent
  address — without the child's factory, so a factory outage that holds the child does not fail the parent. A pinned
  child whose registry builds another version runs nothing (`*ChildVersionMismatchError`): it fails, is cancelled or
  is held as the ready table decides. The completion signal, sent only after a confirmed terminal settlement, is a
  hint; a parked parent re-reads the child when it is re-driven (a queued parent when its lease lapses, a directly
  executed one when its host re-drives it). A ready **parent** still cannot declare
  `AddSubWorkflowQueued`, inline and parked children still refuse a ready graph, and a child enqueued without the
  bind (the public `EnqueueSubWorkflow`, or before this version) is still left claimed when its factory builds a
  ready graph (a compatible level factory still runs it). A parent refuses an existing child row with another parent
  address, and — for a ready declaration — other input bytes. Parent workers must run this
  version before ready children are relied on: an older worker that claims the parent rebuilds the child.
- **Queue dispatch runs `DurableReadyNodes` graphs** (M26 R3d-2c). `RunNext`, `RunNextResult`, the pool and the
  runs scheduled fires enqueue now bind an ordinary or scheduled ready run to the queue under its first eligible
  claim, seed its input and drive it. A run that already has journal progress is not adopted: it is left claimed,
  with an error, for a worker running its old definition. Ready input must be a JSON object: a top-level `null` and
  top-level keys starting with `__` (reserved for the engine) are refused. Once bound, the run requires a compatible
  ready definition; a missing registration leaves it for a registered worker. If construction fails, a committed halt
  or rollback keeps precedence, and a pending cancellation can settle without a definition when no journal exists. A
  cancellation with a journal, an outstanding rollback, or compensable work that prevents abandonment can require a
  **hold**: the run keeps its business key, frees its running slot, and permits a cap-checked reclaim after its lease
  expires. Shutdown and an unconfirmed rollback can also leave a run claimed while it keeps a running slot. The drive
  renews its lease while it runs; cancellation is polled during forward execution and decided at settlement, so a node
  can launch before the drive observes a request. Queued ready **children** followed in R3d-2d (above). Retries, dead letters and superseded aborts are counted as for level runs — including a claim whose run a
  successor bound to the queue meanwhile, which now reports `DispositionSuperseded` instead of an unknown settlement.
- **The queue drive of a ready run** (M26 R3d-2b, internal; dispatch reaches it since R3d-2c). A managed run's drive enters
  in one of two validated modes — forward, or cancellation-only (which never launches a node and confirms its
  cancellation marker before any compensation) — after checking the journal against the run's sticky facts. Every
  attempt of user code, forward or compensation, is admitted under the exact open claim immediately before it runs;
  a lost or unverifiable claim latches, and nothing more runs or is written. A rollback settles only with proof: the
  claim's own final save, committed, synced and followed by a confirmed admission; a compensation the rollback deadline
  overtook before its admission records nothing, and the run stays recoverable. A stopped pass saves nothing of its
  level, so an undo that already succeeded there runs again on recovery (compensations must be idempotent), and a
  sibling that keeps outliving the deadline makes the run recover repeatedly: once dispatch is enabled, monitor runs
  that are left claimed again and again. The drive's result is tagged where
  the engine produces it and settled through the R3d-2a table, with one redirected cancellation pass at most.
  Dispatch reaches it since R3d-2c (above).
- **Storage guards for queued ready runs, and `ErrReadyRunManaged`** (M26 R3d-2a). A `DurableReadyNodes` run driven
  by the work queue will be *managed*: its queue row, lease and journal change only through the queue drive holding
  its exact current claim, and its terminal disposition is decided inside the settlement transaction from its durable
  state — a committed hard halt beats a later cancel, a cancel committed before a success or park redirects that
  drive to the cancellation, a rollback in progress settles only with proof that its final save is durable, and work
  with a committed compensable completion is never abandoned (dead-lettered) while it still owes compensation. This
  step landed the guards only; R3d-2c (above) makes dispatched ready runs managed.
  - Every public writer of a managed run — `MarkDone`, `MarkFailed`, `MarkForRetry`, `CancelPending`, `Claim`,
    `Renew`, `Release`, `AckSignals`, `Delete` (while the run is pending or claimed; a finished run may be deleted),
    `Save`/`SaveCheckpoint`/`SaveDeltaCheckpoint`, and `Execute`/`ExecuteResumable`/`Tick`/`DeliverAndResume` of its
    workflow id, also through a store that embeds a `*SQLiteStore` — returns an error matching `ErrReadyRunManaged`
    (which wraps `ErrValidation`) and writes nothing. A drive is refused before any action runs, including when the
    run is bound while the drive is starting. On the SQLite store, if the run is already managed when `DeliverAndResume`
    writes the signal, the delivery is refused and the mailbox kept; if the delivery commits before the run becomes
    managed, that delivery stands (a same-id signal replaced included) even though the resume is then refused. Through
    a store that embeds a `*SQLiteStore`, a run bound between the check and that store's own delivery likewise keeps
    the delivered signal for its queue drive.
    `CancelRunning` and `DeliverSignal` stay available (they record intent and input; the queue drive acts on them),
    as do reads. `ClaimNext` and
    friends skip a managed run; `ClaimSpecific`/`ClaimSpecificForHost` refuse it with a `*RunRefusedError` whose reason
    is `ErrReadyRunManaged`.
  - SQLite triggers enforce the same rules for any other writer, including a connection of an older engine binary
    that is already open: its claim, reclaim, settlement, park, cancel shortcut, lease refresh, release or delete of
    a managed run aborts. The first managed run enables the `ready_queue.v1` engine feature, so an older M26 binary
    refuses to open the store. **Upgrade:** drain or upgrade every worker before running queued ready workflows, and
    stop direct (non-queue) writers of the workflow ids you will queue as ready runs.
  - `QueuedSubmission` (`InspectSubmission`, `ListSubmissions`) gains `ReadyManaged`, `HasCompensableCompletion`,
    `HardHalted`, `RollingBack` and `RollbackTrigger`: stored facts, not verdicts.
- **`Workflow.ExecuteResumable` and `ErrInterrupted` — a host interruption is not a cancellation** (M26 R3d). For a
  `DurableReadyNodes` workflow, the end of the caller's context (a shutdown or a deadline) stops new launches and
  asks the running nodes to stop; what completes is committed and synced as usual, a node stopped by the request
  goes back to `Pending` (a waiting node keeps its wait), and the call returns an error matching `ErrInterrupted`,
  the context's error and its cause only once that state is checkpointed, synced and still owned by the drive (a
  lost claim is `ErrFencedOut`). Nothing is compensated and no rollback starts, so a saga resumes forward. A node's
  own timeout, or any error that is not a cancellation, is a failure, and a failure committed before or during the
  drain takes precedence; a run whose rollback already started only resumes it. The call reports an interruption
  only when work was kept from running (a stopped node, a ready node not reached, a wait whose wake was not
  checked); otherwise it reports the run's outcome (`ErrSuspended` when only waits remain). When an action, a
  migration or a compensation returns the interruption of a drive it started itself, the result keeps that error
  (text, `errors.Is`/`errors.As` for every other target) but does not match `ErrInterrupted`. A node's timeout is
  its own: a deadline inherited from an enclosing drive interrupts this one instead of failing the node. Resume with the same workflow id: committed nodes never run
  again, an interrupted action may (actions must be idempotent). Only the drive `ExecuteResumable` starts has these
  semantics (a workflow an action drives inside it keeps its own entry point's), and a level graph is refused with
  `ErrValidation` before anything is acquired: `Execute` keeps its caller-cancel behaviour.
- **Ready-node executor — a `DurableReadyNodes` graph now runs as a `Workflow` drive (`Execute`, `Tick`,
  `DeliverAndResume`); `ErrUndeclaredWrite`** (M26 R3c). Each node launches as soon as its dependencies' results are
  durable: it runs on its own copy of the committed state (a fresh copy per retry), and its status, output, declared
  data keys and wait are committed in one checkpoint of its own and synced before any dependent launches or its
  consumed signals are acknowledged. A restart therefore never re-runs a node whose completion was confirmed, and
  re-runs one that had not committed (proven with a killed process). Values are frozen at the node's return in the
  representation every store gives after a reload (strings, bools and finite floats as they are, integers and
  integral floats as `int64`, other values as JSON text, `nil` as `"null"`; NaN, infinities, invalid UTF-8 and
  values the encoder cannot represent fail the node, and a ready graph's node names and write keys must be valid
  UTF-8), so a
  successor reads the same value with or without a restart and a reference the action kept cannot change it. Only
  the engine's signal consumers see the mailbox; a choice's predicates run on a sealed copy (any write fails the
  choice) and the engine bypasses the untaken targets; a rollback marker disarms the run's timers; the keys a
  signal consumer writes are checked against every other writer before the drive
  claims anything. A
  write outside the node's write set (`WritesKeys`), or to another node's state, fails the node with
  `ErrUndeclaredWrite` and discards its result; a failed attempt, tolerated or not, publishes nothing. A
  success-only dependency of a tolerated failure is skipped; an ordinary one runs. The first failure that is not
  tolerated halts the run in its own checkpoint (with a saga's rollback marker): nothing new launches, every node
  that will not run is skipped, running siblings are cancelled (one that still completes is committed), and a
  resumed drive returns the failure without running anything; a saga compensates the completions that were committed, and its
  recovered cause lists only non-tolerated failures. An action whose completion was not committed runs again when
  the run resumes forward (actions must be idempotent); a durable halt stops that replay and a rollback compensates
  only recorded completions, so an effect never recorded under a halt or rollback must be reconciled outside the
  engine. A store fault — a failed checkpoint, sync,
  signal-mailbox read, or a lost claim at acknowledgement — stops the drive without recording a failure or
  compensating. Cancelling the drive's context commits what finished, leaves the rest to run again and, for a saga,
  rolls back once its rollback marker is confirmed (an unconfirmed marker is a store fault, resumed next drive).
  Writes are checked on every attempt, failed ones included. A deferring store
  (FlatBuffers group commit, any `Syncer`) is synced before the drive loads. A ready drive needs a `Checkpointer`
  store (and a `SignalStore` when it waits for signals) and, on a multi-process SQLite store, a claim (the
  `*SQLiteStore` itself as `Workflow.Store`, with a claim locker); each is refused with `ErrValidation` before a
  claim is taken. A bare `DAG.Execute` and sub-workflow children still refuse a ready graph (a queued child is
  left claimed); queue dispatch runs one since R3d-2c (above).
- **Ready-node execution mode, construction only — `ExecutionMode` (`LevelExecution`, `DurableReadyNodes`),
  `WorkflowBuilder.WithExecutionMode`, `NodeBuilder.DependsOnSuccess`, `NodeBuilder.WritesKeys`,
  `MergeBuilder.WritesKeys`** (M26 R3b, requested by a downstream consumer). A `DurableReadyNodes` graph declares
  success-only edges and per-node write sets, and Build validates it: an unknown mode, a ready-only declaration on a
  level graph, a dependency of both kinds, fan-out and every sub-workflow form, a merge join action without a write
  set, a success-only edge touching a choice/merge construct, two nodes consuming one signal, an empty or
  engine-reserved write key, and overlapping write sets of nodes that may run concurrently all fail Build. A ready
  graph's choice and merge actions are frozen at Build (a retained builder cannot change them), and its definition
  identity binds the mode, each node's edges by kind (merge tails apart from ordering dependencies), each choice's
  ordered routing and each write set; a ready graph always uses the versioned identity. Level graphs, their
  identities and their builders are unchanged. At R3b, `DAG.Execute`, `Workflow.Execute`, `Tick` and
  `DeliverAndResume` refused it with `ErrValidation` before touching the store (R3c, above, runs it as a `Workflow`
  drive; a bare `DAG.Execute` still refuses). Dispatch builds the graph only after claiming the item, so it
  refused there (R3d-2c and R3d-2d, above, run it; an unmarked queued child is still refused this way), before any seed or action, and
  leaves the item claimed (`DispositionLeftClaimed`, nothing executed,
  no terminal write, no parent wake): a worker that can run it reclaims it when the lease lapses, its journal (an
  unfinished rollback included) intact. A ready graph cannot be an inline or parked sub-workflow child, and a
  queued child whose type builds a ready graph is not enqueued (an existing child keeps its verdict). A ready
  graph's edge budget counts its final edges, the choice-to-merge edge Build adds included.
- **Durable slot decisions and host-side schedule planning — `ScheduleSpec.Digest`/`InitialState`/`Plan`,
  `ScheduleState`, `SlotPlan`, `SQLiteStore.ScheduleState`/`SlotDecisions`, `SlotDecision`/`SlotReason`,
  `ScheduledSlot`, `WithScheduleErrorHandler`** (M26 R2, requested by a downstream consumer). Every due slot
  records one immutable decision (created, joined, skipped by cap, held by cap — recorded once, and followed by
  created when the cap drains — duplicate, paused invalid) in
  the transaction that advances the schedule, with a per-id sequence that is never reused; decisions outlive
  the schedule. A host can plan slots with the engine's own calculator (no store) and apply them
  conditionally on the generation and revision it read. A schedule id gets a new **generation** on every
  registration after a delete, and a revision that every write increments. Each drive of a scheduled run —
  the first and every reclaim — gets its created decision from `ScheduledSlot(ctx)`, resolved in the claim
  transaction; nothing else does. The poller's per-schedule errors reach `WithScheduleErrorHandler`.
  Interval arithmetic covers the whole int64-nanosecond range without overflow. **Behaviour changes:** the
  first M26 poller scan or the first `CreateSchedule` that creates a schedule cuts the store over
  (`schedule_decisions.v1`): every schedule is hidden from pre-M26 pollers, and older binaries can no longer
  create, pause, resume or fire schedules (also one they scanned before the cutover), claim scheduled runs, or
  end another worker's claim of a scheduled run with an unfenced settlement (they can still delete schedules
  and run unscheduled work) — run M26 pollers first. After the cutover an older binary also cannot write the
  lease of a legacy workflow literally named `schedule:<id>` while schedule `<id>` exists (such a write is
  indistinguishable from a stale poller's fire). Before the cutover, an older binary's change to a row that a
  `ScheduleState` read already backfilled still bumps its revision. A run of generation 2 or later is named
  `sched:<id>:<slot>:g<gen>` (generation 1 keeps `sched:<id>:<slot>`). A `CreateSchedule` row is stored
  hidden (`paused=2`) like a keyed one. Schedule constructors refuse anchors outside the int64-nanosecond
  range (1677-09-21 to 2262-04-11 UTC), `WithInput` copies its bytes, and a stored spec that cannot be planned now also records
  a `SlotPausedInvalid` decision. The `M20Scheduling` TLA+ model now covers generations, host decisions,
  cap-held one-shots and the decision log, and joins the CI TLC gate (30 configs).
- **Dispatch results and receipts — `RunNextResult`, `DispatchResult`, `Disposition`,
  `ErrDispositionUnknown`/`*DispositionUnknownError`, `ErrParentNotification`,
  `SQLiteStore.DispatchOutcome`/`DispatchHistory`, `WithResultObserver`** (M26 R6, requested by a downstream consumer). A dispatch reports the item it claimed
  — on every path — and the disposition its fenced state change recorded (`Done`, `Failed`, `Cancelled`,
  `Requeued`, `Parked`, `LeftClaimed`, `Superseded`); an unconfirmed settlement is `DispositionUnknown` with a
  typed error preserving the store and execution errors. Every claim, by any binary, opens a durable receipt
  (`dispatch_receipts`, by trigger) with a never-reused claim sequence, closed by trigger in the transaction of
  the claim's own state change (so older binaries' transitions are recorded) and never rewritten; a newer claim
  marks older open ones superseded. A failed parent wake is now returned (`ErrParentNotification`). `RunNext` and `Pool` share the
  path. **Behaviour change:** a failed or ambiguous done/park/requeue write after a drive was ignored and
  reported as success; it is now returned (`ErrDispositionUnknown`) from `RunNext` and to a `Pool`'s error
  observer. Two more: every queue claim now issues a **fresh fencing token**, even a same-owner refresh of a
  live lease (it fences any earlier claim of that owner — another handle included); and a done/failed/requeue
  settlement **releases the lease in its own transaction** instead of in a separate best-effort call. And a
  claim **settles once**: `MarkDone`/`MarkFailed`/`MarkForRetry` return false for a claim that already settled
  (e.g. parked — the next claim drains it), and for a handle that holds only a lease from `Claim` rather than a
  queue claim from `ClaimNext` (a lapsed claimed row is taken over with `ClaimNext`).
- **Semantic definition version — `WorkflowBuilder.WithDefinitionVersion`, `DAG.DefinitionVersion`,
  `NodeBuilder.WithExpectedChildVersion`** (M26 R8, requested by a downstream consumer). A host-owned version
  joins the definition identity, so a resume onto changed behaviour that the structural digest cannot see (a
  closure body, a retry classifier, an inline child) is refused with `*DefinitionMismatchError` before any
  action, compensation or signal acknowledgement, unless `WithDefinitionMigration` accepts it. Versioned inline
  children join the parent's identity recursively; a queued child can be pinned to a version, checked by the
  parent before enqueue and by the worker before any child action (`*ChildVersionMismatchError`), and stored on
  its queue row — older engine binaries cannot claim a pinned child, and M26 binaries without this feature refuse
  the store; the pin is checked on every drive entry, also for a host that claims and drives the child itself. A
  versioned run binds its identity before its first action; a journal with progress and no valid recorded digest
  needs explicit adoption; an accepted migration is persisted before any node runs. Unversioned graphs keep their
  digest byte for byte.
- **Drives check ownership before running anything** (M26 R8 review): on a multi-process store, a handle whose
  claim was superseded — or that holds no claim while another owner holds the lease — now gets `ErrFencedOut`
  before any action, compensation, signal acknowledgement or identity write, instead of at its first checkpoint.
  On SQLite a drive whose loaded journal was written by another drive before it acts gets the new
  `ErrJournalChanged` (wraps `ErrBusy`, so dispatch retries it) without running or writing anything; journal
  writes now bump a trigger-maintained revision (`journal_revs`).
- **Keyed admission — `SQLiteStore.EnqueueOrJoin` + `RequireBusinessKey` + `ScheduleSpec.WithBusinessKey`**
  (M26 R1, requested by a downstream consumer). Racing triggers for one business job now resolve to ONE active
  run: `EnqueueOrJoin(ctx, Admission{RequestID, WorkflowID, Type, BusinessKey, Input})` atomically replays a
  known request id (the identical request returns its original decision with `Replayed=true`, also after the
  winner finished; a different request under that id is `ErrAdmissionRequestConflict`), refuses an unrelated
  workflow-id collision (`ErrAdmissionIDConflict`), and otherwise joins the key's active run (`Created=false`,
  input unused, no dispatch slot) or inserts one pending run — recording a receipt in the same commit. The key
  is held until the run's committed terminal transition (never released by a lease lapse or clock jump).
  `RequireBusinessKey` makes a type keyed (unkeyed `Enqueue`/`EnqueueForHost`/sub-workflow children/schedules
  return `ErrBusinessKeyRequired`; enabling it is refused with `ErrBusinessKeyNotQuiescent` while unkeyed
  active work or schedules exist). A keyed schedule fire joins an active run **before** the cap decision, and
  keyed schedules are hidden from pre-M26 pollers (which cannot honor a key).
  `QueuedSubmission.BusinessKey` exposes the key. The invariants are **enforced by the database** (a partial
  unique index and triggers), so they bind every writer — including older engine binaries, whose unkeyed
  enqueues of a keyed type fail rather than bypass the rule. Formal model: `specs/M26KeyedAdmission.tla` (in
  the CI capstones, including older-binary writers) with seven seeded breaks, each checked in CI to still
  falsify its named property.
- **Older binaries are fenced once business keys are used.** From a store's first keyed use, the database
  refuses every lease write by a pre-M26 binary (claim, reclaim, renew, claimed checkpoint, schedule fire) and its
  settling of a claimed run (its no-claim `MarkDone`/`MarkFailed` checked no lease and would free a live run's
  key); it then fails loudly until upgraded; before that, older binaries keep working. Direct drives without a
  claim (`Workflow.Execute`/`Save`/`Delete`) take no lease and are not fenced: keep them off queued keyed ids.
  **Upgrade every engine before using business keys.** A lease row is no longer ever deleted — any delete
  (including an older binary's `Release`) becomes an expire that keeps the fencing token, except that a lease a
  legacy `schedule:`-named workflow may own is kept as it was.
- **Engine-feature gate** (`ErrStoreFeatureUnsupported`): a store records the persisted-semantics features it
  relies on (`engine_features`), and the engine refuses to open a store that declares a feature it does not
  implement — checked before any schema or journal-mode change — so a future feature cannot be silently
  bypassed by this binary.
- **Every specific-run refusal now has a typed reason, not just a cap refusal.** When `RunSpecific`/
  `ClaimSpecific`/`RunSpecificForHost`/`ClaimSpecificForHost` cannot claim the requested run for a non-cap reason,
  they return a `*RunRefusedError` (with the run's type, state, host binding and — when claimed — the live owner)
  that `errors.Is`-matches one of `ErrRunNotFound` (also matches `ErrNotFound`), `ErrRunTerminal`,
  `ErrRunBoundElsewhere`, `ErrRunClaimed` or `ErrRunTypeNotRegistered`. **Behavior change for these specific-run
  APIs:** they previously returned `ran=false, err=nil` for all of these. `RunNext`/`ClaimNext`/`Pool` are unchanged.
- **`StuckItem.CapBlocked`**: `StuckWork` marks a stuck *pending* row whose per-type or global cap is full right
  now, so the any-row drive (`RunNext`/`Pool`, which keeps `ran=false, nil`) can be diagnosed too. Purely additive:
  no new rows, no `Reason` changes.
- **Undo records — `RecordUndo` / `UndoRecord` / `UndoKey`** (Enhancement 1 as a convention): a forward action
  records the undo for its own effect when it applies it, under a node-scoped key (`undo:<node>`) that rides the
  same node-completion checkpoint; that node's compensation reads exactly that record. Bytes are opaque to the
  engine and stored base64-encoded so they survive every store byte-for-byte. A convention, not enforcement.
- **A specific run refused by a concurrency cap now says why.** `RunSpecific`/`ClaimSpecific` and
  `RunSpecificForHost`/`ClaimSpecificForHost` return a typed `*CapacityError` (`errors.Is(err, ErrAtCapacity)`)
  when the requested run is admissible except for a cap — naming the refused run, the full cap's scope
  (`CapScopeType`/`CapScopeGlobal`) and limit, and up to 16 runs holding the slots (the same running-slot set the
  cap counts). Previously this was a silent `ran=false, err=nil`, indistinguishable from "absent", which made a
  cap-blocked scheduled run hard to diagnose. It is backpressure, not failure: the run stays pending with no
  attempt consumed. Other refusals (absent, terminal, other host, claimed-live, unregistered type) keep
  `ran=false, nil`, and `RunNext`/`ClaimNext`/`Pool` are unchanged (for an any-row scan, "nothing admissible now"
  is the backoff signal). **Behavior change for these new specific-run APIs:** a caller that treated any error
  as fatal should treat `ErrAtCapacity` as retry-later. (Requested by a downstream consumer.)
- **`OpenSQLiteReader(path) (*SQLiteReader, error)`** — an existing-only inspection
  handle exposing `ListWorkflows`, `ListPending`, `WorkflowStatus`, `Load`,
  `ListSchedules`, and `Close`, without the writer initializer or write methods.
  It never creates or repairs the database, initializes/migrates its schema, or
  modifies application records. SQLite's own WAL/SHM coordination files may still
  be created, updated, removed, or retained, including on failed opens and close.
  `Load` reconstructs one committed read snapshot; separate calls are not a global
  snapshot, and `WorkflowStatus` retains its granular two-query consistency.
  Requires a trusted local path; no `immutable=1` shortcut for live databases.
  Reader-schema checks are not a whole-database integrity check.
- **`ScheduleSpec.WithInput([]byte)`** — a schedule now carries the JSON-object input its fire enqueues,
  so a scheduled run can be parameterized (e.g. per-tenant/per-engagement), not just typed. The input is
  copied verbatim into each fired run's `work_queue.input` (run provenance) and validated as a JSON object
  at `CreateSchedule` (a malformed payload is refused there, not left to fail at every future fire). Backed
  by an additive nullable `schedules.input` column with the established idempotent-`ALTER` migration; a
  schedule without input behaves exactly as before. (SCHED-INPUT — requested by a downstream consumer.)
- **`Observability.ListSchedules() ([]ScheduleInfo, error)`** — the operator read-model can now enumerate
  every schedule (soonest next-fire first, one atomic SELECT), including paused ones, closing the only
  read-model asymmetry (create/pause/resume/delete existed; no read did). (OBS-RM-06.)
- **`Registry.RegisterWithInput(typ string, factory InputDAGFactory)`** + the new
  **`InputDAGFactory func(input []byte) (*DAG, error)`** type — an **input-aware** registered DAG factory
  that receives the queued input **before** graph construction, so one registered type can build different
  validated per-run graphs (per-run concurrency, fan-out width, validated policy) through the SAME
  capped/fenced dispatch lifecycle — without mutable closures, per-run type names, or an application copy
  of dispatch. Additive: the zero-argument `Register`/`DAGFactory` form is unchanged and fully supported.
  The input is a defensive copy (a constructor cannot mutate the persisted input, the initial journal
  seed, or a child submission); a build error or a `nil` DAG is a terminal validation failure before any
  action runs (never a retry); a reclaim rebuilds from the **durable** queued input; a queued
  sub-workflow child (`AddSubWorkflowQueued` + `WithInput`) can be input-aware and its durable input is
  authoritative on re-drive (a conflicting redefinition is refused); `ValidateNoTypeCycles` explicitly
  refuses an input-aware registry (its edges are input-dependent). (Requested by a downstream consumer.)
- **E-read — `SQLiteStore.InspectSubmission` + `ListSubmissions`** (+ `QueuedSubmission`, `SubmissionCursor`,
  `SubmissionPage`, `Default/MaxSubmissionPageLimit`) — a read-only public surface over the durable
  `work_queue` row. `InspectSubmission(id)` recovers the **original queued type + exact input** and lifecycle
  BY ID for any submission, including terminal records that never obtained a journal (constructor/seed
  failure, cancellation); a missing id is `ErrNotFound`, distinguishable from a storage failure. The input is
  journal-independent (read from the queue row) and a defensive copy. `ListSubmissions(states, limit, after)`
  is bounded (limit clamped to `[1,1000]`) and cursor-resumable via a keyset over the immutable
  `(enqueued_at, workflow_id)`, includes terminal queue-only rows, and documents its point-in-time-per-page
  concurrent-change semantics — never a silent `ListPending` substitute or unbounded dump. Additive; no
  schema/behavior change. (§14.B1 — requested by a downstream consumer.)
- **Targeted host-local dispatch — `SQLiteStore.EnqueueForHost` + `ClaimNextForHost` + `RunNextForHost`, plus
  by-workflow-ID `ClaimSpecificForHost` + `RunSpecificForHost`** — a designated-host binding so a *specific*
  run executes on **its** host, not a generic worker. `EnqueueForHost` stamps the run's `owner_host`
  **atomically** at enqueue (no theft window); the generic `ClaimNext` now excludes host-bound rows
  (`owner_host IS NULL` — matches every pre-existing row, so unchanged); `ClaimNextForHost(host)` claims the
  host's oldest bound run (host-scoped FIFO); and `ClaimSpecificForHost`/`RunSpecificForHost(...workflowID)`
  drive one **specifically requested** run and **fail closed** (no fallback to other work) when it is absent,
  terminal, bound to a different host, claimed-live, or over a shared cap. A dead host's work is never silently
  run elsewhere (reclaim is host-scoped; the durable identity persists until the same host returns). Shared
  caps, token-bound execution/checkpoints, cancellation, bounded retries and durable recovery are all reused
  unchanged (no cap bypass; stale-owner writes fenced). Backed by an additive nullable `work_queue.owner_host`
  column (idempotent `ALTER`; `NULL` = generic); `QueuedSubmission.OwnerHost` exposes the binding to E-read.
  Capped *admission* is at claim, not enqueue; `host` is a caller-supplied routing identity (not an
  authenticated OS host); see the coordinated-upgrade precondition under **Compatibility notes**. (§14.B2 /
  §15.R1 — requested by a downstream consumer.)

**Fixed:**
- **Durability primitives (M26 R3 prerequisites).** (1) A drive's writes are now fenced by the claim it STARTED
  under. The fencing token is held per store handle, so after the same handle re-claimed a workflow (a new token) an
  older drive's checkpoints, identity write and final save used the new token and passed the fence. A drive is now
  bound to the claim dispatch took for it (including the input seed, so a reclaim while the factory builds the graph
  fences the whole run), or the one its multi-process locker acquired, or else the one its handle holds at start;
  every write of the drive (checkpoints, final and rollback saves, signal acknowledgements) is checked against it, and
  its checkpoints renew that claim's lease. A multi-process locker whose claims come from another SQLite store than
  `Workflow.Store` (the field reassigned after `WithMultiProcessLocker`) is refused with `ErrValidation` before the
  drive runs. A workflow driven from inside another workflow's action spawns its own sub-workflows on its own store
  (before, on the outer drive's) and no longer inherits the outer drive's checkpoint, sync or signal plumbing (a
  storeless inner workflow could write its journal through the outer store). A drive that loses its claim during a
  saga rollback stops compensating at that level (its successor owns the rollback). An
  inline sub-workflow or fan-out branch also requires its parent's claim, and a queued child is enqueued only while the
  parent holds its claim, so a superseded parent publishes no child results and creates no child work (only children
  the engine starts on the same store inherit this). A drive that started without a claim is bound to the lease
  generation it saw unowned, so it is refused once the workflow is claimed, even if that claim was released again.
  Binding applies to the concrete
  `*SQLiteStore` only: a store type that embeds it keeps its own `Save`/checkpoint overrides. The public
  `Save`/`SaveCheckpoint`/`SaveDeltaCheckpoint` keep using the handle's current claim. (2) `SQLiteStore.Sync` and the
  Batched(K) boundary checked only that `wal_checkpoint(TRUNCATE)` ran, not its result: with a reader holding the WAL
  the checkpoint is incomplete and does not sync the frames it could not copy, yet durability was reported. They now
  read the result. Strict commits were each synced already; under Batched an incomplete checkpoint is followed by a
  durability barrier, one write SQLite commits with `synchronous=FULL`, which syncs the WAL and every earlier frame,
  so a reader can delay the WAL's truncation but not durability. A barrier that fails is owed: the next commit pays it
  before writing, or fails without writing. A handle's first commit of a workflow also passes one, so a takeover on
  another handle never adds its K unconfirmed commits on top of its predecessor's; this baseline is passed once per
  claim generation (including the parent claims of an inline child), so a handle that returns after a takeover passes
  it again. Every drive on a SQLite store (multi-process or not) pays an owed barrier and its baseline before running
  anything, so the journal it resumes, its definition identity included, is durable before any action (one barrier
  per drive start under Batched). A failed write of a drive whose claim was lost meanwhile reports `ErrFencedOut`; a saga rollback also stops when that
  claim cannot be checked. A Batched checkpoint written after another handle wrote the same workflow passes a new
  baseline first (a write landing just before its transaction makes it roll back unwritten and start over; one that
  keeps landing returns `ErrJournalChanged`, an `ErrBusy`), so commits of several handles never add up beyond K
  unconfirmed; a full `Save` over a journal another handle wrote passes the same baseline and transaction check. An
  incremental or delta checkpoint diffs only against a cached snapshot taken at the journal's current revision
  (checked under its write lock): after another handle's write it rebuilds the snapshot from the rows, in every
  durability mode, instead of writing a mix of both handles' states. A full `Save` whose commit landed but whose barrier failed reports the error yet
  counts as written where that matters: a saga's committed rollback marker still leads to compensation. A barrier write that changes no row
  (which SQLite commits without syncing) fails with `ErrCorruptData`. Under Batched(K) a full `Save` (a
  run's final save) now passes the barrier too, so a finished run is durable as ADR 0012 states. New table
  `durability_barrier` (one row). (3) A journal row write (workflow,
  node, output, data, wait) that changed no row (e.g. skipped by a trigger) was committed as success, so a node could
  be Completed without its data; every such write must now change exactly one row, else the checkpoint fails with
  `ErrCorruptData` and rolls back. Dispatch never retries corruption, even when another error (e.g. I/O) is joined
  to it.
- **A dispatch's lease heartbeat no longer renews after the drive returned.** The heartbeat goroutine was not
  joined: a renewal in flight when `RunNext` returned could land afterwards and extend a parked row's lease by a
  full TTL, delaying its reclaim (seen as an intermittent `TestQueueAdversarial_RepeatedlyParkedChild_…` failure,
  about 1 in 20 runs). It is now joined before the drive's outcome is settled, and a tick racing the drive's end
  never renews (a renewal already running when the drive ends still completes, before the settlement).
- **Lease fencing no longer resets or yields to a stale owner** (found in the M26 review). `Release` and a
  schedule's lease release used to DELETE the lease row, so the next claim restarted at token 1 and a stale
  owner holding token 1 passed the `fencing_token <= held` guards; leases are now expired, never deleted, and
  a released lease is never revived by `Renew` nor listed as a worker. A handle holding no claim can no longer
  terminalize a run while any owner holds its lease — a lapsed lease is not proof the owner is gone; reclaim it.
  A delayed `Release` of an older token no longer erases the handle's newer claim.
- **A cancelled run is no longer abandoned mid-compensation.** The lease heartbeat used to stop when the run was
  cancelled, while compensation was still running, so the lease lapsed and another worker cancelled the
  still-compensating run. The heartbeat now runs until the drive returns; and if an owner dies mid-rollback, the
  reclaimer resumes the journal and finishes the rollback instead of marking the run cancelled (taking a
  concurrency slot like any run). A run requeued to `pending` mid-rollback can no longer be cancelled by
  `CancelPending` (it reports `false`; enforced by the database for every engine version) — it is claimed
  again and settled once its compensation completes. A replacement drive interrupted before it finishes a
  rollback (for example while waiting for a slow owner's drive lock) no longer settles the run either. A
  rollback that did complete always settles it — including one where a compensation failed (`cancelled` for
  an operator cancel), and one a graceful shutdown triggered (`failed`; it used to be left `claimed` and
  re-driven forever, which now also held its business key).
- **The schedules' lease namespace is reserved.** A workflow id starting with `schedule:` is refused
  (`ErrValidation`, also by the database for every writer), so a workflow can no longer share — and steal or
  release — a schedule's lease; deleting a schedule spares a pre-existing workflow of that name.
- **A schedule whose next run id is already taken is paused**, with an error naming the run id. Such a fire
  used to vanish silently (an existing queue row) or queue a run over an unrelated journal-only workflow, which
  a worker would then resume.
- **A long-running node no longer loses its lease mid-flight.** Leases were renewed only on a checkpoint, so a
  single node running longer than the lease TTL (default 30s — e.g. an AI-judge call) let a second worker reclaim
  and re-run it while the first was still running; fencing rejected the stale checkpoint but not the duplicate
  external call. `RunNext`/`Pool` drives now run a lease heartbeat (every TTL/3) for as long as `Execute` runs,
  and a drive whose renew is fenced out (it lost ownership) cancels itself. A parked row's lease still lapses so
  it is reclaimed as before.
- **A dead host's host-bound run no longer holds a shared cap slot forever.** Only the owning host may reclaim a
  host-bound row, yet the cap count still treated its lapsed claim as a running slot — with `Caps{Global: 1}` a
  dead delivery host silently starved every other worker. A lapsed host-bound claim no longer counts toward
  per-type/global caps; when its host returns, the reclaim re-acquires a slot through the normal cap gate
  (backpressure, never an over-cap reclaim). Generic lapsed rows are unchanged (still counted, reclaimed by any
  worker).
- A queued sub-workflow child that failed **construction** (unregistered type, factory error, bad seed)
  *before running* stranded its parent parked forever: the worker terminalized the child but never
  delivered the completion trigger, and even a manual re-drive re-parked because the parked-await consulted
  the (absent) child journal before the queue authority. Now every construction/seed failure wakes the
  parent, and the parked-await resolves a terminal queue child (`failed`/`cancelled`) that has no journal
  as a failure (a `done` row with no journal is a typed integrity error; manual/non-queue children retain
  journal-based waiting). Pre-existing lifecycle bugs, reachable with a zero-arg factory that fails at the
  worker after enqueue — far more likely with input-aware factories.

**Compatibility notes:**
- **Different-type reuse of a queued sub-workflow child ID now refuses** (`ErrValidation`), **including
  legacy-only (zero-argument) registrations.** A parent re-drive that reuses an existing deterministic
  child ID with a *different* registered type is rejected — a child ID must not silently become a
  different type. Ordinary **same-type legacy replay is unchanged and fully supported**; input-conflict
  enforcement remains input-aware-specific. This **broadens** the earlier compatibility scope (it is not
  unchanged behavior for different-type reuse) and is a safety integrity guard, not weakened to preserve
  unsafe reuse.
- **Targeted host-local dispatch requires a coordinated upgrade.** The generic `ClaimNext` predicate
  that excludes host-bound rows exists only in this (M25+) engine; an **older binary** opening the same
  database does not know `owner_host` and would run a host-bound row as generic work. Before enabling
  `EnqueueForHost` submissions, **drain and upgrade every participating engine claimer to M25+**, and do
  not dispatch or roll back an older binary against a database with active host-bound work. Old-database
  readability by the new engine is not the same as safe mixed-version dispatch.

**Changed (BREAKING):**
- **Minimum Go version is now 1.26.0** (was 1.25.0); the release toolchain is `go1.26.12`. Forced by the
  OpenTelemetry security fix below — every fixed OTel release (v1.47.0+) declares `go 1.26.0` — and Go 1.25
  is out of upstream support. CI now tests `1.26.0` (floor) and `1.26.12` (release). *Migration:* build with
  Go 1.26 or newer; no API changes.

**Removed (BREAKING):**
- **`ScheduleSpec.WithCatchupOnce()`** (AUD-067). It was a `RESERVED:` public method that durably
  recorded a `missed_policy='catchup'` intent the engine never acted on — a public promise of behavior
  that did not exist. Missed runs still coalesce into a single fire (skip-to-next, the sole missed-run
  policy); the store's `missed_policy` column is retained as a reserved slot so a real per-missed-slot
  catch-up can be added **additively** later, when it actually does something. *Migration:* delete any
  `.WithCatchupOnce()` call — behavior is unchanged (it was already a no-op). With this removed, the
  intended-public surface now carries **no** `RESERVED:`/`EXPERIMENTAL:` markers (see STABILITY.md).

**Security:**
- **OpenTelemetry raised `v1.40.0` → `v1.48.0`** to close **GO-2026-6974** (CVE-2026-128085 /
  GHSA-q7gw-24fr-5p69: an `AttributeValueLengthLimit` bypass via U+FFFD runes), which `govulncheck` reports
  as reachable from the tracing calls in `DAG.Execute` and the level executor. Hosts using the OTel SDK should
  move to matching `v1.48.0` packages. Minimum-version-selection also lifts `testify` to `v1.12.1` and
  `golang.org/x/sys` to `v0.50.0`.

**CI:**
- **TLC capstones pin the stable TLA+ tools `v1.7.4`** (was `v1.8.0`). Upstream's `v1.8.0` is a rolling
  prerelease whose jar was rebuilt in place on 2026-12-13, so the SHA-256 pin stopped matching and the
  blocking formal-models gate went red with no change in this repo. All 8 capstones pass on `v1.7.4` with
  state counts identical to the previously pinned jar.
- **Fixed a cross-test data race that intermittently failed the `-race` gate**: `RunNext`'s cancel-watcher
  and lease-heartbeat goroutines read test-overridable interval variables themselves; they are now read by
  the caller and passed in. No production behavior change.

## [0.22.4-alpha] — 2026-08-12

**Patch — CI mutation-job rollup fix (no engine change).** With the coverage timeout fixed in
v0.22.3-alpha, all blocking gates pass, but the CI *workflow* still rolled up to `cancelled` every
run: the informational, non-blocking mutation job always exceeds its `timeout-minutes`, and GitHub's
`timeout-minutes` produces a **cancellation** — which `continue-on-error` (which neutralizes a
*failure*, not a cancellation) could not stop from tainting the workflow conclusion.

**CI:**
- The mutation run is now capped by a shell `timeout` (38m) and its exit is swallowed into an
  informational `::notice::`, so the step self-terminates as a clean exit-0 instead of letting GitHub
  cancel the job. The workflow stays green while the mutation results remain in the log (this job is
  informational by design — read the log, not the exit code). `timeout-minutes` is retained only as a
  48m safety backstop for a genuine hang. This makes "green means green" true for the CI rollup.

## [0.22.3-alpha] — 2026-08-12

**Patch — CI coverage-timeout fix (no engine change).** Completes a fully green amd64 CI for the
M23 release chain. The coverage job's focused-coverage step ran `go test -race -covermode=atomic`
over most packages; the `-race` + atomic-coverage combination is ~2–3× heavier than either alone, so
the run sat on its 30-minute timeout and runner variance pushed it over on v0.22.2-alpha's run (it had
passed on v0.22.1's). Raising the timeout would only defer the same failure as the suite grows.

**CI:**
- Coverage generation no longer runs under `-race`. Data-race detection is fully and separately gated
  by the `test` job (`go test ./... -race -timeout 30m`), and statement coverage is race-independent,
  so nothing is lost — the coverage run gains ~2–3× headroom and reflects coverage rather than runner
  load. `-race` dropped from the four coverage targets; the two pure race-test invocations keep it;
  `-covermode=atomic` retained so coverage numbers are unchanged.

## [0.22.2-alpha] — 2026-08-12

**Patch — coverage-gate fix (no engine change).** Closes a pre-existing coverage regression M23
opened, exposed once v0.22.1-alpha's CI ran every job to completion (v0.22.0's run aborted early on
the det-tax failure). M23's audit deletion of `internal/workflow/memory/node_pool.go` removed a
fully-covered file without recalibrating the coverage baseline, mechanically dropping the `memory`
package from 91.7% to 89.7% — below the 90% floor. The uncovered code was genuine: `AppendBuffer`'s
grow branch and `Put`'s nil/oversized edges. This is a test-only + baseline change; no library
behavior is affected.

**Tests:**
- Added `TestAppendBuffer_GrowPath` / `TestAppendBuffer_GrowFromEmpty` (force the buffer-grow branch
  that the existing test never reached — it appended only 43 bytes into a 64-byte buffer) and
  `TestPut_NilAndOversized`. `internal/workflow/memory` is now at 100% coverage; its ratchet baseline
  moves 91.7 → 100.0.

## [0.22.1-alpha] — 2026-08-12

**Patch — det-tax gate root-cause fix.** No behavior change to the engine's public surface; a
CI-only correctness fix plus a leaner hot path. The `v0.22.0-alpha` release's CI went red on the
determinism-tax allocation ceiling (`TestPerfCeiling_DetTax`) under loaded runners (285/278 vs the
quiescent 284/277). Root cause: `(*DAG).Execute` built its per-level engine-reserved key/value with
`fmt.Sprintf`, and `fmt` recycles its printer structs through an internal `sync.Pool` (`ppFree`) that
Go's GC drains on **every** cycle — so under GC pressure each per-level `Sprintf` paid a spurious
extra allocation the ceiling was never calibrated for. This was **not** a determinism-tax regression
and **not** the library's own object pools; the non-durable drive was always correct.

**Fixed:**
- **`(*DAG).Execute` no longer calls `fmt.Sprintf` on the per-level hot path** — the loop-invariant
  reserved key is built once, and both strings are assembled with `strconv.Itoa` + concatenation (no
  `fmt`, no pool). The reserved key/value strings are byte-identical to before, so consumers are
  unaffected. The DAG non-durable drive is now **GC-independent** (a flat allocation count regardless
  of GC pressure) and ~5 allocations leaner per drive.
- A new regression guard `TestDetTax_GCIndependent` asserts each non-durable drive's per-op allocation
  count under GC pressure does not exceed its quiescent count — the direct root-cause guard, distinct
  from the absolute-ceiling `TestPerfCeiling_DetTax` (which additionally pins GC for a deterministic
  ceiling reading).

## [0.22.0-alpha] — 2026-08-12

**M23 — Sealed Graph + Complete Mediation.** The graph surface is **sealed** (a validated `Node`/
`DAG`/`Workflow` can no longer be mutated through a leaked handle), runtime **mediation is completed**
(a consumer action can neither overwrite engine-reserved state nor resume against a drifted graph
definition), plus a full **independent-audit remediation** pass and a **dogfood/hardening** pass over
the surrounding contracts. For a **valid** graph the static-DAG executor is **0-diff / behavior-
compatible** — the seal and the new guards only refuse invalid or drifted inputs earlier and louder.
See [ADR-0022](docs/architecture/adr/0022-sealed-graph-complete-mediation.md).

**This release takes a deliberate pre-1.0 API cut** while the surface is still `-alpha` — see
**Changed (BREAKING)** below. Every break has a mechanical migration; taking them now keeps the 1.0
frozen surface honest.

**Changed (BREAKING):**
- **The `Node` / `DAG` / `Workflow` graph surface is sealed** (SEAL-01/02/06, enforced by
  `pkg/workflow/surface_census_test.go` so it cannot silently regress):
  - **Post-`Build` graph mutators are removed** from the public surface — the per-`Node` setters
    (`AddDependency`, `WithRetries`, `WithTimeout`, …) and `(*DAG).AddDependency` /
    `(*Workflow).AddDependency`. A validated graph can no longer be edited from outside the package.
    *Migration:* express all topology/policy through the builder before `Build`.
  - **Graph fields are unexported; reads move to accessors** — `Node`: `Name()`,
    `GetDependencies()`, `HasDependency(name)`; `DAG`: `Name()` (now a method), `GetNode`,
    `GetLevels`, `DefinitionDigest`, `Validate`, `Execute` (`StartNodes`/`EndNodes` deleted). The
    `Workflow.DAG` field becomes the `w.DAG()` accessor; the exported **config** fields remain
    (`WorkflowID`, `Store`, `MaxSubWorkflowDepth`, `Clock`, `Locker`, `RollbackTimeout`,
    `MetricsConfig`). *(SEAL-01/02/06)*
  - **Constructors are unexported** — `NewNode`, `NewTimerNode` (and the other node constructors),
    `NewDAG`/`NewDAGWithCapacity`, and **`NewWorkflow(store)`** are no longer on the public surface.
    *Migration:* build via the builder; for a **store-backed** run use `workflow.FromBuilder(builder)`
    (a bare `NewWorkflow`/`&Workflow{DAG: …}` cannot carry a store). *(SEAL)*
- **Typed `WithAction(Action)` / `WithActionFunc(func)` split (AUD-041).** `WithAction` now takes a
  typed `Action`; a bare `func(ctx, *WorkflowData) error` goes through `WithActionFunc` (or
  `workflow.ActionFunc`). A bare func no longer silently satisfies `WithAction`.
- **The legacy action adapter is removed (AUD-030).** `WithAction` previously adapted a
  `func(ctx, interface{}) (interface{}, interface{})` by **dropping both return values** — a failed
  step was reported `Completed` (silent data/error loss). That signature is now rejected at `Build`.
  *Migration:* use `func(ctx, *WorkflowData) error` (or an `Action`).
- **`ClaimStore.Claim` is context-aware (AUD-034)** — it now takes a `context.Context` (`Renew` /
  `Release` stay ctx-free).
- **`ApproveSignal` / `RejectSignal` gain a trailing correlation-nonce argument (AUD-025)** —
  `ApproveSignal(node, approver, comment, sigID, nonce)`; a decision without the matching nonce is
  inert (see **Added**).
- **`DAG.TopologicalSort()` returns `[]*Node`, not `[][]*Node` (AUD-039).** It was always one linear
  dependency-respecting order wrapped in a one-element outer slice that read as if it returned parallel
  levels. *Migration:* for the level-wise structure call `GetLevels`.
- **`ChoiceBuilder` / `MergeBuilder` / `FanOutExpander` are now exported types (AUD-040)** — the
  previously unexported choice/merge builders and the fan-out expander are named on the public surface.
- **Typed definition-mismatch + migration hook (AUD-070)** — a resume against a drifted graph now
  returns a typed `*DefinitionMismatchError`, and a `DefinitionMigration` hook lets a host reconcile a
  known migration rather than hard-failing.

**Added:**
- **`DAG.DefinitionDigest()`** — a structural digest of the graph definition (topology, dependency
  edges, per-node retry/timeout/continue-on-error policy, compensation, boundary, action **kind**,
  suspendability). Resume now rejects a **changed graph definition**, not only a removed node
  (backward-compatible: a pre-digest checkpoint falls back to the node-identity check). The digest is
  *structural* — it cannot observe an `ActionFunc`'s runtime behaviour. *(AUD-010)*
- **Complete per-node action mediation via a sealed action view (AUD-018/019).** Each node's action
  runs against a **sealed view** of `WorkflowData`; a consumer `Set` on an engine-reserved
  (`__`-prefixed) key is refused and recorded as a seal violation, so a consumer cannot corrupt the
  executor's own journals / dispositions / correlation state. The engine writes reserved keys through a
  private `setReserved` path the consumer cannot reach.
- **Build-time boundary verifier-dominance — `WithBoundary(doer, verifier, sink)`.** Declares
  `Precedence(verifier, sink)` scoped to control flow: `Build` **refuses** any topology that can reach
  the sink on some route without first passing the verifier — caught at build, not discovered at run.
  *(M23 / VB-08)*
- **Approval correlation nonce — `ApprovalNonce` + `ApprovalNonceFromStore` (AUD-025).** A pure,
  recomputable function of `(workflowID, node, DefinitionDigest)` a host attaches to an approval
  decision; the engine consumes the decision **only if the attached nonce matches**, binding it to a
  specific workflow, node, and graph definition. `(*Workflow).ApprovalNonce(node)` for a live workflow;
  `ApprovalNonceFromStore(store, workflowID, node)` for a dispatcher / signal pump that holds only
  `(store, workflowID)` and reads the digest the executor stamped into the parked state. It is a
  **freshness/correlation token, not an authentication secret** — it defeats a stale or misrouted
  decision, not a party that controls the store (consistent with the M9 store-as-TCB trust model; see
  AUD-069).
- **`WithDefinitionBudget(budget)` (AUD-068)** — an explicit size ceiling on the definition
  (`MaxNodes` / `MaxEdges` / `MaxWidth`; 0 = unlimited), refused at `Build`.
- **Canonical cross-store value fidelity (AUD-026)** — `Save` canonicalizes values so a round-trip is
  value-identical across the InMem / FlatBuffers / JSON / SQLite stores.

**Fixed (runtime safety):**
- **`WorkflowData.Clone` deep-copies the canonical value algebra** — scalars,
  `map[string]interface{}`, and `[]interface{}` (including **nested slices**, cycle-safe). A prior
  round descended into maps but still aliased a nested `[]interface{}` and non-canonical values by
  reference, contradicting the deep-copy claim; `InMemoryStore.Save`/`Load` snapshots are now
  isolated for all canonical values. Cycle-safety keys the visited set on `{ptr, len}` — a genuine
  cycle re-encounters an identical `(ptr,len)`, while two overlapping reslices of different lengths
  stay distinct clones (pointer-only keying collapsed them, corrupting the short view). Non-canonical
  values (typed maps `map[string]T`, pointers, custom structs) are **retained by reference** and
  documented as such — they are outside the store's canonical algebra and cannot cross the durable
  boundary anyway (`Save` canonicalizes; AUD-026). *(AUD-013/014, CUR-003)*
- **Level execution is goroutine-bounded.** The executor now acquires the concurrency slot before
  spawning, so a wide level uses `MaxConcurrency` goroutines, not one per node. *(AUD-017)*
- **Nil / typed-nil / nil-operand built-in actions are rejected at `Build`** (`NewCompositeAction(nil)`,
  `NewRetryableAction(nil, …)`, `NewMapAction(…, nil)`, `NewValidationAction(…, nil, …)`,
  `ActionFunc(nil)`, typed-nil actions) instead of panicking the host at run time. *(AUD-001)*
- **A compiled `*DAG` passed to `WithAction` is rejected at `Build`** (it bypassed `AddSubWorkflow`'s
  depth/cycle/suspendable-child guards). Use `AddSubWorkflow` to nest a child graph. *(AUD-011)*
- **Empty multi-process `ownerID` is rejected** in `Claim`/`WithMultiProcessLocker` (an empty owner
  collapsed distinct processes onto one lease/token). *(AUD-003)*
- **FlatBuffers signals preserve `EnqueuedAt`.** A signal round-tripped through the FlatBuffers store
  previously lost its delivery timestamp. *(CUR-001)*
- **A nil `*WorkflowData` passed to `DAG.Execute`, and a typed-nil `WorkflowStore`, are rejected**
  with `ErrValidation` (via `FromBuilder`/`RunNext`) instead of panicking downstream. *(CUR-002,
  AUD-031)*
- **DAG config setters are synchronized against `Execute`** — a concurrent config mutation and drive
  no longer race the snapshot. *(AUD-032)*
- **The in-process `Locker` honors context cancellation while blocked** — a wake/deliver waiting on the
  single-writer lease returns on ctx cancel, and only honors ctx **while the lease is contended**.
  *(AUD-033)*

**Docs:**
- **Rebuilt `examples/` into a capability progression** — twelve numbered stages
  (`01-hello-dag` → `12-observability`) plus a `capstone-document-pipeline`, each **actually runnable
  and exercised in CI** (the prior examples were compile-only, and four exited 0 no matter how badly
  they failed; the "Run examples" CI step now runs them).
- **Added [ADR-0021](docs/architecture/adr/0021-production-hardening.md) (M22)** and
  **[ADR-0022](docs/architecture/adr/0022-sealed-graph-complete-mediation.md) (M23)**.
- **Corrected public-doc drift vs the code** — the API reference / architecture / README were brought
  back into agreement with HEAD (`TopologicalSort`'s honest return type, the platform-support & store
  capability matrix, the sealed-struct signatures, typed `WithAction`, and the durable-builder example
  now using `FromBuilder`). Added explicit `EXPERIMENTAL:`/`RESERVED:` surface markers (AUD-044),
  corrected over-strong assurance wording to "TLA+-model-checked" / "machine-checked algorithm"
  (AUD-047), and reframed Approval as an **orchestration** gate, not an authorization boundary
  (AUD-069). *(CUR-005, AUD-024/027/038/039/042/044/047/054/069)*

**CI / tests:**
- Every `-race` Make target carries an explicit `-timeout`; coverage profiles are written atomically
  (temp → rename on success). *(AUD-006)*
- Two timing-dependent package tests are made deterministic / opt-in, so a single package green is no
  longer a sample. *(AUD-005)*
- **The TLA+ capstones are model-checked in CI** against a pinned TLC jar. *(AUD-046)*
- **A doctest gate catches stale package-qualified API** in documentation samples. *(AUD-048)*
- **The mutation-test job is timeout-capped and scheduled off the PR path** so a runaway run cannot
  block a PR. *(AUD-050)*
- **The build toolchain is pinned for contributors** (patched standard library). *(AUD-051)*
- **A release preflight binds tag / version / changelog / ancestry to one SHA** so a tag cannot ship
  with a mismatched version constant or changelog. *(CUR-007)*
- **The VB-09 terminal-writer census golden** enforces the set of un-mediated terminal writers against
  a checked-in golden (the deleted `new_simple` writer sites were dropped from it — CUR-006).

## [0.21.0-alpha] — 2026-07-24

**M22 — Production Hardening.** Envelope + ergonomics hardening off a whole-surface proving-ground
stress pass, all **additive** — the static-DAG executor and the dispatch/fencing machinery stay
**0-diff**.

**Added:**
- **Bounded fan-out worker pool.** The fan-out node now drives its branches through a
  `min(N, cap)` worker pool: it spawns **at most `cap` goroutines**, not one per item, so a
  wide fan-out (large `N`, small `MaxConcurrency`) no longer spikes goroutine count to `N`. Peak
  concurrency is provably `min(N, cap)`; the un-fed-index discipline (every index ends with a real
  result **or** a non-nil error, never nil/nil) and the FailFast termination proof are preserved.
- **Per-branch fan-out retry** — **`.WithBranchRetries(count, delay, ...opts)`** on an `AddFanOut`
  node: a failed branch re-drives up to `count` times with a **bounded** (capped-exponential +
  jittered) backoff, **without re-expanding** the fan-out and **without re-running** succeeded
  siblings. Retry sits below the deterministic child-ID journal, so exactly-once **persistence** is
  untouched (it multiplies at-least-once **execution**). A sibling FailFast cancels an in-backoff
  branch within the window.
- **Capped backoff + jitter on `RetryableAction`** — new additive **`WithMaxDelay(d)`** /
  **`WithJitter(f)`** builders; zero values reproduce prior behavior byte-for-byte. Non-retryable
  classification is the existing `WithRetryIf` (a predicate returning false → exactly one attempt).
- **Durable first-of(signal, timer)** — **`AddWaitForSignalTimeout(name, signalName, timeout)`**:
  parks until **either** the named signal arrives **or** an absolute deadline passes — exactly one
  wins (signal-first on a same-encounter tie), the deadline is **durable-remaining across restart**
  (not reset), and the winner is observable (a timeout sets a disposition key a downstream
  `ChoiceNode` can branch on). An additive sibling — `AddWaitForSignal` / `AddTimer` / `WithTimeout`
  are byte-unchanged.

**Changed:**
- **Honest durability contract** in the docs: the guarantee is **at-least-once EXECUTION +
  exactly-once PERSISTENCE** (a crashed node's action re-runs on resume; its persisted result is
  written once). Prior wording implying "zero re-work" was corrected; make non-idempotent side
  effects idempotent.
- **`AddApproval("")` now fails loudly at `Build`** with a typed validation error naming the fix
  (previously it built silently into an unsatisfiable node). A **behavior change**: an empty approval
  name is now a build error. Valid (non-empty) usage is unchanged.
- **Clearer reconvergence error** — an implicit OR-join (a plain node reconverging two branches of
  one `ChoiceNode`) now names the specific offending branch entries + the fix (`use AddMerge`).
- **CI / Makefile**: the full `-race` suite runs with an explicit `-timeout 30m` (headroom for the
  heavy race build; still a hard ceiling on a genuine hang).

Fan-out throughput note: on the SQLite dispatch path, group-commit durability
(`NewSQLiteStore(path, SQLiteBatched(K))` in your `StoreFactory`) amortizes the fsync cost for a
large throughput win over `Strict` — already a one-liner, no new API.

## [0.20.0-alpha] — 2026-07-24

**M21 — Dynamic Fan-out.** Map a branch action over **N items discovered at runtime** → **N
parallel branches**, expressed as **one ordinary DAG node** (`AddFanOut`) whose `Execute` resolves
and **journals the expansion exactly once**, then drives its own `MaxConcurrency`-bounded goroutine
pool. On crash-resume the node **reconstructs the exact same N branches from the journal with zero
re-expansion** — **no determinism/replay tax**, on **any `Checkpointer`** (in-memory / JSON /
SQLite). The static-DAG executor is **0-diff** (`Execute`, `parallel_execution.go`, and
`workflow.go` are byte-unchanged — the moat holds: N lives inside the node, never in the graph). The
core no-replay-crash-resume claim is **machine-checked three ways**: TLA+ (`ExactlyNSpawn` +
`FanInWaitsForAll`, bite-proven) + a **genuine 2-process kill-9** crash test + a **gopter** property
arm. See [ADR-0020](docs/architecture/adr/0020-dynamic-fan-out.md) and the
[fan-out guide](docs/guides/fanout.md).

**Added (all additive; requires a `Checkpointer` store):**
- **`AddFanOut(name, expander, branchAction)`** — declares a fan-out node. The `expander` returns
  the runtime item slice (resolved + journaled once under a reserved `__fanout_items__:<node>` key);
  each branch runs `branchAction` with its item injected under the reserved `FanOutItemKey`
  (`"__fanout_item__"`), read via `data.Get(FanOutItemKey)`. Items are JSON-decoded with
  `UseNumber()`, so `int64` values above 2^53 keep full fidelity.
- **`.WithResults(baseKey, branchResultKey)`** — aggregates each branch's result into indexed parent
  keys `baseKey[i]` in **discovery order**, plus `baseKey.__count__`.
- **`.WithMaxWidth(n)`** — overrides the default width cap (`DefaultFanOutMaxWidth = 1024`); an
  expander exceeding the cap fails **loud and early** with `ErrFanOutMaxWidth`, before any branch is
  materialized (an expansion-DoS bound).
- **`.WithCollectPartial()`** — opt-in: instead of FailFast (any branch failure fails the node and
  cancels siblings), all N branches run and the node **Completes with a partition** — `baseKey[i]`
  successes + `baseKey.__failed__` (a store-uniform JSON index list) + `baseKey.__count__`; a
  contained partial failure does **not** trigger M12 saga compensation.
- New sentinels: `ErrFanOutRequiresCheckpointer`, `ErrFanOutMaxWidth`, `ErrFanOutResultKeyCollision`.

**Guarantees / invariants:**
- **Expansion-once** — the item set is journaled before the branch loop; a resumed or re-driven
  fan-out reads the journal instead of re-calling the expander, so N never drifts. Journal
  corruption (non-string, malformed JSON, or a count/length mismatch) fails safe with
  `ErrValidation` — never a wrong-N fan or a panic.
- **External-cancel safety** — a parent-context cancellation mid-fan-out leaves the node
  **non-terminal** (no durably-persisted poisoned partition), under both policies.
- **Single-level** — nested fan-out is intentionally out of scope (a clean follow-on).

**Unchanged:** `go.mod` / `go.sum` byte-identical (no new dependency); no new entry point or network
surface; one-writer-per-workflow (M16 fencing) preserved.

## [0.19.0-alpha] — 2026-07-23

**M20 — Scheduling + Concurrency Caps.** Two opt-in operational layers over the M16 fence +
M17 dispatch queue: workflows can **run on a schedule** (cron / interval / one-shot), and an
operator can **cap "at most K of type X running at once"** — both **across processes**, with
**zero infrastructure, zero new dependency (the cron parser is hand-rolled), and zero new entry
point** (the poller runs in-process). **Fully additive** — the public `Execute` / `dag.go` path
is **byte-unchanged** (0-diff re-derived vs `v0.18.0-alpha`), and with no schedules and no caps
configured the engine behaves exactly as M19, so 1.0 stays earnable. See
[ADR-0019](docs/architecture/adr/0019-scheduling-and-concurrency-caps.md) and the
[scheduling guide](docs/guides/scheduling.md).

**Added (all additive; scheduling + caps require a `WithMultiProcess()` store):**
- **Durable schedules** — `CreateSchedule` registers a cron, interval, or one-shot schedule in a
  new durable `schedules` SQLite table. An **opt-in in-process poller** fires each due schedule
  onto the M17 `work_queue`. The fire is a single `BEGIN IMMEDIATE` transaction —
  `{ claim the schedule (fenced), enqueue exactly-once for the due slot, advance next-fire }` —
  so a fired slot is enqueued once and only once; execution then inherits M17's at-least-once
  invocation (a scheduled workflow must be idempotent, like any dispatched one).
- **Hand-rolled cron parser** — a dependency-free 5-field cron engine (`cron.go`): ranges, steps,
  and lists (no `L`/`W`/`#`), DOM-DOW as a union (OR). `Next()` is **DST-safe** (spring-forward
  gaps are skipped; a fall-back hour fires exactly once, not twice) and **bounded** — it never
  hangs, returning `ErrCronNoFire` past a multi-year horizon. `go.mod` / `go.sum` are byte-unchanged.
- **Cross-process concurrency caps** — `WithCaps` sets a per-type cap ("at most K of type X
  running") and/or a global cap. The cap is enforced by a row-`COUNT(*)` **inside** the same
  claim/fire transaction (not a fenced counter — a counter leaks slots on crash/reclaim), so it is
  crash- and reclaim-consistent with no reconciler. A claim counts **running only**
  (`claimed` ∧ ¬`parked`) — parked sub-workflow parents are cap-exempt, so a cap can never deadlock
  on K parked parents awaiting a capped child. The scheduler's admission additionally counts
  **pending** work, so a fire that would exceed the cap is treated as a missed slot (skip-to-next)
  rather than growing the queue backlog unbounded.
- **One-shot-at-cap retention** — a one-shot schedule that is due while its type is at cap is
  **retained** (not dropped) and retries on the next tick, so it fires **exactly once** even under
  cap pressure; a recurring schedule at cap skips to its next slot.
- **Operator visibility** — an opt-in, nil-safe **missed-fire metric** on the dispatch-metrics
  bridge counts cap-blocked scheduled fires (incremented post-commit, so a rolled-back fire never
  over-counts). `WithCatchupOnce` is present but **reserved** — missed slots currently coalesce to
  a single fire, which equals the default today.
- **Formal capstone** — three TLA+ arms, each machine-checked and bite-proven (a seeded break must
  falsify): **NoDoubleFire** (`specs/M20Scheduling.tla` — the in-transaction re-check under the
  serialized write lock + atomic advance is the arbiter, not the fence), **CapNeverExceeded**
  (`specs/M20Caps.tla` — the in-transaction COUNT makes the cap TOCTOU-free), and **NoWedge**
  (`specs/M20Parked.tla` — cap-exempt parked parents keep the system deadlock-free). A gopter arm
  bites both safety properties over the real `SQLiteStore`.

**Security:** PASSED (0 blocking, 0 code-defect). Three tracked **LOW** residuals (two carried from
M17/M19, one new defense-in-depth observation) are documented and carried to the 1.0 backlog; none
blocks the release.

## [0.18.0-alpha] — 2026-07-20

**M19 — Composition.** Two opt-in composition seams over the existing durable executor:
a workflow node can **spawn and await a child workflow**, and a node can **gate on an approval**.
Both ride the M10 durable park/wake seam — a composing parent parks (`Waiting`) and wakes on a
**completion signal** (no scheduler, no polling). **Fully additive** — the public `Execute` /
`dag.go` / `parallel_execution.go` path is **byte-unchanged** (0-diff re-derived vs `v0.17.0-alpha`),
so 1.0 stays earnable. See
[ADR-0018](docs/architecture/adr/0018-sub-workflow-composition-and-approvals.md) and the
[sub-workflows guide](docs/guides/sub-workflows.md).

**Added (all additive):**
- **Sub-workflow spawn/await** — `AddSubWorkflow(name, child)` (inline def-value child, spawned
  under a deterministic child ID with its own journal), `AddSubWorkflowParked(name, child)` (parks
  and wakes on an out-of-band completion signal via `DeliverAndResume`), and
  `AddSubWorkflowQueued(name, childType)` (the child is dispatched to the M17 work queue and run by
  a worker). `WithResult(parentKey, childDataKey)` declares the child's result DATA key into the
  parent — the uniform result contract across all three. A failing child fails the sub-workflow node
  (INV-01 fail-fast); the child owns its own saga (a parent's M12 compensation never crosses into a
  child's journal).
- **Approval gates** — `AddApproval(name)`: a node that parks until an approval decision is
  delivered (the same park/wake completion-signal seam as a parked sub-workflow).
- **Exec model** — a phased hybrid: inline (def-value) children run in-process on the drive stack;
  type-ref children route through the M17 queue. The route is a deterministic function of the DAG +
  journal (not a runtime pick), so it is crash-resume-stable.
- **SQLite `SignalStore`** — the durable mailbox backing the completion-signal wake for the SQLite
  store (additive, opt-in with a `WithMultiProcess()` store).
- **Nesting-DoS ceiling** — sub-workflow nesting is bounded by a runtime depth ceiling (default 8,
  overridable inline via `Workflow.MaxSubWorkflowDepth`) enforced on **both** the inline and queue
  spawn paths; depth-exceeded is a loud typed error (`ErrSubWorkflowMaxDepth`), never unbounded
  recursion. `Registry.ValidateNoTypeCycles()` is an opt-in build-time static type-cycle check
  (call once at Registry assembly).
- **Formal capstone** — a TLA+ sub-workflow-await arm (`specs/MCM19Composition.tla`) extends the M10
  durable-executor model: it exhausts at `MaxCrashes=1` (62,790 distinct states, 0 violations) with
  four bite-proven composition invariants (idempotent spawn, park/wake-exactly-on-terminal,
  child-fail⇒parent-fail, bounded nesting); the idempotent-spawn invariant is a discriminator
  (RED in the composition config, INERT in the base). Every base config re-runs byte-behavior-
  unchanged (preservation).

**Security:** PASSED (0 blocking). Three tracked **LOW** residuals are documented and carried to the
1.0 backlog; none blocks the release.

## [0.17.0-alpha] — 2026-07-16

**M18 — Operability.** The operator-facing **read-side + control layer** over the M17 dispatch
queue: see what's in the queue / in-flight / wedged, meter dispatch events, and cancel a running
workflow. **Fully additive/opt-in** — the executor (`Execute`/`dag.go`/`workflow.go`) is
**byte-unchanged**, the dispatch write path and `WorkflowQuery` are untouched, so 1.0 stays earnable.
See [ADR-0017](docs/architecture/adr/0017-cancel-of-running-workflow.md) and the
[dispatch guide](docs/guides/dispatch.md#operator-observability-added-m18).

**Added (all additive; the read-model + cancel require a `WithMultiProcess()` store):**
- **`Observability` read-model** — a type-asserted interface (like `Checkpointer`/`ClaimStore`)
  with five granular queries (four are one atomic SELECT; `WorkflowStatus` composes two — its
  dispatch row + its node tally) — `QueueCounts` (per-state counts), `InFlight`
  (claimed items + lease owner + freshness), `StuckWork` (wedged items classified by `StuckReason`:
  `unregistered_type` / `too_old_pending` / `lapsed_claimed`), `WorkflowStatus` (dispatch state +
  per-node journal tally), `WorkerHealth` (per-owner held/live lease counts) — plus aggregate
  **`Snapshot()`** in one `BEGIN DEFERRED` read-txn (mutually consistent, never torn). Read-only:
  the write path is byte-unchanged.
- **Dispatch metrics** — optional **`WithDispatchMetrics(*DispatchMetrics)`** (`nil` = zero-cost).
  In-process atomic event counters (`reclaimAfterDeath`, `fenceRejections`, `supersededAborts`,
  `retriesAttempted`, `deadLetters`) + **`OTelDispatchBridge`** (the counters as observable
  event-counters **plus** live state gauges read from the read-model, via the OTel API). **Distinct
  from** the M14 per-workflow-run metrics (`Workflow.MetricsConfig`/`metrics.Collector`, unchanged) —
  a two-part provenance split: events (transient, reset-on-restart) vs store-derived state gauges.
- **Cancel-of-running** — **`CancelRunning(workflowID)`** + a durable `cancel_requested` column
  (additive migration): cancel a **claimed, mid-`Execute`** workflow → terminal `cancelled`, never
  resumed. A durable **intent flag** (not a terminal flip) is what distinguishes an operator cancel
  from an AF1 graceful-drain/crash (both byte-identical `context.Canceled`). No token to request
  (operator surface); terminalization stays token-gated; a crashed owner's cancelled row is
  terminalized by the reclaimer (liveness).

**Honesty contracts:** the read-model is a purely additive read side (write path byte-unchanged).
**Cancel is cooperative and best-effort** — a 500 ms watcher cancels the run context and `Execute`
acts at its **next level barrier**, so latency is *next level barrier + ≤500 ms*, **not** an instant
kill (a node already mid-level is not interrupted). Cancel ≠ drain (cancel → terminal `cancelled`;
drain → leave `claimed`, resume). Dispatch metrics **reset on process restart** (events, not durable
state). Lease freshness is a **liveness** read, never a safety input.

**No moat regression, no breaking changes:** additive/opt-in only, executor + FlatBuffers format
byte-unchanged, determinism tax unaffected. Formally verified — `specs/WorkQueue.tla` extended with
the `cancel_requested` transition + the **`NoResumeAfterCancel`** invariant (a cancelled workflow is
never resumed-from-frontier), bite-proven by `WorkQueueBreakCancel.cfg`, **non-redundant** with the
prior C2/F1/NoLostWork/AtMostOneClaimedWriter invariants (which stayed EXACT on the enlarged
218-state exhaustive space). Specs-only; zero production change for the formal arm.

## [0.16.0-alpha] — 2026-07-15

**M17 — Work dispatch (competing consumers → a zero-infra distributed job queue).** A **fully
additive, opt-in** layer on the M16 multi-process store: enqueue workflows durably, run a pool of
worker processes that each claim → rebuild → run → terminalize work items off one shared `.db`
file, surviving worker death via reclaim-after-death. No server, no broker. Engages only under
`WithMultiProcess()` + explicit use; the frozen `WorkflowStore` base and the FlatBuffers format are
untouched, so 1.0 stays earnable. See
[ADR-0016](docs/architecture/adr/0016-work-dispatch-queue-registry-pool.md) and the
[dispatch guide](docs/guides/dispatch.md).

**Added (all additive; all require a `WithMultiProcess()` store):**
- **The durable work-queue** — a `work_queue` table + `Enqueue(workflowID, type, input)` (idempotent
  by id, `queued` false = visible no-op) and the atomic **`ClaimNext(ownerID, types…)`** primitive
  (scan-oldest-pending → claim the M16 lease → flip state, **one `BEGIN IMMEDIATE` txn** so N
  workers never double-claim; `ErrNoWork` when nothing is claimable). Terminal transitions
  `MarkDone`/`MarkFailed`/`MarkForRetry`/`CancelPending` are CAS + fencing-token-guarded (a
  superseded worker's terminal write is a 0-row no-op). Reclaim-after-death broadens the scan to
  lapsed-`claimed` rows; the drive resumes from the committed frontier.
- **The type→factory `Registry`** — `NewRegistry()` + `Register(type, DAGFactory)` maps a DATA
  `type` to CODE (a `func() (*DAG, error)`; actions stay non-serializable closures — the moat). A
  worker claims only registered types; an unregistered item stays `pending` + visible.
- **`RunNext`** (one item: claim → rebuild → seed-on-fresh → `Execute` → terminalize) and the
  store-per-worker **`Pool`** (`NewPool` + `Run`, options `WithPoolSize`/`WithMaxAttempts`/
  `WithPollInterval`). **Store-per-worker is a SAFETY requirement** — each worker opens its own
  `*SQLiteStore` for per-worker `tokenState` isolation; a shared store would un-fence superseded
  writes.
- **Stuck-work visibility** — `ListPending(olderThan)` (FIFO, with `Type`/`EnqueuedAt`/`Attempts`)
  to spot unregistered-type or too-old work. New sentinel **`ErrNoWork`** (`errors.Is`-distinct
  from `ErrBusy`/`ErrIO` — a poller sleeps on it, retries on those).

**Honesty contract:** **exactly-once state PERSISTENCE, at-least-once INVOCATION** — the journal is
written once (fencing), but an action body may run **>1** time on a reclaim, bounded by
`maxAttempts` before dead-lettering. Actions must be idempotent. Graceful `Pool` drain leaves
in-flight work `claimed` to lapse + reclaim — it does **not** lose it. **Documented limit
(version-skew):** all live workers must share a type's factory version (the resume guard is
identity-only); a drifted resume is dead-lettered, not mis-run.

**No moat regression, no breaking changes:** additive/opt-in only, format byte-unchanged,
determinism tax unaffected. Formally verified — `specs/WorkQueue.tla` (queue lifecycle, ≥2
processes, nondeterministic lease-lapse; invariants `TypeOK` / `NoReclaimOfTerminal` (C2) /
`AtMostOneClaimedWriter` / `NoSupersededTerminalize` / `NoLostWork`, each bite-proven by a
`WorkQueueBreak*.cfg` seed-break). M16 `MPFencing.tla` + all prior arms re-run and preserved.


## [0.15.0-alpha] — 2026-07-14

**M16 — Multi-process safety (competing consumers).** A **fully additive, opt-in** extension
of `SQLiteStore`: N worker processes can share one `.db` file, each claiming a distinct
workflow and safely handing off after a crash — with no two live workers ever corrupting one
run's journal. Engages only under `WithMultiProcess()`; the single-process path is byte-for-byte
unchanged and the determinism tax is unaffected, so M17 = 1.0 stays clean. Safety rests on
**monotonic fencing tokens** (a stale/zombie write is rejected by a compare-and-swap inside the
checkpoint transaction); **leases** carry only liveness (a re-claim timing heuristic, never a
safety input). See [ADR-0015](docs/architecture/adr/0015-multi-process-safety-leases-fencing.md).

**Added (all additive — the frozen `WorkflowStore` base is untouched; `ClaimStore` is an
optional, type-asserted interface like `Checkpointer`):**
- **`WithMultiProcess()`** — a `SQLiteOption` that opts the store into cross-process mode
  (DSN `_txlock=immediate`; the fencing CAS enabled on every checkpoint write). Default is the
  M15 single-process store, unchanged.
- **`WithLeaseTTL(d time.Duration)`** — sizes the lease duration (default 30s). Size it **above
  your longest expected single-level compute**: an over-running level is fenced and **redone**
  (a liveness cost), never double-committed. Liveness only — the fencing token, not the lease,
  is the safety mechanism.
- **`ClaimStore`** interface (`Claim` / `Renew` / `Release`) + the monotonic **`FencingToken`**
  type. A `SQLiteStore` opened `WithMultiProcess()` implements it; type-assert like
  `Checkpointer`/`WorkflowQuery`.
- **`Workflow.WithMultiProcessLocker(ownerID string)`** — the **sole public MP entry point**;
  wires cross-process claim/fence into the drive, **deriving** the locker from `w.Store` (the
  fencing token lives in that store instance, so deriving it makes the same-instance mismatch
  unrepresentable — the footgun is structurally removed from the public API). Panics if `w.Store`
  is not a `WithMultiProcess` SQLiteStore (fail-loud). `ownerID` is a caller-supplied opaque,
  stable, per-process identity.
- **Typed sentinels** `ErrFencedOut` (superseded — **abort, do not retry**), `ErrClaimLost`
  (lost to a live owner), `ErrBusy` (transient `SQLITE_BUSY` — **safe to retry**). All
  `errors.Is`-reachable; abort (`ErrFencedOut`) and retry (`ErrBusy`) kept distinct.

**Honesty contract:** **exactly-once state PERSISTENCE across processes, at-least-once EFFECTS**
— never unqualified exactly-once. Side effects must be idempotent; re-claim-after-death resumes
from the **last committed frontier**, not a reset to empty.

**No moat regression, no breaking changes:** additive/opt-in only, format byte-unchanged,
determinism tax unaffected. Formally verified — `specs/MPFencing.tla` (≥2 processes,
nondeterministic lease-lapse, per-level `NoStaleOverwrite`, bite-proven) plus a **real
2-OS-process** test (pause past the lease → `ErrFencedOut` + byte-checked journal, with a
sustained-contention `ErrBusy` variant). All prior verification arms re-run and preserved.

**Toolchain:** built + tested with **go1.25.11**; consumers should use **go >= 1.25.8** for the patched standard library (GO-2026-4341 net/url + the os.ReadDir DoS fixes). The go.mod language floor stays `go 1.25.0` (no consumer is stranded); govulncheck is clean on the release toolchain.


## [0.14.0-alpha] — 2026-07-12

**M15 — SQLite-backed WorkflowStore.** A **fully additive** third first-class store that
persists a run **decomposed into rows** (one row per node) rather than as one blob per file.
It is the **WIDEN-not-freeze** outcome of the 1.0-freeze intake: the structural fix for the
M14 deep-durable `O(N²)` re-serialize tail *and* the enabler for durable-visibility queries —
both delivered over the frozen `WorkflowStore` base, foreclosing nothing about the 1.0 freeze.
See [ADR-0014](docs/architecture/adr/0014-decomposed-sqlite-store.md).

**Added (all additive — the frozen `WorkflowStore` base and every existing signature are
unchanged; the new capabilities are optional, type-asserted interfaces):**
- **`SQLiteStore`** + `NewSQLiteStore(path string, opts ...SQLiteOption)` — a decomposed,
  row-based store backed by pure-Go **`modernc.org/sqlite`** (`CGO_ENABLED=0` preserved).
  Schema: `workflows` (run scalars — **no `status` column; run status is DERIVED per-node**) +
  `nodes` (per-node status + output; a `''` sentinel status = output-only node, **not** a
  phantom `Pending`) + `data_kv` (typed) + `waits`. `Load` reconstructs a `WorkflowData`
  byte-identical to the FB/JSON path. **Single-process only** (single-writer connection +
  in-process lease — not multi-process-safe); call `Close()` at shutdown.
- **`IncrementalCheckpointer`** (`SaveDeltaCheckpoint(ChangeSet, *WorkflowData)`) + the
  `ChangeSet` type — the **structural fix for the deep-durable `O(N²)` tail**. The executor
  passes the per-level changed-set → the store UPSERTs only what changed = `O(Δ)` compute and
  writes = a genuine **`O(N)` forward drive**. (Even the delta-free `Checkpointer` fallback is
  already a large absolute win over the M14 blob store — committed deep benchmark: deep-4000
  ≈1.86s vs M14's ≈44.8s, ~24× faster — but keeps the `O(N²)` compute shape; the true `O(N)`
  is from the incremental interface, **not** decomposition alone.) A store without
  `IncrementalCheckpointer` falls back to the full `SaveCheckpoint` unchanged.
- **`WorkflowQuery`** (`ListByNodeStatus`, `ListRollingBack`) — additive indexed visibility.
  Option A **honest primitives** over the real per-node model (run status is DERIVED); the
  caller composes run-level buckets. Two covering indexes; no per-run decode.
- **SQLite durability modes** — `WithSQLiteDurability(SQLiteStrict() | SQLiteBatched(k))`, the
  analogue of the FB `WithDurabilityMode`. `SQLiteStrict` (default) = `synchronous=FULL` +
  `fullfsync=1`, per-commit power-loss-durable; `SQLiteBatched(k)` = `synchronous=NORMAL` +
  WAL + a durable `wal_checkpoint(TRUNCATE)` every `k`th checkpoint, a **≤`k`-level power-loss
  window** (lost levels re-run idempotently). `Syncer.Sync` is the suspend/completion floor in
  both modes. darwin needs `F_FULLFSYNC` (both modes set `fullfsync=1`).

**Durability honesty:** `SQLiteStore` provides **exactly-once state PERSISTENCE and
at-least-once side EFFECTS** (idempotency-keyed) — never unqualified exactly-once.

**No moat regression, no breaking changes:** the durable format is byte-unchanged, the
determinism tax is frozen, gopter (with the SQLite store substituted) + TLA (a new
`specs/DecomposedCheckpoint.tla` set-of-rows crash-atomicity arm, `INV_NoPartialLevel`) hold.
No `.fbs`/format change.

**Changed — Compatibility:**
- **Minimum Go version raised to 1.25.0** (required by the new `modernc.org/sqlite`
  dependency, whose own module declares `go 1.25.0`). The module directive is now
  `go 1.25.0`; a Go 1.24 toolchain can no longer build the library. `CGO_ENABLED=0` is
  still fully supported (`modernc.org/sqlite` is pure-Go).

## [0.13.0-alpha]

**M14 — Pre-1.0 Remediation.** The last breaking-change window before the 1.0 freeze of all
three axes (API, `.fbs` format, interfaces): close the M13-surfaced before-1.0 gaps with
**zero moat regression**. There is **no format change** this milestone (the `.fbs`/generated
tree is unchanged — delta checkpointing was evaluated and dropped, see below).

**Added (additive):**
- **Group-commit durability modes** on `FlatBuffersStore` — `WithDurabilityMode(Strict() |
  Batched(K))` (variadic option on `NewFlatBuffersStore`, old single-arg calls unchanged),
  plus the `Syncer` interface (`Sync(workflowID)`). Default **`Strict`** is the pre-M14
  durable contract **bit-identical on disk**. `Batched(K)` group-commits a full snapshot every
  `K`th checkpoint, taking a 1000-level durable run from ~10.6s to ~0.25s at `Batched(64)`
  (**≈43-48×**, hardware-varying). `Batched(K)` trades a **≤K-level power-loss window** for
  the speed — safe under the existing at-least-once idempotency contract (the lost levels
  re-run); suspend and completion floors force an immediate `fsync` in every mode. Only
  `FlatBuffersStore` batches; `JSONFileStore` stays `Strict`-only. See
  [ADR-0012](docs/architecture/adr/0012-group-commit-durability-modes.md) and the
  [Persistence guide](docs/guides/persistence.md#durability-modes-strict-vs-batched).
- **Metrics enable-hook** — `Workflow.MetricsConfig *metrics.Config` field + `Workflow.GetMetrics()`.
  Set `MetricsConfig` (e.g. `metrics.NewConfig().WithEnabled(true)`) to opt the workflow's
  internally-built `WorkflowData` into operation-metrics collection; read the collected stats
  after `Execute` with `GetMetrics()`, or export via the OpenTelemetry bridge.

**Breaking (all top-level, confirmed small blast radius — this is the pre-1.0 window to get
the frozen contracts right):**
- **Removed the no-op `MetricsMiddleware()`** — it measured a duration and discarded it (never
  recorded anywhere). *Migration:* enable metrics via `Workflow.MetricsConfig` + `GetMetrics()`
  (above); metrics are a `Workflow` concern, not a middleware wrap.
- **Universal `ErrRolledBack` (REM-03)** — a clean (fully-compensated) saga rollback now wraps
  its cause as `fmt.Errorf("%w: %w", ErrRolledBack, cause)`, so `errors.Is(err, ErrRolledBack)`
  is true for **any** rollback while `errors.As(err, &execErr)` still reaches the cause; a
  **partial** rollback still returns `*SagaError`. The sentinel message was generalized to
  `"workflow rolled back"`. *Migration:* replace any bare `err.(*ExecutionError)` on the
  rollback path with `errors.As`. See
  [ADR-0013](docs/architecture/adr/0013-pre-1.0-error-contract-fixes.md).
- **`WithStore().Build()` now errors (REM-04)** — `builder.WithStore(s).Build()` previously ran
  **silently non-durable** (a bare `*DAG` cannot carry a store); it now returns an
  `ErrValidation` directing you to `FromBuilder`. *Migration:* build a store-backed run with
  `workflow.FromBuilder(builder)` then `wf.Execute(ctx)`; omit `WithStore` for a non-durable
  `Build()`. See [ADR-0013](docs/architecture/adr/0013-pre-1.0-error-contract-fixes.md).

**Assessed and dropped (no code):** a typed action helper (`TypedAction`) — already covered by
the existing compile-safe `Key[T]`/`Get[T]`/`Set[T]` typed-data path; ctx-aware compensation
cancel — already implemented (the rollback-deadline ctx already reaches `Compensation.Execute`).
A ctx-*ignoring* compensation can still leak ≤1 goroutine per node (Go cannot force-kill a
goroutine); this stays a **documented accepted limitation**, unchanged from M12.

**Moat holds:** default paths are byte-identical (durable format + gopter + TLA + format
goldens hold by construction); **no determinism tax** (283/277 unchanged on the non-durable
path); the batched-crash semantics are machine-checked in TLA+ (`specs/GroupCommit.tla`,
bite-proven). The in-code version constant is bumped at release.

## [0.12.0-alpha]

**M12 — Saga / Compensation (durable rollback).** A workflow can now *undo itself*: any node
may declare a compensating action via `NodeBuilder.WithCompensation(action)`, and when the run
fails (a hard node failure) or is canceled/times out, the engine runs each **`Completed`** node's
compensation in **reverse-topological order** — unwinding the successful work back-to-front. The
rollback is **crash-safe**: it checkpoints after each reverse level, and a crash *mid-rollback*
resumes into the rollback drive (never re-running forward) and finishes exactly once. It is
**honest**: a typed `SagaError` enumerates the exact partition of the run's completed work —
`{compensated ⊎ failedToCompensate ⊎ skipped}` — so a rollback where a compensation itself fails
never masquerades as clean, and a rolled-back run is never reported successful. The whole
milestone is **ADDITIVE — NO breaking changes**: two new terminal statuses (`Compensated` wire 7,
`CompensationFailed` wire 8), new durable fields (`rolling_back`, `trigger_cause`), and new
builder/API surface (`WithCompensation`, `WithRollbackTimeout`, `SagaError`,
`CompensationIdempotencyKey`, `ErrRolledBack`); existing DAGs, stores, and `DAG.Execute`'s
signature are unchanged, and a workflow that declares **no** compensation takes the pre-M12 path
**byte-for-byte** (the failure trigger is inert). The moat holds: **no determinism tax** (the
non-saga hot path benchmarks identically to the frozen pre-M12 baseline — 283/277 allocs, ±0%),
and the compensation/abort semantics — reverse-topological order, the honest partition, crash-safe
rollback, and trigger-cause fidelity across a crash — are **machine-checked exhaustively in TLA+**
(6 bite-proven invariants over a diamond saga under `MaxCrashes=1`). The in-code version constant
is `0.12.0-alpha`; every tag is a pre-release, so `go get @latest` resolves to it. See
[docs/guides/workflow-patterns.md](docs/guides/workflow-patterns.md),
[docs/architecture/adr/0011-saga-compensation-durable-rollback.md](docs/architecture/adr/0011-saga-compensation-durable-rollback.md),
and [specs/README.md](specs/README.md).

> **Operator note (trust boundary):** compensation runs your declared undo code on the rollback
> path. As with all persisted state (the M9 durable threat model, T5), the store is a trusted
> input — a forged `rolling_back` marker in the store can drive a spurious rollback, and the
> idempotency contract bounds *double*-apply, not a spurious *first* trigger. Protect the store
> (the library sets `0600`; ensure directory ownership/integrity for the embedded/single-tenant
> deployment model). See ADR-0011 and the security notes.

### Added (0.12.0-alpha — M12)
- **`WithCompensation(action)` on `NodeBuilder`** — declare a node's compensating (undo) action.
  A node with a compensation that `Completed` is compensated on rollback; without one it is a
  rollback no-op (nothing to undo).
- **`Compensated` (8th) and `CompensationFailed` (9th) terminal `NodeStatus` values** — additive
  FlatBuffers wire slots 7 and 8. `Compensated` = the node's effect was successfully undone;
  `CompensationFailed` = the compensation itself failed (best-effort continues; the effect is
  **not** undone and the `SagaError` surfaces it).
- **`SagaError`** — a typed error enumerating the exact `{Compensated, FailedToCompensate,
  Skipped}` partition of the run's completed nodes, wrapping the trigger `Cause` (`errors.As`
  reaches both). Returned when ≥1 compensation failed; a clean rollback returns the trigger cause,
  never a false-clean nil.
- **`WithRollbackTimeout(d)`** — a scoped deadline bounding the rollback (default 5m; negative =
  unbounded). A hung compensation can never hang the run — past the deadline the node is recorded
  `CompensationFailed` and the rollback proceeds.
- **`CompensationIdempotencyKey(ctx)`** — the stable per-node dedup handle a compensation reads.
  Rollback is **at-least-once** (a crash mid-rollback re-runs the level); the key is byte-identical
  across the re-run so a downstream system can dedupe. **Compensations MUST be idempotent** — this
  is a correctness contract, not a nicety.
- **`ErrRolledBack`** — the never-nil floor: a rolled-back run whose trigger cause is not
  reconstructable still surfaces this sentinel, never `nil` (a rolled-back run is never reported
  successful).
- **Durable `trigger_cause` discriminator** — journals *why* a rollback was triggered
  (failure / canceled / deadline) so a resumed rollback recovers the true cause across a crash
  (a cancel stays a cancel, not a mis-inferred node failure).
- **Formal + property verification** — a TLA+ compensation/abort arm (6 bite-proven invariants,
  exhaustive under `MaxCrashes=1`) and gopter properties over saga DAGs (reverse-topo order, the
  honest partition, crash-at-every-position resume).

## [0.11.0-alpha]

**M11 — Conditional Branching (ChoiceNode + OR-join).** A workflow can now *branch on
data*: a `ChoiceNode` evaluates a predicate over `WorkflowData` to activate exactly one
branch and **bypass** the others, with a downstream `MergeNode` that **OR-joins** them —
firing on whichever branch was taken. This is the first true conditional control flow in
the engine (previously every node was strict-AND: a merge below a choice always cascaded
to `Skipped`). The whole milestone is **ADDITIVE — there are NO breaking changes**: a new
terminal `Bypassed` NodeStatus (additive FlatBuffers wire slot 6), new builder helpers
(`AddChoice` / `AddMerge`), and a build-time reconvergence validator; existing DAGs,
stores, and `DAG.Execute`'s signature are unchanged, and a workflow that uses no
ChoiceNode behaves exactly as before. Crucially there is **no determinism tax** — routing
is *data* (a predicate over persisted state), never replayed workflow code — and the
OR-join semantics (including the bypass-satisfies-vs-failure-blocks separator, across a
crash) are **machine-checked exhaustively in TLA+**. The in-code version constant is
`0.11.0-alpha`; every tag is a pre-release, so `go get @latest` resolves to it. See
[docs/guides/workflow-patterns.md](docs/guides/workflow-patterns.md),
[docs/architecture/adr/0010-conditional-branching-bypassed-status.md](docs/architecture/adr/0010-conditional-branching-bypassed-status.md),
and [specs/README.md](specs/README.md).

### Added (0.11.0-alpha — M11)
- **`Bypassed` — the 7th, terminal `NodeStatus`.** A branch not taken by a `ChoiceNode` is
  marked `Bypassed` (distinct from `Skipped` on purpose — bypass is a deliberate not-taken,
  `Skipped` is a failure/skip cascade — so failure diagnostics stay honest). It has its own
  additive FlatBuffers wire slot (6) and round-trips through the file stores.
- **`ChoiceNode` — `WorkflowBuilder.AddChoice(name).When(pred, branch).Otherwise(branch)`.**
  A data-driven router: the predicate reads `WorkflowData`, branches are tried in declared
  order (**first-match**), and the unmatched branches are bypassed. A no-match with no
  `Otherwise` cascades downstream to `Skipped` (`ErrNoBranchMatched` when the choice itself
  has no viable branch).
- **`MergeNode` / OR-join — `WorkflowBuilder.AddMerge(name).From(tail1, tail2, ...)`.**
  Reconverges a `ChoiceNode`'s branch tails: it **fires iff ≥1 taken tail completed** (the
  always-completed choice edge is excluded from the count), is itself `Bypassed` when every
  branch was bypassed (composes downward), and **fail-fasts** if the taken branch failed.
  Pass-through by default; an optional join action is set via `.WithAction(...)`.
- **Build-time reconvergence validator.** Only structured, single-`ChoiceNode`, local
  OR-joins are expressible — every unstructured shape is a typed build error
  (`ErrUnstructuredMerge`, `ErrSharedBranch`, `ErrDanglingMerge`) rather than a runtime
  surprise. This strictness is what keeps the OR-join *local* and exhaustively verifiable.
- **TLA+ OR-join arm (the moat).** The refining spec gains a conditional-branching arm with
  five bite-proven safety invariants (exactly-one-branch-taken, merge-fires-iff-≥1-taken,
  no-bypassed-descendant-runs, the bypass-vs-failure separator, and failed-choice-skips)
  proven exhaustively — including across a crash — with all M10 invariants preserved.

**Not in this release** (deliberate, to protect exhaustive verification / the moat):
unstructured van-der-Aalst OR-join, loops, dynamic `Map` / sub-DAG, and empty-branch merges
(a `ChoiceNode` wired directly to a `MergeNode` with no intervening node — use a pass-through).

## [0.10.0-alpha]

**M10 — Durable Continuations (Tier 2: suspend / resume).** A workflow can now *park*
mid-run — waiting on a durable timer, an external signal, or a data condition — and
re-enter later exactly where it left off, with **no process needing to stay alive** in
between. It is built directly on the M9 crash-resume seam ("suspend is a crash you
chose"): a parked run drains to the level barrier, flushes the M9 checkpoint (now
carrying wake metadata), and `Execute` returns the typed **`ErrSuspended`**; waking is
the M9 resume path re-entered. The whole milestone is **ADDITIVE — there are NO breaking
changes**: a new non-terminal `Waiting` NodeStatus (additive FlatBuffers wire slot), new
node constructors + builder helpers, and new signal-delivery methods; existing DAGs,
stores, and `DAG.Execute`'s signature are unchanged, and a workflow that never uses a
suspension node behaves exactly as before. Crucially there is **no determinism tax** —
a durable timer is stored as *data* (an absolute fire time re-armed on load), never by
replaying workflow code. The in-code version constant is `0.10.0-alpha`; every tag is a
pre-release, so `go get @latest` resolves to it. See [STABILITY.md](STABILITY.md),
[docs/guides/persistence.md](docs/guides/persistence.md), and
[specs/README.md](specs/README.md).

### Added (0.10.0-alpha — M10)
- **`Waiting` — the 6th, non-terminal `NodeStatus`.** A declared suspension node that
  parks is marked `Waiting` (not terminal, not `Skipped`); it drives `Execute` to drain
  the level and return `ErrSuspended` at the barrier. The status has its own additive
  FlatBuffers wire slot, so it round-trips through the file stores. A persisted `Waiting`
  node ⟺ `Execute` returned `ErrSuspended` (a durable park actually succeeded).
- **`ErrSuspended` sentinel + suspend / re-enter core.** `Workflow.Execute` /
  `DAG.Execute` return `ErrSuspended` (distinguish with `errors.Is`) when a declared
  suspension node parks. Only a *declared* suspension node may park — an `ErrSuspended`
  from an ordinary action is a misuse and surfaces as an error. Suspension requires
  running via `Workflow.Execute` with a `Store` (a non-durable park is refused). Re-enter
  by calling `Execute` again with the same `WorkflowID` + store + DAG — the same path M9
  resume uses.
- **Durable timers — `NewTimerNode(name, d)` / `WorkflowBuilder.AddTimer(name, d)`.** A
  timer node parks until an **absolute** fire time (persisted in the checkpoint, re-armed
  on load), so it survives process exit with no determinism tax. The clock is injectable
  via `WithClock(Clock)` on the builder or workflow for deterministic tests.
- **Wait-for-signal — `NewWaitForSignalNode(name, signalName)` /
  `WorkflowBuilder.AddWaitForSignal(name, signalName)`.** Parks until a named external
  `Signal` is delivered to the run's durable inbox, then completes.
- **Wait-for-condition — `NewWaitForConditionNode(name, predicate)` /
  `WorkflowBuilder.AddWaitForCondition(name, predicate)`.** Parks while a
  `func(*WorkflowData) bool` predicate is false; completes when it becomes true (e.g.
  after a signal mutates the data).
- **Signal delivery — `Signal` + `DeliverSignal` on every built-in store +
  `Workflow.DeliverSignal(sig)` / `Workflow.DeliverAndResume(ctx, sig)`.** `Signal`
  carries an `ID` (the inbound analog of `IdempotencyKey`) for dedupe. The three built-in
  stores (`InMemoryStore` / `JSONFileStore` / `FlatBuffersStore`) implement a durable
  inbox; `DeliverAndResume` delivers then re-enters `Execute` to wake the run.
- **`Locker` interface + `NewInProcessLocker()`.** A single-writer lease guarding
  concurrent wake/deliver against a run in flight (in-process now; a distributed lease is
  future work).

### Contract (0.10.0-alpha — M10)
- **At-least-once signal delivery — signal *apply* MUST be idempotent.** A signal may be
  delivered (and applied) more than once across a crash/wake; re-delivering the same
  `Signal.ID` is deduped by construction, and the wait-for-signal apply is idempotent.
  Hard exactly-once (a single same-transaction store) is deferred to the SQLite store
  (M9.x). This is the inbound analog of the M9 at-least-once execution contract.

### Verified (0.10.0-alpha — M10)
- **TLA+ `M10DurableExecutor.tla` — exhaustive suspend / resume capstone.** A refining
  durable model (the M9 `DurableExecutor.tla` left byte-unchanged) adds the non-terminal
  `Waiting` status and the `Suspend` / `Wake` / `FireTimer` / `SendSignal` machinery. It
  defeats the hollow-liveness trap the `Waiting` state invites with the
  **`WakeReady`-conditioned `Stuck` arm**: a node whose wake event has fired is `Stuck`
  (the engine MUST wake it) while a node still legitimately waiting may rest — so
  `Termination` is conditional on event-fairness, not vacuously true. Checked
  exhaustively by TLC at `MaxCrashes=1`: all M9 safety invariants re-verified under
  suspend/wake/crash, plus the M10 safety invariants `WaitingSound`, `NoDoubleFire`,
  `NoSignalLost`, `NoDoubleApply`, `SuspendPreservesJournal`, `NoResurrection`, the
  `WokeOnlyWhenReady` action property, and `Termination` liveness. Every new property is
  mutation-proven to bite (`NoDoubleApply`'s teeth are an accumulate-style property that
  bites only at `MaxCrashes>0` — which is why the capstone raised `MaxCrashes` 0→1), and
  qa independently re-ran the suite. See [specs/README.md](specs/README.md).
- **Note:** `ChoiceNode` and dynamic `Map` / sub-DAG are **not** in this release — they
  are deferred to M11 (dynamic sub-graph instantiation is the only piece that would break
  exhaustive verification). *(`ChoiceNode` + OR-join delivered in [0.11.0-alpha] above;
  dynamic `Map` / sub-DAG remain deferred.)*

## [0.9.0-alpha]

**M9 — Durable Execution Core (Tier 1: crash-resume).** A process can now crash mid-run
and resume from where it left off, re-running only the work that had not completed. The
whole milestone is **ADDITIVE — there are NO breaking changes** (in contrast to the
breaking `0.8.0-alpha`): the new durability is an *optional* `Checkpointer` interface a
store may implement, a new `IdempotencyKey` helper, and internal hardening of the file
writes. Existing code, the `WorkflowStore` interface, and `DAG.Execute`'s signature are
unchanged; a store that does not implement `Checkpointer` behaves exactly as before. The
in-code version constant is `0.9.0-alpha`; every tag is a pre-release, so `go get @latest`
resolves to it. See [STABILITY.md](STABILITY.md) and
[docs/guides/persistence.md](docs/guides/persistence.md).

### Added (0.9.0-alpha — M9)
- **Durable crash-resume via an optional `Checkpointer` interface.** A `WorkflowStore` MAY
  implement `Checkpointer { SaveCheckpoint(*WorkflowData) error }`. When it does,
  `Workflow.Execute` flushes the run's state at each completed level barrier (the
  per-level checkpoint, wired through `ExecutionConfig` — `DAG.Execute`'s signature is
  unchanged). The three built-in stores implement it: `JSONFileStore` /
  `FlatBuffersStore` checkpoint atomically; `InMemoryStore` checkpoints into its map. A
  store that does NOT implement `Checkpointer` keeps the prior save-at-boundaries-only
  behavior with zero overhead.
- **Resume = re-run `Execute` with the same `WorkflowID` + store + DAG.** Nodes the journal
  records `Completed` are skipped and their outputs rehydrated; every not-done node —
  including any node in flight at the crash — re-runs. No new `Resume()` method is needed.
- **Graph-identity guard.** If the persisted state references a node the current DAG no
  longer contains, resume is rejected with `ErrValidation` (the node-identity analog of
  workflow versioning) rather than silently mis-resuming a changed graph.
- **`IdempotencyKey(data *WorkflowData, nodeName string) string`.** A deterministic,
  replay-stable dedupe key for side-effecting actions, derived ONLY from
  `(WorkflowID, nodeName)` so it is byte-identical across a crash-resume re-run. Stable
  format (a compatibility contract): `hex(SHA-256( uint64-LE(len(workflowID)) ||
  workflowID || nodeName ))`. See the at-least-once contract below.

### Fixed (0.9.0-alpha — M9)
- **Atomic file writes (torn-write guard).** Both file stores previously wrote via a bare
  `os.WriteFile`, which a crash mid-write could leave torn/partial. `Save` and
  `SaveCheckpoint` now write via temp-file + `fsync` + atomic `rename` (with a parent-dir
  fsync), so a crash leaves either the prior file or the new file fully intact, never a
  mix. This is both the durability foundation for checkpointing and an independent fix to
  a latent corruption-on-crash bug.

### Contract (0.9.0-alpha — M9)
- **At-least-once on any non-completed node — side effects MUST be idempotent.** On resume,
  any node that had not reached `Completed` when the process died — *including a node that
  was in flight* — re-runs, because the crash can land after a side effect but before that
  node's completion was checkpointed. This is the same guarantee Temporal / DBOS / Restate
  impose; it is a contract, not a bug. Make side-effecting actions idempotent (use
  `IdempotencyKey` to drive downstream dedupe). Documented in
  [STABILITY.md](STABILITY.md) and the persistence guide.

### Verified (0.9.0-alpha — M9)
- **Crash-resume serialization fidelity (int64).** A gopter property over the real
  checkpoint `Save → reload` path asserts every value's exact type and magnitude survives
  (the int64 killers — `MaxInt64` / `MinInt64` / the 2^53 boundary — ride every
  iteration), guarding the durability multiplier of the v0.7.1 int64-via-float64 saga.
  Mutation-proven (reverting the `UseNumber` codec falsifies it).
- **TLA+ `DurableExecutor.tla` — machine-checked resume-equivalence.** A new durable model
  (the base `Executor.tla` left byte-unchanged) adds `Checkpoint` / `Crash` / `Recover` and
  proves, exhaustively across continue-on-error / hard-fail / clean scenarios: the retained
  base safety invariants under crash/recover, **`ExecFidelity`** (a node reported done/
  failed actually executed — the output arm of resume-equivalence), **`StatusConvergence`**
  (every settled state reached with crashes is one a no-crash run could reach — the status
  arm), **`NoDoubleCommit`** (a checkpointed-`done` node never re-runs), and `Termination`
  including post-crash recovery. Every new property is mutation-proven to bite. See
  [specs/README.md](specs/README.md).

## [0.8.0-alpha]

**M8 Phase B — pre-1.0 hardening & consolidation.** The post-v0.7.4 batch from the
deep-review roadmap: it sharpens the execution/error/status contracts for the eventual
1.0, shrinks the public surface, and adds span-per-node tracing. **Pre-1.0, this release
cuts decisively — there are no deprecation cycles or kept aliases** (see the BREAKING
sections). The in-code version constant is `0.8.0-alpha`; every tag is a pre-release, so
`go get @latest` resolves to it. See [STABILITY.md](STABILITY.md).

### BREAKING CHANGES — Removed (0.8.0-alpha — M8 Phase B)
- **`NodeStatus.NotStarted` dropped.** The status enum is now 5 states —
  `Pending` / `Running` / `Completed` / `Failed` / `Skipped`. `NotStarted` was vestigial
  (never written by the engine) and had no FlatBuffers wire slot, so it could not
  round-trip. `Pending` is now the real written initial state (see Added).
- **Process-global metrics facade removed.** Metrics are per-instance only. The
  package-level `Enable` / `Disable` / `TrackOperation` / `Reset` / `Apply` / `Report`
  (and the rest of the standalone facade) are gone, along with the dead lock-contention
  apparatus. There is no process-global metrics state. The per-instance
  `MetricsCollector` and `OTelBridge`/`NewOTelBridge` are unchanged.
- **Five dead aliases removed:** `WithStateStore`, `WithRetry`, `ListNodeStatuses`,
  `NewWorkflowFromBuilder`, `GetNodeByName`.
- **Duplicate config presets removed:** `ReadOptimized` and `HighConcurrency` (byte-identical
  duplicates) and `Production` (its only trait was 1% metrics sampling, moot now that metrics
  default OFF). Presets collapse to `Default` + `LowMemory`.
- **`pkg/workflow/arena` internalized** to `internal/` (zero external importers); the
  `GetArenaStats` / `ResetArena` accessors and the two arena constructors are removed.
- **`SaveToFlatBuffer` / `LoadFromFlatBuffer` shims removed** — their own deprecation
  markers admitted they used JSON, not FlatBuffers.

### BREAKING CHANGES — Changed (0.8.0-alpha — M8 Phase B)
- **`DAG.Execute` now returns an aggregated `*ExecutionError`.** On a fail-fast halt it
  reports *every* node that failed in the halting level via
  `ExecutionError{FailedNodes []NodeError}` (previously only the first failure was
  returned, silently dropping concurrent siblings). `Unwrap() []error` lets `errors.Is`
  reach each node's error and any sentinel it wraps. The `Error()` string carries only
  node names and the actions' own error strings — never `WorkflowData` values, keys, or
  paths. A pure continue-on-error run (no fail-fast failure) still returns `nil`; coe
  failures stay tolerated and observable via `GetNodeStatus`.
- **Cancellation now wins over node failures.** If the context is cancelled or times out,
  `Execute` returns the wrapped ctx error (`errors.Is(err, context.Canceled)` /
  `context.DeadlineExceeded`) — never an `*ExecutionError` — regardless of where the
  cancel landed or whether a genuine failure coexisted. Incidental cancel-induced node
  errors are dropped; genuine failures remain observable via status. No `Cancelled`
  status was added.

### Added (0.8.0-alpha — M8 Phase B)
- **Real `Skipped` status.** A node is marked `Skipped` iff it did not run AND at least
  one dependency is in a terminal non-resolving state (a non-continue-on-error dependency
  that `Failed`, or a dependency that was itself `Skipped`); the rule is transitive.
  Independent nodes that were simply never reached (e.g. a run cancelled or halted before
  them, with no failed/skipped dependency) stay `Pending`, not `Skipped`. `Skipped` is not
  a failure — it never appears in `ExecutionError`.
- **`Pending` is now the written initial state.** Every node is set to `Pending` when
  `Execute` begins, so `GetNodeStatus` is total over the DAG (a never-reached node is
  observably `Pending` rather than absent from the map).
- **OpenTelemetry tracing — span per executed node.** Opt in with
  `WithTracerProvider(tp)` on `ExecutionConfig`, `DAG`, or `WorkflowBuilder`. Each executed
  node gets a span named after the node, a child of a parent `workflow.execute` span, with
  `node.status` / `node.retry_count` attributes and `RecordError` on failure. Skipped nodes
  get no span (a `workflow.skipped_count` parent attribute instead). API-only (the host
  owns the SDK), off by default (a nil provider resolves to a no-op tracer, zero overhead),
  and subject to the same no-leak discipline as `ExecutionError`.
- **Per-instance metrics isolation** — two `WorkflowData` instances never share metrics
  state (pinned by a discriminating regression test).
- **Mutation testing (go-gremlins) in CI** — a non-blocking, informational job scoped to
  the core executor/data files; see [docs/development/mutation_testing.md](docs/development/mutation_testing.md)
  for the accepted-survivor baseline and how to run it.

### Note (0.8.0-alpha — M8 Phase B)
- **`JSONFileStore` is un-deprecated** and is a first-class, supported store (it has
  out-of-tree consumers and its JSON is the better format for hand-recovery). Its
  `MigrateToFlatBuffers` path is now bounded (no unbounded `os.ReadFile`).

## [Unreleased]

Historical milestone record for M4–M8 (the detailed batch notes below predate the
`[0.8.0-alpha]` section above, which is the released summary of M8 Phase B). Version
lineage: M5 set `0.5.0-alpha`; the 0.6 line was never cut as a const; M7 close set
`0.7.0-alpha`; 0.7.1–0.7.3 patched the first-CI-run findings; `0.7.4-alpha` was the
M8 Tier-1 "polish & honesty" batch; **`0.8.0-alpha` is the M8 Tier-2 / Phase B batch**
(see `version.go` and the `[0.8.0-alpha]` section). Every tag is a pre-release, so
`go get @latest` resolves to the latest (`v0.8.0-alpha`). See [STABILITY.md](STABILITY.md).

### Changed (0.7.4-alpha — M8 Tier-1)
- **Metrics are now OFF by default + a metrics-free fast path on the data plane.**
  Observability is opt-in (matches the OTel "host owns it" philosophy); removes a
  measured ~3× per-op tax on `Set`/`Get`/`SetNodeStatus` when unused. Enable via the
  per-instance `MetricsConfig`.
- **Dropped string interning from the read path** — `Get*`/`Has*` no longer take the
  interner lock (Go maps key by value, so it bought nothing on reads); interning
  stays on the write path.
- **Symmetric bounded reads on the JSON load paths (closes M5-SEC-01).** `JSONFileStore.Load`
  and `WorkflowData.LoadFromJSON`/`LoadFromFlatBuffer` now read via
  `io.LimitReader(cap+1)` with a strict over-cap reject (`ErrCorruptData`) + an
  element-count cap — mirroring the FlatBuffers path, no `os.Stat` TOCTOU.
- **Coverage gate hardened** from a knife-edge `<90` to a hard-floor + per-package
  ratchet (catches silent erosion above the floor; absorbs jitter).
- **Explicit persistence trust contract** documented in STABILITY.md (per-store
  guarantees, caller trust boundary, honest availability ceiling).

### Fixed (0.7.4-alpha — M8 Tier-1)
- **Context cancellation now halts scheduling between levels** — a cancelled
  workflow no longer launches subsequent levels; `Execute` returns the ctx error.
- **`Workflow.Execute` no longer swallows `Store.Load` errors on resume** — a corrupt
  persisted state surfaces instead of silently starting fresh.

### Added (0.7.4-alpha — M8 Tier-1)
- Runnable godoc `Example_*` functions (build→Execute, string + typed `Key[T]` data,
  store round-trip) so pkg.go.dev shows compile-checked usage; `doc.go` rendering fixed.
- Test coverage for the FlatBuffers all-types Save→Load dispatch (previously only
  int64/string were exercised).

### Changed
- **Dead-code prune + docs accuracy (0.7.3-alpha).** Removed the orphaned
  `internal/workflow/concurrent` package (zero production importers after the
  0.7.2 `concurrent_map.go` deletion) and its coverage/property-test gate entries;
  swept the now-dangling references to it from the docs. Corrected the install/
  versioning docs: all tags are pre-releases (no stable `v1`+ release), so
  `go get @latest` resolves to the highest pre-release (`v0.7.3-alpha`) — the prior
  notes wrongly implied a stable `v0.1.0` and that `@latest` wouldn't select the
  current release. Removed the ancient `v0.1.0-alpha`/`v0.1.1-alpha` tags. No
  library-facing API or behavior change.
- **Test coverage gate cleared honestly (0.7.2-alpha).** The first CI run of
  `v0.7.1-alpha` failed the per-package coverage gate (`pkg/workflow` 88% vs the 90%
  threshold). Closed it the honest way rather than padding or lowering the bar:
  deleted the entirely-dead `pkg/workflow/concurrent_map.go` (an unexported,
  test-only wrapper over `internal/workflow/concurrent` with zero production
  callers) and added behavior-asserting tests for genuinely-public untested API
  (`WithExecutionConfig`, builder/DAG error paths, `GetFloat64`/`GetInt` conversions,
  the int64 JSON round-trip incl. `MaxInt64`, store `Delete`). `pkg/workflow` → 90%.

### Fixed
- **int64 JSON-persistence fidelity (0.7.1-alpha).** `WorkflowData.LoadFromJSON`
  (and `JSONFileStore` save/load) decoded JSON numbers through `interface{}` →
  `float64`, silently losing precision for int64 magnitudes above 2^53 (e.g.
  `MaxInt64` rounded to 2^63, then `int64(2^63)` overflowed — platform-defined, so
  it passed on arm64 and corrupted on amd64). Now decoded with
  `json.Decoder.UseNumber()` + `json.Number.Int64()`, preserving the full int64
  range exactly and matching the FlatBuffers `value_long` path. Surfaced by the
  first CI run of `TestCrossBackendParity` on amd64.
- **release workflow.** `release.yml` referenced the SLSA Go *builder* workflow with
  builder-style inputs (invalid → the workflow failed to parse). Switched to the
  generic SLSA generator attesting the released artifact (SBOM) by digest, which is
  the correct tool for a library (no built binary).

### Added
- **Typed-key data API (milestone M7)** — an additive, type-safe layer over the
  string-keyed `WorkflowData.Set`/`Get`: `Key[T]` (with `NewKey[T](name)` and
  `Name()`) plus the package-level generic functions `Set[T]`, `Get[T]`
  (comma-ok; returns `(zero, false)` on absent-or-type-mismatch, never panics),
  and `GetOr[T]`. Producer and consumer share a typed `Key`, so type mismatches
  are compile errors. Values live in the same underlying store as the string API,
  so the two fully interoperate; the typed layer adds no state and inherits
  `WorkflowData`'s locking. (Go forbids type-parameterized methods, hence
  package-level functions.) See
  [api-reference.md → Typed-Key Data API](docs/reference/api-reference.md#typed-key-data-api-added-v070).
- **Per-node continue-on-error (milestone M7)** — `Node.WithContinueOnError()` and
  `NodeBuilder.WithContinueOnError()`, plus the `Node.ContinueOnError` field. A
  node so marked still records `Failed` on failure, but the failure no longer
  cancels its siblings or fails the workflow; dependents run and observe its
  `Failed` status. The dependency guard treats a continue-on-error `Failed`
  dependency as *resolved* (`DEC-P21-depguard`); a normal `Failed` dependency
  still blocks fail-fast. `DAG.Execute` returns `nil` iff every
  non-continue-on-error node succeeded. The default (unset) behavior is unchanged.
  See [api-reference.md → Failure Semantics](docs/reference/api-reference.md#failure-semantics).
- **Formal & property-based verification of the executor (milestone M7)** —
  `pkg/workflow/invariants_property_test.go` is a gopter property suite over random
  DAGs (topological order, peak concurrency within `MaxConcurrency`, run-once
  completeness, dependencies-before-run, and the continue-on-error/fail-fast
  failure semantics), gated in `go test ./...`. `specs/` adds a TLA+/PlusCal model
  of the level executor (`Executor.tla` + `MCExecutor.tla` with three `.cfg`
  scenarios), TLC-checked for safety (concurrency bound, dependencies-before-run,
  fail-fast halting) and liveness (termination / deadlock-freedom). See
  [`specs/README.md`](specs/README.md) for the honest scope.
- **OpenTelemetry metrics bridge (milestone M6)** — `pkg/workflow/metrics`
  gains `OTelBridge` and `NewOTelBridge(c *MetricsCollector, mp metric.MeterProvider)`
  (plus `(*OTelBridge).Shutdown`), bridging the existing metrics to OpenTelemetry
  via the OTel metrics **API only** (no SDK in the library's non-test dependency
  graph; the host owns the SDK/exporter). It registers 6 observable instruments
  under `flow_orchestrator.operation.*`. A separate-module
  `examples/observability/` and the [Observability guide](docs/guides/observability.md)
  ship with it.
- **CI/release hardening (milestone M5)** — the curated `golangci-lint` v2 set now actually
  runs in CI (pinned **v2.12.2**, matching the `Makefile`; the prior 4-milestone "dark lint"
  came from a floated `latest` running v1 against a v2 config plus CI never triggering on the
  branch). CI now triggers on `anvil-m1`/`main` pushes and all PRs, runs a `[1.24.x, 1.25.11]`
  Go matrix (go.mod floor + patched dev toolchain), and gates on build, `go vet`, `gofmt`,
  `go test ./... -race`, and `govulncheck` (pinned `v1.4.0`, blocking on *called*
  vulnerabilities). GitHub Actions are SHA-pinned.
- **Contributor-experience files (milestone M5, REL-01)** — root `CONTRIBUTING.md`,
  `CODE_OF_CONDUCT.md` (Contributor Covenant), `.github/ISSUE_TEMPLATE/` (bug + feature),
  `.github/PULL_REQUEST_TEMPLATE.md`, and honest README maturity/coverage badges.
- **Layered bounds guard on `FlatBuffersStore.Load` (milestone M4)** — malformed, truncated, or
  absurd-element-count `.fb` input is rejected *before* the FlatBuffers decode (a file-size cap,
  a root-offset and minimum-length sanity pre-check, and per-element count caps), returning
  `ErrCorruptData` with `data == nil` and no panic. The M1 `recover()` remains as a residual
  backstop. Bounds are internal default constants (64 MiB file size, 1 Mi elements) — **no new
  public surface**. See [ADR-0008](docs/architecture/adr/0008-layered-bounds-guard-trust-reratify.md).
- `FuzzFlatBuffersStoreLoad` fuzz harness with a seeded malformed corpus and regression-seed
  replay wired into the normal test suite (M4).

### Changed
- **Version constant bumped to `0.5.0-alpha`** (M5; folds in M4's skipped bump). The
  authoritative release version remains the git tag, cut post-release; the constant is the
  in-code dev marker.
- **Install guidance is now honest** (M5, REL-02): `docs/getting-started/*` use a working
  install line plus a "Versioning" note. *(Historical: at M5 the latest tag was `v0.1.1-alpha`,
  which predated the M2–M5 hardening. That tag — and `v0.1.0-alpha` — were later deleted; the
  only published tags are now `v0.7.0/0.1/0.2-alpha`, and `@latest` resolves to `v0.7.2-alpha`.
  The install docs reflect the current state.)*
- **FlatBuffers `Load` size cap is now race-free** (M5, SEC-01): enforced atomically by reading
  through an `io.LimitReader(cap+1)` rather than `os.Stat`-then-`os.ReadFile`, removing the
  TOCTOU window. Posture and bounds unchanged.
- The persistence trust contract is **re-ratified, not re-opened** (M4): "malformed input is
  rejected before structural traversal," not merely recovered-from-panic. Posture unchanged
  (caller-controlled; ceiling = availability; NOT adversarial-proof). The semantic-forgery
  residual is disclosed explicitly — the guard checks structure, not meaning, so a
  well-formed-but-hostile file can still load. See `docs/guides/persistence.md` and ADR-0008.

## [0.3.0-alpha] - 2026-06-15

"API Truth & Surface Cleanup" (milestone M3). Aggressive pre-1.0 cleanup so the public
`pkg/workflow` surface tells the truth before later milestones harden, gate, and instrument
it. See [STABILITY.md](STABILITY.md) for the going-forward contract.

### Added
- `ExecutionConfig.MaxConcurrency` is now **wired end-to-end** into `DAG.Execute` — the
  per-level concurrency limit is configurable, with a bounded default of 16.
- `WorkflowBuilder.WithExecutionConfig(ExecutionConfig)` and `DAG.WithExecutionConfig(ExecutionConfig)`
  hooks to set the execution config.
- `DefaultMaxConcurrency` constant (16).
- Store/persistence error sentinels for `errors.Is` branching: `ErrNotFound`,
  `ErrValidation`, `ErrCorruptData`, `ErrIO` (wrapped with `%w`; `ErrCorruptData` keeps a
  generic public message so it does not leak file paths). Distinct from the existing
  action-execution sentinels (`ErrInputNotFound`/`ErrInvalidInput`/`ErrExecutionFailed`) —
  the two families are intentionally not aliased.

### Changed
- **BREAKING**: Moved internal packages out of `pkg/`: the generated FlatBuffers code
  (`pkg/workflow/fb/workflow` → `internal/workflow/fb/workflow`), the concurrent-map
  implementations (`pkg/workflow/concurrent` → `internal/workflow/concurrent`), and the
  misc helpers (`pkg/workflow/utils` → `internal/workflow/utils`).
  *Migration:* these were infrastructure/generated code with no intended external use; do
  not import them. Use the public `pkg/workflow` API.
- **BREAKING**: Unexported in-package-only helpers: `ExecuteNodesInLevel` →
  `executeNodesInLevel`; `StatusToFBStatus` (FB converter); the `ConcurrentMap`/
  `ReadOptimizedMap` family; the `StringInterner` family.
  *Migration:* these had no external callers; drive execution via `DAG.Execute` and the
  builder.
- **BREAKING**: `DefaultConfig().MaxConcurrency` default changed **4 → 16**. *Effective*
  concurrency is unchanged — the live execution path was already running a hardcoded 16; the
  default now matches it, and the value is honored end-to-end. A non-positive value coerces
  to 16; concurrency is never unbounded.

### Removed
- **BREAKING**: Deleted the unused standalone parallel executor:
  `ParallelNodeExecutor`, `NewParallelNodeExecutor`, and `ExecuteNodes`.
  *Migration:* use `ExecutionConfig.MaxConcurrency` via `WithExecutionConfig` on the builder
  or DAG — `DAG.Execute` now honors it directly.
- **BREAKING**: Removed inert `WorkflowDataConfig` fields `MaxInternStringLength` and
  `InternStringCapacity` (and the preset assignments to them). They were written by config
  presets but never read by the interner, so removal is **not a behavior change**.
  *Migration:* delete any assignments to these fields. (Configurable interning may return as
  an honest feature in a future release.)
- **BREAKING**: Removed the inert `ExecutionConfig.PreserveOrder` field (never wired).

### Fixed
- Documentation reconciled to the cleaned surface (`docs/reference/configuration.md`,
  `docs/reference/api-reference.md`, `docs/guides/performance-optimization.md`): the
  previously-documented phantom `MaxConcurrency` knob, the deleted `ParallelNodeExecutor`,
  the removed intern knobs, and the now-internal concurrent-map API.

## [0.2.0-alpha] - 2026-06-15

"Persistence Fidelity" (milestone M2). Integer round-trip fidelity for the FlatBuffers store,
plus the M1 correctness/security fixes that were never recorded in this file.

### Added
- `WorkflowData.GetInt64(key string) (int64, bool)` — a portable integer accessor that
  returns the full `int64` range on every architecture. Use it for values that may exceed
  `MaxInt32`; `GetInt` remains `(int, bool)` (platform-width) for backward compatibility.
- FlatBuffers schema gained an additive `value_long:long` field on `KeyValueInt`
  (regenerated FB code), enabling faithful `int64` storage.

### Fixed
- **Integer fidelity (FB store)**: the FlatBuffers store previously clamped integers to
  `int32` on save, silently corrupting values outside the `int32` range. Save now writes the
  full `int64` (`value_long`); Load reads `value_long` with a fallback to the legacy `value`
  for older files. The FlatBuffers store now matches the JSON store, which already round-tripped
  `int64` faithfully. (M2 fidelity contract: int64-widen-additive.)
- **`GetInt` documentation**: documented the 32-bit platform limit (values > `MaxInt32` are
  not representable as `int` on 32-bit builds — use `GetInt64`); this is a documented limit,
  not a silent bug.
- **(M1) Persistence crash hardening**: `FlatBuffersStore.Load` wraps decoding in `recover()`
  and returns a "corrupt workflow file" error instead of panicking on a malformed `.fb` file.
  (A full FlatBuffers verifier and size cap remain deferred.)
- **(M1) Path-traversal guard**: an unexported `validateWorkflowID` guard now protects all
  file-store entry points (save/load/list/delete), rejecting unsafe workflow IDs.

### Compatibility
- **Data-compatible**: older `.fb` files (with only the legacy `value` field) still load via
  the legacy fallback; the schema change is additive.

## [0.1.1-alpha] - 2025-07-01

### Changed
- **BREAKING**: Updated GitHub username from `pparaujo` to `ppcavalcante`
- **BREAKING**: Updated module path from `github.com/pparaujo/flow-orchestrator` to `github.com/ppcavalcante/flow-orchestrator`
- Updated all import statements throughout the codebase
- Updated documentation and configuration files to reflect new username

### Added
- Comprehensive documentation structure
- Development guides and references

## [0.1.0-alpha] - 2025-05-15

### Added
- Initial alpha release
- Core workflow engine
- DAG execution model
- WorkflowData management
- Basic middleware system
- Simple persistence layer
- Memory optimization components
- Concurrent data structures
- Workflow builder API
- Basic examples

### Known Issues
- API may change before the stable release
- Limited persistence options
- Documentation is being improved

[Unreleased]: https://github.com/ppcavalcante/flow-orchestrator/compare/v0.15.0-alpha...HEAD
[0.15.0-alpha]: https://github.com/ppcavalcante/flow-orchestrator/compare/v0.14.0-alpha...v0.15.0-alpha
[0.14.0-alpha]: https://github.com/ppcavalcante/flow-orchestrator/compare/v0.13.0-alpha...v0.14.0-alpha
[0.13.0-alpha]: https://github.com/ppcavalcante/flow-orchestrator/compare/v0.12.0-alpha...v0.13.0-alpha
[0.12.0-alpha]: https://github.com/ppcavalcante/flow-orchestrator/releases/tag/v0.12.0-alpha
[0.11.0-alpha]: https://github.com/ppcavalcante/flow-orchestrator/releases/tag/v0.11.0-alpha
[0.7.2-alpha]: https://github.com/ppcavalcante/flow-orchestrator/releases/tag/v0.7.2-alpha
[0.7.1-alpha]: https://github.com/ppcavalcante/flow-orchestrator/releases/tag/v0.7.1-alpha
[0.7.0-alpha]: https://github.com/ppcavalcante/flow-orchestrator/releases/tag/v0.7.0-alpha
[0.3.0-alpha]: https://github.com/ppcavalcante/flow-orchestrator/compare/v0.2.0-alpha...v0.3.0-alpha
[0.2.0-alpha]: https://github.com/ppcavalcante/flow-orchestrator/compare/v0.1.1-alpha...v0.2.0-alpha
[0.1.1-alpha]: https://github.com/ppcavalcante/flow-orchestrator/compare/v0.1.0-alpha...v0.1.1-alpha
[0.1.0-alpha]: https://github.com/ppcavalcante/flow-orchestrator/releases/tag/v0.1.0-alpha

<!--
Close-ritual note: this CHANGELOG is updated at every milestone close as part of the
documentation workstream. Each milestone records its Added/Changed/Removed/Fixed entries
with migration notes for any breaking change; breaks are batched into a minor release per
STABILITY.md. The git tags above are created at release time. The published tags are
`v0.7.0-alpha`, `v0.7.1-alpha`, `v0.7.2-alpha` (the old `v0.1.x-alpha` tags were deleted);
`@latest` resolves to `v0.7.2-alpha`. The v0.1.x/0.2.0/0.3.0 sections below are historical
milestone records — their compare links may 404 since those tags no longer exist.
-->

