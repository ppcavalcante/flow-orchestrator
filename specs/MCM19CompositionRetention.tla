------------------- MODULE MCM19CompositionRetention -------------------
(* Project to p and one selected swOk or swFail. Keep the actual M19 spawn,
   park, parent journal, wake, restart and result mapping. Split child exit
   from the parent's observation of it. A lost hint cannot discharge an edge. *)
EXTENDS MCM19Composition
CONSTANT Fault
VARIABLES child, result, proof, observed, lost, consumed, rows, selected, early
members == {"parent","child"}
extra == <<child, result, proof, observed, lost, consumed, rows, selected, early>>
engine == <<status, halted, journal, exec, up, crashes, wakeReady, clock, fireCount,
            mailbox, delivered, applied, recorded, rollingBack, triggerCause, spawned, childTerminal>>
state == <<engine, extra>>

RetInit ==
    /\ Init /\ child \in {swOk, swFail}
    /\ result = "none" /\ proof = 0 /\ observed = 0 /\ lost = FALSE /\ consumed = 0
    /\ rows = {"parent"} /\ selected = 0 /\ early = FALSE

\* A single real SpawnChild registers the reverse edge in the same step.
Spawn ==
    /\ SpawnChild(child)
    /\ rows' = members
    /\ UNCHANGED <<child, result, proof, observed, lost, consumed, selected, early>>

Parked == journal[child] = "waiting"
ExitChild ==
    /\ spawned[child] = 1 /\ proof = 0 /\ up
    /\ early' = ~Parked
    /\ result' = IF child \in ChildFailSet THEN "failed" ELSE "succeeded"
    /\ proof' = 1 /\ lost' \in BOOLEAN
    /\ UNCHANGED <<engine, child, observed, consumed, rows, selected>>

\* When the notification was lost, retry delivery after reopening the
\* checkpointed parent. ChildComplete makes the result visible to M19.
Deliver ==
    /\ proof > 0 /\ (~lost \/ crashes > 0)
    /\ "child" \in rows /\ ChildComplete(child) /\ childTerminal'[child] = result
    /\ observed' = proof
    /\ UNCHANGED <<child, result, proof, lost, consumed, rows, selected, early>>

Parent ==
    /\ (Start(p) \/ Finish(p) \/ Start(child)
        \/ (spawned[child] = 1 /\ Suspend(child))
        \/ Wake(child) \/ Finish(child)
        \/ (Parked /\ lost /\ observed = 0 /\ Crash)
        \/ (Parked /\ status[child] \in {"done","failed"} /\ Crash)
        \/ Recover)
    /\ UNCHANGED extra

\* M10 Recover restores the parked checkpoint and loses the volatile
\* wake bit. The child's result is durable independently of that bit.
ReadAgain ==
    /\ up /\ crashes > 0 /\ Parked /\ status[child] = "waiting"
    /\ ~wakeReady[child] /\ observed > 0 /\ childTerminal[child] = result
    /\ "child" \in rows /\ wakeReady' = [wakeReady EXCEPT ![child] = TRUE]
    /\ UNCHANGED <<status, halted, journal, exec, up, crashes, clock, fireCount, mailbox,
                   delivered, applied, recorded, rollingBack, triggerCause, spawned, childTerminal, extra>>

\* A volatile Finish is insufficient. The terminal parent checkpoint cites
\* the exact delivered child proof. A later child revision invalidates it.
Save ==
    /\ Checkpoint
    /\ consumed' = IF status[child] \in {"done","failed"} THEN observed ELSE consumed
    /\ UNCHANGED <<child, result, proof, observed, lost, rows, selected, early>>

Plan ==
    /\ selected = 0
    /\ LET candidate == IF Fault = "Undelivered" /\ Parked /\ lost /\ observed = 0
                        THEN proof ELSE consumed
       IN candidate > 0 /\ selected' = candidate
    /\ UNCHANGED <<engine, child, result, proof, observed, lost, rows, consumed, early>>

RepublishChild ==
    /\ proof = 1 /\ selected = 1
    /\ proof' = 2
    /\ UNCHANGED <<engine, child, result, observed, lost, rows, consumed, selected, early>>

Retire ==
    /\ selected > 0 /\ (Fault = "Stale" \/ selected = proof)
    /\ rows' = {}
    /\ UNCHANGED <<engine, child, result, proof, observed, lost, consumed, selected, early>>

\* Mutation at the child index. Leave the parked journal and the actual
\* M19 spawn untouched. Observe the missing result at THAT live edge.
ChildOnly ==
    /\ Fault = "ChildOnly" /\ proof > 0 /\ Parked /\ lost /\ observed = 0
    /\ rows' = rows \ {"child"}
    /\ UNCHANGED <<engine, child, result, proof, observed, lost, consumed, selected, early>>

RetNext ==
    \/ ("parent" \in rows /\
        (Spawn \/ Parent \/ ReadAgain \/ Save \/ ExitChild \/ Deliver \/ Plan \/
         RepublishChild \/ Retire \/ ChildOnly))
    \/ ((rows = {} \/ (selected > 0 /\ proof # selected)) /\ UNCHANGED state)

RetSpec == RetInit /\ [][RetNext]_state

LiveEdge ==
    ("parent" \in rows /\ Parked /\ spawned[child] = 1 /\ result # "none")
       => "child" \in rows
Discharged ==
    rows = {} => (journal[child] \in {"done","failed"} /\ consumed > 0 /\ consumed = proof /\
                  childTerminal[child] = result)
NotEarly == ~(rows = {} /\ early /\ ~lost /\ consumed > 0)
NotVolatile == ~(rows = {} /\ crashes = 1 /\ ~lost /\ consumed = 1 /\ exec[child] >= 3)
NotConsumed ==
    ~(rows = {} /\ lost /\ crashes = 1 /\ child = swOk /\ observed = 1 /\
      consumed = 1 /\ journal[child] = "done" /\ childTerminal[child] = "succeeded")
NotFailed ==
    ~(rows = {} /\ child = swFail /\ journal[child] = "failed" /\ childTerminal[child] = "failed")
=============================================================================
