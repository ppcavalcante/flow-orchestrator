# Pruning terminal SQLite workflows

Use `PruneTerminal` to remove the journals of finished workflow families in bounded
pages. Use `ExpireReceipts` separately when you are ready to give up admission
deduplication and dispatch history. Both operations are explicit. The engine starts
no maintenance job. The existing `Delete` operation keeps its single-ID behavior,
including clearing an early mailbox even when it returns `ErrNotFound`.

**Plan for permanent ID retirement.** Use a fresh workflow ID for each new run.
A late signal, stale save or new admission proposing a retired ID is refused.
Check `errors.Is(err, workflow.ErrRetiredID)`. Stale owners can instead receive
`ErrFencedOut`. Replaying an already settled prepared drive with the correct
reference still returns its stored status.

## Activate offline

Activation is one-way. It works for single-process and multi-process stores on
Unix filesystems that support advisory locks on the database directory.

1. Stop schedulers, producers, workers and direct launches. Drain running actions,
   compensation and pending writes. Close **all** handles in the dedicated database
   directory, including old binaries and read-only clients. Take a consistent backup.
2. Upgrade every writer before enabling retention. Do not use hard links or move
   live database files. The directory lock excludes cooperating handles. A
   pre-existing handle without a working lock can outlive activation, and SQL
   guards cannot stop an action already running outside SQLite.
3. Run activation once with exclusive access. An incompatible open can produce
   `ErrBusy`. Older engines may refuse a store marked `retention.v1`.

```go
policy := workflow.RetentionPolicy{
    MinRetention:     48 * time.Hour,
    ReceiptRetention: 7 * 24 * time.Hour,
}
if err := workflow.EnableRetention(ctx, path, policy); err != nil {
    return err
}
```

4. Reopen the store. Have one maintenance process obtain an independently
   verified UTC reading and call `store.ConfirmClock(ctx, verifiedUTC)`.
   Start upgraded workers. Confirmation invalidates cursors while preserving
   verified terminal dates. Do not repeat it before every page.

`RetentionPolicy{}` uses a **24-hour minimum**, the same minimum for receipts,
and one hour for `MaxClockStep`. You can choose a tolerance from one second
through 24 hours. Zero selects the default. Receipt retention must cover the minimum. The
longer duration protects both journals and receipts. You can repeat the offline
procedure to raise minimums. You cannot lower them or change the clock tolerance.
IDs with evidence of use before activation stay ineligible. A later save or
`Delete` does not convert an old ID into a new one.

## Run a sweep

Choose a fixed cutoff for the whole sweep. This example estimates each page.
For removal, start again with an empty cursor and `DryRun: false`.

```go
opts := workflow.PruneOptions{
    FinishedBefore: time.Now().UTC().Add(-30 * 24 * time.Hour),
    ReplayWindow:   7 * 24 * time.Hour,
    MaxFamilies:    50,
    MaxRows:        10_000,
    DryRun:         true,
}
for {
    page, err := store.PruneTerminal(ctx, opts)
    if err != nil {
        return err
    }
    log.Printf("examined %d, families %d, rows %d, skipped %d",
        page.Examined, page.Families, page.Rows, page.Skipped)
    if !page.More {
        break
    }
    opts.Cursor = page.NextCursor
}
```

- `FinishedBefore` must be a positive, representable Unix nanosecond instant.
  The first page freezes trusted now, the earlier of now and the supplied
  cutoff, and the highest published terminal sequence. Each later page resumes
  by sequence and ID. Later publications wait for a new sweep.
- `MaxFamilies` is 1 through 1,000. It counts examined roots, including
  ineligible ones. `MaxRows` is 6 through 100,000. The budget includes changed
  dependent rows, markers, scope records, trigger effects, clock observations
  and durability barriers. An empty page can still charge a clock observation.
  Invalid or unbounded limits return `ErrValidation`.
- `Skipped` counts oversized families and corrupt candidates, including
  unexpected row changes. The cursor advances past them. The store rolls
  back writes to a corrupt candidate. Investigate persistent skips. Families
  with active owners, outstanding obligations or time left on the replay
  window count only toward `Examined`.
  Start a fresh sweep with a larger limit to reconsider oversized families.
  Families above the hard ceiling remain intact. A family that fits a fresh
  page but exceeds the remaining space waits at the front of the next page.
- A dry run takes a separate read-only snapshot for each candidate and
  releases the handle between them. Estimates can change during the page.
  A real pass preserves any longer replay duration for candidates it commits,
  including oversized families. Set store-wide minimums offline for a guarantee
  covering **all** families. Earlier promises survive republication.
- Each eligible family commits atomically in its own writer transaction.
  A crash leaves that family intact or fully retired. Earlier families can
  already be committed. On error, counts include only confirmed progress.
  Retrying the prior cursor is safe while its epoch is valid.

### Receipts and the replay horizon

The family's verified terminal time must be strictly before the frozen
cutoff. The frozen trusted time must reach both the latest prior promised
deadline and that terminal time plus the longest applicable duration.
`ReplayWindow` can extend this duration. Zero keeps existing minimums and
promises. Negative values are invalid. An earlier cutoff cannot shorten a promise.

