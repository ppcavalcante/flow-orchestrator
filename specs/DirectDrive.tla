---------------------------- MODULE DirectDrive ----------------------------
(***************************************************************************)
(* M26 R5b-F — the prepared direct drive (DriveRef): durable cancellation  *)
(* intent, an execution-epoch pin, forward admission, late returns,        *)
(* checkpoint, rollback marker, undo, the intent-aware terminal decision,  *)
(* crash, local loss and takeover.                                         *)
(*                                                                         *)
(* A separate module, so WorkQueue's configs, its cancel-reclaim oracle    *)
(* and NoResumeAfterCancel stay exactly as they are.                       *)
(*                                                                         *)
(* Store (persisted, survives every crash): intent, epoch, active, done,   *)
(* marker, undone, outcome, drained, predUnknown. Process-local: pe[p],    *)
(* the epoch process p believes it holds (0 = not driving). An admitted    *)
(* forward call is a record in `inflight`: it was admitted under epoch ep  *)
(* and is "running" until it returns. A call keeps running after its       *)
(* process crashes or loses its pin (a late return), so its effect is      *)
(* independent of any persisted fact. `effect` is the external oracle.     *)
(*                                                                         *)
(* The model is abstract about time: a lease lapse is a nondeterministic   *)
(* takeover (Pin while another epoch is active); it makes no timing claim. *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Procs, Nodes, MaxEpoch,
    CheckIntentAtAdmit,   \* forward admission reads intent in its own snapshot
    CheckIntentAtSettle,  \* the forward terminal CAS requires no intent
    CheckEpochAtWrite,    \* every owner write requires the exact active epoch
    KeepIntentOnPin,      \* recovery keeps the persisted intent
    JoinBeforeDrain       \* the marker and the drain acknowledgement wait for this epoch's calls

ASSUME MaxEpoch \in Nat /\ MaxEpoch >= 1

VARIABLES
    intent, epoch, active, done, marker, undone, outcome, drained, predUnknown,
    pe, inflight, effect,
    \* ghosts (never read by a guard)
    admittedAfterIntent, staleWrite, successUnderIntent, intentEver, lateAfterIntent,
    cancelAfterTerminal, intentEpoch, allDoneAtIntent, takenOver

store  == <<intent, epoch, active, done, marker, undone, outcome, drained, predUnknown>>
ghosts == <<admittedAfterIntent, staleWrite, successUnderIntent, intentEver, lateAfterIntent,
            cancelAfterTerminal, intentEpoch, allDoneAtIntent, takenOver>>
vars   == <<store, pe, inflight, effect, ghosts>>

Epochs   == 0..MaxEpoch
Outcomes == {"none", "success", "cancelled"}
Calls    == [node : Nodes, ep : 1..MaxEpoch, st : {"running", "returned"}]

Init ==
    /\ intent = FALSE /\ epoch = 0 /\ active = 0
    /\ done = [n \in Nodes |-> FALSE] /\ marker = FALSE /\ undone = [n \in Nodes |-> FALSE]
    /\ outcome = "none" /\ drained = 0 /\ predUnknown = FALSE
    /\ pe = [p \in Procs |-> 0] /\ inflight = {} /\ effect = [n \in Nodes |-> FALSE]
    /\ admittedAfterIntent = FALSE /\ staleWrite = FALSE /\ successUnderIntent = FALSE
    /\ intentEver = FALSE /\ lateAfterIntent = {} /\ cancelAfterTerminal = FALSE
    /\ intentEpoch = 0 /\ allDoneAtIntent = FALSE /\ takenOver = {}

\* The authority every owner write checks (a stale owner is one whose epoch is no longer active).
Auth(p)  == pe[p] # 0 /\ (CheckEpochAtWrite => pe[p] = active)
Stale(p) == pe[p] # active
Mine(p)  == {c \in inflight : c.ep = pe[p]}
Open     == outcome = "none"

(* ---- the driver ---------------------------------------------------------- *)

\* ExecuteDrive acquires the pin: a CAS bumping the epoch. A still-active epoch means its incarnation never wrote its
\* exit (a crash or a lost owner): takeover, and the predecessor's effects become unknown (sticky).
Pin(p) ==
    /\ Open /\ pe[p] = 0 /\ epoch < MaxEpoch
    /\ epoch' = epoch + 1 /\ active' = epoch + 1
    /\ pe' = [pe EXCEPT ![p] = epoch + 1]
    /\ predUnknown' = (predUnknown \/ active # 0)
    /\ intent' = (IF KeepIntentOnPin THEN intent ELSE FALSE)
    /\ takenOver' = (IF active # 0 THEN takenOver \union {active} ELSE takenOver)
    /\ UNCHANGED <<done, marker, undone, outcome, drained, inflight, effect, admittedAfterIntent, staleWrite,
                   successUnderIntent, intentEver, lateAfterIntent, cancelAfterTerminal, intentEpoch,
                   allDoneAtIntent>>

\* Forward admission: one fresh observation of intent and the exact pin, immediately before the call.
Admit(p, n) ==
    /\ Open /\ pe[p] # 0 /\ pe[p] = active
    /\ CheckIntentAtAdmit => ~intent
    /\ ~marker /\ ~done[n]
    /\ ~\E c \in inflight : c.node = n /\ c.ep = pe[p]
    /\ inflight' = inflight \union {[node |-> n, ep |-> pe[p], st |-> "running"]}
    /\ admittedAfterIntent' = (admittedAfterIntent \/ intent)
    /\ UNCHANGED <<store, pe, effect, staleWrite, successUnderIntent, intentEver, lateAfterIntent,
                   cancelAfterTerminal, intentEpoch, allDoneAtIntent, takenOver>>

\* An admitted call returns, possibly late (after its process crashed, lost the pin, or intent committed).
Return(c) ==
    /\ c \in inflight /\ c.st = "running"
    /\ inflight' = (inflight \ {c}) \union {[c EXCEPT !.st = "returned"]}
    /\ effect' = [effect EXCEPT ![c.node] = TRUE]
    /\ lateAfterIntent' = (IF intent THEN lateAfterIntent \union {c.node} ELSE lateAfterIntent)
    /\ UNCHANGED <<store, pe, admittedAfterIntent, staleWrite, successUnderIntent, intentEver,
                   cancelAfterTerminal, intentEpoch, allDoneAtIntent, takenOver>>

\* The owner checkpoints a returned result. Allowed under intent: a returned result is preserved (and later undone).
Checkpoint(p, c) ==
    /\ Open /\ Auth(p) /\ c \in Mine(p) /\ c.st = "returned"
    /\ done' = [done EXCEPT ![c.node] = TRUE]
    /\ inflight' = inflight \ {c}
    /\ staleWrite' = (staleWrite \/ Stale(p))
    /\ UNCHANGED <<intent, epoch, active, marker, undone, outcome, drained, predUnknown, pe, effect,
                   admittedAfterIntent, successUnderIntent, intentEver, lateAfterIntent,
                   cancelAfterTerminal, intentEpoch, allDoneAtIntent, takenOver>>

\* Forward completion: the terminal CAS on the exact pin, refused once intent committed first.
FinishForward(p) ==
    /\ Open /\ Auth(p) /\ ~marker
    /\ \A n \in Nodes : done[n]
    /\ Mine(p) = {}
    /\ CheckIntentAtSettle => ~intent
    /\ outcome' = "success" /\ active' = 0 /\ pe' = [pe EXCEPT ![p] = 0]
    /\ successUnderIntent' = (successUnderIntent \/ intent)
    /\ staleWrite' = (staleWrite \/ Stale(p))
    /\ UNCHANGED <<intent, epoch, done, marker, undone, drained, predUnknown, inflight, effect,
                   admittedAfterIntent, intentEver, lateAfterIntent, cancelAfterTerminal, intentEpoch, allDoneAtIntent, takenOver>>

\* Diverting to cleanup: the rollback marker, confirmed only after this epoch's admitted calls returned and were
\* checkpointed (the join).
WriteMarker(p) ==
    /\ Open /\ Auth(p) /\ intent /\ ~marker
    /\ JoinBeforeDrain => Mine(p) = {}
    /\ marker' = TRUE
    /\ staleWrite' = (staleWrite \/ Stale(p))
    /\ UNCHANGED <<intent, epoch, active, done, undone, outcome, drained, predUnknown, pe, inflight, effect,
                   admittedAfterIntent, successUnderIntent, intentEver, lateAfterIntent,
                   cancelAfterTerminal, intentEpoch, allDoneAtIntent, takenOver>>

\* Ownership-only undo admission (compensation is not refused by intent).
Undo(p, n) ==
    /\ Open /\ Auth(p) /\ marker /\ done[n] /\ ~undone[n]
    /\ undone' = [undone EXCEPT ![n] = TRUE]
    /\ staleWrite' = (staleWrite \/ Stale(p))
    /\ UNCHANGED <<intent, epoch, active, done, marker, outcome, drained, predUnknown, pe, inflight, effect,
                   admittedAfterIntent, successUnderIntent, intentEver, lateAfterIntent,
                   cancelAfterTerminal, intentEpoch, allDoneAtIntent, takenOver>>

\* The cancellation finalizer: the exact pin, the marker, every recorded result undone, the join; publishes the
\* scoped drain (this epoch only) and releases the pin.
FinishCancel(p) ==
    /\ Open /\ Auth(p) /\ marker
    /\ \A n \in Nodes : done[n] => undone[n]
    /\ JoinBeforeDrain => Mine(p) = {}
    /\ outcome' = "cancelled" /\ drained' = pe[p] /\ active' = 0 /\ pe' = [pe EXCEPT ![p] = 0]
    /\ staleWrite' = (staleWrite \/ Stale(p))
    /\ UNCHANGED <<intent, epoch, done, marker, undone, predUnknown, inflight, effect,
                   admittedAfterIntent, successUnderIntent, intentEver, lateAfterIntent,
                   cancelAfterTerminal, intentEpoch, allDoneAtIntent, takenOver>>

\* Host interruption (§3 resumable): after the join, the pin is released without starting rollback; any intent stays.
Interrupt(p) ==
    /\ Open /\ Auth(p) /\ Mine(p) = {}
    /\ active' = 0 /\ pe' = [pe EXCEPT ![p] = 0]
    /\ staleWrite' = (staleWrite \/ Stale(p))
    /\ UNCHANGED <<intent, epoch, done, marker, undone, outcome, drained, predUnknown, inflight, effect,
                   admittedAfterIntent, successUnderIntent, intentEver, lateAfterIntent,
                   cancelAfterTerminal, intentEpoch, allDoneAtIntent, takenOver>>

\* A crash or an observed local loss: the process stops writing; its admitted calls keep running (orphans).
Stop(p) ==
    /\ pe[p] # 0
    /\ pe' = [pe EXCEPT ![p] = 0]
    /\ UNCHANGED <<store, inflight, effect, ghosts>>

(* ---- the host ------------------------------------------------------------ *)

\* RequestCancel: generation-scoped, independent of ownership; the first request wins; terminal → unchanged.
RequestCancel ==
    /\ IF Open /\ ~intent
         THEN /\ intent' = TRUE /\ intentEver' = TRUE /\ intentEpoch' = active
              /\ allDoneAtIntent' = (\A n \in Nodes : done[n])
              /\ UNCHANGED cancelAfterTerminal
         ELSE /\ UNCHANGED <<intent, intentEver, intentEpoch, allDoneAtIntent>>
              /\ cancelAfterTerminal' = (cancelAfterTerminal \/ ~Open)
    /\ UNCHANGED <<epoch, active, done, marker, undone, outcome, drained, predUnknown, pe, inflight, effect,
                   admittedAfterIntent, staleWrite, successUnderIntent, lateAfterIntent, takenOver>>

Next ==
    \/ \E p \in Procs : \/ Pin(p) \/ FinishForward(p) \/ WriteMarker(p) \/ FinishCancel(p)
                        \/ Interrupt(p) \/ Stop(p)
                        \/ \E n \in Nodes : Admit(p, n) \/ Undo(p, n)
                        \/ \E c \in inflight : Checkpoint(p, c)
    \/ \E c \in inflight : Return(c)
    \/ RequestCancel

Spec == Init /\ [][Next]_vars

(* ---- invariants ------------------------------------------------------------ *)

TypeOK ==
    /\ intent \in BOOLEAN /\ epoch \in Epochs /\ active \in Epochs /\ active <= epoch
    /\ done \in [Nodes -> BOOLEAN] /\ marker \in BOOLEAN /\ undone \in [Nodes -> BOOLEAN]
    /\ outcome \in Outcomes /\ drained \in Epochs /\ predUnknown \in BOOLEAN
    /\ pe \in [Procs -> Epochs] /\ inflight \subseteq Calls /\ effect \in [Nodes -> BOOLEAN]
    /\ lateAfterIntent \subseteq Nodes /\ takenOver \subseteq 1..MaxEpoch

\* No forward call is admitted once intent is committed (WorkQueue's NoResumeAfterCancel, for direct drives).
NoResumeAfterCancel == ~admittedAfterIntent

\* No owner write by an incarnation whose pin is no longer active.
NoStaleOwnerWrite == ~staleWrite

\* Completion never publishes success over a committed intent.
NoSuccessOverIntent == outcome = "success" => ~successUnderIntent

\* A committed intent is never lost (crash, recovery, takeover).
IntentDurable == intentEver => intent

\* A drain acknowledgement names an incarnation none of whose admitted calls is outstanding or unrecorded.
DrainHonest == drained # 0 => ~\E c \in inflight : c.ep = drained

\* A cancelled run with a known predecessor history left no recorded or returned effect undone.
CancelledUndoesKnownEffects ==
    (outcome = "cancelled" /\ ~predUnknown) => \A n \in Nodes : effect[n] => undone[n]

\* Only one incarnation holds the pin; a released pin is held by no process.
OnePin ==
    /\ Cardinality({p \in Procs : active # 0 /\ pe[p] = active}) <= 1
    /\ active = 0 \/ active = epoch
    /\ \A p \in Procs : pe[p] <= epoch

(* ---- reachability witnesses (each is negated: TLC must find a violation) ---- *)

\* A call admitted before intent returns after it, is checkpointed, and is undone in a cancelled outcome.
NotLateSuccessUndone ==
    ~(outcome = "cancelled" /\ ~predUnknown /\ \E n \in lateAfterIntent : undone[n])
\* Terminal first: a later RequestCancel changes nothing.
NotTerminalFirst == ~(outcome = "success" /\ cancelAfterTerminal)
\* Intent after every forward result was recorded: everything is undone.
NotIntentAfterAllResults == ~(outcome = "cancelled" /\ allDoneAtIntent /\ \A n \in Nodes : undone[n])
\* The incarnation that saw the intent was lost; a later one drains (a lost notification before recovery).
NotRecoveryDrain == ~(outcome = "cancelled" /\ intentEpoch \in takenOver /\ drained # intentEpoch)
\* A successor drains with the predecessor's effects unknown.
NotSuccessorDrainUnknown == ~(outcome = "cancelled" /\ predUnknown /\ drained # 0)
=============================================================================
