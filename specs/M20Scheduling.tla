-------------------------- MODULE M20Scheduling --------------------------
(***************************************************************************)
(* M20 ph102 + M26 R2 — scheduling safety.                                  *)
(*                                                                          *)
(* ONE schedule id, owned either by the engine (N pollers racing to fire it) *)
(* or by a HOST (N host processes deciding slots with the pure planner,     *)
(* optimistically). An operator may delete it and register it again: each   *)
(* registration is a GENERATION (never reused), with its own next slot and  *)
(* revision (a new registration restarts at revision 0 and, for the same    *)
(* spec, at the same first slot — the replacement race).                    *)
(*                                                                          *)
(* TLC serializes actions == the SQLite BEGIN IMMEDIATE write lock. No wall *)
(* clock: `now` is an abstract monotonic Tick.                              *)
(*                                                                          *)
(* Engine fire (one txn): the in-txn re-check (next <= now) decides the due *)
(* slot — created (enqueue), joined (the key's active run), skipped by cap  *)
(* (recurring), or held by cap (one-shot: recorded once, NOT consumed) —    *)
(* records the decision, and advances, atomically.                          *)
(* Host decision: read (generation, revision, next) then, in its own txn,   *)
(* commit iff generation AND revision still match; else retry from a read.  *)
(*                                                                          *)
(* Seeded breaks (each must Falsify its invariant):                         *)
(*   Recheck = FALSE              the advance is deferred -> NoDoubleFire     *)
(*   HostChecksGeneration = FALSE the host compares revision only ->          *)
(*                                ExactlyOneDecisionPerConsumedSlot           *)
(*   DecisionInFireTxn = FALSE    the decision is written after the advance   *)
(*                                and a crash loses it ->                     *)
(*                                ExactlyOneDecisionPerConsumedSlot           *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    Procs,                 \* poller (engine) or host process ids
    MaxSlot,               \* bound the clock/slot index (state-space cap)
    MaxGen,                \* bound the registrations (generations) of the id
    HostOwned,             \* TRUE = a host decides slots; FALSE = engine pollers fire
    OneShot,               \* TRUE = a one-shot schedule (slot 0 only); FALSE = recurring
    Recheck,               \* TRUE = real; FALSE = SEED-BREAK (deferred advance)
    HostChecksGeneration,  \* TRUE = real; FALSE = SEED-BREAK (revision-only compare)
    DecisionInFireTxn      \* TRUE = real; FALSE = SEED-BREAK (decision after the advance, losable)

ASSUME MaxSlot \in Nat /\ MaxSlot >= 1 /\ MaxGen \in Nat /\ MaxGen >= 1
ASSUME \A b \in {HostOwned, OneShot, Recheck, HostChecksGeneration, DecisionInFireTxn} : b \in BOOLEAN

Slots    == 0..MaxSlot
Gens     == 1..MaxGen
LastSlot == IF OneShot THEN 0 ELSE MaxSlot
NoSnap   == [g |-> 0, r |-> 0, s |-> 0]

\* ---- Run ids (M26 R2): generation 1 keeps sched:<id>:<slot>; a later generation appends g<gen> AFTER the slot. An
\* id is a sequence of colon-separated fields; a slot is a decimal field, a generation suffix is a "g"-prefixed field.
\* The check is over adversarial ids whose fields look like slots and generation suffixes ("x:g2", "x:1", "x:1:g2").
SampleIds   == {<<"x">>, <<"x", "g2">>, <<"x", "1">>, <<"x", "1", "g2">>, <<"x", "g2", "1">>}
SampleSlots == {"1", "2"}
SampleGens  == {1, 2}
GenField(g) == IF g = 1 THEN "" ELSE IF g = 2 THEN "2" ELSE "3"
RunIdS(id, g, s) == <<"sched">> \o id \o <<s>> \o (IF g = 1 THEN <<>> ELSE <<"g" \o GenField(g)>>)
ASSUME \A i1, i2 \in SampleIds, g1, g2 \in SampleGens, s1, s2 \in SampleSlots :
          RunIdS(i1, g1, s1) = RunIdS(i2, g2, s2) => (i1 = i2 /\ g1 = g2 /\ s1 = s2)

VARIABLES
    now,         \* abstract current time
    gen,         \* the current registration (0 = deleted)
    regLast,     \* the registry's last generation (survives deletion; never reused)
    nf,          \* nf[g]: registration g's next slot (frozen once g is deleted)
    rev,         \* rev[g]: registration g's revision
    capFull,     \* environment: the concurrency cap is full
    keyBusy,     \* environment: the schedule's business key has an active run (a fire joins it)
    enq,         \* GHOST enq[g][s]: runs enqueued for (generation, slot)
    dec,         \* dec[g][s]: CONSUMING decisions recorded for (generation, slot)
    held,        \* held[g][s]: a held-by-cap observation was recorded (non-consuming)
    snap,        \* host: snap[p] = the (g, r, s) it read; NoSnap = none
    pendingAdv,  \* Recheck break: a fire's advance has not settled
    pendingDec   \* DecisionInFireTxn break: <<g, s>> whose decision is not yet written (<<0, 0>> = none)

vars == <<now, gen, regLast, nf, rev, capFull, keyBusy, enq, dec, held, snap, pendingAdv, pendingDec>>

Init ==
    /\ now = 0 /\ gen = 1 /\ regLast = 1
    /\ nf = [g \in Gens |-> 0] /\ rev = [g \in Gens |-> 0]
    /\ capFull \in BOOLEAN /\ keyBusy \in BOOLEAN
    /\ enq = [g \in Gens |-> [s \in Slots |-> 0]]
    /\ dec = [g \in Gens |-> [s \in Slots |-> 0]]
    /\ held = [g \in Gens |-> [s \in Slots |-> FALSE]]
    /\ snap = [p \in Procs |-> NoSnap]
    /\ pendingAdv = FALSE /\ pendingDec = <<0, 0>>

Tick ==
    /\ now < MaxSlot
    /\ now' = now + 1
    /\ UNCHANGED <<gen, regLast, nf, rev, capFull, keyBusy, enq, dec, held, snap, pendingAdv, pendingDec>>

Env ==
    /\ \/ capFull' = ~capFull /\ UNCHANGED keyBusy
       \/ keyBusy' = ~keyBusy /\ UNCHANGED capFull
    /\ UNCHANGED <<now, gen, regLast, nf, rev, enq, dec, held, snap, pendingAdv, pendingDec>>

\* The operator deletes the schedule; the registry keeps the id's counters.
Delete ==
    /\ gen > 0 /\ pendingDec = <<0, 0>> /\ ~pendingAdv
    /\ gen' = 0
    /\ UNCHANGED <<now, regLast, nf, rev, capFull, keyBusy, enq, dec, held, snap, pendingAdv, pendingDec>>

\* ... and registers the same spec again: a fresh generation, revision 0, the same first slot.
Recreate ==
    /\ gen = 0 /\ regLast < MaxGen
    /\ regLast' = regLast + 1 /\ gen' = regLast + 1
    /\ nf' = [nf EXCEPT ![regLast + 1] = 0] /\ rev' = [rev EXCEPT ![regLast + 1] = 0]
    /\ UNCHANGED <<now, capFull, keyBusy, enq, dec, held, snap, pendingAdv, pendingDec>>

Due == gen > 0 /\ nf[gen] <= LastSlot /\ nf[gen] <= now

\* ---- Engine: one poller's fire txn.
Fire(p) ==
    /\ ~HostOwned /\ Due /\ pendingDec = <<0, 0>>
    /\ LET g == gen
           s == nf[gen]
       IN IF capFull /\ ~keyBusy /\ OneShot
          THEN \* held: recorded once, not consumed, nothing enqueued
               /\ held' = [held EXCEPT ![g][s] = TRUE]
               /\ UNCHANGED <<nf, rev, enq, dec, pendingAdv, pendingDec>>
          ELSE \* created (enqueue), joined (key busy) or skipped by cap (recurring): consumes the slot
               /\ enq' = IF ~keyBusy /\ ~capFull
                         THEN [enq EXCEPT ![g][s] = IF @ < 2 THEN @ + 1 ELSE 2] ELSE enq
               /\ IF DecisionInFireTxn
                    THEN /\ dec' = [dec EXCEPT ![g][s] = IF @ < 2 THEN @ + 1 ELSE 2]
                         /\ pendingDec' = <<0, 0>>
                    ELSE /\ pendingDec' = <<g, s>> /\ UNCHANGED dec
               /\ IF Recheck
                    THEN /\ nf' = [nf EXCEPT ![g] = s + 1] /\ rev' = [rev EXCEPT ![g] = @ + 1]
                         /\ pendingAdv' = FALSE
                    ELSE /\ pendingAdv' = TRUE /\ UNCHANGED <<nf, rev>>
               /\ UNCHANGED held
    /\ UNCHANGED <<now, gen, regLast, capFull, keyBusy, snap>>

\* Seed-break only: the deferred advance settles.
DeferredAdvance ==
    /\ ~Recheck /\ pendingAdv /\ gen > 0
    /\ nf' = [nf EXCEPT ![gen] = IF @ <= MaxSlot THEN @ + 1 ELSE @] /\ rev' = [rev EXCEPT ![gen] = @ + 1]
    /\ pendingAdv' = FALSE
    /\ UNCHANGED <<now, gen, regLast, capFull, keyBusy, enq, dec, held, snap, pendingDec>>

\* Seed-break only: the late decision write happens, or a crash loses it.
LateDecision ==
    /\ ~DecisionInFireTxn /\ pendingDec /= <<0, 0>>
    /\ \/ dec' = [dec EXCEPT ![pendingDec[1]][pendingDec[2]] = IF @ < 2 THEN @ + 1 ELSE 2]
       \/ UNCHANGED dec   \* crash before the write
    /\ pendingDec' = <<0, 0>>
    /\ UNCHANGED <<now, gen, regLast, nf, rev, capFull, keyBusy, enq, held, snap, pendingAdv>>

\* ---- Host: read the state, then decide in its own txn conditional on what it read.
HostRead(p) ==
    /\ HostOwned /\ gen > 0 /\ snap[p] = NoSnap
    /\ snap' = [snap EXCEPT ![p] = [g |-> gen, r |-> rev[gen], s |-> nf[gen]]]
    /\ UNCHANGED <<now, gen, regLast, nf, rev, capFull, keyBusy, enq, dec, held, pendingAdv, pendingDec>>

HostCommit(p) ==
    /\ HostOwned /\ snap[p] /= NoSnap
    /\ LET sp == snap[p]
           match == gen > 0 /\ rev[gen] = sp.r /\ (HostChecksGeneration => gen = sp.g)
       IN IF match /\ sp.s <= LastSlot /\ sp.s <= now
          THEN \* the planned slot of the registration it read: decide it (created) and advance the row
               /\ enq' = [enq EXCEPT ![sp.g][sp.s] = IF @ < 2 THEN @ + 1 ELSE 2]
               /\ dec' = [dec EXCEPT ![sp.g][sp.s] = IF @ < 2 THEN @ + 1 ELSE 2]
               /\ nf' = [nf EXCEPT ![gen] = sp.s + 1] /\ rev' = [rev EXCEPT ![gen] = @ + 1]
          ELSE UNCHANGED <<enq, dec, nf, rev>>   \* not due, or a conflict: roll back, read again
    /\ snap' = [snap EXCEPT ![p] = NoSnap]
    /\ UNCHANGED <<now, gen, regLast, capFull, keyBusy, held, pendingAdv, pendingDec>>

Next ==
    \/ \E p \in Procs : Fire(p) \/ HostRead(p) \/ HostCommit(p)
    \/ Tick \/ Env \/ Delete \/ Recreate \/ DeferredAdvance \/ LateDecision

Spec == Init /\ [][Next]_vars

------------------------------------------------------------------------
TypeOK ==
    /\ now \in 0..MaxSlot /\ gen \in 0..MaxGen /\ regLast \in Gens
    /\ nf \in [Gens -> 0..(MaxSlot + 1)] /\ rev \in [Gens -> Nat]
    /\ enq \in [Gens -> [Slots -> 0..2]] /\ dec \in [Gens -> [Slots -> 0..2]]
    /\ held \in [Gens -> [Slots -> BOOLEAN]]

\* A slot of a registration is enqueued at most once — scoped to (id, generation, slot).
NoDoubleFire == \A g \in Gens, s \in Slots : enq[g][s] <= 1

\* Every slot a registration consumed (behind its next slot) has exactly one consuming decision, and no slot it has
\* not consumed has one. (While a seed-break's late decision is in flight the check waits for it.)
ExactlyOneDecisionPerConsumedSlot ==
    pendingDec = <<0, 0>> /\ ~pendingAdv =>
        \A g \in 1..regLast, s \in 0..LastSlot : dec[g][s] = (IF s < nf[g] THEN 1 ELSE 0)

\* A held observation does not consume its slot: until a later decision admits it, it is still the next slot.
HeldSlotNotConsumed == \A g \in Gens, s \in Slots : held[g][s] /\ dec[g][s] = 0 => nf[g] = s

=============================================================================
