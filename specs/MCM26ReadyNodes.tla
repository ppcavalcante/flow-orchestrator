------------------------- MODULE MCM26ReadyNodes -------------------------
(* Model-checking harness for M26ReadyNodes: the graph fixtures (tuples the  *)
(* .cfg cannot express), selected by Fixture, and the reachability witnesses. *)
(* A witness is the NEGATION of a situation that must be reachable: its       *)
(* config lists it as an invariant and TLC must report it violated.           *)
(*                                                                          *)
(*   pipe    a  ||  b1 -> b2               the pipelining the mode exists for *)
(*   halt    a  ||  b1 -> b2, b1 fails      a hard halt, no saga               *)
(*   saga    a  ||  b1 -> b2, b2 fails      a, b1 compensable (parallel undo)  *)
(*   chain   p -> q, p -> f, f fails        p, q compensable: q undone first   *)
(*   edges   t -> o (ordinary), t -> s (success-only); t fails, tolerated      *)
(*   choice  c -> {x, y} -> m (merge)       c takes one arm, bypasses the other *)
(*   wide    r1 -> d, r2                    two runnable roots (K = 1)        *)
(*   signal  w -> b, a                      w waits for a signal while a runs *)
(*                                                                          *)
(* Rows abstract a node's owned data/output; a wait's due time and a choice's *)
(* bypass of its arms ride in the same row group of the same transaction.     *)
EXTENDS Naturals, FiniteSets, Sequences

CONSTANTS Fixture, K, Store, MaxDrives, MaxKills, MaxLosses, MaxInterrupts, MaxSyncFails,
          SyncBarrier, DurableHalt, AckAfterSync, NoInterruptUndo, AtomicGroup, MarkerWithHalt, ClosureGuard,
          PrivateDelta, KBound, BaselineBarrier, MarkerConfirmed, ResumeSkip, OrderGuard, HonestComp, CompFails

F(pipe, halt, saga, chain, edges, choice, wide, signal) ==
    CASE Fixture = "pipe" -> pipe [] Fixture = "halt" -> halt [] Fixture = "saga" -> saga
      [] Fixture = "chain" -> chain [] Fixture = "edges" -> edges [] Fixture = "choice" -> choice
      [] Fixture = "wide" -> wide [] Fixture = "signal" -> signal

AB == {"a", "b1", "b2"}
MCNodes == F(AB, AB, AB, {"p", "q", "f"}, {"t", "o", "s"}, {"c", "x", "y", "m"}, {"r1", "r2", "d"}, {"w", "a", "b"})
MCEdges == F({<<"b1", "b2", "ord">>}, {<<"b1", "b2", "ord">>}, {<<"b1", "b2", "ord">>},
             {<<"p", "q", "ord">>, <<"p", "f", "ord">>},
             {<<"t", "o", "ord">>, <<"t", "s", "succ">>},
             {<<"c", "x", "ord">>, <<"c", "y", "ord">>, <<"x", "m", "merge">>, <<"y", "m", "merge">>},
             {<<"r1", "d", "ord">>}, {<<"w", "b", "ord">>})
MCTolerated   == F({}, {}, {}, {}, {"t"}, {}, {}, {})
MCFailSet     == F({}, {"b1"}, {"b2"}, {"f"}, {"t"}, {}, {}, {})
MCCompensable == F({}, {}, {"a", "b1"}, {"p", "q"}, {}, {}, {}, {})
MCCompFailSet == IF CompFails THEN MCCompensable \cap {"a", "p"} ELSE {}
MCConsumers   == F({}, {}, {}, {}, {}, {}, {}, {"w"})
MCChoices     == F({}, {}, {}, {}, {}, {"c"}, {}, {})
MCArms        == [c \in MCChoices |-> {"x", "y"}]

VARIABLES log, stable, up, mem, res, launched, prior, halted, hostInt, intrd, barrier, pendAck, rbMem, phase, finalDone,
          mailbox, drives, kills, losses, intrs, syncFails, runs, conf, bad, hist, undone, undoCount, killBuf, lostNodes

INSTANCE M26ReadyNodes WITH Nodes <- MCNodes, Edges <- MCEdges, Tolerated <- MCTolerated, FailSet <- MCFailSet,
    Compensable <- MCCompensable, CompFailSet <- MCCompFailSet, Consumers <- MCConsumers, Choices <- MCChoices,
    ChoiceArms <- MCArms

------------------------------------------------------------------------------
(* Reachability witnesses (each must be VIOLATED).                           *)

\* 1. At the kill: b2 had launched while a's action was executing, b1 and b2 were both confirmed and a was still
\*    executing (no result). The restart confirms a alone; b1 and b2 ran exactly once.
NotPipelineResume ==
    ~ /\ "pipeKill" \in hist /\ kills = 1 /\ {"b1", "b2"} \subseteq conf
      /\ runs["b1"] = 1 /\ runs["b2"] = 1 /\ runs["a"] = 2 /\ "a" \in conf
\* 1b. An action returned (its result buffered, never published) when the process died; it ran again and completed.
NotPrepublicationReplay == ~ \E n \in killBuf : runs[n] = 2 /\ n \in conf
\* 2. Interrupt -> a sibling success accepted in the drain -> a genuine failure (marker) -> kill after the marker is
\*    confirmed, before any undo -> the recovered rollback undoes both.
NotInterruptFailRollback ==
    ~ /\ {"intrThenFail", "crashAfterMarker", "rolledBack"} \subseteq hist /\ undone = {"a", "b1"}
\* 2b. Failure first, a late compensable success committed after the halt, and that success undone.
NotLateSuccessUndone == ~ ("lateSuccess" \in hist /\ "rolledBack" \in hist /\ undone = {"a", "b1"})
\* 2c. Interruption alone stopped an action cooperatively; a later drive replayed it to completion, nothing undone.
NotInterruptResume ==
    ~ ("endedIntr" \in hist /\ "done" \in hist /\ undone = {} /\ \E n \in MCNodes : runs[n] = 2 /\ n \in conf)
\* 3. A landed hard halt survives a failed Sync: still durable on the next drive.
NotHaltSurvivesSyncFail == ~ ("syncFailedOnHalt" \in hist /\ drives = MaxDrives /\ HardIn(Stab))
\* 3a. The final checkpoint of a halted or interrupted drive fails: the drive stops with no report and no undo.
NotFinalBarrierStops == ~ ("finalSyncFailed" \in hist)
\* 3b. A completion lost with the unsynced tail ran again and completed.
NotLostTailReplay == ~ \E n \in lostNodes : runs[n] = 2 /\ n \in conf
\* 3c. Killed after w's confirmed commit, before its ack: the next drive advances b; w ran once; the signal stays
\*     present and inert.
NotCrashBeforeAck ==
    ~ ("crashBeforeAck" \in hist /\ drives = 2 /\ "b" \in conf /\ mailbox["w"] = "present" /\ "w" \in conf /\ runs["w"] = 1)
\* 3c'. Killed after the ack: the next drive advances b; w ran once.
NotCrashAfterAck == ~ ("crashAfterAck" \in hist /\ drives = 2 /\ "b" \in launched /\ "b" \in conf /\ runs["w"] = 1)
\* 3d. A waiting branch alongside runnable work: the drive parks after other work completed.
NotWaitAlongside == ~ ("parkedWithProgress" \in hist)
\* 4. Related compensable successes undone in reverse dependency order (q before p).
NotOrderedUndo == ~ ("rolledBack" \in hist /\ undone = {"p", "q"})
\* 4b. A compensation ran, the process died before its save, and the recovered rollback ran it again.
NotUnsavedUndoReplay == ~ (kills = 1 /\ losses = 0 /\ \E n \in MCNodes : undoCount[n] = 2)
\* edges / choice: the tolerated ordinary edge runs, the success-only edge skips; the merge runs on one arm.
NotEdges == ~ (Stab["o"].st = "completed" /\ Stab["s"].st = "skipped")
NotMerge == ~ (Stab["m"].st = "completed" /\ \E arm \in {"x", "y"} : Stab[arm].st = "bypassed")
=============================================================================
