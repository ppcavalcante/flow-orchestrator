# Formal specifications (TLA+)

Machine-checked models of flow-orchestrator's core algorithms — M7 Phase 22,
Layer 2 (the algorithm-design proof; Layer 1 is the gopter property suite in
`pkg/workflow/invariants_property_test.go`, which checks the Go *implementation*).

## `Executor.tla` — the DAG level-executor

Models `DAG.Execute` / `executeNodesInLevel` (`pkg/workflow/parallel_execution.go`):
node scheduling under a concurrency bound, dependency resolution including the
continue-on-error rule, and fail-fast halting.

**Properties checked (exhaustively, by TLC):**

| Property | Kind | Meaning |
|---|---|---|
| `ConcurrencyBound` | safety | never more than `MaxConc` nodes running at once |
| `DepsBeforeRun` | safety | a node runs only after every dependency is *resolved* (Completed, or a continue-on-error dep that Failed — `DEC-P21-depguard`) |
| `HardFailureHalts` | safety | any hard (non-coe) failure ⇒ scheduling halted ⇒ (with `Start` requiring `~halted`) no node starts after a hard failure: **failure-safety** |
| `SkippedSound` | safety | a node is `skipped` only if it has a terminal non-resolving dependency (a non-coe `failed` dep, or a `skipped` dep) — `DEC-CHUNK3-status` S1. A node whose deps all resolved, or an independent unreached node, is never skipped. |
| `Termination` | liveness | every behavior eventually reaches a **settled** fixed point (`<>[]Settled`) and stays there — no deadlock AND no refuse-to-schedule livelock. `Settled` = no node is `Stuck`, where Stuck = `running` (must Finish), or `pending` and eligible to start (deps resolved, `~halted` — a correct scheduler MUST start it), or `pending` with a skip-cause dep (must Skip). A legitimately-blocked pending node (halted/unresolved-deps AND no skip-cause — the independent-unreached case) is NOT Stuck and may rest, so the target is `Settled`, not all-nodes-terminal. Deliberately stronger than `<>[]nothing-enabled`, which a refuse-to-schedule bug satisfies vacuously. |

