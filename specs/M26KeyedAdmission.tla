------------------------- MODULE M26KeyedAdmission -------------------------
(***************************************************************************)
(* M26 R1 — keyed admission ("atomic enqueue or join by business key").    *)
(* A NEW, SEPARATE bounded-exhaustive spec: it composes with nothing and     *)
(* re-proves nothing; WorkQueue/M20Caps/M20Scheduling are UNTOUCHED.         *)
(*                                                                          *)
(* Writers race for ONE business key: keyed requests (EnqueueOrJoin, each    *)
(* with its own request id and proposed run id) and a schedule fire (a       *)
(* keyed ScheduleSpec). Each admission is ONE immediate write transaction:   *)
(* replay a known request id, else join the key's active run, else insert    *)
(* one pending run — under the per-type cap for a fire. Runs then move       *)
(* through the queue lifecycle: claim (under the running cap), delayed retry *)
(* (claimed -> pending), lease lapse (a liveness event that changes NO       *)
(* state), and terminal transitions. A crash before commit is "the action    *)
(* did not happen"; a crash after commit is covered by request replay.       *)
(*                                                                          *)
(* MIXED FLEET: older engine binaries know nothing about keys. Their poller *)
(* (OldFire) would fire a keyed schedule UNKEYED, so a keyed schedule is     *)
(* stored hidden from it (schedules.paused=2, which older pollers skip).     *)
(* Their plain Enqueue (OldEnqueue) writes unkeyed runs; for a type that     *)
(* requires a key the database's require-key trigger refuses them. Old       *)
(* plain enqueues are UNRELATED work: they are not the keyed business job,   *)
(* so AtMostOneActivePerKey ranges over the job's runs (JobIds) only, while  *)
(* they still count toward the caps, which makes CapNeverExceeded         *)
(* non-trivial.                                                             *)
(*                                                                          *)
(* Each guard has a CONSTANT toggle whose FALSE value is the seeded break    *)
(* that must FALSIFY an invariant:                                           *)
(*   Atomic=FALSE      (NO exclusion: lookup and insert in separate steps   *)
(*                      AND no unique index — the code relies on either)     *)
(*                       -> AtMostOneActivePerKey falsifies                  *)
(*   HoldOnLapse=FALSE (a lease lapse releases the key: modeled as the row   *)
(*                      leaving the active-key index while still claimed)    *)
(*                       -> AtMostOneActivePerKey falsifies                  *)
(*   Replay=FALSE      (a known request id is decided again)                 *)
(*                       -> ReceiptsStable falsifies                         *)
(*   HideFromOld=FALSE (keyed schedule visible to older pollers)            *)
(*                       -> AtMostOneActivePerKey falsifies (OldFire)        *)
(*   Trigger=FALSE     (no require-key trigger in the database)              *)
(*                       -> RequiredAdmitsNoUnkeyed falsifies                *)
(*   JoinBeforeCap=FALSE (a fire checks the cap before the active run)       *)
(*                       -> NoCapBlockWhileJoinable falsifies                *)
(*   ClaimCapGuard=FALSE (claim ignores the running cap)                     *)
(*                       -> CapNeverExceeded falsifies                       *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Requests,     \* keyed request ids (EnqueueOrJoin callers)
    Fires,        \* schedule fires (keyed ScheduleSpec slots); no receipts
    Olds,         \* older-binary plain Enqueue calls of the same type: unkeyed, unrelated work
    Prop,         \* Prop[w]: the run id writer w proposes (distinct per writer)
    Cap,          \* per-type cap: running claims, and a fire's pending+running backlog
    Atomic,       \* TRUE = one immediate txn (real); FALSE = SEED-BREAK split lookup/insert
    HoldOnLapse,  \* TRUE = lapse changes no state (real); FALSE = SEED-BREAK lapse releases the key
    Replay,       \* TRUE = receipts replay (real); FALSE = SEED-BREAK a known request re-decides
    HideFromOld,  \* TRUE = keyed schedules are invisible to older pollers (real)
    Trigger,      \* TRUE = the require-key trigger refuses an unkeyed insert for a keyed type (real)
    JoinBeforeCap, \* TRUE = a fire checks the key's active run before the cap (real)
    ClaimCapGuard \* TRUE = a claim respects the running cap (real)

KeyedWriters == Requests \cup Fires
Writers == KeyedWriters \cup Olds
Ids == {Prop[w] : w \in Writers}
JobIds == {Prop[w] : w \in KeyedWriters}   \* the keyed business job's runs (keyed or, via an old fire, not)
Active == {"pending", "claimed"}
Terminal == {"done", "failed", "cancelled"}
NoReceipt == [winner |-> "none", created |-> FALSE]

ASSUME Cap \in Nat /\ Cap >= 1
ASSUME Atomic \in BOOLEAN /\ HoldOnLapse \in BOOLEAN /\ Replay \in BOOLEAN
ASSUME HideFromOld \in BOOLEAN /\ Trigger \in BOOLEAN /\ JoinBeforeCap \in BOOLEAN /\ ClaimCapGuard \in BOOLEAN
ASSUME Cardinality(Ids) = Cardinality(Writers)   \* proposed run ids are distinct

VARIABLES
    qstate,   \* qstate[i] \in {"none"} \cup Active \cup Terminal — the work_queue row
    keyed,    \* keyed[i]: the row carries the business key (an older poller's fire does not)
    indexed,  \* indexed[i]: the row's key is visible to the active-key lookup (the partial unique index)
    receipt,  \* receipt[r]: the committed decision for request r, or NoReceipt
    seen,     \* split mode only: seen[w] = the winner a writer's separate lookup observed ("unset" = not looked)
    decided,  \* decided[w]: TRUE once writer w's admission committed (a fire happens once)
    required, \* RequireBusinessKey has been applied to the type
    schedCreated,       \* the keyed schedule exists
    blockedWhileActive  \* a fire was ever reported cap-blocked while the key had an active run

vars == <<qstate, keyed, indexed, receipt, seen, decided, required, schedCreated, blockedWhileActive>>
extra == <<required, schedCreated, blockedWhileActive>>

Winners == {i \in Ids : qstate[i] \in Active /\ indexed[i]}
Running == {i \in Ids : qstate[i] = "claimed"}
Backlog == {i \in Ids : qstate[i] \in Active}

TypeOK ==
    /\ qstate \in [Ids -> {"none"} \cup Active \cup Terminal]
    /\ keyed \in [Ids -> BOOLEAN]
    /\ indexed \in [Ids -> BOOLEAN]
    /\ required \in BOOLEAN /\ schedCreated \in BOOLEAN /\ blockedWhileActive \in BOOLEAN
    /\ receipt \in [Requests -> [winner : Ids \cup {"none"}, created : BOOLEAN]]
    /\ decided \in [Writers -> BOOLEAN]

Init ==
    /\ qstate = [i \in Ids |-> "none"]
    /\ keyed = [i \in Ids |-> FALSE]
    /\ indexed = [i \in Ids |-> FALSE]
    /\ receipt = [r \in Requests |-> NoReceipt]
    /\ seen = [w \in KeyedWriters |-> "unset"]
    /\ decided = [w \in Writers |-> FALSE]
    /\ required = FALSE /\ schedCreated = FALSE /\ blockedWhileActive = FALSE

Insert(w) ==
    /\ qstate' = [qstate EXCEPT ![Prop[w]] = "pending"]
    /\ keyed' = [keyed EXCEPT ![Prop[w]] = TRUE]
    /\ indexed' = [indexed EXCEPT ![Prop[w]] = TRUE]

\* ---- the atomic admission (EnqueueOrJoin) ----
AdmitAtomic(r) ==
    /\ Atomic
    /\ IF receipt[r] # NoReceipt /\ Replay
       THEN UNCHANGED vars                                    \* replay: return the stored decision
       ELSE /\ ~decided[r] \/ ~Replay
            /\ IF Winners # {}
               THEN /\ receipt' = [receipt EXCEPT ![r] = [winner |-> CHOOSE x \in Winners : TRUE, created |-> FALSE]]
                    /\ UNCHANGED <<qstate, keyed, indexed>>
               ELSE /\ qstate[Prop[r]] = "none"               \* else: id collision -> rejected, nothing committed
                    /\ Insert(r)
                    /\ receipt' = [receipt EXCEPT ![r] = [winner |-> Prop[r], created |-> TRUE]]
            /\ decided' = [decided EXCEPT ![r] = TRUE]
            /\ UNCHANGED <<seen, extra>>

\* ---- the type policy and the keyed schedule's creation ----
RequireKey ==
    /\ ~required
    /\ \A i \in Ids : qstate[i] \in Active => keyed[i]       \* checked migration: no unkeyed active work
    /\ required' = TRUE
    /\ UNCHANGED <<qstate, keyed, indexed, receipt, seen, decided, schedCreated, blockedWhileActive>>

CreateKeyedSchedule ==   \* any type: a keyed schedule no longer needs a keyed type
    /\ ~schedCreated
    /\ schedCreated' = TRUE
    /\ UNCHANGED <<qstate, keyed, indexed, receipt, seen, decided, required, blockedWhileActive>>

\* ---- the keyed schedule fire (this engine): join BEFORE the cap, else insert under the backlog cap ----
FireJoin(f) ==
    /\ decided' = [decided EXCEPT ![f] = TRUE]               \* joined: slot consumed, nothing enqueued
    /\ UNCHANGED <<qstate, keyed, indexed, receipt, seen, required, schedCreated, blockedWhileActive>>
FireCapBlocked ==                                            \* not consumed: retried on a later tick
    /\ blockedWhileActive' = (blockedWhileActive \/ Winners # {})
    /\ UNCHANGED <<qstate, keyed, indexed, receipt, seen, decided, required, schedCreated>>
FireInsert(f) ==
    /\ Insert(f)
    /\ decided' = [decided EXCEPT ![f] = TRUE]
    /\ UNCHANGED <<receipt, seen, required, schedCreated, blockedWhileActive>>

FireAtomic(f) ==
    /\ Atomic /\ schedCreated /\ ~decided[f]
    /\ IF JoinBeforeCap
       THEN IF Winners # {} THEN FireJoin(f)
            ELSE IF Cardinality(Backlog) < Cap THEN FireInsert(f) ELSE FireCapBlocked
       ELSE IF Cardinality(Backlog) >= Cap THEN FireCapBlocked
            ELSE IF Winners # {} THEN FireJoin(f) ELSE FireInsert(f)

\* ---- OLDER engine binaries: they know nothing about keys ----
OldFire(f) ==   \* an older poller fires the keyed schedule UNKEYED — if it can see it
    /\ schedCreated /\ ~decided[f]
    /\ ~HideFromOld                                          \* real: paused=2 is skipped by older pollers
    /\ ~required \/ ~Trigger                                  \* else the require-key trigger aborts the insert
    /\ Cardinality(Backlog) < Cap
    /\ qstate' = [qstate EXCEPT ![Prop[f]] = "pending"]       \* keyed/indexed stay FALSE: an unkeyed run
    /\ decided' = [decided EXCEPT ![f] = TRUE]
    /\ UNCHANGED <<keyed, indexed, receipt, seen, required, schedCreated, blockedWhileActive>>

OldEnqueue(o) ==   \* an older binary's plain Enqueue of the type: an unkeyed, unrelated run
    /\ ~decided[o] /\ qstate[Prop[o]] = "none"
    /\ ~required \/ ~Trigger                                  \* else the require-key trigger aborts the insert
    /\ qstate' = [qstate EXCEPT ![Prop[o]] = "pending"]
    /\ decided' = [decided EXCEPT ![o] = TRUE]
    /\ UNCHANGED <<keyed, indexed, receipt, seen, required, schedCreated, blockedWhileActive>>

\* ---- SEED-BREAK: lookup and insert as separate steps ----
LookupSplit(w) ==
    /\ ~Atomic
    /\ ~decided[w] /\ seen[w] = "unset"
    /\ seen' = [seen EXCEPT ![w] = IF Winners = {} THEN "none" ELSE "some"]
    /\ UNCHANGED <<qstate, keyed, indexed, receipt, decided, extra>>

InsertSplit(w) ==
    /\ ~Atomic
    /\ ~decided[w] /\ seen[w] # "unset"
    /\ IF seen[w] = "none" /\ qstate[Prop[w]] = "none"
       THEN Insert(w)
       ELSE UNCHANGED <<qstate, keyed, indexed>>
    /\ decided' = [decided EXCEPT ![w] = TRUE]
    /\ UNCHANGED <<receipt, seen, extra>>

\* ---- the queue lifecycle ----
Claim(i) ==
    /\ qstate[i] = "pending" /\ (Cardinality(Running) < Cap \/ ~ClaimCapGuard)
    /\ qstate' = [qstate EXCEPT ![i] = "claimed"]
    /\ UNCHANGED <<keyed, indexed, receipt, seen, decided, extra>>

DelayedRetry(i) ==
    /\ qstate[i] = "claimed"
    /\ qstate' = [qstate EXCEPT ![i] = "pending"]
    /\ UNCHANGED <<keyed, indexed, receipt, seen, decided, extra>>

LeaseLapse(i) ==   \* liveness only: never a state change in the real model
    /\ qstate[i] = "claimed" /\ ~HoldOnLapse /\ indexed[i]
    /\ indexed' = [indexed EXCEPT ![i] = FALSE]
    /\ UNCHANGED <<qstate, keyed, receipt, seen, decided, extra>>

Finish(i) ==
    /\ \/ qstate[i] = "claimed" /\ \E t \in Terminal : qstate' = [qstate EXCEPT ![i] = t]
       \/ qstate[i] = "pending" /\ qstate' = [qstate EXCEPT ![i] = "cancelled"]   \* CancelPending
    /\ UNCHANGED <<keyed, indexed, receipt, seen, decided, extra>>

Next ==
    \/ \E r \in Requests : AdmitAtomic(r)
    \/ \E f \in Fires : FireAtomic(f) \/ OldFire(f)
    \/ \E o \in Olds : OldEnqueue(o)
    \/ RequireKey \/ CreateKeyedSchedule
    \/ \E w \in KeyedWriters : LookupSplit(w) \/ InsertSplit(w)
    \/ \E i \in Ids : Claim(i) \/ DelayedRetry(i) \/ LeaseLapse(i) \/ Finish(i)

Spec == Init /\ [][Next]_vars

\* ---- invariants ----
\* At most one NON-TERMINAL run of the keyed business job (whether or not its row carries the key).
AtMostOneActivePerKey == Cardinality({i \in JobIds : qstate[i] \in Active}) <= 1

\* A created receipt names the request's own run.
ReceiptsWellFormed ==
    \A r \in Requests : receipt[r] # NoReceipt /\ receipt[r].created => receipt[r].winner = Prop[r]

\* Once the type requires a key, no unkeyed run of it is ever active (every writer, any version).
RequiredAdmitsNoUnkeyed == required => \A i \in Ids : qstate[i] \in Active => keyed[i]

\* A fire is never reported cap-blocked while it could have joined the key's active run.
NoCapBlockWhileJoinable == ~blockedWhileActive

CapNeverExceeded == Cardinality(Running) <= Cap

\* A committed decision never changes (a lost response's retry gets the original answer).
ReceiptsStable == [][\A r \in Requests : receipt[r] # NoReceipt => receipt'[r] = receipt[r]]_vars
=============================================================================
