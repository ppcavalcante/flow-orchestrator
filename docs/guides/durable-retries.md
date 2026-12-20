# Durable node retries

A node with `WithDurableRetry` keeps its retry budget in the store. The engine reserves each attempt number
before invoking the action and commits the outcome with the node transition. A crash can leave a reservation
without an outcome, even before invocation. That number is spent. The engine cannot tell whether an external
effect already happened.

This guide covers what the engine guarantees, what the host must do, and the limits of this release.

## Requirements

- The workflow runs in `DurableReadyNodes` mode.
- For a direct drive, use a single-process `*SQLiteStore` as `Workflow.Store` without a wrapper.
  For [prepared drives](direct-drive.md#durable-node-retries) call `ExecuteDrive`
  for every pass. The raw direct entry points below apply only to unprepared runs.
  Drive a raw run with `Execute`, `ExecuteResumable`, `Tick` or `DeliverAndResume`. Use `RepairDeferred` to maintain
  an existing run without invoking actions.
- For a [queued run](#queued-runs), open the store with `WithMultiProcess()` even with a single worker.
  Durable retries are supported only on top-level queue entries. Direct multi-process drives and queued
  children refuse them.
- Every raw direct drive of one workflow ID in the process uses the same `Workflow.Locker` (the default in-process locker
  does).

```go
policy := workflow.DurableRetryPolicy{
    MaxAttempts:   5,                // the first attempt included
    InitialDelay:  time.Second,
    MaxDelay:      time.Minute,
    Factor:        2,
    Jitter:        0.2,
    PolicyVersion: "charge-v1",      // part of the definition identity
}
b := workflow.NewWorkflowBuilder().
    WithWorkflowID("order-42").
    WithStore(store).
    WithExecutionMode(workflow.DurableReadyNodes)
b.AddNode("charge").WithAction(charge).WithDurableRetry(policy)
w, err := workflow.FromBuilder(b)
if err != nil {
    return err
}
return w.Execute(ctx)
```

The builder rejects a positive `WithRetries` count, a `RetryableAction`, and wait, control-flow, fan-out
or sub-workflow actions on a durable node. A retry wrapper hidden inside an `ActionFunc` can escape detection.
Keep the action itself free of retries.

For one logical external effect, pass the **same key on every attempt**, for example
`workflow.IdempotencyKey(data, "charge")`, to a downstream service that deduplicates requests.
If a charge succeeds just before a crash, the next attempt has a new number. Including that number in the key
could charge the customer twice. Use `number, remaining, ok := workflow.CurrentAttempt(ctx)` for diagnostics.

## What happens to an attempt

| Outcome | Budget left | Result |
| --- | --- | --- |
| success | — | the node completes |
| failure, `Classify` says retry | yes | a deferred retry after the backoff (`Retrying`) |
| failure, `Classify` says retry | no | `Exhausted`: the node fails |
| failure, `Classify` says do not retry | — | `Failed`: the node fails |
| unknown (a crash or interruption during the action) | yes | `Interrupted`, then a deferred retry |
| unknown | no | `Interrupted`; the node waits for a resolution (below) |

The table assumes the run is still moving forward. Siblings can proceed during backoff, and a retry can become
due within the same drive. Once nothing can run and only waits remain, a direct drive returns `ErrSuspended`
and a queue worker records `DispositionParked`.
A final failure without `WithContinueOnError` halts the run or starts rollback when the graph has compensations.
A stop closes pending retries and retains unknown outcomes for external reconciliation.

## The host loop for raw direct runs

The host drives each raw run. `AttemptRuns` lists only active raw direct bindings. Queue workers handle
[queued runs](#queued-runs) separately.

1. At startup, page `AttemptRuns` and call `Execute` for each active run. This recovers any attempt a crash left
   open.
2. Periodically, for each active run, call `RepairDeferred` and `Tick(ctx, time.Now())`. Do not rely on
   `DueTimers` alone: it reports only wall-clock-due timers and stays read-only.
3. Call `Execute` after requesting a resolution, after a `RepairDeferred` that reports `repaired`, and whenever new
   work may be runnable.

`Tick` fires for a graph with a durable node when a timer is due, a deferred retry is due, or a resolution request is
pending. It first validates the run's definition and binding, so a changed definition is reported even when nothing
is due.

## Clocks

The decision to retry is stored as wall time: `next_eligible = decided_at + delay`.

- If the live clock reads before the decision, reconciliation can rebase a still-future deferral once per
  attempt, recording a `Rebased` event. A due retry or a stop takes precedence. A rebase consumes no attempt.
- A forward jump can make one pending retry per node due immediately. It never creates a backlog of missed
  attempts. The next delay starts from the next decision.
- Each store handle also keeps a monotonic deadline for every deferral it decides or observes, never moved later.
  A second regression of the same attempt therefore writes nothing: the handle's deadline still makes the retry
  due.
- `Tick` uses `now` for initial retry eligibility. Later retry decisions use `Workflow.Clock`. Ordinary timers
  still use the pinned instant for that drive.

Limitation: the monotonic deadline lives in one store handle. A new process, or a different handle, starts from the
stored wall time again and from the first observation of it.

## Unknown outcomes and resolution

When the last attempt's outcome is unknown, the node rests `IndeterminateBlocking` and direct drives return an
`*IndeterminateError` (`ErrAttemptIndeterminate`). A queued run parks when it has no other runnable work.
Inspect `AttemptSummary` to identify blocking nodes. The engine cannot tell whether the effect happened, so it neither
retries nor fails the node. The host reconciles the external effect, then records its decision:

```go
rec, err := store.RequestAttemptResolution(ctx, "order-42", "charge", attempt,
    workflow.ResolveFailed, "ticket-1234")
```

- A successful new request records a pending decision. It starts no drive. A running sibling may still finish.
  For prepared runs, use `RequestDriveAttemptResolution` with the full reference in place
  of the ID. Call `ExecuteDrive` to apply the request or finish a pending stop.
  For raw direct runs, `Execute`, `Tick` or `RepairDeferred` can apply it during reconciliation. If repair consumes the only
  pending request, call `Execute` to run any released dependents, finish rollback or retire the run.
  For queued runs a pending request makes a parked run eligible for dispatch. A committed cancellation
  or halt blocks new requests and supersedes pending ones during cleanup.
- `ResolveFailed` is the only decision. A `WithContinueOnError` node's failure is tolerated (its ordinary dependents
  run; `DependsOnSuccess` dependents are skipped). Otherwise it is a hard failure: the run halts, or rolls back.
- The key (1–128 bytes) makes the request idempotent. The same key and decision return the recorded request in its
  current state (`ResolutionPending`, `ResolutionApplied` with `AppliedSequence`, or `ResolutionSuperseded`), also
  after the run retired. A different key or decision is `ErrConflict`. The key is never logged or returned.
- A stop wins: if the run halted or started rolling back before the request was applied, the request is recorded as
  superseded and the attempt stays an unknown outcome, retained.
- With several requests, tolerated ones apply in node order up to the first hard one, which applies and stops the
  run; later requests are superseded.

The host remains responsible for the external effect, including an action that may still be running and evidence of
a success that arrives later.

## Retirement

When a durable run finishes — success, a halt, or a finished rollback — its final write retires it. After that:

- For prepared runs, settlement retires the retry ledger atomically. Replay with
  `ExecuteDrive` returns the stored terminal status.
- For raw direct runs, `Execute`, `ExecuteResumable`, `Tick`, `RepairDeferred` and `DeliverAndResume` return
  `ErrAttemptRunBound`. For queued runs, terminal settlement retires the ledger in the same transaction.
  A matching specific dispatch of a terminal queue entry returns `ErrRunTerminal`. Use a fresh ID for new work.
- `Load` (while the journal is kept), `AttemptSummary`, `AttemptEvents` and resolution replay keep working. Use them
  to find the outcome after a lost response.
- Raw direct runs leave `AttemptRuns`. You may delete the journal after retirement. The ID stays reserved.

If a crash interrupts retirement, call `ExecuteDrive` for a prepared run, `Execute` for a raw run or continue polling for a queued run.
If work was still outstanding, recovery can run actions or compensations.

## Signals

For a raw direct run, `DeliverAndResume` takes the drive's lease, binds the run (or validates its binding),
and conditions the mailbox write on that exact binding. A caller with another definition, a retired run or a run with
a queue entry adds and replaces nothing. Binding, delivery and drive commit separately. If a full mailbox
rejects delivery after a fresh bind, the ID stays bound and appears in `AttemptRuns`. No action ran in that
call. Retry delivery on that binding. A successful delivery can also outlive a failed drive.

`DeliverSignal` may buffer a signal before any drive. It refuses a retired run (`ErrAttemptRunBound`), for a new
signal and a replacement alike. A signal delivered before the retirement may stay buffered.

## Compensation retries

`WithCompensationRetries(n)` retries a failed compensation up to `n` times after the first try, during a rollback.
It works on every `DurableReadyNodes` graph, queued ones included. Without it, a node's compensation inherits
`WithRetries`, and a durable node's compensation is tried once. Compensation retries are not crash-durable: a
rollback resumed after a crash starts the undo's allowance again.

## Queued runs

Use `Enqueue` with `RunNext`, `RunNextResult`, `RunSpecific` or a `Pool`. Use `EnqueueForHost` with
`RunNextForHost` or `RunSpecificForHost` for a host-bound run. All require a `*SQLiteStore` opened
with `WithMultiProcess()`. Register the type on every worker that will drive it.

Enqueue stores the type and input. At first dispatch the factory builds the graph and the worker binds its
definition and seed to the attempt ledger in one transaction before invoking actions. Keep the definition
stable across workers. An unavailable or incompatible factory runs no actions. Settlement can fail the run
when it owes nothing, or hold it for recovery when retries, unknown outcomes or compensation remain.

### Parking and recovery

Siblings may run during backoff. When the run parks, it releases its running slot and lease. A worker
with a matching host and registered type can reclaim it subject to capacity limits. The earliest of these
events makes a parked run eligible.

- A retry or timer is due.
- A cancellation or pending resolution request is recorded.
- An external wait reaches its next poll, scheduled one lease TTL from parking. For example, use
  `DeliverSignal` to buffer a signal. It does not by itself make the park due.

A run waiting only for resolution can stay parked indefinitely. For a matching, registered run,
`RunSpecific` and `RunSpecificForHost` return `ran=false` and a `*RunRefusedError` matching `ErrRunNotDue`
before a wake. Neither falls back to another run. A normal park resets the queue attempt count and
reclaim starts it at one. The node's `MaxAttempts` budget survives across claims.

A protected hold (`DispositionLeftClaimed` with the row parked) releases the slot but keeps the lease
and queue attempt count. Once the lease lapses, another worker can retry recovery. A corrupt timed park
detected before reclaim stays untouched. A general scan skips it and a specific request that encounters
the corruption returns `ErrCorruptData`.

Cancellation before reservation consumes no attempt. If the worker still owns a reservation and confirms
cancellation at admission, it records `Abandoned` and spends the number. Work already admitted can finish
or be interrupted. The worker drains it before cancellation cleanup and any required compensation.
After a lost claim the next worker reconciles any open reservation.

Queued retries use the store's wall clock and each handle's monotonic deadlines. A handle that has never
observed a deferral establishes its own deadline from the persisted timing information. After a clock
regression a new handle can therefore wait longer than a handle that already observed the deferral.

## Rolling out

The option is part of the definition identity and is unknown to older engines:

- Quiesce older writers of the same database before binding any durable run. Journal triggers can reject an
  older engine's checkpoint after its action has already run. They cannot prevent external effects.
- Upgrade every worker before enqueueing ready graphs with `WithCompensationRetries`, and before the first enqueue of
  a graph with `WithDurableRetry`. An older worker cannot run a queued durable run. Once the store records the queued
  retry extension (`attempt_queue.v1`), an older binary may refuse to open it.
- Changing a policy (its `PolicyVersion`, budget or delays) changes the definition digest. A run started with the old
  policy is refused with the new definition; finish it with the old one, or start new work under a fresh ID.
