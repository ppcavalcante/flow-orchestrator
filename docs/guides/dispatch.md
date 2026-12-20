# Work dispatch (competing consumers → a zero-infra distributed job queue)

Added in **M17**. Dispatch is an **opt-in** layer on top of the multi-process SQLite store
([Multi-process safety](persistence.md#multi-process-safety-competing-consumers)) that turns the
library into a **zero-infra distributed job queue**: enqueue workflows durably, run a pool of
worker processes that each claim → rebuild → run → terminalize work items off the shared `.db`
file, and survive worker death via reclaim-after-death. No server, no broker — just the shared
SQLite file and the M16 fencing model.

It is built from three pieces:
- a durable **`work_queue`** table + the atomic **`ClaimNext`** primitive (the queue),
- a per-worker **`Registry`** mapping a workflow `type` → a DAG factory (the "how to build it"),
- a **`Pool`** of store-per-worker goroutines that drain registered work (the runtime).

See [ADR-0016](../architecture/adr/0016-work-dispatch-queue-registry-pool.md).

## Why a registry — actions are CODE, only `type` + `input` are DATA

The store persists a run's execution **state** (the per-node journal), never its **definition**
(the DAG topology and the node actions). Actions are Go closures — inherently non-serializable —
so a worker that pulls a workflow off the queue **cannot reconstruct its DAG from the store.** It
must be told how to build it. That is the registry's job, and it is the moat holding: the *shape*
of a workflow (`type`) and its *input* travel as DATA through the queue; the *behavior* (the DAG
factory's action closures) stays as CODE, registered in-process on each worker.

```go
reg := workflow.NewRegistry()
reg.Register("order-processing", func() (*workflow.DAG, error) {
    b := workflow.NewWorkflowBuilder()
    b.AddNode("charge").WithAction(chargeCard)
    b.AddNode("ship").WithAction(shipOrder).DependsOn("charge")
    return b.Build()
})
```

`Register(type, factory)` fails loud on an empty type, a nil factory, or a **duplicate**
registration (a silent overwrite would make dispatch depend on registration order). A `type` with
**no** registered factory is simply **un-runnable by that worker** — a worker claims only types it
has registered (the `ClaimNext` type filter), so an unregistered item stays `pending` and
**visible** in the queue (see [stuck-work visibility](#stuck-work-visibility)), never a
claim-fail-release loop.

> **Version-skew limitation (DEC-M17-VERSIONSKEW).** The resume guard (`checkGraphIdentity`) is
> **identity-only** — it checks that persisted node *names* still exist in the current DAG, not
> that the DAG's *shape* matches. So **all live workers must share the same factory version** for a
> given type. If two workers register structurally different DAGs under one type, a reclaim across
> them can drift; the drifted resume is dead-lettered (`ErrValidation`), not silently mis-run.
> Rolling a factory change out means draining the pool, not a mixed-version fleet.

### Input-aware factories — one type, per-run graphs

Sometimes one registered type must build **different, validated graphs per run** — a per-run
concurrency limit, a fan-out width, a validated execution policy — without mutable closures,
per-run type names, or an application copy of dispatch. Register an **input-aware** factory that
receives the queued input **before** graph construction:

```go
reg.RegisterWithInput("triage", func(input []byte) (*workflow.DAG, error) {
    var cfg triageConfig
    if err := json.Unmarshal(input, &cfg); err != nil {
        return nil, fmt.Errorf("%w: %w", workflow.ErrValidation, err) // a bad payload is a terminal failure, never a retry
    }
    b := workflow.NewWorkflowBuilder().
        WithExecutionConfig(workflow.ExecutionConfig{MaxConcurrency: cfg.Concurrency})
    // ... build the per-run graph from cfg ...
    return b.Build()
})
```

`RegisterWithInput` shares the **same** namespace, claim filtering and dispatch lifecycle as
`Register` (a duplicate across either method is refused). The constructor contract:

- **Input is the original queued bytes, as a defensive copy** — mutating the slice cannot alter the
  persisted input, the initial journal seed, or a child submission. The engine keeps its own copy.
- **Return a fresh graph and perform no external effects.** The factory may be invoked **multiple
  times** (including while preparing a queued child before its own worker claims it, and on a
  reclaim after a worker dies — it always rebuilds from the *durable* queued input, never worker
  defaults). Decode / validate / build locally only: no network, model calls, or long-running work.
- **It is trusted application code** (actions stay CODE — the moat holds), not user-supplied
  executable payload; this adds no arbitrary-callback panic policy.
- A build error or a `nil` DAG is a **typed validation failure before any action runs** — no
  fallback graph, no hot retry loop for an invalid payload.

A queued **sub-workflow child** can be input-aware too (`AddSubWorkflowQueued` + `WithInput`): the
child is built from *its own* input, and once its queue row exists that durable input is
authoritative — a parent re-drive that declares a conflicting input is refused, not silently
reinterpreted. Control-plane fields (parent address, completion signal, nesting depth) stay
engine-set trusted columns; similarly-named payload keys cannot change them.

> **Compatibility change — different-type reuse of a queued child ID (declared).** A parent re-drive
> that tries to reuse an existing deterministic child ID with a **different registered type** now
> refuses with `ErrValidation`, **including legacy-only (zero-argument) registrations**. Ordinary
> same-type legacy replay is unchanged and fully supported; input-conflict enforcement
> remains input-aware-specific. This **broadens** the original compatibility scope: it is *not*
> unchanged behavior for different-type reuse of the same child ID. The change is a durable-type
> integrity guard (a child ID must not silently become a different type); it never weakens to preserve
> unsafe reuse.

> **`ValidateNoTypeCycles` and input-aware types.** The opt-in static cycle check cannot inspect an
> input-dependent factory (its edges depend on the per-run input), so a registry containing any
> input-aware type returns an explicit `ErrValidation` from that helper — omit the optional check;
> the runtime depth ceiling (`ErrSubWorkflowMaxDepth`) still bounds every spawn chain.

The zero-argument `Register`/`DAGFactory` form is unchanged and fully supported; input-aware
factories are purely additive.

## Enqueue → claim → run → terminalize

```go
// Producer: durably submit work. Idempotent by workflow_id.
store, _ := workflow.NewSQLiteStore("./shared.db", workflow.WithMultiProcess())
queued, _ := store.Enqueue("order-4711", "order-processing", []byte(`{"amount":100}`))
// queued == true if a new pending row landed; false if that id already existed (a visible no-op).
```

- **`Enqueue(workflowID, type, input)`** inserts a `pending` `work_queue` row. It is **idempotent
  and detectable** (`INSERT … ON CONFLICT(workflow_id) DO NOTHING`): re-submitting any existing id
  — pending, claimed, or terminal — returns `queued=false` with the existing row byte-unchanged
  (a `failed` id stays `failed`), never a silent black hole. `input` is an opaque payload, nullable.
- **`ClaimNext(ownerID, types…)`** atomically claims the **oldest** claimable item of a matching
  type and returns a `WorkItem` (or `ErrNoWork`). The whole scan → claim-the-lease → flip-state is
  **one `BEGIN IMMEDIATE` transaction**, so N contending workers never double-claim — exactly one
  wins each row on the write lock. A terminal row (`done`/`failed`/`cancelled`) is never returned.
- The worker rebuilds the DAG from the registry, seeds the input (on a fresh run only — see below),
  drives `Execute` **on the same store instance**, and terminalizes the row: **`MarkDone`** on
  success, **`MarkForRetry`** (bounded) or **`MarkFailed`** on failure. `RunNext` /
  `Pool` do all of this for you.

The high-level entry is `RunNext` (one item) or the `Pool` (a whole fleet); you rarely call
`ClaimNext`/`MarkDone` directly.

```go
// Consumer: run one claimable item of a registered type.
ran, err := workflow.RunNext(ctx, store, reg, "worker-1")
// ran == false + nil err  → nothing claimable right now (ErrNoWork, back off).
// ran == true             → an item was driven; err carries an Execute failure if any.
```

## The worker `Pool` — store-per-worker

For a fleet, use `Pool`: N goroutines that each open their **own** `*SQLiteStore` on the shared
`.db` file and loop `claim → run → terminalize`, backing off when the queue is empty.

```go
factory := func() (*workflow.SQLiteStore, error) {
    return workflow.NewSQLiteStore("./shared.db", workflow.WithMultiProcess())
}
pool, _ := workflow.NewPool(factory, reg, "host-A",
    workflow.WithPoolSize(8),
    workflow.WithMaxAttempts(3),
    workflow.WithPollInterval(100*time.Millisecond),
)
err := pool.Run(ctx) // blocks until ctx is cancelled AND every worker has drained cleanly.
```

> **Store-per-worker is LOAD-BEARING for safety, not ergonomics.** Each worker MUST open its own
> `*SQLiteStore` (the `StoreFactory` returns a **new** instance per call). The fencing token a
> worker holds lives in that store instance's in-memory `tokenState`. If N workers *shared* one
> store, a reclaim would clobber the shared `tokenState[workflowID]` — worker B reclaiming a
> workflow would overwrite worker A's token in the same map, and A's stale checkpoint write would
> land **unfenced** (a double-commit). Separate store instances isolate `tokenState` exactly as
> separate OS processes do — this is the M16 real-multi-process model applied **in-process**, over
> one shared `leases` table as the fencing arbiter. A factory that returns one shared instance
> silently un-fences the pool.

Each worker derives a distinct `ownerID` from the prefix (`"host-A-0"`, `"host-A-1"`, …).
`WithPoolSize` has no upper cap — the caller owns capacity policy (each worker holds one `*sql.DB`
handle; the write lock + `busy_timeout` serialize contention regardless).

### Dispatch throughput — enable group-commit in the factory

Dispatch throughput is dominated by the per-level `fsync`. A `Strict` store `fsync`s every checkpoint;
`SQLiteBatched(k)` amortizes the sync across up to `k` completed levels — roughly a **16×** dispatch
throughput win at `k=16` in the proving-ground measurement, at the cost of losing **≤ k** completed levels
on a power loss (bounded, re-run idempotently on resume). It is a one-liner in your `StoreFactory`:

```go
factory := func() (*workflow.SQLiteStore, error) {
    return workflow.NewSQLiteStore("./shared.db",
        workflow.WithMultiProcess(),
        workflow.SQLiteBatched(16), // group-commit: ~16× dispatch throughput; ≤16 levels at risk on power loss
    )
}
```

More `WithPoolSize` workers does **not** by itself scale a `Strict` store (they serialize on the write
lock + sync); the durability mode is the lever. See the [Persistence guide](./persistence.md) for the full
`Strict` vs `Batched(k)` durability contract.

## The honesty contract — exactly-once PERSISTENCE, at-least-once INVOCATION

**The durable journal is written exactly once per level even under competing consumers** (the M16
fencing CAS rejects a superseded worker's write). But **an action BODY may run more than once**:
a worker can execute a node's action, then die before its checkpoint commits, and the re-claimer
re-runs that node from the last committed frontier. So the guarantee is:

- **Exactly-once state PERSISTENCE** — the per-node journal is written once (fencing).
- **At-least-once INVOCATION** — an action body runs **≥1** time, **bounded by `maxAttempts`**
  before the item is dead-lettered.

**Actions must be idempotent** — the same discipline the crash-resume model already requires (use
`IdempotencyKey` / `CompensationIdempotencyKey` to dedupe downstream effects). Never read this as
unqualified exactly-once. Reclaim-after-death resumes from the **last committed frontier**, not a
reset to empty: a fresh run seeds its input, but a re-claim of a workflow with an existing journal
**skips the re-seed** and resumes — committed levels are not re-executed with side effects, not lost.

## Retry vs dead-letter (fail-closed)

When a drive fails, the disposition is **fail-closed** — anything not provably transient is
dead-lettered, so no error class can spin a hot re-claim loop:

| Failure | Disposition |
|---|---|
| Transient infra (`ErrBusy` / `ErrIO` — a store write-lock or IO fault, **outside** node logic) | **Retry** — requeued `claimed`→`pending` while `attempts < maxAttempts`; then dead-lettered. |
| Poison (`*ExecutionError` — a node's action logic failed) | **Dead-letter** immediately (`MarkFailed`) — re-running the same DAG on the same input re-fails. |
| Topology drift (`ErrValidation` from the resume guard) | **Dead-letter** — a drifted DAG always re-drifts (version-skew is out of scope, above). |
| Superseded (`ErrFencedOut`) | **Abort silently, touch no queue state** — a re-claimer owns the item now and will terminalize it under its own token. |
| Unclassified | **Dead-letter** (fail-closed) — never route an unknown error to retry. |

Two precedence rules make this robust. **`ErrFencedOut` is checked first** — a superseded worker
aborts before any other disposition. And **poison is checked before shutdown**: a node whose own
action returns `context.Canceled`/`DeadlineExceeded` (from its *own* internal timeout, while the
parent context stays live) surfaces as an `*ExecutionError` and is treated as poison — only a
*bare* cancel/deadline (a genuine parent-context shutdown, below) is treated as a drain rather than
a failure.

## Graceful drain does not lose in-flight work

When you cancel the `Pool`'s context, each worker finishes its **in-flight** `runNext` first, then
stops claiming new work and closes its store. For a workflow that is **mid-drive** when the cancel
lands, `Execute` returns a bare `context.Canceled` — and dispatch treats that as a **shutdown, not
a failure**: the item is left `claimed` (**not** dead-lettered), and the lease is **not** released.
The lease lapses on its TTL, the reclaim scan rediscovers the `claimed`-but-lapsed row, and a
successor resumes it from the committed frontier. **Graceful shutdown never loses in-flight work** —
a drain is indistinguishable from a crash at the queue layer, by design.

(The drain deliberately leaves the lease intact to lapse, so a successor takes over only after the TTL. Before
M26 this was also what kept the item reclaimable at all — a released lease row was deleted and fell out of the
reclaim scan; a release now only expires the row, keeping its fencing token.)

**One exception — a saga the shutdown rolled back.** If the cancel reaches a workflow with compensations,
its saga rolls back on the spot. When that rollback **completes**, nothing is left to resume (a successor
would only rebuild the same result), so the run is settled `failed` — the same disposition as a rollback a
node failure triggers — and its business key is freed. `cancelled` is reserved for an operator's
`CancelRunning`. A rollback the shutdown interrupts before it completes is left `claimed` as above, and a
successor finishes it.

## Stuck-work visibility

Because an unregistered type or a too-old item stays `pending` forever, an operator can inspect the
queue:

```go
// Pending items enqueued at or before `olderThan` (unix-nanos; <=0 = all pending), oldest-first.
stuck, _ := store.ListPending(time.Now().Add(-1*time.Hour).UnixNano())
for _, it := range stuck {
    // it.Type unregistered by any worker? it.EnqueuedAt very old? it.Attempts climbing toward maxAttempts?
}
```

- **`ListPending(olderThan)`** returns pending items (FIFO), each with `Type`, `EnqueuedAt`, and
  `Attempts` (a climbing count = a poison item cycling toward its dead-letter). Read-only, indexed.
- **`CancelPending(workflowID)`** cancels a **pending** item (`pending`→`cancelled`, CAS-guarded).
  A cancel of a **claimed** (already-running) item is **rejected** (a detectable `flipped=false`) —
  dispatch does not interrupt mid-flight work.

## Error taxonomy

| Sentinel | Meaning | A poller should |
|---|---|---|
| `ErrNoWork` | `ClaimNext` found nothing claimable (empty / no type match / all contended away). | **Back off** (sleep), not retry — it is not an error. |
| `ErrBusy` | Transient `SQLITE_BUSY` write-lock contention. | **Retry** the claim. |
| `ErrFencedOut` | The worker was superseded by a re-claim mid-drive. | **Abort** the drive; the successor owns it. |

`ErrNoWork` is `errors.Is`-distinct from `ErrBusy`/`ErrIO` so a poller sleeps on an empty queue but
retries on transient contention.

## Operator observability (added M18)

M18 adds an opt-in, type-asserted **`Observability`** read-model over the dispatch queue — the
operator's "what's happening" view. It is a **purely additive read side**: the write path
(`Enqueue`/`ClaimNext`/the terminal transitions) is byte-unchanged. Four of the five granular
methods are **one atomic SELECT** each; `WorkflowStatus` composes **two** (its dispatch row + its
node tally), so its two halves can reflect different instants under a concurrent *cross-process*
writer — use `Snapshot()` when you need every part to agree (it wraps all its component queries in
one consistent read-transaction). Requires an mp store.

```go
// A WithMultiProcess SQLiteStore implements Observability. NOTE: do NOT type-assert here —
// `store` is a *SQLiteStore, a CONCRETE type, and Go only permits a type assertion on an
// interface value. Assign or convert instead (the interface is satisfied statically; the
// package carries `var _ Observability = (*SQLiteStore)(nil)`).
var obs workflow.Observability = store

counts, _ := obs.QueueCounts("")            // per-state row counts: {"pending":3,"claimed":2,"done":10,…}
inflight, _ := obs.InFlight()               // claimed items + lease owner + freshness (LeaseLive)
stuck, _ := obs.StuckWork(cutoff, regTypes) // wedged items, each with a StuckReason
ws, _ := obs.WorkflowStatus("order-4711")   // one workflow's dispatch state + per-node journal tally
workers, _ := obs.WorkerHealth()            // per-owner held/live lease counts

// One mutually-consistent snapshot (BEGIN DEFERRED read-txn — all parts reflect one instant).
snap, _ := store.Snapshot(cutoff, regTypes) // QueueSnapshot{Counts, InFlight, Stuck, Workers}
```

- **`QueueCounts(typ)`** — per-`state` counts (`typ==""` = whole queue; else filtered to that type).
- **`InFlight()`** — the `claimed` items, each with `OwnerID` + `Expiry` + `LeaseLive` (`expiry >= now`
  on the injected lease clock — a *liveness* read, never a safety input; the read-model only reports it).
- **`StuckWork(olderThan, registeredTypes)`** — wedged items classified by `StuckReason`:
  `unregistered_type` (no worker can build it), `too_old_pending` (enqueued before the cutoff, still
  unclaimed), or `lapsed_claimed` (a dead worker's abandoned claim awaiting reclaim). `registeredTypes=nil`
  skips the unregistered-type check.
- **`WorkflowStatus(id)`** — one workflow's dispatch fields (`State`/`Attempts`/`OwnerID`) plus its
  per-node-status journal tally (`NodeCounts`); `Queued=false` when the id has no `work_queue` row.
- **`WorkerHealth()`** — per-owner `TotalHeld` / `LiveHeld` lease counts.
- **`Snapshot(olderThan, registeredTypes)`** — the four aggregate views in **one** `BEGIN DEFERRED`
  read-txn, so a concurrent writer's flip is either fully visible or fully absent across all parts —
  never torn. Use it when you need the counts, in-flight list, stuck items, and worker health to *agree*.

## Cancelling a running workflow (added M18)

M17's `CancelPending` only cancels a *pending* item. M18 adds **`CancelRunning(workflowID)`** to cancel
a **claimed, mid-`Execute`** workflow — it ends terminally `cancelled` and is **never resumed**.

```go
requested, _ := store.CancelRunning("order-4711")
// requested == true if this call set the cancel flag; false if already-cancelled or already-terminal.
```

**How it works — a durable intent flag, not a terminal flip.** `CancelRunning` sets a durable
`cancel_requested` column on the `work_queue` row; it does **not** itself terminalize. That intent flag
is what distinguishes an **operator cancel** (→ terminal `cancelled`, never resumed) from an **AF1
graceful drain or a crash** (→ leave `claimed`, resume from the committed frontier later) — the two are
byte-identical `context.Canceled` at the queue layer, so the durable flag is the only thing that tells
them apart. The actual terminalization is done by the token-holding owner (or, if the owner crashed, by
a reclaimer inside `ClaimNext`) — always **fencing-token-gated**, so a cancel can never clobber a live
worker's completion.

**Delivery is cooperative, not an instant kill (document this honestly).** A background watcher polls
the flag every **500 ms** and cancels the running `Execute`'s context; `Execute` observes it at its
**next level barrier**. So cancel latency is **the next level barrier + ≤500 ms** — a long single node
already mid-level runs to that level's completion; it is not interrupted. This is a graceful cooperative
cancel (safe, no torn state), not a hard abort.

**Authority — no token required (an operator surface).** Any holder of a store handle (a CLI, an admin
process, a pool worker) may call `CancelRunning` — setting a flag on a separate column is fencing-safe by
construction (it cannot lose to a live `MarkDone` nor clobber a reclaimer's completion; only the
token-holder terminalizes). It is idempotent: a double-cancel or a cancel-of-terminal is a detectable
0-row no-op (`requested=false`). Formally, `WorkQueue.tla` carries a machine-checked **`NoResumeAfterCancel`**
invariant — a `cancel_requested` workflow is never resumed-from-frontier. See
[ADR-0017](../architecture/adr/0017-cancel-of-running-workflow.md).

For an unqueued SQLite workflow, see [Cancelling a direct workflow](direct-drive.md)
for `PrepareDrive`, `ExecuteDrive`, `RequestCancel` and `DriveStatus`.

## Long actions and lease renewal

Use `WithLeaseHeartbeat` when an action, factory or compensation can run for a long time
between checkpoints. It renews the claim on the worker's own store and sets a local deadline
for giving up if the worker can no longer confirm ownership.

```go
// Pass this factory to NewPool, or call it once per standalone dispatcher.
factory := func() (*workflow.SQLiteStore, error) {
    return workflow.NewSQLiteStore("./shared.db",
        workflow.WithMultiProcess(),
        workflow.WithLeaseTTL(30*time.Second),
        workflow.WithLeaseHeartbeat(0), // renew every 10 seconds
    )
}
```

**Omitting the option preserves existing behavior**, including the dispatcher's existing
heartbeats. Passing zero explicitly enables the cutoff and selects one third of the lease
duration (TTL). A single-process store refuses the option, even with zero. The resolved
interval must be at least 10 ms and strictly below half the TTL. With the option enabled,
the TTL cannot exceed 2⁶² nanoseconds. Invalid settings return `ErrValidation` before the
store creates directories or files.

### Which calls are covered?

- **Dispatch** covers `RunNext`, `RunNextResult`, targeted and host-local dispatch, and
  `Pool` workers. Renewal starts after the claim, before factory lookup and input seeding.
  It continues through execution and drain, including compensation. The worker stops and
  joins the renewer before settlement. It checks the exact claim inside the settlement
  transaction and the local cutoff immediately before commit.
  If settlement redirects to cancellation, renewal resumes under the existing deadline.
  Parked work gets no further heartbeat.
- **Direct drives** use `w.WithMultiProcessLocker(ownerID)` with the same concrete
  `*SQLiteStore` that the workflow writes to. Give each competing owner a distinct ID.
  A direct drive without a claim gets no heartbeat. A manual `store.Claim` followed by
  `Execute` using the cached token returns `ErrValidation` on a heartbeat-enabled store.
  Use the locker to acquire the claim as part of the drive. Store wrappers are unsupported.
  Manual claim APIs alone do not start a renewer.

### How the cutoff works

With the settings above, the first heartbeat is due 10 seconds after the claim starts.
The worker must confirm renewal before 20 seconds have elapsed. If it starts a renewal
at second 10 and confirms it at second 12, the new cutoff is second 30. Each window
starts **before** the claim or confirmed renewal transaction. Checkpoint writes can
refresh the database lease without moving this local deadline.

The cutoff uses monotonic elapsed time. Leave enough room for contention and commit
latency in the interval between a scheduled heartbeat and the cutoff
(`TTL - 2 × interval`). The worker retries transient contention within that window.
An uncertain commit can end the drive earlier. The database lease's wall-clock expiry
determines when a competitor can reclaim. The worker still checks the exact owner and
token because a clock jump can let another worker claim before the local cutoff.

### What to do after a loss

Once the worker loses assurance, it cancels the drive context and refuses further
admissions, owner writes and release under that claim. Any remaining lease is left to
expire. A late renewal cannot restart the drive. A direct drive reports an error matching
`ErrFencedOut`, which can mean local uncertainty even if no successor has claimed the run.

For dispatch, inspect `RunNextResult` or the pool's `WithResultObserver`. A worker that
loses its claim checks its own receipt read-only. It reports `DispositionSuperseded` when
the receipt confirms supersession. If settlement cannot be confirmed, expect
`DispositionUnknown` and an error matching `ErrDispositionUnknown`. Reconcile with
`store.DispatchOutcome(ctx, res.WorkflowID, res.ClaimSequence)` before retrying.
The local result can have `Executed=true` while the receipt still has `Executed=false`
because the worker could no longer write that fact.

A call admitted before takeover can still run. An owner commit authorized immediately
before the cutoff can still complete under SQLite's writer lock. Honor context cancellation
and use stable idempotency keys for external effects, including work inside your own wrappers.
The cutoff limits how long the worker can authorize new work. Waiting for application code, locks or database I/O
can delay its return.

## Dispatch metrics (added M18)

Optional in-process **`DispatchMetrics`** — event counters over the dispatch layer, distinct from the
M14 per-workflow-run metrics (`Workflow.MetricsConfig` / `metrics.Collector` — that path is unchanged;
see the [Observability guide](observability.md)). **`nil` = zero-cost**: unset, every increment site is
a single nil check.

```go
dm := workflow.NewDispatchMetrics()
store, _ := workflow.NewSQLiteStore("./shared.db",
    workflow.WithMultiProcess(),
    workflow.WithDispatchMetrics(dm), // opt-in; omit for zero-cost
)
// … run the pool …
dm.ReclaimAfterDeath(); dm.FenceRejections(); dm.SupersededAborts(); dm.RetriesAttempted(); dm.DeadLetters()
```

The five counters are **events, not durable state** — `reclaimAfterDeath`, `fenceRejections`,
`supersededAborts`, `retriesAttempted`, `deadLetters` — and they **reset on process restart** (this is
correct: they count what *this* process observed, not a durable tally). For OpenTelemetry, wire the
**`OTelDispatchBridge`** — it exposes the five counters as observable event counters **plus** live state
gauges read from the read-model (`QueueCounts`/`InFlight`), all through the OTel **API** (the host owns
the SDK/exporter):

```go
// NewOTelDispatchBridge takes an Observability, and *SQLiteStore satisfies it — pass the
// store directly (no assertion: it is a concrete type).
bridge, _ := workflow.NewOTelDispatchBridge(store, dm, meterProvider)
defer bridge.Shutdown(ctx)
```

## Targeted host-local dispatch (added M25)

Sometimes a specific run must execute on a **designated host** — its own runner, fixtures, output
paths and timeout — rather than being picked up by any generic worker. Bind a run to a host at
**submit** time and drive it from that host:

- `EnqueueForHost(id, type, input, host)` writes the run with its `owner_host` **binding set
  atomically** on the pending row. There is no theft window: a generic `ClaimNext`/`RunNext`/`Pool`
  will **never** claim a host-bound row (the generic scan excludes `owner_host IS NOT NULL`).
- `RunNextForHost(ctx, store, reg, ownerID, host)` drives the host's **oldest** eligible bound run
  (host-scoped FIFO); `RunSpecificForHost(ctx, store, reg, ownerID, host, workflowID)` drives one
  **specifically requested** run and nothing else — it **fails closed** (`ran=false`, no fallback to
  other work) when the requested run is absent, terminal, bound to a different host, claimed-live, or
  over a shared cap. A run refused **only by a cap** returns a typed `*CapacityError`
  (`errors.Is(err, ErrAtCapacity)`) naming the cap scope, limit and the runs holding the slots, so a
  cap-blocked run is diagnosable instead of a silent `ran=false`; it stays pending (backpressure). `RunNext`/
  `Pool` keep `ran=false, nil` when everything admissible is cap-blocked. Every other specific-run refusal returns a typed
  `*RunRefusedError` (`ErrRunNotFound`, `ErrRunTerminal`, `ErrRunBoundElsewhere`, `ErrRunClaimed`,
  `ErrRunTypeNotRegistered`); for the any-row drive, `StuckWork` marks cap-held rows with `CapBlocked`. `ClaimSpecificForHost` is the
  claim-only primitive (and `RunSpecific`/`ClaimSpecific` the generic-row equivalents).
- Host-bound runs use the engine's normal **shared caps**, token-bound execution/checkpoints,
  cancellation, bounded retries and durable recovery — no cap bypass, stale-owner writes fenced.

**Ownership and recovery contract (read before relying on it):**

- **Binding is at enqueue; capped *admission* is at claim.** `EnqueueForHost` creates a *pending*
  host-bound row; whether it may *run* is still gated by the shared cap at claim time. A run at cap
  stays pending (backpressure).
- **`host` is a caller-supplied routing identity, not an authenticated OS host.** Stable, unique host
  identities and trusted embedders are required; the engine does not verify host identity.
- **A duplicate `EnqueueForHost` returns `(false, nil)`** — a detectable no-op that does **not** change
  the existing row's host/type/input/state. It is not a rebind. Inspect the durable binding with
  `InspectSubmission(id).OwnerHost` to fail closed on identity before driving.
- **Recovery is host-scoped.** A lapsed host-bound run is reclaimable **only by the same host** (its
  `owner_host` identity persists), so a dead host's work is never silently executed elsewhere. To hand
  work off a permanently-dead host, an operator re-submits or cancels it through the ordinary
  lifecycle — the engine does **not** migrate ownership, and "resubmit on another host" is a *new* run
  identity, not a rebind of the old one.
- **Cancellation** of a *pending* host-bound row terminalizes it (`CancelPending`); `CancelRunning` on
  a *claimed* row records intent — the owner or an eligible same-host reclaimer still completes the
  lifecycle. Cancel does not instantly drain a permanently-unavailable host.
- **Scope.** Binding a root run does **not** propagate `owner_host` to its queued sub-workflow children
  or schedule-fired rows (those existing enqueue paths are unbound); route those explicitly if needed.
- **Legacy direct-drive bypass (pre-existing).** The legacy direct `Claim`/`WithMultiProcessLocker(...)`
  `.Execute` path is outside the host-bound queue/cap protocol; application cutover must not use it as a
  workaround for host binding.

> **Mixed-version rollout precondition (required).** The generic `ClaimNext` predicate that excludes
> host-bound rows exists only in M25+ engines. An **older binary** opening the same database does **not**
> know `owner_host` and will run a host-bound row as ordinary generic work. Therefore: **stop/drain and
> upgrade every participating engine claimer to M25+ before enabling host-bound submissions**, and do
> **not** dispatch (or roll back to) an older binary against a database with active host-bound work
> unless you have a demonstrated safe procedure. Old-database *readability* by the new engine is not the
> same as safe mixed-version *dispatch*.

## Inspecting and discovering submissions (added M25)

Read-only recovery/inspection over the durable queue row, independent of any journal:

- `InspectSubmission(id)` returns the authoritative `QueuedSubmission` — original **type**, exact
  **input**, lifecycle state, attempts, control-plane fields and `OwnerHost` — **by ID**, even for a
  terminal record that never obtained a journal (a constructor/seed failure or a cancellation before any
  action). A missing id is `ErrNotFound`, **distinguishable** from a storage failure
  (`ErrBusy`/`ErrIO`/`ErrCorruptData`).
- `ListSubmissions(states, limit, after)` is a **bounded, cursor-resumable** sweep over the immutable
  `(enqueued_at, workflow_id)` key that includes terminal queue-only rows. It is a **finite per-page
  sweep, not a lossless change feed**: a fixed forward cursor never skips or duplicates a row that stays
  in the filter, but a row whose **filter membership changes behind the cursor** is not caught by
  continuing that sweep — run a **fresh sweep**, or track ids and re-`InspectSubmission` them, where
  concurrent completeness matters. Do not log raw submission `Input` (it is opaque caller payload).

## Dispatch results and receipts (added M26)

`RunNext` says only whether it drove something. `RunNextResult` says **which item** it claimed and **what it
did with it**:

```go
res, err := workflow.RunNextResult(ctx, store, reg, "worker-1")
// res.WorkflowID, res.Type, res.Claimed, res.Executed, res.Disposition, res.ClaimSequence
```

- **Every claim is reported**, including one whose factory, seed, pre-drive cancellation or execution failed.
  An empty registry or no eligible item is `DispositionNoWork` with no id; a claim error is an error, never
  an empty poll.
- **`Disposition`** is `Done`, `Failed`, `Cancelled`, `Requeued`, `Parked`, `LeftClaimed` (no terminal
  write — a graceful drain, unknown cancel intent, an unfinished rollback, a lapsed lease nobody took) or
  `Superseded` (a newer claim of the item exists). It is reported **only from the fenced state change that
  made it**: never inferred from a nil action error, a checkpoint, the clock or another worker's completion.
  A stale owner racing a successor reports `Superseded`, never the successor's `Done`.
- **An unconfirmed settlement** (its write failed or its commit acknowledgement was lost) returns the id, the
  claim sequence, `DispositionUnknown` and a `*DispositionUnknownError` (`ErrDispositionUnknown`) that wraps
  both the store error and the drive's own error. Reconcile before retrying.
- **`Executed`** says the drive entered `Workflow.Execute`; it does not assert that an action ran.

**Receipts.** Every claim — by any binary, through any claim path — opens a durable receipt with a
store-issued `ClaimSequence` (never reused; independent of retry counters, which can reset). The receipt is
closed **by the state change itself** (database triggers on the queue row, so an older binary's done, failed,
cancelled, requeue or park is recorded too), and a dispatch confirms its own receipt inside that transaction —
settling only the exact claim it made, never a later claim on the same store handle. A newer claim marks older
open receipts `Superseded`. A closed receipt is never rewritten. So a reply lost in transit is recoverable:

```go
r, err := store.DispatchOutcome(ctx, res.WorkflowID, res.ClaimSequence) // one claim; ErrNotFound if none
rs, err := store.DispatchHistory(ctx, "worker-1", afterSeq, 100)       // this owner's claims, oldest first
```

An open receipt reads `DispositionUnknown`. Receipts are kept until pruning (a later item) removes them.
A completion signal to a parent is separate from the child's recorded disposition: a failed notification
does not change it, and is returned joined to the result as `ErrParentNotification`. The parent is woken
whenever the child is terminal — even when the child's own settlement reply was lost. `Pool` workers share the same path; `WithResultObserver` reports every dispatch they make.

## Keyed admission — one active run per business key (added M26)

A recurring business job is often started by several racing triggers — a timer, an operator, a CLI —
each with its own request id and possibly a different input. Running each in turn does unwanted work.
`EnqueueOrJoin` makes the first request win and tells the others which run is active:

```go
res, err := store.EnqueueOrJoin(ctx, workflow.Admission{
	RequestID:   "cli-7f3a",          // this request's idempotency id; resend it unchanged on retry
	WorkflowID:  "nightly-2026-12-14", // the run id to create if this request wins
	Type:        "nightly-report",
	BusinessKey: "nightly-report",    // the exclusion key
	Input:       []byte(`{"by":"cli"}`),
})
if err != nil {
	return err // ErrBusy/ErrIO: retry with the SAME request; the receipt makes that safe
}
if !res.Created {
	fmt.Printf("already running as %s; this request's input was not used\n", res.WorkflowID)
}
```

In one immediate write transaction it (1) replays a known `RequestID` — the identical request returns its
**original** decision with `Replayed=true`, even after the winner finished, and a *different* request under
that id is `ErrAdmissionRequestConflict`; (2) refuses a proposed `WorkflowID` owned by an unrelated run
(`ErrAdmissionIDConflict`); (3) **joins** the key's active run — leaving its input and future work untouched,
consuming no dispatch slot — or inserts one pending run; (4) records the decision as the request's receipt in
the same commit.

- **The key is held until a committed terminal transition** (`done`/`failed`/`cancelled`): through pending,
  running, delayed retries, parking, reclaim, cancellation drain and saga rollback. A lease lapse or a clock
  jump never releases it. A key is an exclusion domain across types within one store.
- **`RequireBusinessKey(ctx, type)`** makes a type keyed: from then on no unkeyed run of it can be inserted —
  plain `Enqueue`/`EnqueueForHost`, queued sub-workflow children and unkeyed schedules all return
  `ErrBusinessKeyRequired`. It is a checked migration: it refuses with `ErrBusinessKeyNotQuiescent` while the
  type still has non-terminal unkeyed work or an unkeyed schedule.
- **Schedules:** `ScheduleSpec.WithBusinessKey(key)` keys every fired run. A due fire whose key is active
  **joins** it — the slot is consumed (a recurring schedule advances, a one-shot is done) but nothing is
  enqueued — and that check runs **before** the cap decision, so a join is never reported as a cap-missed fire.
  A keyed schedule is stored so that pollers from engine versions before this release never see it: they
  cannot honor a key, so they skip it instead of firing it unkeyed (their listings show it, not paused).
  Run at least one upgraded poller to fire keyed schedules.
- `InspectSubmission`/`ListSubmissions` expose the run's `BusinessKey`.

**Mixed fleets.** The rules live in the database, so they bind every writer — including an older engine
binary that has never heard of business keys: a partial unique index allows at most one non-terminal row per
key; triggers refuse an unkeyed insert for a type `RequireBusinessKey` made keyed (an older binary's plain
`Enqueue` of that type fails instead of slipping through); and keyed schedules are hidden from older pollers.
For a type that does **not** require a key, an older binary can still submit unkeyed runs — they are ordinary
unrelated work, which no key excludes — so call `RequireBusinessKey` when every submission of a type must be
keyed.

**Upgrade every engine before using business keys.** An older binary cannot keep a key's guarantees while it
*runs* work (it can fire a keyed schedule unkeyed after a stale scan, and stops renewing a lease when a run is
cancelled mid-rollback). So from the first keyed use of a store — its first `EnqueueOrJoin`,
`RequireBusinessKey` or keyed `CreateSchedule` — the database **refuses every lease write by an older binary**:
it can no longer claim, reclaim, renew, checkpoint a claimed run or fire a schedule — nor settle a claimed run,
which is then always another engine's — and fails loudly until upgraded. Until that first keyed use, older
binaries keep working. The fence covers only claimed work: an older binary that drives or saves a workflow
**directly** (`Workflow.Execute`, `Save`, `Delete` without a claim) takes no lease, so the database cannot tell
it apart. Never point such direct drives at the workflow ids of queued, keyed runs. Independently of keys, a lease row is never deleted: an older
binary's lease release becomes an expire that keeps the fencing token, so tokens never restart.

From this release on, the engine also refuses to open a store that declares an engine feature it does
not implement (`ErrStoreFeatureUnsupported`), before changing anything in it (including its journal mode).
A store opened before a newer binary declared such a feature is not re-checked while it stays open.

**Retention:** receipts are kept indefinitely for now (bounded pruning is planned); request deduplication is
promised for as long as a receipt exists.

## Requirements

- Dispatch requires a **`WithMultiProcess()`** SQLite store — `Enqueue`/`ClaimNext`/the transitions
  all reject a single-process store with `ErrValidation`.
- The `work_queue` table is **additive** — shipped tables and the FlatBuffers format are untouched;
  dispatch engages only when you use it. The M25 `owner_host` column is likewise additive (nullable;
  `NULL` = generic), added with the established idempotent `ALTER TABLE` migration.
  The M26 `business_key` columns (work queue and schedules) are likewise additive and nullable; the keyed
  admission index, triggers and `type_policies`/`admission_receipts`/`engine_features` tables are created with
  `IF NOT EXISTS` on every open.