`MCExecutor.tla` is the model-checking harness: it supplies the concrete diamond
DAG `n1 → {n2,n3} → n4` (tuple syntax that TLC `.cfg` files can't express) and
forwards the remaining constants from the config.

## Scenarios

- **`Executor.cfg`** — continue-on-error CONTINUES: `n2` is continue-on-error and
  fails; `n4` still runs because the coe-failed dep is *resolved*. Exercises the
  coe-unblock arm of `DEC-P21-depguard`.
- **`ExecutorHardFail.cfg`** — hard failure HALTS: `n2` is a normal node and fails;
  `n4` (its dependent) never starts and is **skipped** (it has a non-resolving
  failed dep — the S1 `Skip` rule). Exercises `HardFailureHalts` non-vacuously +
  failure-safety + `SkippedSound`.
- **`ExecutorConc1.cfg`** — `MaxConc=1` (< the diamond's width 2). Makes the
  `ConcurrencyBound` check (and its mutation) non-vacuous; no failures.

## Running TLC

**Automated (AUD-046):** `scripts/formal/run_tlc.sh` model-checks the capstones
below on every CI run against a **pinned, SHA-256-verified** `tla2tools.jar` (not
a floating `latest`), so a spec that rots relative to the code reddens a merge
rather than waiting for someone to run TLC by hand. Locally:
`JAVA=/opt/homebrew/opt/openjdk@17/bin/java scripts/formal/run_tlc.sh`. (The
`*Break` mutation configs — which expect a violation — are excluded from that
gate and run by hand as documented in the mutation tables below.)

Manually, TLC requires Java (17+) and the official TLA+ tools jar. When running
several configs back-to-back, give each run a unique `-metadir` — otherwise
successive runs against one module collide on the default states dir and throw
`StringIndexOutOfBoundsException` (a single run needs no such flag):

```sh
curl -fsSL -o /tmp/tla2tools.jar \
  https://github.com/tlaplus/tlaplus/releases/latest/download/tla2tools.jar

cd specs
java -cp /tmp/tla2tools.jar tlc2.TLC -config Executor.cfg          MCExecutor.tla
java -cp /tmp/tla2tools.jar tlc2.TLC -config ExecutorHardFail.cfg  MCExecutor.tla
java -cp /tmp/tla2tools.jar tlc2.TLC -config ExecutorConc1.cfg     MCExecutor.tla
```

**Verified result (all three configs):** `Model checking completed. No error has been
found.` — all five safety invariants (incl. `SkippedSound`) + `Termination`
(`<>[]Settled`) hold over the complete state space. (`tla2tools.jar` is intentionally
not vendored; fetch it as above.)

## Why this is not theater — and what it does NOT prove

A proof that cannot fail is worthless. Each invariant was **mutation-tested** —
the spec was deliberately broken and TLC confirmed to *catch* it:

| Mutation | Result |
|---|---|
| remove `Cardinality(Running) < MaxConc` from `Start` — **checked at `MaxConc=1` (`ExecutorConc1.cfg`)** | `ConcurrencyBound is violated` ✓ |
| remove `DepsResolved(n)` from `Start` | `DepsBeforeRun is violated` ✓ |
| hard failure no longer sets `halted` | `HardFailureHalts is violated` ✓ |
| revert `Skip` to S2 (drop the `HasSkipCauseDep(n)` guard — skip ANY pending node once halted) | `SkippedSound is violated` ✓ (an independent pending node with no failed/skipped dep gets wrongly skipped) |
| **stuck scheduler:** `Start` can never fire (a runnable pending node hangs forever) | `Termination`: `Temporal properties were violated` ✓ (with `-deadlock off`; with default deadlock-checking it surfaces as `Deadlock reached`). Proves the `<>[]Settled` liveness is NOT vacuous — a refuse-to-schedule executor is caught, not relabeled as "done". |
| **stalled node:** a `running` node can never `Finish` | `Termination` violated / `Deadlock reached` ✓ (a Stuck `running` node never settles) |

> Note: the `ConcurrencyBound` mutation is **vacuous when `MaxConc` ≥ the max level
> width** (the bound can't be exceeded, so TLC reports no error even with the guard
> removed). `ExecutorConc1.cfg` (MaxConc=1, diamond width 2) makes it bite — the
> guard-removed spec there gives `ConcurrencyBound is violated`. (Same vacuous-pass
> lesson as the Layer-1 overlap-window fix; surfaced by qa cross-review.) The other
> two mutations are structural and bite at any `MaxConc`.

**Honest scope — two complementary layers, neither sufficient alone:**

- **Layer 2 (this TLA+ model)** proves the **algorithm design/logic** is correct for
  *all* interleavings (exhaustive over the instance): the dependency-resolution rule
  (`DEC-P21-depguard`), the fail-fast halt logic, the scheduling discipline.
  **It assumes the scheduler enforces its guards** — it models "a node starts only
  when `Running < MaxConc`", it does **not** model the Go `chan` semaphore's
  acquire/release. So a *mechanism* bug (e.g. the real semaphore releasing early)
  is **out of scope for TLC** — only Layer 1 catches that. Faithfulness of model↔code
  is human-reviewed, not extracted.
- **Layer 1 (gopter suite, `pkg/workflow/invariants_property_test.go`)** runs the
  **real** `DAG.Execute` — actual semaphore, goroutines, map — over random DAGs, and
  is mutation-tested against the real code. Demonstrated: breaking the real semaphore
  (`make(chan struct{}, len(level))`) drove peak in-flight 8→60 and the
  concurrency property fired. It is *sampling* (random small DAGs), not exhaustive.

**Together:** design proved exhaustively (Layer 2) + implementation checked on the
real mechanism and shown falsifiable (Layer 1). **Not covered by either:** the Go
memory model beyond what `-race` samples; very large DAGs; and the model↔code
faithfulness step (reviewed, not mechanically guaranteed — that ceiling needs
deductive proof, which DEC-M7-verify deliberately did not take on).

## `DurableExecutor.tla` — M9 crash-resume (durable execution core)

Refines the base `Executor` model with a **durable result journal** and process
**crash / recover**, modelling what M9 (chunks 1–3) actually built in
`pkg/workflow`: a per-level checkpoint flushed at the level barrier
(`Workflow.Execute` wires the `Checkpointer` callback; `JSON`/`FB SaveCheckpoint`
write atomically), a crash that abandons in-memory state at any point, and resume =
re-running `Execute` with the same `WorkflowID`+`Store` (completed nodes skipped and
rehydrated, the not-done frontier — incl. any node in flight at the crash — re-run).

`Executor.tla` is left **byte-unchanged** (DESIGN-M9 §8 sanctions a separate
module); the base safety invariants are **retained and re-checked** under
crash/recover, proving durability does not break the scheduling discipline. New
variables: `journal` (durable persisted status), `exec` (per-node execution tally),
`up` (process alive), `crashes` (bounded by `MaxCrashes`). New actions: `Checkpoint`
(persist the snapshot at a quiescent `Running={}` barrier — a sound *superset* of
the code's per-level barriers, since a finer checkpoint only shrinks the resume
frontier, never changes the converged result), `Crash` (`up→FALSE`, in-memory
abandoned, at any point), `Recover` (`status := journal`, `halted` re-derived).

**Properties checked (exhaustively, by TLC):**

| Property | Kind | Meaning |
|---|---|---|
| `ConcurrencyBound`, `DepsBeforeRun`, `HardFailureHalts`, `SkippedSound` | safety | the base scheduling invariants, **re-verified under crash/recover** (durability preserves them) |
| `ExecFidelity` | safety | the **output arm of resume-equivalence**: a node reported `done`/`failed` must have *actually executed* (`exec[n] ≥ 1`). A crash+recover may change *which* run produced a result (the at-least-once frontier) but may never **fabricate** a result no run produced — exactly what a phantom checkpoint (recording a node done before it ran) would do. |
| `StatusConvergence` | safety | the **status arm of resume-equivalence** (defined in `MCDurableExecutor.tla`): every *settled* state reached with crashes is a status vector a NO-CRASH run could also reach (`Settled ⇒ ValidFinal(status)`). Crash/recover introduces **no new terminal state** — it cannot leave a node in a status the un-crashed run never produces. Asserted directly (not by composition) and bite-proven. NOT a single unique vector — see the within-level race note below. |
| `NoDoubleCommit` | safety | a node durably recorded `done` is never reverted or re-executed: `journal[n]="done" ⇒ status[n]="done"`, so it is skipped on resume (`Start` needs `pending`) and never runs again. (The at-least-once duplicate concerns nodes *not yet* journaled done.) |
| `Termination` | liveness | `<>[]Settled` **including after a crash**: a down process must `Recover` (weak fairness) and then drain. `Settled` requires `up`, so a behavior that crashes and never recovers is never settled. |

> **Within-level fail-fast race (why `StatusConvergence` is a SET membership, not an
> equality).** Writing the status arm first as `status = Expected` (a unique vector)
> surfaced a real subtlety — the value of bite-proving a "follows-by-composition"
> claim. Under a HARD failure of `n2`, its level-sibling `n3` has a genuinely
> NON-deterministic terminal status: `done` if `n3` finished before `n2`'s failure
> halted scheduling, or `pending` if the halt pre-empted `n3`'s start. This race is
> present in the base `Executor` model too (`Start` is per-node, gated on `~halted`;
> an independent pending node legitimately rests — `DEC-CHUNK3`) and is faithful to
> the executor abstraction. So the no-crash final is a *set* of valid vectors, and
> resume-equivalence is "crash adds no new final", i.e. `Settled ⇒ ValidFinal(status)`.
> When `n2` does not hard-fail (Clean / continue-on-error), `ValidFinal` pins every
> node to one status (the unique final).

### Durable scenarios

- **`DurableExecutorClean.cfg`** — no failures; a single crash at any point. The
  purest resume-equivalence case (crash → recover → converge to all-`done`); the
  phantom-completion mutation bites here most clearly.
- **`DurableExecutor.cfg`** — continue-on-error (`n2` coe-fails) + crash.
- **`DurableExecutorHardFail.cfg`** — hard failure (`n2` fails, halts) + crash;
  `halted` is re-derived from the reloaded journal so the failure stays observed
  and `n4` stays skipped across recover.

### Running TLC (durable)

```sh
cd specs
java -cp /tmp/tla2tools.jar tlc2.TLC -config DurableExecutorClean.cfg    MCDurableExecutor.tla
java -cp /tmp/tla2tools.jar tlc2.TLC -config DurableExecutor.cfg         MCDurableExecutor.tla
java -cp /tmp/tla2tools.jar tlc2.TLC -config DurableExecutorHardFail.cfg MCDurableExecutor.tla
```

**Verified result (`MaxCrashes=1`, single crash at every reachable point):**
`No error has been found.` — Clean 426 distinct states, coe 426, HardFail 318.

### Why this is not theater — durable mutation table

Each NEW property was mutation-tested; TLC confirmed it *catches* the deliberate break:

| Mutation | Result |
|---|---|
| `Recover` fabricates `done` for un-run (`journal=pending`) nodes — resume skips a node that never ran | `ExecFidelity is violated` ✓ (counterexample: Crash → Recover yields `status[n]="done"` with `exec[n]=0`; the no-crash run would have `exec ≥ 1`) |
| `Recover` resets all nodes to `pending` (drops the skip-completed restore) — a checkpointed-`done` node re-runs | `NoDoubleCommit is violated` ✓ (`journal[n]="done"` while `status[n]≠"done"` after recover) |
| `Recover` mis-derives `halted` (forces `TRUE`) — wrong-frontier recovery | `StatusConvergence is violated` ✓ (Clean config: Crash → Recover with `halted=TRUE` leaves un-run nodes resting `pending` forever — a terminal state no no-crash run reaches. `ExecFidelity`/`SkippedSound`/`HardFailureHalts` stay *silent*, so this isolates the status arm's teeth.) |
| drop `WF_vars(Recover)` — a crashed process may never recover | `Termination`: `Temporal properties were violated` ✓ (counterexample: Crash → `up=FALSE` → **Stuttering** forever, never `Settled`). Proves the durable liveness is not vacuous. |

> Redundant teeth (informative): the phantom-*journal* variant (`Checkpoint` records a
> `pending` node as `done`) also bites — caught by `NoDoubleCommit` at checkpoint time
> (`journal="done"` while `status="pending"`); and `Recover` sweeping an un-run node to
> `skipped` bites both `SkippedSound` (no skip-cause) and `StatusConvergence`. The four
> mutations above are chosen to ISOLATE each new invariant's independent teeth.

**Honest scope (same as Layer 2 above):** the durable model proves the crash-resume
*algorithm* — checkpoint/crash/recover logic, the at-least-once frontier, the
memoization (skip-completed) guarantee — for all interleavings with up to
`MaxCrashes` crashes at every reachable point. It assumes the model faithfully
mirrors the code's per-level flush (human-reviewed; the `Running={}` barrier is a
sound superset). It does **not** model the atomic file write itself (temp+fsync+
rename — that is the Go-side `TestWriteFileAtomic_*` suite) nor int64 serialization
fidelity (the Go-side `TestCheckpointFidelity_*` property). `MaxCrashes=1` checks
single-crash resume exhaustively; raising it checks crash-during-recovery.

**Context cancellation (DEC-CHUNK6) — Layer 1 only, deliberately not in the TLA+
model.** The model's universe is `Start`/`Finish`/`Skip` with no `ctx` and no
cancel action: cancellation is a *cooperative Go-context* concern (a node MAY or
MAY NOT observe cancel, depending on whether its action selects on `ctx.Done()`),
which TLA's atomic-action model represents poorly and which would not earn its
keep as a modeled transition. The cancellation contract — *cancellation always
wins (Execute returns the wrapped `ctx` error, never an `*ExecutionError`), no
`Cancelled` status, and no Skip sweep on the cancel path (unreached/downstream
stay `Pending`)* — is therefore verified by the **Layer-1 gopter property
`TestCancellationProperty` (`pkg/workflow/cancel_semantics_test.go`)** over the
real `DAG.Execute`, mutation-proven to bite (reverting cancel-wins, or re-running
the Skip sweep on cancel, both falsify it), plus example-based tests. It is **out
of scope for the TLA+ model by design**, not an omission.

## `M10DurableExecutor.tla` — M10 durable continuations (suspend / timer / signal)

The M10 verification capstone. Refines the M9 durable model with the non-terminal
**`Waiting`** status and the durable-continuation machinery M10 built in `pkg/workflow`:
a declared *suspension node* (`n \in Suspendable`) that parks (`Suspend`), a durable
timer that fires when the clock reaches its persisted `fireAt` (`FireTimer`), an external
signal delivered to a mailbox outside the snapshot (`SendSignal`) and consumed
idempotently, and the `Wake` that re-enters the M9 resume path. `DurableExecutor.tla`
(M9) is left **byte-unchanged** (`git diff` empty since the M9 seal); the M9 safety
invariants are **retained and re-checked** under the new actions.

**The anti-vacuity device — the `WakeReady`-conditioned `Stuck` arm.** The `Waiting`
state is exactly where a liveness property goes hollow: a parked workflow trivially
"makes progress" by resting forever. The model defeats this by conditioning `Stuck` on
`WakeReady`: a node whose wake event **has** fired (timer due, or signal delivered) is
`Stuck` — the engine MUST wake it — while a node still legitimately waiting is allowed to
rest. Liveness (`Termination`) is thus conditional on event-fairness, not vacuously true.

**Properties checked (exhaustively, by TLC at `MaxCrashes=1`):** all M9 safety invariants
(`ConcurrencyBound`, `DepsBeforeRun`, `HardFailureHalts`, `SkippedSound`, `ExecFidelity`,
`NoDoubleCommit`) **re-verified under suspend/wake/crash**, plus the M10-specific safety
invariants `WaitingSound`, `NoDoubleFire`, `NoSignalLost`, `NoDoubleApply`,
`SuspendPreservesJournal`, and `NoResurrection`, plus the `Termination` liveness and the
`WokeOnlyWhenReady` action property.

### M10 scenarios

- **`M10DurableExecutor.cfg` / `MCM10DurableExecutor.tla`** — a diamond
  `n1 → {n2 timer, n3 signal} → n4`: a durable timer node and a wait-for-signal node run
  in parallel and re-converge. Exercises suspend, timer fire, signal deliver+consume,
  wake, and crash at every reachable point.
- **`M10FailResume.cfg` / `MCM10FailResume.tla`** — a hard-fail / resume shape
  (`nF` hard-fails, `nD` depends on it, `nT` is an independent timer): models
  plain-resume-of-a-hard-failed-run (`DEC-M10-P39-T5` Option A) — the independent overdue
  timer completes while the failed node stays terminal `Failed` and `NoResurrection`
  holds.

### Running TLC (M10)

```sh
cd specs
java -cp /tmp/tla2tools.jar tlc2.TLC -config M10DurableExecutor.cfg MCM10DurableExecutor.tla
java -cp /tmp/tla2tools.jar tlc2.TLC -config M10FailResume.cfg       MCM10FailResume.tla
```

**Verified result (`MaxCrashes=1`, single crash at every reachable point):**
`No error has been found.` — diamond **14,380** distinct states (depth 36), fail-resume
**915** distinct states (depth 19). (State counts as recorded in the phase-39 verification;
qa re-ran both and confirmed clean.)

### Why this is not theater — M10

Each new invariant + the liveness was mutation-tested and TLC confirmed the deliberate
break is *caught*: dropping the `exec++` on finish falsifies `ExecFidelity`; dropping the
`~wakeReady` guard on `FireTimer` falsifies `NoDoubleFire`; dropping the mailbox guard on
consume falsifies `NoSignalLost`; a per-attempt (accumulate) apply key falsifies
`NoDoubleApply` (`recorded` reaches 2, outside `{0,1}`); modelling the mailbox *inside* the
snapshot so a checkpoint clears it falsifies `SuspendPreservesJournal`; dropping the
crash-isolation prefix falsifies `WokeOnlyWhenReady`; and dropping `WF(Wake)` fairness
falsifies `Termination` (Stuttering forever, while **zero** safety invariant is violated —
proving the liveness teeth are independent of the safety teeth). The crash-isolation and
`NoDoubleApply` teeth bite **only** at `MaxCrashes>0` (the Recover reload is what makes them
non-vacuous), which is why the capstone raised `MaxCrashes` from 0 to 1.

**Honest scope (same discipline as the M9 model).** The M10 model proves the
suspend/timer/signal *algorithm* — the park/checkpoint/wake logic, the at-least-once
timer-fire and signal-consume frontier, idempotent apply, and no-resurrection — for all
interleavings with a single crash at every reachable point. It uses a **boolean-per-timer**
abstraction of time (`clock >= fireAt` as a fired flag), not real durations, and assumes
the model faithfully mirrors the code's per-level flush and the mailbox-outside-snapshot
placement (human-reviewed). The Go-side atomic write, int64 fidelity, and the FlatBuffers
signal-decode bounds guard are covered by the `pkg/workflow` test suites, not this model.

## `M10DurableExecutor.tla` — M11 OR-join arm (ChoiceNode + MergeNode) — phase 44

M11 conditional branching is modeled by **extending the M10 refining spec in place** with a
node-role-aware OR-join arm (the TLA twin of the Go `dependentRole`): a 7th `bypassed`
status, a **ChoiceNode** (activates exactly one branch, bypasses the rest — a *deterministic*
per-choice pick `ChosenBranch`, and a `ChoiceFailSet` no-match-fails arm), the cause-aware
`Bypass`/`DiamondSkip` propagation, and a **MergeNode** OR-join launch-eligibility (`fires
iff ≥1 taken tail resolved, Choice-dep EXCLUDED from the count; all-bypassed → bypassed; a
failed/skipped tail Skips fail-fast`). The arm is **inert when `ChoiceNodes = MergeNodes =
{}`**, so the M10 diamond config re-runs the extended spec **byte-behaviour-unchanged at
14,380 distinct states** — that re-run *is* the preservation proof (DEC-M11-P44-PRESERVE:
preservation by re-verification, not byte-identity; `DepsBeforeRun` was restated role-aware
in the process).

### M11 scenarios

- **`M11ChoiceMerge.cfg` / `MCM11ChoiceMerge.tla`** — a single Choice `c` → three branches
  (each entry → interior) → a Merge `m` over `{bAi, bBi}` (branch C a leaf), `FailSet={bA}`,
  crash-free. Routed by the cfg constants `pick` (branch taken) and `cfail` (`{c}` = c fails
  to route). Exercises fail-blocks (`pick=bA`), bypass-satisfies (`pick=bB`), all-bypassed /
  anti-vacuity (`pick=bC`), choice-routing-failure (`cfail={c}`, 44-F1), and coe-failed-tail-
  fires (`ContinueOnError={bA}`).
- **`M11CrashChoice.cfg` / `MCM11CrashChoice.tla`** — a single Choice / 2 branches / Merge
  under **one crash** (`MaxCrashes=1`, DEC-M11-P44-CRASHCHOICE): the OR-join composes with
  crash-resume — a bypassed branch stays bypassed after Recover, and a taken-tail failure
  still blocks the merge post-crash (75–175 distinct states; no product explosion).

### Running TLC (M11)

```
# preservation (M10 re-run under the extended spec)
java -cp /tmp/tla2tools.jar tlc2.TLC -config M10DurableExecutor.cfg MCM10DurableExecutor.tla
# every M11 route + the crash routes, exhaustively:
./run_m11_capstone.sh
```

### Why this is not theater — M11

Every M11 invariant is **bite-proven non-vacuous** (falsify→restore, each reddening *only*
its target): letting the Choice bypass no branch falsifies `ExactlyOneBranchTaken`; counting
the Choice-dep as a taken tail falsifies `MergeFiresIffTakenTailComplete` (the anti-vacuity /
red-team MAJOR-1 property); letting a bypassed node bump `exec` falsifies `BypassedNeverRuns`;
modelling the merge as firing on any *resolved-or-skipped* predecessor falsifies
`BypassVsFailureSeparator` (the critical bypass-vs-failure separator — **and it falsifies
across a crash** too); and letting a *failed* Choice bypass its branches falsifies
`ChoiceFailureSkipsNotBypasses` (the 41-F1 anti-mislabel guarantee). Dropping `WF(MergeStart
∨ MergeBypass)` falsifies `Termination` while the complete state space passes every safety
invariant — the liveness teeth are independent of the safety teeth.

**Honest scope.** The model is a documented *superset* of the Go OR-join: `ChosenBranch` is a
deterministic constant (it *assumes* CHOICE-02 same-branch-on-resume — the Go test verifies
it), and `MergeBypass` is not `~halted`-gated (a wider behavior than the code's "leave a
clean-dep merge Pending on an unrelated halt", safe because `MergeDepsSatisfied` excludes any
failed/skipped tail). VER-03: the choice path adds **no determinism tax** (`no-determinism-tax`
analyzer: 0 findings) and the non-choice hot path is byte-identical to the phase-41 baseline
(277 allocs/op, ~676 KB/op unchanged — this phase changes no Go production code).

## `M26KeyedAdmission.tla` — M26 R1 keyed admission (enqueue-or-join by business key)

Three keyed requests (`EnqueueOrJoin`, each with its own request id and proposed run id) and one keyed
schedule fire race for one business key; an older engine binary's plain enqueue adds unrelated unkeyed work
(and its poller would fire the keyed schedule unkeyed if it could see it). Each admission is one immediate write transaction: replay a known
request id, else join the key's active run, else insert one pending run (a fire also checks the backlog cap,
**after** the join check). Runs then claim (under the running cap), take a delayed retry (claimed → pending),
lapse their lease (a liveness event that changes no state) and finish. A crash before commit is "the action did
not happen"; a crash after commit is covered by request replay.

Invariants: `TypeOK`, `AtMostOneActivePerKey`, `ReceiptsWellFormed`, `CapNeverExceeded`; action property
`ReceiptsStable` (a committed decision never changes, so a lost response's retry gets the original answer).

```bash
java -cp /tmp/tla2tools.jar tlc2.TLC -config M26KeyedAdmission.cfg MCM26KeyedAdmission.tla   # No error; 27799 distinct states
```

### Why this is not theater — M26 R1

Each guard has a seeded break that must falsify, run on TLC v1.7.4 — and `scripts/formal/run_tlc.sh` checks in CI
that each still falsifies exactly its named property:

| config | seeded break | result |
|---|---|---|
| `M26KeyedAdmissionBreakSplit.cfg` | `Atomic = FALSE` — no exclusion: lookup and insert in separate steps and no unique index (the code relies on either) | `AtMostOneActivePerKey` violated |
| `M26KeyedAdmissionBreakLapse.cfg` | `HoldOnLapse = FALSE` — a lease lapse releases the key | `AtMostOneActivePerKey` violated |
| `M26KeyedAdmissionBreakReplay.cfg` | `Replay = FALSE` — a known request id is decided again | `ReceiptsStable` violated |
| `M26KeyedAdmissionBreakOldPoller.cfg` | `HideFromOld = FALSE` — keyed schedules visible to older pollers, which fire them unkeyed | `AtMostOneActivePerKey` violated |
| `M26KeyedAdmissionBreakTrigger.cfg` | `Trigger = FALSE` — no require-key trigger: an older plain enqueue of a keyed type slips in | `RequiredAdmitsNoUnkeyed` violated |
| `M26KeyedAdmissionBreakCapOrder.cfg` | `JoinBeforeCap = FALSE` — a fire checks the cap before the key's active run | `NoCapBlockWhileJoinable` violated |
| `M26KeyedAdmissionBreakClaimCap.cfg` | `ClaimCapGuard = FALSE` — a claim ignores the running cap | `CapNeverExceeded` violated |

The Go implementation carries the same guards as database-level enforcement (a partial unique index on the key
over `pending`/`claimed` rows and require-key triggers), mutation-tested in
`pkg/workflow/workflow_store_sqlite_admission_test.go`.

**What this model does not cover** (checked by tests instead, not by TLC):

- **Lease ownership and fencing.** Runs are claimed and finished atomically; there are no fencing tokens, stale
  owners or lease releases. Token monotonicity across release, the no-unclaimed-settle rule and the heartbeat
  are covered by `pkg/workflow/lease_token_monotonic_test.go`.
- **Stale scans by older pollers.** `OldFire` is one atomic step, so it cannot model a poller that scanned a
  schedule id before the schedule was re-created keyed. The database closes that window by refusing every
  pre-M26 lease write once keys are used (`pkg/workflow/m26_mixed_fleet_test.go`).
- **Saga rollback.** A cancelled run finishing compensation on another worker is covered by
  `TestReclaim_CancelledRunMidRollbackIsResumedNotAbandoned`.
- **`Atomic = FALSE` (the Split break) also skips receipts**: it shows that exclusion needs the atomic step or
  the unique index, not that receipts alone would be enough.

## `M26ReadyNodes.tla` — M26 R3e-1 durable ready-node execution (`DurableReadyNodes`)

A new, separate module: `Executor`, `DurableExecutor`, `DecomposedCheckpoint`, `M10DurableExecutor` and `MCM12Saga`
are unchanged and keep their level invariants. (`DecomposedCheckpoint` and `MCM12Saga` are not in
`scripts/formal/run_tlc.sh`; they are still run by hand as described above.)

The model follows `executeReady` in `pkg/workflow/ready_exec.go`. One coordinator launches every node whose
dependencies are resolved (`readyClassify`: ordinary edges accept a tolerated failure, success-only edges need
`Completed`, a merge accepts `Bypassed` but needs one taken arm), up to `K`. An action's return is private and
buffered; the coordinator accepts results one at a time, in any order. Each acceptance commits one transaction
carrying the node's whole row group; on a hard failure the same transaction carries the skips and the saga's
rollback marker. Every commit owes a barrier (Sync), and nothing is accepted, launched or acknowledged through it.
A failed Sync stops the drive. A halted or interrupted drive checkpoints and syncs its final state before
reporting, and that Sync can fail too. A new drive confirms what it loads and returns a persisted hard failure
without running anything. A rollback runs each compensation, then saves the statuses (so a death before the save
replays the compensation), in reverse dependency order, under a confirmed marker. A host interruption drains and
publishes genuine results; interruption alone never arms a rollback, and a genuine failure in the drain outranks it.

Durability: `log` is the sequence of committed transactions and `stable` its durable prefix. `Store` is `"strict"`
(COMMIT is durable; the coordinator still waits for its Sync, which can fail), `"batched"` (the barrier confirms) or
`"deferred"` (a process-local group checkpoint, lost by any crash until flushed). `Kill` is process death, during a
drive or between drives: a WAL store keeps every commit. `Lose` is power loss: an unsynced suffix of whole
transactions is lost, possibly none. Rows keep a node's original forward outcome when a compensation rewrites its
status, and the run versions of its status and of its data, so a torn publication or a leaked data write is visible.
A row stands for the node's owned data and output; a wait's due time and a choice's bypass of its arms ride in the
same row group of the same transaction.

Fixtures (`MCM26ReadyNodes.tla`, selected by `Fixture`): `pipe` (a ∥ b1 → b2), `halt`, `saga` (b2 fails; a and b1
compensable, parallel), `chain` (p → q and p → f; f fails; p and q compensable, so q is undone first), `edges`,
`choice` (choice + merge), `wide` (two roots, K = 1), `signal` (a consumer waits while other work runs). Fourteen
positive configs check all sixteen invariants: `TypeOK`, `NoPublicationOfInFlightDelta` (status and data version),
`NoLaunchAfterDurableHalt`, `LaunchOnlyOnSyncedPrereqs`, `BoundedConcurrency`, `NoDoubleConfirmedCompletion`,
`ConfirmedRetained`, `AckImpliesConfirmed`, `NoCompensationForInterruption` (activation and every undo need a durable
hard failure and a durable completion), `UndoOnlyAfterConfirmedMarker`, `HaltMarkerAgree` (on every log prefix),
`ReverseOrder`, `NoUndoAfterConfirmedSave`, `HonestPartition`, `AtomicGroups` (every row) and `DependencyClosure`
(executed nodes only, on both the visible and the durable state). The largest has 54,507 distinct states.

### Why this is not theater — M26 R3e-1

Each guard has a seeded break (`M26ReadyNodesBreak<Guard>.cfg`, that guard `FALSE`, only its target invariant
checked), and each required situation has a reachability witness (`M26ReadyNodesW<Name>.cfg`, all guards on, the
invariant `Not<Name>` negating the situation). `scripts/formal/run_tlc.sh` checks in CI that each one is reported
violated under exactly that name.

| seeded break | result |
|---|---|
| `SyncBarrier = FALSE` — launch through an unconfirmed commit | `LaunchOnlyOnSyncedPrereqs` |
| `BaselineBarrier = FALSE` — a drive acts on what it loaded before confirming it | `LaunchOnlyOnSyncedPrereqs` |
| `DurableHalt = FALSE` — recovery ignores a persisted hard failure | `NoLaunchAfterDurableHalt` |
| `AckAfterSync = FALSE` — a consumed signal is acknowledged before its commit is confirmed | `AckImpliesConfirmed` |
| `NoInterruptUndo = FALSE` — an interruption with committed debt arms a rollback | `NoCompensationForInterruption` |
| `AtomicGroup = FALSE` — status and data commit in two transactions | `AtomicGroups` |
| `MarkerWithHalt = FALSE` — the saga's hard failure and its marker commit in two transactions | `HaltMarkerAgree` |
| `ClosureGuard = FALSE` — an unresolved dependency does not block a launch | `DependencyClosure` |
| `PrivateDelta = FALSE` — a commit also carries another buffered result's data | `NoPublicationOfInFlightDelta` |
| `KBound = FALSE` — launches ignore `K` | `BoundedConcurrency` |
| `MarkerConfirmed = FALSE` — failed Syncs of the marker are ignored | `UndoOnlyAfterConfirmedMarker` |
| `ResumeSkip = FALSE` — a loaded completion is run again | `NoDoubleConfirmedCompletion` |
| `OrderGuard = FALSE` — an undo does not wait for its compensable dependent's | `ReverseOrder` |
| `HonestComp = FALSE` — a failed compensation is saved as compensated | `HonestPartition` |

Witnesses: `PipelineResume` (at the kill b1 and b2 are confirmed while a's action is still executing; the restart
runs a alone; b1 and b2 ran once), `PrepublicationReplay` (an action that had returned but was never published runs
again), `InterruptFailRollback` (interrupt → a sibling success accepted in the drain → genuine failure → kill after
the confirmed marker, before any undo → recovered rollback of both), `LateSuccessUndone`, `InterruptResume` (a
cooperatively stopped action replayed to completion, nothing undone), `HaltSurvivesSyncFail`, `FinalBarrierStops`,
`LostTailReplay` (the completion lost with the tail runs again), `CrashBeforeAck` and `CrashAfterAck` (the next drive
advances the consumer's dependent; the consumer ran once), `WaitAlongside`, `OrderedUndo`, `UnsavedUndoReplay` (a
compensation run before a death and before its save runs again), `Edges`, `Merge`.

**What this model does not cover** (checked by tests instead):

- **Queue settlement, cancellation, takeover and parents** are R3e-2 (`M26ReadyQueue`). Only one drive runs at
  a time here, under a fixed definition with no other writer; ownership loss is not modelled.
- **Write sets and conflicting keys**: rows are per node. The overlap refusal and disjoint writes are tested in
  `pkg/workflow/ready_*_test.go`.
- **Derived skips** commit one node per transaction, and undos save at any point: finer than the code's
  fixed-point and per-reverse-level commits.
- **The real process kill**: `TestReadyExec_KilledProcessResumesOnlyTheUnfinishedNode` blocks A, waits until B and
  C are both committed, kills the process with SIGKILL, and checks that the restart runs A alone.

## `M26ReadyQueue.tla` and `M26ReadyParent.tla` — M26 R3e-2 settlement of queued ready runs

New, separate modules; `WorkQueue` and the other models are unchanged. Scope: serialized committed database
history and process death. Each action is one committed transaction or one read.

**`M26ReadyQueue`** has one managed run (work_queue row, ready_runs facts, dispatch receipts), two workers, an
operator's cancellation intent and another run competing for the one running slot.
- A run is claimed from pending, taken over after a lease lapse, or reclaimed from a hold or park after its expiry,
  under the cap. The drive's mode comes from the facts read at entry, in `enterQueuedLocked`'s order: a stored
  rollback, a non-saga halt, a requested cancellation (cancellation-only, never forward), then forward. A
  cancellation requested during an admitted drive is still honored at settlement.
- The current claim makes fenced journal writes that renew its lease: forward work, a hard halt carrying the saga's
  failure marker, arming the cancellation rollback, and undos. The proof is a final save (another fenced write)
  followed by its confirmation under the same still-usable claim at that revision. A takeover between the two leaves
  no proof, and the next claim proves again.
- A settlement is ONE transaction. It samples the facts, decides with a first-match transcription of `decideReady`
  (`Decide`), and writes the row and the receipt. A redirect writes nothing and runs one cancellation pass. A second
  redirect falls back in a later transaction, under a fresh exact-claim check. A lost or unverifiable claim probes
  only its own receipt.

The drive's outcome and the proof it presents are **adversarial** (any outcome, any issued proof, or a forgery that
differs in its claim, trigger or revision), so the table alone must protect every invariant. That cannot establish
the drive's honesty: that Succeeded means every node completed, that a park has a real wait, that every compensable
result is recorded and every undo ran before the proof. Those are assumptions at this boundary, modelled by
`M26ReadyNodes`. `M26ReadyQueueHonest.cfg` and every witness use a restricted outcome set (`Honest`): outcomes the
drive's mode and the facts allow, and a rolled-back outcome only with the claim's own issued proof. It still
abstracts the engine.

Each settlement, write and probe records a violation flag computed from the facts its transaction sampled and the
row and receipt it WROTE, independently of `Decide`. Invariants: `CancelBeatsSuccess`, `HaltBeatsLateCancel`,
`TerminalCause` (Failed, Done and Cancelled each have their cause; a rollback ends as its trigger says),
`NoAbandonWithDebt`, `RollbackSettlesOnlyWithProof` (a terminal rollback only with a valid issued proof; a
mismatched proof writes nothing), `NoTerminalWithRollbackOutstanding`, `SettlementWritesMatch` (the row and receipt
match the disposition and are written only by the current claim over its open receipt: a hold is claimed, parked
off the slot, with a fresh expiry, unchanged attempts and a LeftClaimed receipt; an ordinary park resets attempts
and keeps the lease expiry it had; other receipts untouched), `NoStaleWriter`, `NoForwardAfterMarker`, `ReportIsOwnTransition`,
`CapRespected`, `AtMostOneRedirect`. Positive configs: `M26ReadyQueue`, `M26ReadyQueueDeep`, `M26ReadyQueueNoSaga`
(adversarial outcomes) and `M26ReadyQueueHonest`; the largest has 69,260 distinct states.

| seeded break | result |
|---|---|
| `OneTxn = FALSE` — the cancellation intent is read before the settlement transaction | `CancelBeatsSuccess` |
| `HaltFirst = FALSE` — the table skips the committed halt | `HaltBeatsLateCancel` |
| `DebtGuard = FALSE` — exhausted retries or poison with compensable work fail | `NoAbandonWithDebt` |
| `ProofRequired = FALSE` — a rolled-back outcome settles without a proof | `NoTerminalWithRollbackOutstanding` |
| `ProofClaim`, `ProofTrig`, `ProofRev = FALSE` — one field of the proof is not compared | `RollbackSettlesOnlyWithProof` |
| `UnavailableHold = FALSE` — an unavailable definition fails a run that is rolling back | `RollbackSettlesOnlyWithProof` |
| `UnavailableCancel = FALSE` — an unavailable definition fails a requested run with no journal | `TerminalCause` |
| `Fence = FALSE` — a superseded claim writes the journal | `NoStaleWriter` |
| `SettleFence = FALSE` — a superseded claim settles while its successor's receipt is open | `SettlementWritesMatch` |
| `OwnReceipt = FALSE` — a probe reports the row's current state | `ReportIsOwnTransition` |
| `HoldCap = FALSE` — a held row is reclaimed while the slot is taken | `CapRespected` |
| `HoldFrees = FALSE` — a hold keeps its running slot | `SettlementWritesMatch` |
| `RedirectOnce = FALSE` — a second redirect runs another pass | `AtMostOneRedirect` |
| `MarkerStops = FALSE` — a drive that loads the marker runs forward work | `NoForwardAfterMarker` |

Witnesses (restricted outcome sets; each trace was read): `HoldThenSettle` (a real hold — retries exhausted with
compensable work unfinished, LeftClaimed and parked — reclaimed after its expiry and settled), `HeldSlotBlocked`
(another run takes the slot such a hold freed), `RedirectCancels` (a forward drive with a journal, entered before the
cancellation, is redirected and its pass settles Cancelled), `Superseded`,
`ShutdownCancelRecovery` (shutdown with committed debt and no cancellation → LeftClaimed → cancellation while the
claim is left → a later claim enters cancellation-only, with no redirect, and settles Cancelled with its own valid
proof), `TakeoverMidRollback` (compensable work committed before the cancellation; a later claim finishes the undo an earlier
claim armed), `Reproved`
(a final save taken over before confirmation; the next claim proves again).

**`M26ReadyParent`** has a level parent awaiting a queued ready child. The child's row may already exist: the
parent's own row (a replay), or one addressed elsewhere. `mine` stands for the whole compatibility predicate
(parent, completion signal, input bytes; for a managed row also capability, type and pin); the individual
comparisons are tested in Go. Each poll reads the child's queue state, then its journal; a child may fail after
publishing its final result. `ParentVerdictMatchesChild`: the parent completes only with its own Done child's final
result. `NoAwaitForeign`: a foreign row is never awaited. `StateFirst = FALSE` (journal read first) and
`WinnerCheck = FALSE` (winner adopted unchecked) each falsify `ParentVerdictMatchesChild`; witnesses `Completes`
and `RefusesForeign` (an actual foreign winner).

**What these models do not cover** (checked by tests or assumed): renewals and heartbeats as separate actions
(every fenced write renews); the probe's executed bit and an unreadable probe; a lost settlement response (the
caller reports Unknown while the receipt stands); malformed facts (`Consistent` holds on every modelled history) and
a trigger without its rollback flag (one enum); wake hints and mailbox delivery
(`pkg/workflow/ready_child_review_test.go`); mixed-fleet legacy writers (`m26_mixed_fleet_test.go`); a done child
whose retained result is missing (Go reports `ErrCorruptData`).

