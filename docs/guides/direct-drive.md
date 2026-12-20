# Cancelling a direct workflow

Prepare a drive when an operator needs to cancel a workflow by ID, even across a restart.
The host owns the run loop. It can start the workflow, leave it parked and drive it again
to process a signal or finish cancellation. For jobs already on the queue, use the
[queue cancellation methods](dispatch.md).

## Before enabling prepared drives

- Build a `DurableReadyNodes` workflow on a concrete `*workflow.SQLiteStore`.
  Level execution, store wrappers and prepared graphs with `WithDurableRetry` are
  unsupported. Ordinary retry waits can be interrupted. For durable node retry budgets,
  see [Durable node retries](durable-retries.md).
- Upgrade all writers and let older drivers finish before the first preparation.
  The first successful `PrepareDrive` installs persistent SQLite triggers and records
  `direct_drive.v1`. Older binaries may refuse to open the store. A database guard
  cannot recall an action already running in an older process.
- **Every write to a guarded engine table incurs overhead across that store**,
  even for ordinary IDs. The row triggers cover journal writes, lease claims and
  heartbeat renewals, signals, the work queue, ready runs, retry records, receipts
  and schedule decisions. Only delta checkpoints were measured. A local arm64
  interleaved A/B run of `BenchmarkSQLiteDeepDurable_Delta/delta-batched-wal/depth=1000`
  took 345 ms before preparation and 420 ms with the guards installed (about 20%
  longer). Other workloads may differ. Use a separate database to isolate the cost.

## Prepare and launch

Choose a fresh workflow ID beginning with `wf-drive-` followed by a nonempty suffix.
Keep this ID in the host's durable work list. After a restart, call `PrepareDrive`
on the same database with that ID to recover the same opaque `DriveRef`.
This works even before the first checkpoint and after settlement. Use a fresh ID for
each new order. The reference identifies a logical run across changes of owner.
Compare references directly in memory. `ref.WorkflowID()` returns the ID, and
`%v` and `%+v` print only that ID. Keep the ID for storage or transport.

```go
func start(ctx context.Context, store *workflow.SQLiteStore) (workflow.DriveStatus, error) {
    const id = "wf-drive-order-42"
    b := workflow.NewWorkflowBuilder().WithStore(store).WithWorkflowID(id).
        WithExecutionMode(workflow.DurableReadyNodes)
    b.AddWaitForSignal("wait", "paid")
    w, err := workflow.FromBuilder(b)
    if err != nil {
        return workflow.DriveStatus{}, err
    }
    ref, err := store.PrepareDrive(ctx, id)
    if err != nil {
        return workflow.DriveStatus{}, err
    }
    return w.ExecuteDrive(ctx, ref)
}
```

This example uses single-process SQLite. Keep that database under one process.
Multiple handles in the process serialize execution of the same prepared ID.
For multiple processes, open the database with `WithMultiProcess()` and configure
`w.WithMultiProcessLocker(ownerID)` on the same store before calling `ExecuteDrive`.
Give each worker a distinct, nonempty owner ID. Keep the store mode and workflow
definition consistent after the first acquisition.

The example parks with `ErrSuspended` unless the signal is already buffered. Deliver
mail with `store.DeliverSignal(id, sig)` and call `ExecuteDrive` again. Mail can arrive
before preparation. A request to cancel or a settled drive blocks further delivery.
For a timer, drive again when it is due. There is no background job that restarts a
parked workflow.

Preparation excludes queue-owned IDs and IDs already used for raw execution.
Once prepared, use `ExecuteDrive` for every pass. Raw `Execute`, `ExecuteResumable`,
`Tick`, `DeliverAndResume`, manual claims and `Delete` cannot take over a prepared ID.

## Request cancellation and check drain

The host authenticates the requester and records their identity. A handle on the
same database can call `store.RequestCancel(ctx, ref, reason)` independently of
the driver. The first accepted reason is durable. Zero is valid. Repeating the
request returns the current status without overwriting the reason.

- If settlement commits first, the request returns the settled status unchanged.
- If cancellation commits first, later forward admissions are refused. A call
  admitted earlier can still start or finish. The driver interrupts running actions
  and retry waits cooperatively, records returned results and runs any required
  compensation. A hard failure recorded before cancellation keeps precedence.
- If the drive has never launched, parked, stopped with the host or crashed, run
  `ExecuteDrive` again to finish cleanup. Recording intent alone starts no work.
  Cancelling the host context alone is a resumable interruption (`ErrInterrupted`).
  Use `RequestCancel` for an operator's durable stop.

Read `store.DriveStatus(ctx, ref)` without claiming the drive. Check the status
returned by `ExecuteDrive` even when it also returns an error. **Only
`st.Terminal && st.Outcome == workflow.DriveCancelled` confirms operator
cancellation as the final outcome.** Otherwise check `errors.Is(err, workflow.ErrInterrupted)`
first. Cancelling the host context during an action can match both `ErrInterrupted`
and `context.Canceled` while the drive remains resumable. An operator cancellation
can also match `context.Canceled`. A replay after settlement returns the same
status and a nil error without invoking any action.

| Field | How to interpret it |
| --- | --- |
| `Terminal`, `Outcome` | Final outcomes are `DriveSucceeded`, `DriveCancelled`, `DriveFailed` and `DriveCompensationFailed`. A zero outcome has no final verdict. |
| `CancelRequested`, `Reason` | An accepted request remains visible even if an earlier hard failure determines the outcome. |
| `Epoch`, `Active` | Each acquisition advances the epoch. An active epoch lacks a recorded exit and may belong to a crashed process. |
| `Drained`, `DrainedEpoch` | That epoch joined all admitted calls and committed their results and any compensation outcome. Check for failed compensation separately. |
| `PredecessorUnknown` | A replacement took over an epoch without a confirmed exit. This stays true even after the replacement drains. |
| `LastRenewal` | The last recorded renewal for this active lease, otherwise zero. This is diagnostic only. |

A pin can commit without its owner receiving confirmation. Recovery conservatively
sets `PredecessorUnknown` even if that predecessor admitted nothing. A successor
cannot certify that earlier external work stopped. Use idempotent effects and
external fencing where required. The engine can join only the calls it owns.
Applications must manage background work and cancellation inside custom wrappers.

## Leases and recovery

For long actions on multi-process SQLite, opt into
[lease renewal](dispatch.md#long-actions-and-lease-renewal) with `WithLeaseHeartbeat(0)`.
Renewal covers execution and drain and stops on park or exit. Undo timeouts are
cooperative. **An undo that ignores cancellation can block the return indefinitely**
while the heartbeat keeps renewing a held lease. Single-process drives have no heartbeat.

Use `errors.Is` to distinguish the following cases.

- `ErrDriveRefStale` covers an unknown reference, a zero reference or a workflow or
  generation mismatch. `ErrDriveStoreMismatch` identifies another database.
  Physical copies retain the same identity. Restore exclusively. Independent forks
  of a prepared store are unsupported.
- `ErrDefinitionChanged` means an unsettled drive needs its original definition.
  A replay after settlement returns status before comparing definitions.
- `ErrClaimLost` can mean another owner still holds the lease. `ErrFencedOut`
  during execution indicates loss of ownership or assurance. Stop using that
  incarnation. If the exit is uncertain, read status and recover under a new
  acquisition when eligible.

Run the [park and cancel example](../../examples/13-prepared-drive/) with
`go run ./examples/13-prepared-drive`.
