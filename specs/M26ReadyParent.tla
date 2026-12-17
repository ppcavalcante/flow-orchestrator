---------------------------- MODULE M26ReadyParent ----------------------------
(***************************************************************************)
(* M26 R3e-2 — a level parent awaiting a queued ready child (R3d-2d).        *)
(* pkg/workflow/subworkflow_queue.go (enqueue, winner validation) and       *)
(* subworkflow_parked.go (the parked parent's poll).                        *)
(*                                                                          *)
(* The child's row may already exist when the parent enqueues: its own row  *)
(* (a replay), or one written for another parent, another completion signal *)
(* or other input bytes. The parent's idempotent INSERT then reports zero    *)
(* rows and the parent must validate the winner before awaiting it. Once     *)
(* awaiting, each poll reads the child's QUEUE STATE, then (on done) its     *)
(* retained journal: pending/claimed park, failed/cancelled fail the node,   *)
(* done takes the journal's final result. A running child publishes an       *)
(* intermediate journal result before its final one; the state moves to done *)
(* only after the final result is committed.                                 *)
(*                                                                          *)
(* mine is the WHOLE compatibility predicate of an existing row (parent,     *)
(* completion signal, input bytes; for a managed row also capability, type  *)
(* and pin); the individual comparisons are tested in Go                    *)
(* (the TestReadyChild and TestReview2d tests). A done child's retained final result  *)
(* is assumed present (Go fails a queue-done child without a journal as     *)
(* ErrCorruptData). A child may fail after publishing its final result.    *)
(*                                                                          *)
(*   StateFirst=FALSE  (journal read before the state)                      *)
(*                       -> ParentVerdictMatchesChild falsifies              *)
(*   WinnerCheck=FALSE (the winner's address and input are not checked)     *)
(*                       -> ParentVerdictMatchesChild falsifies              *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS StateFirst, WinnerCheck

VARIABLES
    cst,      \* child queue state: "none" (no row) | "pending" | "claimed" | "done" | "failed" | "cancelled"
    mine,     \* the row is addressed to this parent and completion signal, with this parent's input bytes
    cjnl,     \* the child's journal result: "empty" | "partial" | "final"
    pphase,   \* the parent: "enqueue" | "await" | "read2" | "end"
    seen,     \* the first read of a poll ("none" between polls)
    verdict   \* "none" | "suspended" | "refused" | "failed" | "partial" | "final" | "foreign"

vars == <<cst, mine, cjnl, pphase, seen, verdict>>

TypeOK ==
    /\ cst \in {"none","pending","claimed","done","failed","cancelled"} /\ mine \in BOOLEAN
    /\ cjnl \in {"empty","partial","final"} /\ pphase \in {"enqueue","await","read2","end"}
    /\ verdict \in {"none","suspended","refused","failed","empty","partial","final","foreign"}

\* A row may already exist: none, this parent's own (replay), or a foreign one (any other address or input).
Init ==
    /\ \/ cst = "none" /\ mine = TRUE
       \/ cst = "pending" /\ mine \in BOOLEAN
    /\ cjnl = "empty" /\ pphase = "enqueue" /\ seen = "none" /\ verdict = "none"

Enqueue ==
    /\ pphase = "enqueue"
    /\ IF cst = "none"
       THEN cst' = "pending" /\ pphase' = "await" /\ UNCHANGED verdict
       ELSE IF WinnerCheck /\ ~mine
            THEN pphase' = "end" /\ verdict' = "refused" /\ UNCHANGED cst   \* ErrValidation: never awaits it
            ELSE pphase' = "await" /\ UNCHANGED <<cst, verdict>>
    /\ UNCHANGED <<mine, cjnl, seen>>

\* The child runs under the queue: claimed, an intermediate commit, the final commit, then done; or it fails.
Child ==
    /\ \/ cst = "pending" /\ cst' = "claimed" /\ UNCHANGED cjnl
       \/ cst = "claimed" /\ cjnl = "empty" /\ cjnl' = "partial" /\ UNCHANGED cst
       \/ cst = "claimed" /\ cjnl = "partial" /\ cjnl' = "final" /\ UNCHANGED cst
       \/ cst = "claimed" /\ cjnl = "final" /\ cst' = "done" /\ UNCHANGED cjnl
       \/ cst \in {"pending","claimed"} /\ cst' \in {"failed","cancelled"} /\ UNCHANGED cjnl
    /\ UNCHANGED <<mine, pphase, seen, verdict>>

\* A poll: two reads (state then journal; the break swaps them), the child may move between them.
Read1 ==
    /\ pphase = "await"
    /\ seen' = IF StateFirst THEN cst ELSE cjnl
    /\ pphase' = "read2"
    /\ UNCHANGED <<cst, mine, cjnl, verdict>>

Read2 ==
    /\ pphase = "read2"
    /\ LET state  == IF StateFirst THEN seen ELSE cst
           result == IF StateFirst THEN cjnl ELSE seen
       IN CASE state \in {"pending","claimed"} -> verdict' = "suspended" /\ pphase' = "await"
            [] state \in {"failed","cancelled"} -> verdict' = "failed" /\ pphase' = "end"
            [] state = "done" -> verdict' = (IF ~mine THEN "foreign" ELSE result) /\ pphase' = "end"
    /\ seen' = "none"
    /\ UNCHANGED <<cst, mine, cjnl>>

Next == Enqueue \/ Child \/ Read1 \/ Read2 \/ UNCHANGED vars
Spec == Init /\ [][Next]_vars

\* The parent completes the node only with its own Done child's FINAL result: never a stale read, never a foreign
\* row's result, never a result of a child that failed.
ParentVerdictMatchesChild ==
    /\ verdict \notin {"empty","partial","foreign"}
    /\ verdict = "final" => (mine /\ cst = "done" /\ cjnl = "final")
\* A foreign row is never awaited.
NoAwaitForeign == pphase \in {"await","read2"} => mine
\* A failed verdict only for a failed or cancelled child of its own.
FailedOnlyOnFailure == verdict = "failed" => (mine /\ cst \in {"failed","cancelled"})

\* Witnesses: the parent completes with its child's final result; a foreign winner is refused.
NotCompletes == verdict # "final"
NotRefusesForeign == ~ (verdict = "refused" /\ ~mine /\ cst # "none")
=============================================================================
