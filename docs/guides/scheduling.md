# Scheduling + concurrency caps

Added in **M20**. Two **opt-in** layers on top of the multi-process SQLite store and the
[work dispatch queue](dispatch.md):

- **Schedules** — run a workflow on a cron / interval / one-shot cadence. A schedule fires a run of a
  target workflow `type` onto the dispatch `work_queue` when its due time passes. An in-process
  **poller** (an embedder-started goroutine, no server) drives it; many pollers across many processes
  fire the same schedule safely, exactly once per due slot.
- **Concurrency caps** — bound "at most K of type X running at once" (per-type) plus an optional
  global cap, enforced at claim time as backpressure across all worker processes.

Both are additive: no cap configured leaves the M17 claim path unchanged, and no poller started means
no schedules fire. See [ADR-0019](../architecture/adr/0019-scheduling-and-concurrency-caps.md).

## Prerequisites

Both features live on the **multi-process** SQLite store (they coordinate across processes through the
shared `.db` file and the M16 fencing model). `CreateSchedule`, the poller, and cross-process caps all
require an mp store — see [Multi-process safety](persistence.md#multi-process-safety-competing-consumers).

A scheduled run reaches a worker through the [dispatch queue](dispatch.md), so the workflow `type` a
schedule targets must be **registered** on the workers that should run it, exactly like any dispatched
workflow.

## Scheduling a workflow

Build a `ScheduleSpec` with one of the three constructors, register it with `CreateSchedule`, and run a
`SchedulePoller`:

```go
// A cron schedule: fire "nightly-report" runs at 02:30 UTC every day.
spec, err := workflow.NewCronSchedule("nightly", "nightly-report", "30 2 * * *", time.Now())
if err != nil { /* bad cron spec / empty id or type */ }

created, err := store.CreateSchedule(spec) // created=false ⇒ this id already existed (idempotent)

// Start a poller (one per process is typical). Run blocks until ctx is cancelled.
poller, err := workflow.NewSchedulePoller(store, "poller-A")
go poller.Run(ctx)
```

The three schedule kinds:

| Constructor | Fires |
|---|---|
| `NewCronSchedule(id, typ, spec, anchor)` | per the 5-field cron `spec`, first slot strictly after `anchor` |
| `NewIntervalSchedule(id, typ, period, anchor)` | every `period` starting at `anchor + period` (`period` > 0) |
| `NewOneshotSchedule(id, typ, fireAt)` | once at `fireAt`, then auto-deletes |

`anchor` / `fireAt` are evaluated in **UTC** — see [Cron + DST](#cron--dst) below.

### Lifecycle

| Method | Effect |
|---|---|
| `CreateSchedule(spec)` | durably register. Re-registering an existing id is a **no-op** (`created=false`) — the fire state is left byte-unchanged, never a silent `next_fire` reset that would double-fire. A registration after a delete takes a new **generation** (see [Slot decisions](#slot-decisions-and-host-planning)). |
| `PauseSchedule(id)` | stop firing (idempotent; a missing id is a 0-row no-op). |
| `ResumeSchedule(id)` | fire again on the next due slot. |
| `DeleteSchedule(id)` | remove the schedule and release its lease so the id is immediately re-registerable. |

### The poller

`NewSchedulePoller(store, ownerID, opts...)` builds a poller; `Run(ctx)` scans due schedules and fires
each every `pollInterval` (default 1s; set with `WithSchedulePollInterval`) until `ctx` is cancelled.

- **`ownerID` must be distinct per process/poller** — it is the fencing owner id that arbitrates
  cross-process races.
- The poll cadence is **pure liveness**. Miss a tick and the slot fires on the next one; the stored
  due time and the fence are the safety arbiters, not the cadence. A longer interval only delays a
  fire, never drops or doubles it.
- The first scan runs immediately on `Run` (no initial delay), so an already-due schedule fires
  promptly on start.
- A per-schedule error (a transient busy DB, a lost race) is retried next tick — the poller never dies
  on one bad schedule. `WithScheduleErrorHandler(func(id string, err error))` sees each one (`id` is ""
  for a scan or cutover error); it is called with no store lock held, so it may call the store.
- Before its first scan, an M26 poller commits the **schedule cutover** in its own transaction (see
  [Older binaries](#older-binaries)).

### Fire semantics — exactly-once-enqueue, at-least-once-invocation

A due slot is **enqueued exactly once**, even under N racing pollers across N processes (the fire runs
in one serialized transaction; see the ADR). But a scheduled run, like any dispatched run, may be
**invoked** more than once (worker crash → reclaim). **The target workflow must be idempotent** — the
scheduled run gets a deterministic id (`sched:<schedule-id>:<slot>`, with `:g<generation>` appended for a
registration after the first), which is your idempotency key. Every drive of a scheduled run — the first
and any reclaim — can read its slot with `ScheduledSlot(ctx)`.

### Missed runs

If the poller is down and comes back after several slots have elapsed, **all missed slots coalesce
into a single fire**: the schedule fires **once**, then advances to the next future slot. There is
deliberately no catch-up-all — replaying every missed slot would grow the backlog unbounded.

There is currently **one** missed-run policy (skip-to-next, the coalesce-to-one behavior above). A
distinct per-missed-slot catch-up is a deferred additive increment; the store's `missed_policy` column
reserves the slot for it. (Pre-1.0, AUD-067 removed the earlier `WithCatchupOnce()` reserved flag —
it recorded a 'catchup' intent the engine never honored, so it was a public promise of behavior that
did not exist. Real catch-up, if added, will be introduced additively when it actually does something.)

## Concurrency caps

Bound how many runs of a type may be **running at once**. Set caps at store construction with
`WithCaps` (immutable thereafter):

```go
store, err := workflow.NewSQLiteStore(path, workflow.WithMultiProcess(),
    workflow.WithCaps(workflow.Caps{
        PerType: map[string]int{"report": 3, "export": 1}, // ≤3 reports, ≤1 export running at once
        Global:  10,                                        // ≤10 runs of any type running at once
    }),
)
```

- **Per-type and global gates both apply (AND).** A claim is admitted iff `count(type) < PerType[type]`
  (if that type is capped) **and** `count(*) < Global` (if a global cap is set).
- A type **absent** from `PerType` (or mapped to `≤ 0`) is **unbounded** for that type. An **untyped**
  run (`type=""`) is governed by the **global** cap only.
- The zero-value `Caps` is fully unbounded — the claim path is byte-behavior-unchanged from M17.

### How caps behave

- **A cap is backpressure, not rejection.** A worker that would exceed a cap **skips** the candidate
  and leaves it claimable-later. An at-cap item is a **no-op skip, never a failed workflow** — it
  simply waits in the queue until a running slot frees up.
- **Parked sub-workflow children are cap-exempt.** A cap counts only *running* slots. An
  [M19 sub-workflow](sub-workflows.md) parent that is parked awaiting a child does not consume a slot
  — otherwise K parked parents each awaiting a capped child would deadlock the cap.
- **Lowering a cap does not kill in-flight runs.** Caps are immutable store config; to change one,
  reopen the store/pool with a new value on the same DB file. In-flight runs finish; nothing new is
  admitted until the running count drops below the new cap.

### Schedules × caps

When a schedule fires while its target type is at cap:

- **A recurring schedule** treats it as a **missed slot**: the fire is **not** enqueued and the
  schedule advances to its next slot. Enqueuing anyway would grow the backlog unbounded.
- **A one-shot is RETAINED**, not dropped. A one-shot is a run-**once** instruction with no next slot
  to advance to — dropping it on a *transient* cap would be silent data loss. So it stays due and
  **fires exactly once when the cap drains**. This costs no backlog (it is one durable `schedules` row
  that does not advance, not a growing queue), and the cap is still respected (it does not fire while
  full).

### Observing missed fires

A due fire the cap blocked — for **both** the recurring missed-slot and the one-shot retain cases —
increments the **`flow_orchestrator.dispatch.missed_fires`** metric, so an operator can see that a
schedule is starved by a saturated cap. It is opt-in via `WithDispatchMetrics` (and the OTel bridge);
with no metrics configured there is no cost. See [Observability](observability.md).

```go
m := &workflow.DispatchMetrics{}
store, _ := workflow.NewSQLiteStore(path,
    workflow.WithMultiProcess(),
    workflow.WithCaps(workflow.Caps{PerType: map[string]int{"report": 1}}),
    workflow.WithDispatchMetrics(m),
)
// ... later, from an operator/health endpoint:
starved := m.MissedFires() // cumulative due-fires blocked by a saturated cap
```

## Cron + DST

The cron parser is a hand-rolled **5-field** subset — minute, hour, day-of-month, month, day-of-week —
supporting `*`, ranges (`1-5`), steps (`*/15`, `0-30/10`), and lists (`1,15,30`). It does **not**
support the extended `L` / `W` / `#` operators (this keeps the parser dependency-free and its surface
small). When both day-of-month and day-of-week are restricted, a slot matching **either** fires (the
standard cron OR-union).

Cron specs are evaluated in **UTC**, and the constructor anchors in UTC too — this is load-bearing for
consistency. If the first fire were computed on your local calendar but every subsequent fire on the
UTC calendar, the schedule would silently shift by your zone offset after the first fire.

DST is handled correctly:

- **Spring-forward** — a slot in the skipped hour never occurs, so it does not fire.
- **Fall-back** — a slot in the repeated hour fires **once**, not twice (a naive real-instant advance
  would double-fire at the fall-back hour; the parser reconstructs the canonical slot instead).

A cron spec with no fire within a bounded search horizon (e.g. a spec that can never match) returns
`ErrCronNoFire` rather than hanging the poller.

## Slot decisions and host planning

Every due slot gets a **durable decision**, written in the same transaction that advances the schedule:

| `SlotReason` | Meaning | Consumes the slot |
|---|---|---|
| `SlotCreated` | the fire enqueued the run `WorkflowID` | yes |
| `SlotJoined` | a keyed schedule's key already had an active run, `WorkflowID` | yes |
| `SlotSkippedByCap` | a recurring fire at cap; nothing enqueued | yes |
| `SlotHeldByCap` | a one-shot at cap; recorded once, decided again when the cap drains | no |
| `SlotDuplicate` | the run id was already taken; the schedule is paused | no |
| `SlotPausedInvalid` | the stored spec cannot be planned; the schedule is paused | no |

`SlotDecisions(ctx, id, after, limit)` pages them in `Sequence` order (`limit` 1..`MaxSlotDecisions`).
Sequences are per id and never reused, also across a delete and re-register; decisions outlive the
schedule. A decision is immutable.

`ScheduledSlot(ctx)` returns the `SlotCreated` decision of the run being driven. It is resolved in the
claim transaction (a claim whose decision is missing is refused with `ErrCorruptData`), delivered to every
drive of the run, and absent everywhere else — a manual run with a `sched:`-shaped id, or a drive started
from inside a scheduled one.

**Generations and revisions.** A schedule id is registered as generation 1; after a delete, the next
`CreateSchedule` of that id takes generation 2, and so on (never reused). Every write to the row (a fire,
pause, resume) increments its `Revision`. `ScheduleState(ctx, id)` returns the current
`{ID, Generation, Revision, SpecDigest, Next, Paused, Exhausted}`.

**Host planning.** A host that decides slots itself uses the engine's own calculator, with no store:

```go
st, err := spec.InitialState(1)          // the registration's first state; generation >= 1
plan, err := spec.Plan(st, time.Now())   // SlotPlan{Due, Slot, NextIfConsumed, Exhausts}
```

`Plan` refuses (`ErrSchedule`) a state of another registration — another id, generation 0, a different
`spec.Digest()` — and instants outside the int64-nanosecond range. Missed slots coalesce exactly as in the
poller: one plan for the oldest due slot, next = the first grid slot strictly after `now`. Apply a plan
conditionally on the `Generation` **and** `Revision` you read: a delete and re-register resets the
revision, so the revision alone does not identify the registration.

### Older binaries

Pre-M26 pollers cannot record decisions. The first M26 poller scan, or the first `CreateSchedule` that
actually creates a schedule, performs the **cutover** (feature `schedule_decisions.v1`): it backfills the
generation and digest of every schedule and hides them from older pollers. From then on an older binary
cannot create, pause, resume or fire a schedule (also one it scanned before the cutover), claim a
scheduled run (it could not deliver its slot), or end another worker's claim of one with an unfenced
settlement; it can still delete a schedule and run unscheduled work. Until the cutover, older pollers keep
firing as before. Run M26 pollers before (or with) the first M26 `CreateSchedule`.

A `ScheduleState` read before the cutover backfills that row: it fixes the row's generation and a
**synthetic first fire** (the row's next slot at that read), so its `SpecDigest` can differ from the digest
of the spec that originally created it — plan with the `ScheduleSpec` that matches the stored row. From
then on an older binary's pause, resume or advance of the row still increments its `Revision`.

## Guarantees and limits

- **Exactly-once-enqueue** per due slot across N processes; **at-least-once-invocation** (make the
  workflow idempotent).
- **Zero new dependency** (the cron parser is hand-rolled) and **zero new network entry point** (the
  poller is an in-process goroutine).
- Firing an **unregistered** target type still enqueues the run — it will sit `pending` and visible in
  the queue until a worker that registered the type claims it (the stranded-row risk of a typo'd
  target type is on you to catch).
- A **corrupt** stored schedule spec (only reachable via direct DB tamper — the constructors validate)
  pauses the row rather than spinning the poller, records `SlotPausedInvalid`, and is operator-visible
  as `paused`.
- Schedule instants are limited to the int64-nanosecond range (1677-09-21 to 2262-04-11 UTC); constructors refuse an
  anchor outside it.

See also: [Work dispatch](dispatch.md), [Sub-workflows](sub-workflows.md),
[Persistence](persistence.md), [Observability](observability.md).