## `M26NodeRetry.tla` — M26 R4c durable node retries on a direct drive

This bounded model checks one single-process run with independent siblings. Each has a total attempt budget
and a fixed positive delay `D`. The process can lose its workers and cached deadlines at any point. A committed
reservation survives even if its acknowledgement was lost. Each subsequent drive starts with reconciliation.
The coordinator waits for confirmation before admission. Invocation and an optional external effect are
separate worker steps. An admitted worker may race a stop.

`durable_drive.go` commits each outcome with the journal transition. A hard failure also closes deferred
siblings, retains blocking unknowns and supersedes their pending requests. Open siblings drain or are
reconciled after a crash. A retryable failure on the last attempt remains exhausted during drain.
`attempt_resolution.go` records a host request separately. Reconciliation applies requests in node order
through the first hard decision. A request received during work may wait for the next drive. The model
assumes a lost initial reply and permits same-key replay at each disposition, including after retirement.

`durable_time.go` observes every deferral on entry and on a poll. The handle keeps the earliest of its
previous deadline and monotonic now plus the remaining wall delay clamped to `[0,D]`. Each live drive
uses its fixed deadline. A backward jump may require one rebase per attempt, unless the row is already
due. A rebase cannot extend the cached deadline. A new process starts a new observation interval.

| Positive config | Distinct states | Coverage |
|---|---:|---|
| `M26NodeRetry` | 354,931 | Two siblings, two attempts, one hard node, one reversal |
| `M26NodeRetryOrder` | 154,811 | Three siblings, two hard nodes, one attempt, no clock steps |
| `M26NodeRetryClock` | 17,682 | One sibling, two attempts, two reversals |
| `M26NodeRetryForward` | 11,179 | One sibling, three attempts, one independent forward jump |
| `M26NodeRetryFair` | 122 | Two suspect deferrals after restart, frozen wall, fair recovery |