A retired winner's original admission decision still replays even with no queue
row. Dispatch outcomes remain readable until receipt expiry. **Beyond the
window, request deduplication is no longer promised.** A reused request key with
a new workflow ID may create work after expiry.

Run `store.ExpireReceipts(ctx, opts)` in a separate loop, starting with an
empty cursor. This keeps high-volume receipt removal from consuming the
family sweep's budget. Use the same option rules. `Examined` counts candidate
winners, `Receipts` counts expired records and `Rows` counts all changed rows.
`Skipped` counts winners that failed validation and kept their receipts.
One winner can span pages, so follow `More` even if `NextCursor` repeats.
Use a fresh dry run to estimate this phase too.

### Restarts and clock anomalies

Cursors are opaque and authenticated. Keep the options and phase unchanged.
You may continue on another handle to the same database in the same process.
A changed policy, new clock attestation, different process, foreign database
or altered token returns `ErrPruneCursor`, which matches `ErrValidation`.
Discard that cursor. After process restart, verify UTC independently, call
`ConfirmClock`, then begin a new sweep. A copied database includes the cursor
secret and identity. Protect backups like the live database.

`ConfirmClock` returns `ErrValidation` if the independent reading differs
from the store's wall clock by more than `MaxClockStep`. A rejected reading
leaves the previous anchor or suspension in place. Correct the clock first.
After confirmation, a wall-clock regression or cumulative skew exceeding
`MaxClockStep` from the fixed monotonic anchor suspends both retirement and
receipt expiry across handles.
`ErrRetentionClock` requires investigation and a new trusted attestation.
Never feed the suspect wall clock straight back into `ConfirmClock`.
Dry runs report anomalies without persisting suspension. A process lacking the
anchor cannot prune or expire receipts, and its refusal leaves the anchored
process's trust intact. The same restriction applies to a competing maintenance
process after another process takes over attestation.

### When the replay window starts

A worker in the process holding the verified anchor can date a terminal
proof when it publishes it. If all members have verified dates, the latest
member date starts the family's window.

Workers in another process, or workers publishing while trust is suspended,
can publish undated proofs. For a family containing any undated proof, the
first real `PruneTerminal` pass that observes the publication under a trusted
anchor records a conservative family date. It uses the later of the trusted
observation and any verified member dates. A dry run cannot start this clock.

**Allow one trusted sighting plus the full replay window** for these
families. For example, with a 24-hour window, a first sighting at noon
Monday allows retirement no earlier than noon Tuesday. The cutoff and
any longer promise still apply. A daily restart and confirmation leave the
recorded sighting intact. Reopening work revokes the publication. A new
publication must earn its own date and honor prior promises.

Without activation, maintenance returns `ErrRetentionDisabled`.

## What remains

A parked parent protects its finished child. Every member needs independent
terminal evidence and discharge of any child result. An expired lease alone
proves nothing about drain. Outstanding owners, delayed retries, unfinished
rollback, undrained cancellation and unresolved references prevent retirement.

Retirement removes journals, mailboxes, terminal queue rows, obsolete workflow
leases and detailed attempt events. It retains permanent ID markers and journal
revisions, retry summaries and truncation cursors, resolution history, prepared
drive status and pin receipts. Schedule definitions, current schedule leases,
slot history and active business keys survive. Plan for continued growth of
this retained metadata. A prepared retry drive retires its attempt ledger
with terminal settlement. After pruning, use `PrepareDrive` to recover the
original reference, `DriveStatus` and `AttemptSummary` for outcomes, and
`RequestDriveAttemptResolution` with the original decision and key to replay
a recorded resolution. `AttemptEvents` reports truncation for removed history.

## Cost

A real sweep uses a FULL SQLite transaction for each candidate. Even a
candidate whose window has yet to elapse can advance the clock high water
or extend a durable promise. Keep page budgets small on busy stores.
Validation and retirement of one family hold the writer together. Two
local measurements of that operation on the preceding revision took
2.94 s and 4.23 s for a single root with 99,984 integer data entries and
100,000 row changes. SQLite's 5-second busy timeout limits the wait for
a lock. It does not bound the time a writer holds it.

Activation adds guards and bookkeeping to writes across the store.
We measured `BenchmarkSQLiteDeepDurable_Delta/delta-batched-wal/depth=1000`
on an arm64 Mac with 12 interleaved single-iteration samples per configuration.
The measured Git tree was `8a59aa1c6aeeae4505ca487b76c43761c98c4e91`,
before the documentation update. The baseline was commit `ba0c42f`.
The timed region includes store open, checkpoints and sync. It excludes
offline activation and the wait between benchmark turns.

| Configuration | Median | Range |
| --- | ---: | ---: |
| Baseline | 6.219 s | 4.322–8.478 s |
| Revised, disabled | 6.400 s | 4.776–9.550 s |
| Revised, enabled | 5.674 s | 4.272–8.755 s |

Other tests shared the host. One-minute load averages were 8.80 before
building the benchmarks, 6.66 at the start of sampling and 5.58 at the end.
The ranges overlap. The lower median for the enabled configuration does
not establish a speedup, and these samples cannot isolate the size of the
write overhead. Measure on a copy of your database before choosing a
maintenance budget.
