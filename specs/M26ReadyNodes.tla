---------------------------- MODULE M26ReadyNodes ----------------------------
(***************************************************************************)
(* M26 R3e-1 — durable ready-node execution (DurableReadyNodes).            *)
(* A NEW, SEPARATE bounded-exhaustive spec: Executor, DurableExecutor,       *)
(* DecomposedCheckpoint, M10DurableExecutor and MCM12Saga are UNTOUCHED and  *)
(* keep their level invariants.                                              *)
(*                                                                          *)
(* What the code does (pkg/workflow/ready_exec.go, executeReady/run):        *)
(*   - ONE coordinator launches every node whose dependencies are resolved   *)
(*     (readyClassify) up to MaxConcurrency, each on a private snapshot.    *)
(*   - Results come back one at a time. The coordinator ACCEPTS one result:  *)
(*     applies its delta to the base, commits ONE checkpoint transaction     *)
(*     (the node's whole row group: status, data, output, bypasses, waits,  *)
(*     and on a hard failure the skips and the rollback marker), then Syncs  *)
(*     it (the barrier). Only after the barrier does it acknowledge the      *)
(*     consumed signals and loop to launch more. Other workers may finish    *)
(*     and buffer results during the barrier; nothing is accepted or         *)
(*     launched through it.                                                  *)
(*   - A failed checkpoint or Sync stops the drive: no further acceptance,   *)
(*     launch, ack or undo; drained results are discarded.                   *)
(*   - A new drive passes a baseline barrier (SQLite prepareDrive, the        *)
(*     deferred flush) before it loads, so what it builds on is durable; a   *)
(*     persisted hard failure of a run that does not compensate is returned  *)
(*     as the halt and nothing runs (readyHardFailures).                     *)
(*   - A hard failure halts: unlaunched pending nodes are Skipped and, in a  *)
(*     saga, the rollback marker is armed IN THE SAME transaction. Undo runs  *)
(*     only after that marker is confirmed, in reverse dependency order,      *)
(*     one durable save per undo (a finer superset of per-reverse-level).    *)
(*   - A host interruption (ExecuteResumable) stops launches, drains, and    *)
(*     publishes genuine results; a cooperatively stopped node is not        *)
(*     published. Interruption alone never arms a rollback; a genuine hard   *)
(*     failure during the drain outranks it.                                 *)
(*                                                                          *)
(* DURABILITY. log = the sequence of committed transactions; stable = the    *)
(* length of its physically durable prefix. Store:                           *)
(*   "strict"   COMMIT is synced (stable = Len(log) at every commit);         *)
(*   "batched"  COMMIT appends; the barrier (Sync) confirms it;              *)
(*   "deferred" a process-local group checkpoint: unflushed commits live in  *)
(*              memory and BOTH crash kinds lose them.                       *)
(* Kill  = process death: a WAL store keeps every committed txn, volatile    *)
(*         drive state is lost; a deferred store loses its unflushed suffix.  *)
(* Lose  = power loss: an unsynced SUFFIX OF WHOLE TRANSACTIONS is lost       *)
(*         (possibly none); a durable commit is never lost.                  *)
(*                                                                          *)
(* Rows carry the node's status, its ORIGINAL forward outcome (kept when a   *)
(* compensation rewrites the status), the run version of the status and the *)
(* run version of its data/output — a torn publication shows as a mismatch. *)
(*                                                                          *)
(* Each guard has a CONSTANT toggle; FALSE is a seeded break that must       *)
(* FALSIFY exactly the invariant named in scripts/formal/run_tlc.sh.         *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    Nodes,          \* node names (strings)
    Edges,          \* <<d, n, kind>>: n depends on d; kind \in {"ord","succ","merge"}
    Tolerated,      \* continue-on-error nodes
    FailSet,        \* nodes whose action fails genuinely on every attempt
    Compensable,    \* nodes that declare a compensation (a saga iff non-empty)
    CompFailSet,    \* compensable nodes whose compensation fails
    Consumers,      \* signal consumers: suspend until a signal is delivered; ack after confirmation
    Choices,        \* choice nodes
    ChoiceArms,     \* ChoiceArms[c]: the arms of choice c; it takes one and bypasses the others
    K,              \* MaxConcurrency
    Store,          \* "strict" | "batched" | "deferred"
    MaxDrives, MaxKills, MaxLosses, MaxInterrupts, MaxSyncFails,
    \* guards: TRUE = the real code; FALSE = the seeded break
    SyncBarrier,     \* no acceptance or launch through an unconfirmed commit
    DurableHalt,     \* recovery returns a persisted hard failure instead of running
    AckAfterSync,    \* a consumed signal is acknowledged only after its commit is confirmed
    NoInterruptUndo, \* interruption alone never arms a rollback
    AtomicGroup,     \* a node's row group commits in one transaction
    MarkerWithHalt,  \* a saga's hard failure and its rollback marker commit in one transaction
    ClosureGuard,    \* launch only when every dependency is resolved
    PrivateDelta,    \* a commit carries only the accepted result
    KBound,          \* launched-and-unaccepted nodes <= K
    BaselineBarrier, \* a drive confirms what it loads before acting on it
    MarkerConfirmed, \* a failed Sync of the marker stops the drive (no undo)
    ResumeSkip,      \* a loaded completed node is not run again
    OrderGuard,      \* undo waits for its compensable dependents' undos
    HonestComp       \* a failed compensation is saved as CompensationFailed

Saga == Compensable # {}

VARIABLES
    log, stable,                                   \* durable
    up, mem, res, launched, prior, halted, hostInt, \* volatile (one drive)
    intrd, barrier, pendAck, rbMem, phase, finalDone,
    mailbox,                                       \* environment: the signal mailbox
    drives, kills, losses, intrs, syncFails,       \* bounds
    runs, conf, bad, hist, undone, undoCount,      \* ghosts
    killBuf, lostNodes

durable  == <<log, stable>>
volatile == <<up, mem, res, launched, prior, halted, hostInt, intrd, barrier, pendAck, rbMem, phase, finalDone>>
bounds   == <<drives, kills, losses, intrs, syncFails>>
ghosts   == <<runs, bad, hist, undone, undoCount, killBuf, lostNodes>>
vars     == <<durable, volatile, mailbox, bounds, ghosts, conf>>

RowSt == {"pending","completed","failed","skipped","bypassed","waiting","compensated","compfailed"}
MemSt == RowSt \cup {"running"}
Row(s, f, v, dv) == [st |-> s, fwd |-> f, ver |-> v, dver |-> dv]
Fresh == Row("pending", "pending", 0, 0)
Undone == {"compensated","compfailed"}

------------------------------------------------------------------------------
(* The durable state: the fold of the first k committed transactions.        *)
RECURSIVE FoldRows(_, _)
FoldRows(l, k) ==
    IF k = 0 THEN [n \in Nodes |-> Fresh]
    ELSE LET prev == FoldRows(l, k - 1) IN
         [n \in Nodes |-> IF n \in DOMAIN l[k].rows THEN l[k].rows[n] ELSE prev[n]]
RbIn(l, k) == \E i \in 1..k : l[i].rb

Vis  == FoldRows(log, Len(log))   \* what a load sees (every committed txn)
Stab == FoldRows(log, stable)     \* what survives any crash

StOf(R) == [n \in Nodes |-> R[n].st]
HardIn(R) == \E n \in Nodes : R[n].fwd = "failed" /\ n \notin Tolerated
Completions(l, k) == LET R == FoldRows(l, k) IN {n \in Nodes : R[n].fwd = "completed"}

------------------------------------------------------------------------------
(* readyClassify, over a status map S.                                       *)
DepsOf(n) == {e \in Edges : e[2] = n}
IsMerge(n) == \E e \in DepsOf(n) : e[3] = "merge"
Taken(S, d) == S[d] = "completed" \/ (d \in Tolerated /\ S[d] = "failed")
Cls(S, e) ==
    LET d == e[1] k == e[3] IN
    IF (k = "succ" /\ S[d] = "completed") \/ (k # "succ" /\ Taken(S, d)) \/ (k = "merge" /\ S[d] = "bypassed")
        THEN "res"
    ELSE IF (k = "succ" /\ S[d] = "failed") \/ S[d] \in {"failed","skipped"} THEN "fail"
    ELSE IF S[d] = "bypassed" THEN "byp"
    ELSE "open"
Classify(S, n) ==
    LET cs == {Cls(S, e) : e \in DepsOf(n)} IN
    IF "fail" \in cs THEN "skipped"
    ELSE IF "open" \in cs THEN "wait"
    ELSE IF "byp" \in cs /\ "res" \in cs THEN "skipped"
    ELSE IF "byp" \in cs THEN "bypassed"
    ELSE IF IsMerge(n) /\ ~\E e \in DepsOf(n) : e[3] = "merge" /\ Taken(S, e[1]) THEN "bypassed"
    ELSE "run"
\* The seeded ClosureGuard break: an unresolved ("open") dependency does not block the launch.
LooseClassify(S, n) ==
    LET cs == {Cls(S, e) : e \in DepsOf(n)} \ {"open"} IN
    IF "fail" \in cs THEN "skipped" ELSE IF "byp" \in cs THEN "bypassed" ELSE "run"

RECURSIVE Reach(_, _)
Reach(S, i) == IF i = 0 THEN S ELSE Reach(S \cup {e[2] : e \in {x \in Edges : x[1] \in S}}, i - 1)
Desc(n) == Reach({n}, Cardinality(Nodes)) \ {n}

Running == {n \in Nodes : mem[n] = "running"}
Debt(n) == n \in Compensable /\ mem[n] = "completed"
Unsaved == {n \in Nodes : mem[n] \in Undone /\ Vis[n].st \notin Undone}
Launchable(n) ==
    /\ n \notin launched /\ mem[n] \in {"pending","waiting"}
    /\ (IF ClosureGuard THEN Classify(mem, n) ELSE LooseClassify(mem, n)) = "run"
Derivable(n) ==
    /\ n \notin launched /\ mem[n] = "pending"
    /\ Classify(mem, n) \in {"skipped","bypassed"}
Prevented == intrd # {} \/ \E n \in Nodes : n \notin launched /\ mem[n] \in {"pending","waiting"} /\ Classify(mem, n) = "run"
Quiet == up /\ ~barrier /\ pendAck = {} /\ Running = {}

------------------------------------------------------------------------------
TypeOK ==
    /\ \A i \in 1..Len(log) :
          /\ log[i].rb \in BOOLEAN /\ DOMAIN log[i].rows \subseteq Nodes
          /\ \A m \in DOMAIN log[i].rows :
                log[i].rows[m] \in [st : RowSt, fwd : RowSt, ver : 0..MaxDrives, dver : 0..MaxDrives]
    /\ stable \in 0..Len(log)
    /\ up \in BOOLEAN /\ halted \in BOOLEAN /\ hostInt \in BOOLEAN /\ barrier \in BOOLEAN /\ rbMem \in BOOLEAN
    /\ finalDone \in BOOLEAN
    /\ mem \in [Nodes -> MemSt]
    /\ res \in [Nodes -> {"none","ok","fail","susp","intr"}]
    /\ prior \in [Nodes -> {"pending","waiting"}]
    /\ launched \subseteq Nodes /\ intrd \subseteq Nodes /\ pendAck \subseteq Consumers
    /\ phase \in {"run","rollback"}
    /\ mailbox \in [Consumers -> {"none","present","acked"}]
    /\ runs \in [Nodes -> 0..MaxDrives] /\ undoCount \in [Nodes -> 0..MaxDrives]
    /\ conf \subseteq Nodes /\ undone \subseteq Compensable /\ killBuf \subseteq Nodes /\ lostNodes \subseteq Nodes

Init ==
    /\ log = <<>> /\ stable = 0
    /\ up = FALSE /\ mem = [n \in Nodes |-> "pending"] /\ res = [n \in Nodes |-> "none"]
    /\ launched = {} /\ prior = [n \in Nodes |-> "pending"] /\ halted = FALSE /\ hostInt = FALSE
    /\ intrd = {} /\ barrier = FALSE /\ pendAck = {} /\ rbMem = FALSE /\ phase = "run" /\ finalDone = FALSE
    /\ mailbox = [c \in Consumers |-> "none"]
    /\ drives = 0 /\ kills = 0 /\ losses = 0 /\ intrs = 0 /\ syncFails = 0
    /\ runs = [n \in Nodes |-> 0] /\ conf = {} /\ bad = {} /\ hist = {} /\ undone = {}
    /\ undoCount = [n \in Nodes |-> 0] /\ killBuf = {} /\ lostNodes = {}

\* The volatile state after the drive ends (normalized, so ended drives do not multiply states).
Reset ==
    /\ up' = FALSE /\ mem' = [n \in Nodes |-> "pending"] /\ res' = [n \in Nodes |-> "none"]
    /\ launched' = {} /\ prior' = [n \in Nodes |-> "pending"] /\ halted' = FALSE /\ hostInt' = FALSE
    /\ intrd' = {} /\ barrier' = FALSE /\ pendAck' = {} /\ rbMem' = FALSE /\ phase' = "run" /\ finalDone' = FALSE

\* Commit transactions (AtomicGroup break: status first, data second; MarkerWithHalt break: marker second).
\* Every commit owes the coordinator a confirmation (the barrier); a strict store is already durable at COMMIT.
CommitTxns(txns) ==
    /\ log' = log \o txns
    /\ stable' = IF Store = "strict" THEN Len(log) + Len(txns) ELSE stable
    /\ barrier' = TRUE
Commit(rows, rb) ==
    CommitTxns(CASE ~AtomicGroup ->
                   << [rows |-> [m \in DOMAIN rows |-> [rows[m] EXCEPT !.dver = Vis[m].dver]], rb |-> rb],
                      [rows |-> rows, rb |-> FALSE] >>
                 [] rb /\ ~MarkerWithHalt ->
                   << [rows |-> rows, rb |-> FALSE], [rows |-> [m \in {} |-> Fresh], rb |-> TRUE] >>
                 [] OTHER -> << [rows |-> rows, rb |-> rb] >>)

\* Entering a rollback with no durable hard failure is compensation for something else.
Activation(stab) == IF HardIn(stab) THEN {} ELSE {"activateNoCause"}

------------------------------------------------------------------------------
(* A drive starts: baseline barrier, load, recovery decision.               *)
StartDrive ==
    /\ ~up /\ drives < MaxDrives
    /\ drives' = drives + 1
    /\ LET L == Vis
           s2 == IF BaselineBarrier THEN Len(log) ELSE stable
       IN
       /\ stable' = s2
       /\ IF DurableHalt /\ HardIn(L) /\ ~RbIn(log, Len(log))
          THEN UNCHANGED <<volatile, bad>>   \* the persisted halt is returned; nothing runs
          ELSE /\ up' = TRUE
               /\ mem' = [n \in Nodes |-> IF ~ResumeSkip /\ L[n].st = "completed" THEN "pending" ELSE L[n].st]
               /\ rbMem' = RbIn(log, Len(log))
               /\ phase' = IF RbIn(log, Len(log)) THEN "rollback" ELSE "run"
               /\ bad' = bad \cup (IF RbIn(log, Len(log)) THEN Activation(FoldRows(log, s2)) ELSE {})
               /\ UNCHANGED <<res, launched, prior, halted, hostInt, intrd, barrier, pendAck, finalDone>>
    /\ UNCHANGED <<log, mailbox, kills, losses, intrs, syncFails, runs, hist, undone, undoCount, killBuf, lostNodes>>

Launch(n) ==
    /\ up /\ phase = "run" /\ (~barrier \/ ~SyncBarrier) /\ pendAck = {}
    /\ ~halted /\ ~hostInt /\ ~rbMem
    /\ Launchable(n)
    /\ KBound => Cardinality(Running) < K
    /\ mem' = [mem EXCEPT ![n] = "running"]
    /\ prior' = [prior EXCEPT ![n] = mem[n]]
    /\ res' = [res EXCEPT ![n] = "none"]
    /\ launched' = launched \cup {n}
    /\ runs' = [runs EXCEPT ![n] = @ + 1]
    /\ bad' = bad \cup (IF n \in conf THEN {"double"} ELSE {})
                  \cup (IF Classify(StOf(Stab), n) # "run" THEN {"unsynced"} ELSE {})
                  \cup (IF HardIn(Stab) THEN {"lah"} ELSE {})
    \* pipelined: a dependent node launches while another node's action is still executing
    /\ hist' = hist \cup (IF DepsOf(n) # {} /\ \E a \in Running : res[a] = "none" THEN {"pipelined"} ELSE {})
    /\ UNCHANGED <<durable, up, halted, hostInt, intrd, barrier, pendAck, rbMem, phase, finalDone, mailbox, bounds,
                   undone, undoCount, killBuf, lostNodes>>

\* A launched node's action returns privately; its result is buffered until accepted (the send order is free).
Finish(n) ==
    /\ up /\ mem[n] = "running" /\ res[n] = "none"
    /\ \/ n \in FailSet /\ res' = [res EXCEPT ![n] = "fail"]
       \/ n \notin FailSet /\ n \in Consumers /\ mailbox[n] = "none" /\ res' = [res EXCEPT ![n] = "susp"]
       \/ n \notin FailSet /\ (IF n \in Consumers THEN mailbox[n] # "none" ELSE TRUE) /\ res' = [res EXCEPT ![n] = "ok"]
       \/ (halted \/ hostInt) /\ res' = [res EXCEPT ![n] = "intr"]   \* stopped cooperatively
    /\ UNCHANGED <<durable, up, mem, launched, prior, halted, hostInt, intrd, barrier, pendAck, rbMem, phase, finalDone,
                   mailbox, bounds, ghosts>>

Accept(n) ==
    /\ up /\ phase = "run" /\ (~barrier \/ ~SyncBarrier) /\ pendAck = {}
    /\ mem[n] = "running" /\ res[n] # "none"
    /\ res' = [res EXCEPT ![n] = "none"]
    /\ CASE res[n] = "intr" ->
              /\ mem' = [mem EXCEPT ![n] = prior[n]] /\ intrd' = intrd \cup {n}
              /\ UNCHANGED <<durable, barrier, pendAck, halted, rbMem, hist>>
         [] res[n] = "susp" /\ rbMem ->   \* a run that rolls back never parks again
              /\ mem' = [mem EXCEPT ![n] = prior[n]]
              /\ UNCHANGED <<durable, barrier, pendAck, halted, rbMem, intrd, hist>>
         [] res[n] = "susp" ->
              /\ mem' = [mem EXCEPT ![n] = "waiting"]
              /\ Commit([m \in {n} |-> Row("waiting", "waiting", runs[n], runs[n])], FALSE)
              /\ UNCHANGED <<pendAck, halted, rbMem, intrd, hist>>
         [] res[n] = "ok" ->
              \E t \in (IF n \in Choices THEN ChoiceArms[n] ELSE {n}) :
                LET byp  == IF n \in Choices THEN {m \in ChoiceArms[n] \ {t} : mem[m] = "pending"} ELSE {}
                    \* the seeded PrivateDelta break: other buffered results' DATA rides along (status untouched)
                    leak == IF PrivateDelta THEN {} ELSE {m \in Running \ {n} : res[m] = "ok"}
                IN /\ mem' = [m \in Nodes |-> IF m = n THEN "completed" ELSE IF m \in byp THEN "bypassed" ELSE mem[m]]
                   /\ Commit([m \in {n} \cup byp \cup leak |->
                                IF m \in byp THEN Row("bypassed", "bypassed", 0, 0)
                                ELSE IF m \in leak THEN [Vis[m] EXCEPT !.dver = runs[m]]
                                ELSE Row("completed", "completed", runs[m], runs[m])], FALSE)
                   /\ pendAck' = IF n \in Consumers THEN {n} ELSE {}
                   /\ hist' = hist \cup (IF halted THEN {"lateSuccess"} ELSE {})
                                   \cup (IF hostInt /\ ~halted THEN {"drainOK"} ELSE {})
                   /\ UNCHANGED <<halted, rbMem, intrd>>
         [] res[n] = "fail" ->
              LET hard  == n \notin Tolerated
                  first == hard /\ ~halted
                  skips == IF first THEN {m \in Nodes : m \notin launched /\ mem[m] = "pending"} ELSE {}
              IN /\ mem' = [m \in Nodes |-> IF m = n THEN "failed" ELSE IF m \in skips THEN "skipped" ELSE mem[m]]
                 /\ Commit([m \in {n} \cup skips |->
                              IF m = n THEN Row("failed", "failed", runs[n], runs[n]) ELSE Row("skipped", "skipped", 0, 0)],
                           first /\ Saga)
                 /\ halted' = (halted \/ hard)
                 /\ rbMem' = (rbMem \/ (first /\ Saga))
                 /\ hist' = hist \cup (IF hard /\ hostInt /\ "drainOK" \in hist THEN {"intrThenFail"} ELSE {})
                 /\ UNCHANGED <<pendAck, intrd>>
    /\ UNCHANGED <<up, launched, prior, hostInt, phase, finalDone, mailbox, bounds, runs, bad, undone, undoCount,
                   killBuf, lostNodes>>

\* Settle a node its dependencies already decide (Skipped/Bypassed), one commit per node.
Derive(n) ==
    /\ up /\ phase = "run" /\ ~barrier /\ pendAck = {} /\ ~finalDone
    /\ (~halted /\ ~hostInt) \/ Running = {}
    /\ Derivable(n)
    /\ LET s == Classify(mem, n) IN
       /\ mem' = [mem EXCEPT ![n] = s]
       /\ Commit([m \in {n} |-> Row(s, s, 0, 0)], FALSE)
    /\ UNCHANGED <<up, res, launched, prior, halted, hostInt, intrd, pendAck, rbMem, phase, finalDone, mailbox, bounds,
                   ghosts>>

\* The barrier: confirm what was committed, or fail and stop the drive.
Sync ==
    /\ up /\ barrier
    /\ \/ /\ stable' = Len(log) /\ barrier' = FALSE
          /\ UNCHANGED <<log, up, mem, res, launched, prior, halted, hostInt, intrd, pendAck, rbMem, phase, finalDone,
                         syncFails, hist>>
       \/ /\ syncFails < MaxSyncFails /\ syncFails' = syncFails + 1
          /\ hist' = hist \cup {"syncFailed"} \cup (IF HardIn(Vis) /\ ~HardIn(Stab) THEN {"syncFailedOnHalt"} ELSE {})
                          \cup (IF finalDone /\ phase = "run" THEN {"finalSyncFailed"} ELSE {})
          /\ IF ~MarkerConfirmed /\ rbMem
             THEN /\ barrier' = FALSE   \* the seeded break: carry on as if the marker were confirmed
                  /\ UNCHANGED <<durable, up, mem, res, launched, prior, halted, hostInt, intrd, pendAck, rbMem, phase,
                                 finalDone>>
             ELSE /\ Reset /\ UNCHANGED durable
    /\ UNCHANGED <<mailbox, drives, kills, losses, intrs, runs, bad, undone, undoCount, killBuf, lostNodes>>

Ack(n) ==
    /\ up /\ n \in pendAck /\ (~barrier \/ ~AckAfterSync)
    /\ mailbox' = [mailbox EXCEPT ![n] = "acked"]
    /\ pendAck' = pendAck \ {n}
    /\ UNCHANGED <<durable, up, mem, res, launched, prior, halted, hostInt, intrd, barrier, rbMem, phase, finalDone,
                   bounds, ghosts>>

HostInterrupt ==
    /\ up /\ phase = "run" /\ ~hostInt /\ intrs < MaxInterrupts
    /\ hostInt' = TRUE /\ intrs' = intrs + 1
    /\ UNCHANGED <<durable, up, mem, res, launched, prior, halted, intrd, barrier, pendAck, rbMem, phase, finalDone,
                   mailbox, drives, kills, losses, syncFails, ghosts>>

\* A halted or interrupted drive checkpoints and syncs its final state before reporting (that Sync can fail).
FinalCheckpoint ==
    /\ Quiet /\ phase = "run" /\ (halted \/ hostInt) /\ ~finalDone
    /\ \A n \in Nodes : ~Derivable(n)
    /\ barrier' = TRUE /\ finalDone' = TRUE
    /\ UNCHANGED <<durable, up, mem, res, launched, prior, halted, hostInt, intrd, pendAck, rbMem, phase,
                   mailbox, bounds, ghosts>>

\* Every launched result is accepted and nothing is left to derive: the drive decides how it ends.
EndDrive ==
    /\ Quiet /\ phase = "run"
    /\ \A n \in Nodes : ~Derivable(n)
    /\ (halted \/ hostInt) => finalDone
    /\ (halted \/ hostInt \/ \A n \in Nodes : ~Launchable(n))
    /\ \/ /\ halted /\ ~Saga
          /\ Reset /\ UNCHANGED <<durable, hist, bad>>
       \/ /\ halted /\ Saga
          /\ phase' = "rollback"
          /\ bad' = bad \cup Activation(Stab)
          /\ UNCHANGED <<durable, up, mem, res, launched, prior, halted, hostInt, intrd, barrier, pendAck, rbMem,
                         finalDone, hist>>
       \/ /\ ~halted /\ hostInt /\ Prevented
          /\ IF ~NoInterruptUndo /\ Saga /\ \E n \in Nodes : Debt(n)
             THEN /\ CommitTxns(<< [rows |-> [m \in {} |-> Fresh], rb |-> TRUE] >>)  \* the seeded break
                  /\ rbMem' = TRUE /\ phase' = "rollback"
                  /\ bad' = bad \cup Activation(Stab)
                  /\ UNCHANGED <<up, mem, res, launched, prior, halted, hostInt, intrd, pendAck, finalDone, hist>>
             ELSE /\ Reset /\ hist' = hist \cup (IF intrd # {} THEN {"endedIntr"} ELSE {})
                  /\ UNCHANGED <<durable, bad>>
       \/ /\ ~halted /\ ~(hostInt /\ Prevented)
          /\ hist' = hist \cup (IF \E n \in Nodes : mem[n] = "waiting"
                                THEN (IF \E m \in launched : mem[m] = "completed" THEN {"parkedWithProgress"} ELSE {"parked"})
                                ELSE {"done"})
          /\ Reset /\ UNCHANGED <<durable, bad>>
    /\ UNCHANGED <<mailbox, bounds, runs, undone, undoCount, killBuf, lostNodes>>

\* Run one compensation (its effect happens now); the status is saved by UndoSave. A death before the save loses it,
\* and the recovered rollback runs it again.
UndoRun(n) ==
    /\ up /\ phase = "rollback" /\ ~barrier /\ Debt(n)
    /\ OrderGuard => \A m \in Desc(n) : ~Debt(m)
    /\ undone' = undone \cup {n}
    /\ undoCount' = [undoCount EXCEPT ![n] = @ + 1]
    /\ bad' = bad \cup (IF ~RbIn(log, stable) THEN {"undoNoMarker"} ELSE {})
                  \cup (IF ~(HardIn(Stab) /\ Stab[n].st = "completed") THEN {"undoNoCause"} ELSE {})
                  \cup (IF \E m \in Desc(n) : Debt(m) THEN {"order"} ELSE {})
                  \cup (IF Stab[n].st \in Undone THEN {"undoTwice"} ELSE {})
    /\ mem' = [mem EXCEPT ![n] = IF n \in CompFailSet THEN "compfailed" ELSE "compensated"]
    /\ UNCHANGED <<durable, up, res, launched, prior, halted, hostInt, intrd, barrier, pendAck, rbMem, phase, finalDone,
                   mailbox, bounds, runs, hist, killBuf, lostNodes>>

\* Save the compensations run so far (a finer superset of the per-reverse-level save).
UndoSave ==
    /\ up /\ phase = "rollback" /\ ~barrier /\ Unsaved # {}
    /\ Commit([m \in Unsaved |-> [Vis[m] EXCEPT !.st = IF HonestComp THEN mem[m] ELSE "compensated"]], FALSE)
    /\ UNCHANGED <<up, mem, res, launched, prior, halted, hostInt, intrd, pendAck, rbMem, phase, finalDone,
                   mailbox, bounds, ghosts>>

RollbackEnd ==
    /\ up /\ phase = "rollback" /\ ~barrier /\ Unsaved = {} /\ \A n \in Nodes : ~Debt(n)
    /\ hist' = hist \cup {"rolledBack"}
    \* the persisted partition: every completed compensable node saved with its compensation's real outcome
    /\ bad' = bad \cup (IF \E n \in Compensable : Vis[n].fwd = "completed" /\
                             Vis[n].st # (IF n \in CompFailSet THEN "compfailed" ELSE "compensated")
                        THEN {"partition"} ELSE {})
    /\ Reset
    /\ UNCHANGED <<durable, mailbox, bounds, runs, undone, undoCount, killBuf, lostNodes>>

Deliver(c) ==
    /\ c \in Consumers /\ mailbox[c] = "none"
    /\ mailbox' = [mailbox EXCEPT ![c] = "present"]
    /\ UNCHANGED <<durable, volatile, bounds, ghosts>>

\* Process death, during a drive or between drives (a deferred store still holding an unflushed suffix).
Kill ==
    /\ kills < MaxKills /\ (up \/ stable < Len(log)) /\ kills' = kills + 1
    /\ log' = IF Store = "deferred" THEN SubSeq(log, 1, stable) ELSE log
    /\ killBuf' = killBuf \cup {n \in Nodes : up /\ mem[n] = "running" /\ res[n] = "ok"}
    /\ hist' = hist \cup (IF up /\ RbIn(log, stable) /\ undone = {} /\ "intrThenFail" \in hist THEN {"crashAfterMarker"} ELSE {})
                    \cup (IF up /\ "pipelined" \in hist /\ Nodes \ Running \subseteq conf /\ \E a \in Running : res[a] = "none"
                          THEN {"pipeKill"} ELSE {})
                    \cup (IF up /\ pendAck # {} /\ ~barrier THEN {"crashBeforeAck"} ELSE {})
                    \cup (IF up /\ \E c \in Consumers : mailbox[c] = "acked" THEN {"crashAfterAck"} ELSE {})
    /\ Reset
    /\ UNCHANGED <<stable, mailbox, drives, losses, intrs, syncFails, runs, bad, undone, undoCount, lostNodes>>

\* Power loss: an unsynced suffix of whole transactions is lost (a deferred store loses all it had not flushed).
Lose ==
    /\ Store # "strict" /\ losses < MaxLosses /\ losses' = losses + 1
    /\ \E k \in (IF Store = "deferred" THEN {stable} ELSE stable..Len(log)) :
         /\ log' = SubSeq(log, 1, k)
         /\ lostNodes' = lostNodes \cup (Completions(log, Len(log)) \ Completions(log, k))
         /\ hist' = hist \cup (IF k < Len(log) THEN {"lostTail"} ELSE {})
    /\ Reset
    /\ UNCHANGED <<stable, mailbox, drives, kills, intrs, syncFails, runs, bad, undone, undoCount, killBuf>>

Step ==
    \/ StartDrive \/ Sync \/ FinalCheckpoint \/ EndDrive \/ UndoSave \/ RollbackEnd \/ HostInterrupt \/ Kill \/ Lose
    \/ \E n \in Nodes : Launch(n) \/ Finish(n) \/ Accept(n) \/ Derive(n) \/ UndoRun(n) \/ Ack(n) \/ Deliver(n)

Next ==
    \/ /\ Step
       /\ conf' = conf \cup Completions(log', stable')
    \/ /\ ~up /\ drives = MaxDrives /\ UNCHANGED vars   \* every drive spent: terminal stutter

Spec == Init /\ [][Next]_vars

------------------------------------------------------------------------------
(* SAFETY.                                                                   *)

\* Nothing of a launched, not-yet-accepted run is visible: neither its status nor its data version.
NoPublicationOfInFlightDelta == \A n \in Running : Vis[n].ver < runs[n] /\ Vis[n].dver < runs[n]
NoLaunchAfterDurableHalt == "lah" \notin bad
LaunchOnlyOnSyncedPrereqs == "unsynced" \notin bad
BoundedConcurrency == Cardinality(Running) <= K
\* A node whose forward completion was ever durable never runs forward again (replay before that is allowed).
NoDoubleConfirmedCompletion == "double" \notin bad
ConfirmedRetained == \A n \in conf : Stab[n].fwd = "completed"
AckImpliesConfirmed == \A c \in Consumers : mailbox[c] = "acked" => c \in conf
\* A rollback is entered, and an undo admitted, only on a DURABLE genuine hard failure (and an undo only for a
\* durable completion): interruption alone never compensates.
NoCompensationForInterruption == bad \cap {"activateNoCause","undoNoCause"} = {}
UndoOnlyAfterConfirmedMarker == "undoNoMarker" \notin bad
\* For a saga, the hard failure and the rollback marker agree on every log prefix (any crash point).
HaltMarkerAgree == Saga => \A k \in 0..Len(log) : HardIn(FoldRows(log, k)) <=> RbIn(log, k)
\* Undo in reverse dependency order: no compensable dependent's completion is still owed.
ReverseOrder == "order" \notin bad
\* A confirmed compensation is never run again.
NoUndoAfterConfirmedSave == "undoTwice" \notin bad
\* A finished rollback persists each compensation's real outcome.
HonestPartition == "partition" \notin bad

\* A node's row group is one unit: the status and its data/output belong to the same run (every row).
GroupsWhole(R) == \A n \in Nodes : R[n].dver = R[n].ver
AtomicGroups == GroupsWhole(Vis) /\ GroupsWhole(Stab)

\* Executed-dependency closure, by ORIGINAL forward outcomes: an executed node's dependencies resolved it.
EdgeOK(R, e) ==
    LET f == R[e[1]].fwd IN
    CASE e[3] = "succ"  -> f = "completed"
      [] e[3] = "ord"   -> f = "completed" \/ (e[1] \in Tolerated /\ f = "failed")
      [] e[3] = "merge" -> f \in {"completed","bypassed"} \/ (e[1] \in Tolerated /\ f = "failed")
ClosedIn(R) ==
    \A n \in Nodes : R[n].fwd \in {"completed","failed","waiting"} =>
        /\ \A e \in DepsOf(n) : EdgeOK(R, e)
        /\ IsMerge(n) => \E e \in DepsOf(n) : e[3] = "merge" /\ (R[e[1]].fwd = "completed" \/ (e[1] \in Tolerated /\ R[e[1]].fwd = "failed"))
DependencyClosure == ClosedIn(Vis) /\ ClosedIn(Stab)

=============================================================================