`ReservationHistory` checks the summary against a separate count of committed reservations. `AtomicHistory`
checks journal status, retry wait and closing history after every transition, including with siblings in
flight. This refines the waiting and wake rules of M10’s `WaitingSound` and `WokeOnlyWhenReady` for engine
retry waits via `AtomicHistory` and `NoEarlyRetry`. `StopCleanup` and `NoAdmissionAfterStop` allow draining.
`NoBurst` checks that at most one extra reservation fits beyond the ordinary delay budget on a forward jump.

`BoundedEligibility` checks the deadline from the first observation on a handle. `DeadlineStable` checks
each later observation. Skipping a necessary rebase violates the stored-wall guarantee even when the live
deadline still works. `Settled` separately checks progress in a fair suffix, following M10’s conditioned
progress approach. After the last crash the host eventually reconciles both suspect rows. Monotonic time
advances through their delay, slots are available, and continuously enabled work advances and returns.
Each remaining attempt eventually finishes, closes under a stop or rests awaiting resolution. This covers
one run and excludes host paging latency, repeated handle loss and waiting for external decisions.

| Seeded break | Required violation |
|---|---|
| `ResetOnRecovery` | `WithinBudget` |
| `InvokeBeforeConfirm` | `InvokedOnlyReserved` |
| `SplitOutcome` | `AtomicHistory` |
| `NoRebase`, `RepeatRebase` | `StoredDelayBound` |
| `ExtendBound` | `BoundedEligibility` |
| `InterruptAsFailed` | `NoFailureFromInterruption` |
| `NoSupersede` | `RequestOnlyWhileBlocking` |
| `AnyOrder` | `StopBeatsResolution` |
| `DoubleClose` | `OneOutcomePerNumber` |
| `EarlyRetire` | `NoRetireWithObligations` |
| `ReserveAfterStop` | `NoReserveAfterStop` |
| `EarlyRetry` | `NoEarlyRetry` |
| `Reapply` | `ResolutionOnce` |

The `W` configs require reachable witnesses. `LostConfirm` loses a committed reservation before invocation.
`InterruptThenSucceed` loses an effect’s result and succeeds on the next number. `RetryThenSucceed` starts
with a retryable failure. `Resolved`, `Superseded`, `LostAckReplay`, `Drain` and `RetiredAfterStop` exercise
host decisions and stops. `RebasedThenSucceed`, `SecondRegressionDue`, `ForwardDue`, `HiddenSuspect` and
`TwoSuspects` cover recovery and independent clocks. The second regression follows the first rebase on
the same attempt. The hidden suspect has a later stored wake than an unaffected sibling.

The safety runs allow arbitrary sibling scheduling, quiet yields and worker interruptions. One wall sample
abstracts entry through the recheck. Go tests cover different Tick and live samples, jitter, SQL compare-and-set
checks, pending-set races, request key conflicts and mailbox guards. Dependencies and rollback execution belong
to `M26ReadyNodes`. Queue admission, takeover, cancellation, park and receipt rules, cross-run fairness and
M20Parked’s occupied-slot count belong to R4d. No other module is composed into this one.

## `M26RetryQueue.tla` — M26 R4d queued durable retries

This model follows a claimed top-level run across a retry, a released park and a fresh claim.
It checks the queue boundary of the direct retry protocol. Run the registered configurations with
`scripts/formal/run_tlc.sh` and the pinned TLC jar. The six positive runs use these finite projections.

| Configuration | Distinct states | Starting point and coverage |
|---|---:|---|
| `M26RetryQueue` | 111,720 | First claim, two workers, two attempt numbers, up to three claims, cap one |
| `M26RetryQueueResolution` | 3,768 | Recovery with the last reservation open, request before or after park, cancellation |
| `M26RetryQueueLegacy` | 26 | An ordinary park retains its owner and needs lease lapse |
| `M26RetryQueueClock` | 8,470 | Released retry, two handles, first observation at decision or halfway through, two reversals |
| `M26RetryQueueMixed` | 5,106 | Retry plus an external poll with a shorter interval |
| `M26RetryQueueFair` | 66 | Two released suspect runs, page size one, frozen wall, one competing slot holder |

### What the transitions represent

- `Reserve`, `Confirm`, `Admit` and `Invoke` separate the ledger commit, its acknowledgement, the final
  forward gate and user code. A committed cancellation blocks new reservations and admissions. An already
  admitted action may finish. A positive refusal consumes its reservation as abandoned. After takeover
  only the successor can close an orphan. Closing a deferred retry during cleanup consumes no new outcome.
- `Fault` represents an unavailable definition or failed checkpoint with debt. `Hold` closes the receipt as
  left claimed, keeps the attempts count and refreshes the lease off-slot. `Finish` represents settlement
  and retirement together. The cancellation cleanup, request disposition and outcome count project
  `attempt_ledger_write.go`, `attempt_resolution.go` and the obligations check in `ready_runs.go`.
- `Park` projects one transaction in `dispatch_result.go`. It closes the current receipt, resets queue
  attempts, records the wake, clears the owner and expires the lease while retaining the token. Token
  equality alone therefore cannot authorize a checkpoint. `OldWorker` presents a saved claim after release
  or supersession. `Claim` checks the slot, takes a fresh token and opens a new receipt. Receipt sequence
  and fencing token are tracked separately. A superseded open receipt closes, and a parked one stays parked.
  The competitor and target each need the single running slot, following M20Parked. Replacing the current
  running claim by takeover is slot-neutral. Reclaiming a park or hold takes a slot even on cancellation.
- `Observe` and `Apply` separate reading a page from committing a repair in `attempt_queue_repair.go`.
  The plan carries the token, receipt, journal and retry revisions. A competing claim, cancellation or
  matured deadline can intervene. Repair moves the decision, wait, next eligibility, wake, event count
  and revisions together, preserving the external poll. The timing projections start at a valid released
  park with one fixed generation and attempt. Each worker has its own cached deadlines. The independent
  `limit` records the earliest observed monotonic instant plus remaining delay clamped to [0,2].
  The mixed poll interval is one. A due claim carries eligibility through another reversal to reservation.
  `NoTime` exceeds all reachable clock values.
- `FairSpec` checks `FairClaim` under weak fairness of page visits, elapsed ticks, competitor release and
  the compatible worker's claim. Each page visits one run. The two suspect rows must both be serviced
  within two pages. Elapsed ticks in this suffix start after the second page, separating observation
  latency from eligibility. The competitor can enter once and must eventually leave. This proves eventual
  claim in that suffix only. Repeated handle loss, unlimited competing arrivals and external decisions
  have no progress bound here.

The profiles share the transition definitions. The drive projection treats a published outcome as one
journal and ledger update and coalesces invocation with possible external effect. It tracks one retryable
node and a tolerated resolution. Multi-node ordering and budget history are covered by `M26NodeRetry`.
`M26ReadyQueue` covers the detailed saga proof, settlement replies and rollback protocol. These modules
are checked separately. The queue model assumes intact storage, stable binding identity, compatible
workers and atomic transactions. The clock projection omits worker execution after claim and retains at most
one outstanding maintenance plan. The fair projection combines the read and guarded write of each page.
SQL validation, larger pages and injected storage faults remain Go test concerns. Queued coordinator
integration and enablement are separate follow-on work.

### Mutation controls

Every safety check has a configuration named `M26RetryQueueBreak<name>.cfg`. Each enables one fault.
The harness requires the named invariant or action property to fail. The cursor control also checks the
bounded precursor to the fair progress property.

| Break | Required violation |
|---|---|
| `LeaseShortcut` | `NoEarlyClaim` |
| `TerminalOpen` | `NoTerminalDebt` |
| `MissCleanup` | `StopClean` |
| `ReuseToken` | `FreshClaim` |
| `StaleWriter`, `TokenOnly` | `NoStaleWrite` |
| `AdmitCancelled`, `ReserveCancelled` | `NoLateAdmission`, `NoLateReserve` respectively |
| `LoseWake`, `DropOffer` | `WakeStored`, `CarryDue` respectively |
| `NoCap` | `CapOne` |
| `KeepOwner` | `ReleaseOnPark` |
| `EarlyHold`, `EarlyLegacy` | `LapseRequired` |
| `ReleaseHold`, `ReleaseLegacy` | `HoldKeepsLease`, `LegacyKeepsLease` respectively |
| `DropRequest`, `DropPoll` | `PendingWakes`, `PollWakes` respectively |
| `StaleRepair`, `SkipWait` | `ClosedRepair`, `RepairAtomic` respectively |
| `ResetBound`, `FullDelay` | `DeadlineBound` |
| `SuspectOnly` | `MaturityOffWall` |
| `RebaseTwice` | `RebaseOnce` |
| `StuckCursor` | `TwoPages` |

### Ordered witnesses

A `W` configuration chooses a route. The ghost `stepNo` requires its exact sequence of action labels
from the chosen initial state. Each `Not<name>` checks the endpoint as well as the completed route.
The monitor only restricts transitions. Positive and mutation runs disable it.

| Witness | Required history |
|---|---|
| `LateRequest`, `ParkRequest` | Recover the unknown, request just before or just after park, reclaim solely on the request, apply and retire |
| `CancelRequest` | A pending request survives park, then cancellation wins and supersedes it |
| `OldToken` | Release with token retained, then reject that token before any new claim |
| `Takeover` | Confirm Started, lapse before admission, transfer to worker 2, reject the old writer and close once on recovery |
| `CrashBeforePark` | Publish Deferred, crash, lapse, reclaim the occupied slot and park with the original wake |
| `Capacity` | A competitor fills the freed slot, cancellation wakes the park, capacity blocks reclaim, release permits cleanup |
| `Hold`, `Legacy` | Hold through contention or park with a live legacy lease, then reclaim after lapse with the correct attempt count |
| `Drain`, `Refusal` | Keep a success after cancellation during invocation or abandon after cancellation before admission |
| `Handoff` | Claim when due, reverse the wall and reserve the next number using that claim's offer |
| `SecondReversal` | Rebase once, reverse again, observe on the same handle and reclaim by elapsed time alone |
| `Frozen`, `Remaining`, `Poll` | Reach the original bound under a frozen wall, retain a partial interval across reversal, or wake on the shorter external poll |
| `Fair` | Visit peer, target and peer again under contention, mature both, observe a blocked claim and reclaim after slot release |

## `MPFencingHeartbeat.tla` — M26 R5a lease heartbeat

Extends `MPFencing` (whose two configurations are unchanged) with guarded renewal, release, checkpoint refresh, an
independent local loss (`Uncertain`: the drive's local cutoff) and two competing workers. Wall-clock lapse and the
cutoff are abstract events: the model makes no quantitative timing claim.

| Config | Distinct states | Checks |
|---|---|---|
| `MPFencingHeartbeat` | 4,609 | `NoStaleOverwrite`, `NoStaleRenewal` (no renewal with a superseded token), `NoUseAfterLoss` (no owner operation after a local loss) |

`NoStaleOverwrite` alone cannot detect an old owner's renewal that extends the successor's expiry without a journal
write; `NoStaleRenewal` does. Negative controls (each must violate exactly the named property):

| Config | Fault or witness | Violates |
|---|---|---|
| `MPFencingHeartbeatBreakRenew` | renewal ignores the token | `NoStaleRenewal` |
| `MPFencingHeartbeatBreakLoss` | no local check after a loss | `NoUseAfterLoss` |
| `MPFencingHeartbeatBreakWrite` | fencing off | `NoStaleOverwrite` |
| `MPFencingHeartbeatReject` | witness: an old owner's renewal is rejected | `NoRejectedOld` |
| `MPFencingHeartbeatRevive` | witness: a lapsed but unclaimed lease is renewed by its owner | `NoRenewAfterLapse` |
| `MPFencingHeartbeatCutoff` | witness: a live lease's owner cuts off locally | `NoLiveCutoff` |

Both `MPFencing` configurations and every row above run in `scripts/formal/run_tlc.sh`.

## `DirectDrive.tla` — M26 R5b prepared direct drive (DriveRef)

The direct-drive cancellation protocol, in a separate module so `WorkQueue`'s configurations, its cancel-reclaim
oracle and its `NoResumeAfterCancel` stay unchanged. The store holds the persisted intent, the execution epoch and the
active pin, the recorded results (`done`), the rollback marker, undo, the outcome, the scoped drain and the sticky
`predUnknown`. A process holds only the epoch it believes is active. An admitted forward call is tracked
independently of the process that admitted it: it can return late, after its process crashed, lost the pin or saw
intent, and the external `effect` oracle records its return. A takeover is a pin while another epoch is still
active. Time is abstract.

| Config | Distinct states | Checks |
|---|---|---|
| `DirectDrive` | 202,314 | `NoResumeAfterCancel` (no forward admission after committed intent), `NoStaleOwnerWrite`, `NoSuccessOverIntent` (the forward terminal CAS loses to intent), `IntentDurable`, `DrainHonest` (a drain names an incarnation with no outstanding admitted call), `CancelledUndoesKnownEffects`, `OnePin` (at most one process holds the active pin; the active pin is the latest epoch) |

| Config | Fault or witness | Violates |
|---|---|---|
| `DirectDriveBreakAdmit` | admission ignores intent | `NoResumeAfterCancel` |
| `DirectDriveBreakSettle` | the forward terminal CAS ignores intent | `NoSuccessOverIntent` |
| `DirectDriveBreakStale` | owner writes skip the epoch check | `NoStaleOwnerWrite` |
| `DirectDriveBreakIntentLost` | recovery drops the persisted intent | `IntentDurable` |
| `DirectDriveBreakEarlyDrain` | marker and drain acknowledged without the join | `DrainHonest` |
| `DirectDriveWLateSuccessUndone` | witness: a call admitted before intent returns after it and is undone | `NotLateSuccessUndone` |
| `DirectDriveWTerminalFirst` | witness: completion first, a later request changes nothing | `NotTerminalFirst` |
| `DirectDriveWIntentAfterAllResults` | witness: intent after every result was recorded; all undone | `NotIntentAfterAllResults` |
| `DirectDriveWRecoveryDrain` | witness: the incarnation that saw intent is lost; a later one drains | `NotRecoveryDrain` |
| `DirectDriveWSuccessorDrainUnknown` | witness: a successor drains with the predecessor unknown | `NotSuccessorDrainUnknown` |

## M26 R7d — bounded retirement of terminal families

Three modules extend the existing models. The configurations run sequentially in
`scripts/formal/run_tlc.sh`. Each `Break` selects one defect. Each `W` keeps the
guards and negates a history so that a counterexample demonstrates reachability.
The results cover bounded safety and specific executions. They make no fairness
or eventual deletion claim.

| Configuration | Distinct states | Scope |
|---|---:|---|
| `WorkQueueRetention` | 46,802 | Two competing pruners, two index entries and a changing proof |
| `WorkQueueRetentionReplay` | 4,278 | Successive claims, lost reply, keyed decision and incremental expiry |
| `WorkQueueRetentionRecovery` | 880 | Two workers with a scan between lapse and takeover |
| `WorkQueueRetentionSweep` | 1,379 | Strict cutoff, absolute promise, invalidation and a later sweep |
| `MPFencingRetention` | 314 | Cutover floor, release, lease deletion and delayed operations |
| `MPFencingRetentionForced` | 308 | The same allocator under forced ID reuse |
| `MCM19CompositionRetention` | 220 | Parent and one successful or failing child, at most one crash |

### Queue and receipts

The models assume drained offline activation. First use under the writer after
cutover can enroll a family. Evidence at bootstrap or sticky prior use excludes
it. Enrollment uses no ID prefix. In the scan arm the first page probes a
three-unit family against a two-unit budget. The next page selects a fitting
family. The writer checks for cancellation of the maintenance call, proof
replacement, external references, clock distrust, a raised minimum or a
competing retirement. Queue cancellation has its own transition.

`Released` checks the surviving owner and the terminal writer's actual receipt
at retirement. After dependent GC it uses a snapshot of the settlement.
`BreakOwner` retains the owner at exit. `BreakUndrained` publishes in
`ReclaimCancels`, where the reclaimer owns the lease and has no terminal
settlement. Both violate `Released`. The two-worker witness scans a parked
claim after lapse. Another worker takes over, settles and releases. Only a
fresh watermark reaches the new proof. A superseded open receipt also excludes
publication, but that guard is conservative and unchecked here: no seeded break
removes it, and the harm from a fenced old worker is covered by the MPFencing floor.
The stale-scan watermark check in the recovery arm is likewise only a reachability
witness (`WReclaimed`), because a lapsed scan's zero cutoff refuses the page anyway. The replay arm checks the exact earlier parked and later terminal
receipts, including a lost reply. The original R6 `ReportIsOwnTransition`
and `OnlyTheCurrentClaimIsOpen` apply until dependent GC starts. The keyed
admission survives retirement. Expiring its payload preserves the permanent
refusal of the old ID.

A tick is one day. Each sweep freezes trusted time N and cutoff C equal to
the smaller of FinishedBefore and N. The terminal timestamp T must satisfy
T < C even if the clock advances before the writer starts. In the sweep arm
the old proof promises day six (day three plus three days). A replacement
proof with an earlier terminal timestamp of day two keeps that absolute
promise. `BreakPromise` permits removal at day five. The later sweep has a
fresh watermark and larger budget. Separate witnesses show the formerly
oversized family fitting and the republished candidate being rediscovered.
Distrust suspends both retirement and expiry.

### Fencing and composition

The cutover high-water mark is zero or two. Both absent-row allocators share
one abstract allocation. Ordinary takeover uses the inherited `Claim` and
`LeaseLapse`. The bootstrap stress case injects a delayed operation holding a
token in 1..cut for an absent lease. This tests the allocator independently
of offline drain. `BreakBootstrap` allows that delayed operation to overwrite
a successor. Both `Forced` and `BreakFloor` bypass the permanent marker once
after expiry. Only the latter skips folding the deleted token into the floor.
`NoOldIncarnationWrite` detects the delayed payload even when the numeric
tokens coincide. `BreakMarker` exposes a delayed id-only signal. The previous
`BreakLapse` checked only a simulated owner flag. The queue recovery arm now
tests the actual owner and missing terminal settlement at deletion.

The M19 model follows a real spawn and the parked parent journal. Child
completion may precede the park checkpoint. A lost notification can be
redelivered on recovery. A crash after volatile Finish and before Save
requires another read of the result. The terminal parent checkpoint cites
the exact consumed child proof. `BreakUndelivered` selects the child proof
during a lost notification. `BreakStale` ignores a newer child proof. Both
violate `Discharged`. The child-only deletion leaves the parent's actual
waiting edge pointing at a missing row and violates `LiveEdge`.

### Scope of the checks

`Origin`, `TrustedOnly`, `GCTrusted` and `CurrentProof` are proxies for the
first-use census, clock trust (for retirement and for expiry) and exact
publication checks. No clock jump is modelled. External dependencies use a
bounded blocker field. Row costs, manifest verification and the atomic family
writer are abstractions. Implementation tests cover the detailed SQL guards,
partial failures, overflow, ConfirmClock and cumulative monotonic elapsed
time. R7a tests also cover CompensationFailed as a finished rollback. That
outcome has no distinct transition here.
