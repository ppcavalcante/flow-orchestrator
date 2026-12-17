---------------------------- MODULE M26ReadyQueue ----------------------------
(***************************************************************************)
(* M26 R3e-2 — settlement of a queued ready run. A NEW, SEPARATE module:    *)
(* WorkQueue, M26KeyedAdmission and M26ReadyNodes are unchanged.            *)
(*                                                                          *)
(* One managed run (work_queue row + ready_runs facts + dispatch receipts)  *)
(* and two workers. Scope: serialized committed database history and        *)
(* process death; every action below is one committed transaction or read.  *)
(*                                                                          *)
(*   Claim      pending, a lapsed claim (takeover) or a held/parked row      *)
(*              after its expiry under the one running slot; a new token and *)
(*              receipt, attempts+1, the old open receipt Superseded. The    *)
(*              drive's mode is chosen from the facts it reads at entry      *)
(*              (enterQueuedLocked): the stored rollback first, a non-saga   *)
(*              halt, a requested cancellation (cancellation-only), forward. *)
(*   Forward    fenced forward journal writes: start, commit compensable     *)
(*              work, more progress, finish, or a hard halt carrying the     *)
(*              saga's failure marker in the same transaction                *)
(*   Arm        the cancellation-only pass arms the cancellation rollback    *)
(*   UndoStep   one undo under the marker                                    *)
(*   ProveSave / ProveConfirm  the final save (a fenced write that renews)   *)
(*              and its confirmation under the same still-usable claim: only *)
(*              then is the proof (claim, trigger, revision) issued          *)
(*   Cancel     the operator's durable cancellation intent (at any time,     *)
(*              also during an admitted drive)                               *)
(*   Settle     ONE transaction: sample the facts, decide (decideReady,      *)
(*              transcribed in Decide), write the row and the receipt; a     *)
(*              REDIRECT writes nothing and runs one cancellation pass; a    *)
(*              second redirect falls back (no write) and settles fallback   *)
(*              in a later transaction under a fresh exact-claim check       *)
(*   Unverify / Probe  a lost or unverifiable claim reports Superseded only  *)
(*              on its own superseded receipt, else Unknown, never a write   *)
(*                                                                          *)
(* OUTCOMES. With Honest = FALSE the drive may report ANY outcome and offer *)
(* any issued proof or a forged one (wrong claim, trigger or revision): the *)
(* table alone must keep every invariant. It cannot establish the drive's   *)
(* honesty: that Succeeded means every node completed, that a park has a    *)
(* real wait, that every compensable result is recorded and every undo ran  *)
(* before the proof are assumptions at this boundary (ready_exec, modelled  *)
(* by M26ReadyNodes). Honest = TRUE restricts outcomes to what the drive's   *)
(* mode and its own history allow; the reachability witnesses use it.       *)
(*                                                                          *)
(* The invariants read flags each settlement, write and report computes from *)
(* the facts its transaction sampled and what it WROTE (primed row and      *)
(* receipt), independently of Decide. Not exercised: malformed facts         *)
(* (Consistent holds on every modelled history), a trigger without its      *)
(* rollback flag (one enum here), renewals as separate actions (every fenced *)
(* write renews), the probe's executed bit, a lost response after a commit  *)
(* (the caller then reports Unknown; the receipt stands).                    *)
(*                                                                          *)
(* Each guard has a CONSTANT toggle; FALSE is a seeded break that must       *)
(* FALSIFY exactly the invariant named in scripts/formal/run_tlc.sh.         *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Workers,        \* two worker ids
    Saga,           \* the definition has compensations
    Honest,         \* outcomes and proofs restricted to the drive's real history (witnesses)
    MaxClaims,      \* bound on claim tokens
    MaxAttempts,    \* the retry budget (attempts are bucketed at it)
    MaxRev,         \* bound on journal revisions
    \* guards: TRUE = the real code; FALSE = the seeded break
    OneTxn,         \* the settlement samples the cancel intent inside its own transaction
    HaltFirst,      \* a committed halt precedes a cancellation in the table
    DebtGuard,      \* exhausted retries / poison with compensable work hold instead of failing
    ProofRequired,  \* a rolled-back outcome settles terminally only with a proof
    ProofClaim,     \* a proof must name the settling claim
    ProofTrig,      \* ... the stored trigger
    ProofRev,       \* ... and the current journal revision
    UnavailableHold,   \* an unavailable definition holds a run that is rolling back
    UnavailableCancel, \* an unavailable definition cancels a requested run with no journal
    Fence,          \* a journal write needs the current claim
    SettleFence,    \* a settlement needs the current claim's open receipt
    OwnReceipt,     \* a probe reports only its own receipt
    HoldCap,        \* reclaiming a held row needs a free slot
    HoldFrees,      \* a hold frees the running slot (parked flag)
    RedirectOnce,   \* a second redirect falls back
    MarkerStops     \* a drive that loads the rollback marker runs the rollback, never forward work

Outcomes == {"succeeded","parked","retry","shutdown","fallback","poison","halted","cancelled","rolledback","unavailable"}
Terminal == {"done","failed","cancelled"}
NoW == [c |-> 0, trig |-> "none", rev |-> 0]   \* no proof

VARIABLES
    st, held, tok, attempts, lapsed, cancel,          \* work_queue row (held = the parked flag: off the slot)
    jnl, comp, fin, halted, rb, undoLeft, rev,        \* ready_runs facts + journal
    rcpt,                                             \* dispatch receipts by claim token
    busy,                                             \* another run holds the one running slot
    drv,                                              \* per worker: its drive
    proofs,                                           \* proofs ever issued
    armedBy,                                          \* ghost: the claim that armed the rollback marker
    bad, hist                                         \* ghosts: violation flags, witness flags

vars == <<st, held, tok, attempts, lapsed, cancel, jnl, comp, fin, halted, rb, undoLeft, rev, rcpt, busy, drv, proofs,
          armedBy, bad, hist>>
row   == <<st, held, tok, attempts, lapsed, cancel>>
facts == <<jnl, comp, fin, halted, rb, undoLeft, rev>>

Idle == [c |-> 0, pass |-> "none", redirects |-> 0, lost |-> FALSE, seen |-> FALSE, saved |-> 0, proved |-> FALSE,
         ff |-> FALSE]
Facts == [cancel |-> cancel, jnl |-> jnl, comp |-> comp, halted |-> halted, rb |-> rb]

------------------------------------------------------------------------------
(* checkReadyConsistent + decideReady (first-match, as Go's switch).         *)
Consistent(f) ==
    /\ f.rb = "fail" => f.halted
    /\ f.rb = "cancel" => ~f.halted /\ f.cancel
    /\ (f.halted /\ f.comp) => f.rb # "none"
    /\ (f.rb # "none" \/ f.halted \/ f.comp) => f.jnl

Retry(abandon) == IF attempts < MaxAttempts THEN "requeued" ELSE IF abandon THEN "failed" ELSE "hold"

Decide(f, o, proven) ==
    IF ~Consistent(f) THEN "unknown"
    ELSE IF o = "fallback" THEN "left"
    ELSE IF o = "unavailable" THEN
        IF f.rb # "none" THEN (IF UnavailableHold THEN "hold" ELSE "failed")
        ELSE IF f.halted /\ HaltFirst THEN "failed"
        ELSE IF f.cancel /\ ~f.jnl THEN (IF UnavailableCancel THEN "cancelled" ELSE "failed")
        ELSE IF f.cancel \/ f.comp THEN "hold"
        ELSE "failed"
    ELSE IF o \in {"succeeded","parked","halted","rolledback"} /\ ~f.jnl THEN "unknown"
    ELSE IF f.rb # "none" THEN
        IF o = "rolledback" THEN (IF ~proven /\ ProofRequired THEN "hold" ELSE IF f.rb = "fail" THEN "failed" ELSE "cancelled")
        ELSE IF o = "shutdown" THEN "left"
        ELSE IF o = "retry" THEN Retry(~DebtGuard)
        ELSE IF o \in {"poison","halted"} THEN (IF DebtGuard THEN "hold" ELSE "failed")
        ELSE "unknown"
    ELSE IF f.halted /\ HaltFirst THEN
        IF o = "shutdown" THEN "left"
        ELSE IF o \in {"retry","poison","halted","cancelled"} THEN "failed"
        ELSE "unknown"
    ELSE IF f.cancel THEN
        IF o = "cancelled" THEN (IF f.comp THEN "redirect" ELSE "cancelled")
        ELSE IF o \in {"halted","rolledback"} THEN "unknown"
        ELSE "redirect"
    ELSE
        IF o = "succeeded" THEN "done"
        ELSE IF o = "parked" THEN "parked"
        ELSE IF o = "retry" THEN Retry(~f.comp \/ ~DebtGuard)
        ELSE IF o = "shutdown" THEN "left"
        ELSE IF o = "poison" THEN (IF f.comp /\ DebtGuard THEN "hold" ELSE "failed")
        ELSE "unknown"

\* What a drive in its mode, with its own history, can really report (Honest).
HonestOut(d) ==
    IF d.proved THEN {"rolledback"}
    ELSE IF d.pass = "cancel" /\ ~jnl THEN {"cancelled"}
    ELSE
    {"shutdown","fallback","retry"} \cup
    CASE d.pass = "fwd" -> (IF fin /\ ~halted THEN {"succeeded"} ELSE {}) \cup (IF jnl /\ ~fin /\ ~halted THEN {"parked"} ELSE {})
                           \cup (IF halted /\ ~Saga THEN {"halted"} ELSE {})
                           \cup {"poison"}
      [] d.pass = "halted" -> {"halted"}
      [] d.pass = "rollback" -> {"poison"}
      [] d.pass = "cancel" -> (IF ~comp THEN {"cancelled"} ELSE {}) \cup {"poison"}

\* The proofs a settlement may present: its own issued one (Honest), or any issued one or a forgery that differs from
\* the current (claim, trigger, revision) in some field.
Offers(d) ==
    IF Honest THEN {p \in proofs : p.c = d.c} \cup {NoW}
    ELSE proofs \cup {NoW} \cup
         ({[c |-> c, trig |-> t, rev |-> r] : c \in {d.c, d.c - 1} \cap 1..MaxClaims, t \in {"fail","cancel"},
                                              r \in {rev, rev - 1} \cap 0..MaxRev}
          \ {[c |-> d.c, trig |-> rb, rev |-> rev]})
\* The implementation's comparison (each field can be dropped by its break).
Accepts(p, d) ==
    /\ p # NoW
    /\ ProofClaim => p.c = d.c
    /\ ProofTrig => p.trig = rb
    /\ ProofRev => p.rev = rev
\* The independent judgement: issued, and naming this claim, the stored trigger and the current revision.
Valid(p, c) == p \in proofs /\ p.c = c /\ p.trig = rb /\ p.rev = rev

------------------------------------------------------------------------------
TypeOK ==
    /\ st \in {"pending","claimed","done","failed","cancelled"}
    /\ held \in BOOLEAN /\ lapsed \in BOOLEAN /\ cancel \in BOOLEAN /\ busy \in BOOLEAN
    /\ tok \in 0..MaxClaims /\ attempts \in 0..MaxAttempts /\ rev \in 0..MaxRev
    /\ jnl \in BOOLEAN /\ comp \in BOOLEAN /\ fin \in BOOLEAN /\ halted \in BOOLEAN
    /\ rb \in {"none","fail","cancel"} /\ undoLeft \in 0..1 /\ armedBy \in 0..MaxClaims
    /\ rcpt \in [1..MaxClaims -> {"none","open","superseded","done","parked","requeued","failed","cancelled","left"}]
    /\ drv \in [Workers -> [c : 0..MaxClaims, pass : {"none","fwd","halted","rollback","cancel"}, redirects : 0..2,
                            lost : BOOLEAN, seen : BOOLEAN, saved : 0..MaxRev, proved : BOOLEAN, ff : BOOLEAN]]

Init ==
    /\ st = "pending" /\ held = FALSE /\ tok = 0 /\ attempts = 0 /\ lapsed = FALSE /\ cancel = FALSE
    /\ jnl = FALSE /\ comp = FALSE /\ fin = FALSE /\ halted = FALSE /\ rb = "none" /\ undoLeft = 0 /\ rev = 0
    /\ rcpt = [i \in 1..MaxClaims |-> "none"] /\ busy = FALSE
    /\ drv = [w \in Workers |-> Idle] /\ proofs = {} /\ armedBy = 0 /\ bad = {} /\ hist = {}

SlotTaken == st = "claimed" /\ ~held

\* The mode a drive enters, from the facts it reads at entry.
EntryPass ==
    IF rb # "none" THEN (IF MarkerStops THEN "rollback" ELSE "fwd")
    ELSE IF halted /\ ~Saga THEN "halted"
    ELSE IF cancel /\ ~halted THEN "cancel"
    ELSE "fwd"

Claim(w) ==
    /\ drv[w].c = 0 /\ tok < MaxClaims
    /\ \/ st = "pending" /\ ~busy
       \/ st = "claimed" /\ ~held /\ lapsed                      \* takeover of a lapsed claim (its own slot)
       \/ st = "claimed" /\ held /\ lapsed /\ (~busy \/ ~HoldCap) \* a held or parked row after its expiry, under the cap
    /\ tok' = tok + 1
    /\ rcpt' = [i \in 1..MaxClaims |-> IF i = tok + 1 THEN "open" ELSE IF i = tok /\ rcpt[i] = "open" THEN "superseded" ELSE rcpt[i]]
    /\ attempts' = IF attempts < MaxAttempts THEN attempts + 1 ELSE attempts
    /\ st' = "claimed" /\ held' = FALSE /\ lapsed' = FALSE
    /\ drv' = [drv EXCEPT ![w] = [Idle EXCEPT !.c = tok + 1, !.pass = EntryPass, !.seen = cancel]]
    /\ hist' = hist \cup (IF st = "claimed" /\ held /\ rcpt[tok] = "left" /\ "retryHold" \in hist THEN {"heldReclaimed"} ELSE {})
                    \cup (IF \E v \in Workers : drv[v].c = tok /\ drv[v].saved > 0 /\ ~drv[v].proved THEN {"saveTakenOver"} ELSE {})
    /\ UNCHANGED <<cancel, facts, busy, proofs, armedBy, bad>>

Lapse ==
    /\ st = "claimed" /\ ~lapsed
    /\ lapsed' = TRUE
    /\ UNCHANGED <<st, held, tok, attempts, cancel, facts, rcpt, busy, drv, proofs, armedBy, bad, hist>>

\* One fenced journal write of kind k; it renews the lease. A stale drive's write is refused unless Fence is broken.
Write(w, k) ==
    /\ drv[w].c # 0 /\ ~drv[w].lost /\ ~drv[w].ff /\ rev < MaxRev /\ st = "claimed"
    /\ Fence => drv[w].c = tok
    /\ rev' = rev + 1 /\ lapsed' = (lapsed /\ drv[w].c # tok)
    /\ bad' = bad \cup (IF drv[w].c # tok THEN {"stale"} ELSE {})
                  \cup (IF k = "fwd" /\ rb # "none" THEN {"fwdAfterMarker"} ELSE {})
    /\ UNCHANGED <<st, held, tok, attempts, cancel, rcpt, busy, proofs>>

Forward(w) ==
    /\ drv[w].pass = "fwd" /\ ~halted
    /\ Write(w, "fwd")
    /\ \/ /\ ~jnl /\ jnl' = TRUE /\ UNCHANGED <<comp, fin, halted, rb, undoLeft, armedBy>>
       \/ /\ jnl /\ ~fin /\ Saga /\ ~comp /\ comp' = TRUE /\ UNCHANGED <<jnl, fin, halted, rb, undoLeft, armedBy>>
       \/ /\ jnl /\ UNCHANGED <<jnl, comp, fin, halted, rb, undoLeft, armedBy>>     \* more progress (a node commits)
       \/ /\ jnl /\ ~fin /\ fin' = TRUE /\ UNCHANGED <<jnl, comp, halted, rb, undoLeft, armedBy>>
       \/ /\ jnl /\ ~fin /\ rb = "none" /\ halted' = TRUE
          /\ rb' = IF Saga THEN "fail" ELSE "none"
          /\ undoLeft' = IF Saga /\ comp THEN 1 ELSE 0
          /\ armedBy' = IF Saga THEN drv[w].c ELSE armedBy
          /\ UNCHANGED <<jnl, comp, fin>>
    /\ UNCHANGED <<drv, hist>>

\* The cancellation-only pass arms the cancellation rollback for committed compensable work.
Arm(w) ==
    /\ drv[w].pass = "cancel" /\ cancel /\ comp /\ rb = "none" /\ ~halted
    /\ Write(w, "arm")
    /\ rb' = "cancel" /\ undoLeft' = 1 /\ armedBy' = drv[w].c
    /\ UNCHANGED <<jnl, comp, fin, halted, drv, hist>>

UndoStep(w) ==
    /\ rb # "none" /\ undoLeft > 0
    /\ Write(w, "undo")
    /\ undoLeft' = undoLeft - 1
    /\ hist' = hist \cup (IF drv[w].c > armedBy THEN {"takeoverUndo"} ELSE {})
    /\ UNCHANGED <<jnl, comp, fin, halted, rb, armedBy, drv>>

\* The final save: a fenced write of the finished partition (it renews the lease) ...
ProveSave(w) ==
    /\ rb # "none" /\ undoLeft = 0 /\ ~drv[w].proved
    /\ Write(w, "save")
    /\ drv' = [drv EXCEPT ![w].saved = rev + 1]
    /\ UNCHANGED <<jnl, comp, fin, halted, rb, undoLeft, armedBy, hist>>

\* ... confirmed (synced, then admitted) under the same still-usable claim at that revision: the proof.
ProveConfirm(w) ==
    /\ drv[w].saved # 0 /\ drv[w].saved = rev /\ ~drv[w].proved /\ ~drv[w].lost /\ drv[w].c = tok /\ st = "claimed"
    /\ proofs' = proofs \cup {[c |-> tok, trig |-> rb, rev |-> rev]}
    /\ drv' = [drv EXCEPT ![w].proved = TRUE]
    /\ hist' = hist \cup (IF "saveTakenOver" \in hist THEN {"reproved"} ELSE {})
    /\ UNCHANGED <<row, facts, rcpt, busy, armedBy, bad>>

Cancel ==
    /\ ~cancel /\ st \notin Terminal
    /\ cancel' = TRUE
    /\ hist' = hist \cup (IF st = "claimed" /\ tok > 0 /\ rcpt[tok] = "left" /\ "shutdownDebt" \in hist
                          THEN {"cancelWhileLeft"} ELSE {})
                    \cup (IF comp THEN {"cancelAfterDebt"} ELSE {})
    /\ UNCHANGED <<st, held, tok, attempts, lapsed, facts, rcpt, busy, drv, proofs, armedBy, bad>>

\* Another run takes or frees the one running slot.
Slot ==
    /\ \/ ~busy /\ ~SlotTaken /\ busy' = TRUE
       \/ busy /\ busy' = FALSE
    /\ hist' = hist \cup (IF busy' /\ st = "claimed" /\ held /\ lapsed /\ rcpt[tok] = "left" /\ "retryHold" \in hist THEN {"heldBlocked"} ELSE {})
    /\ UNCHANGED <<row, facts, rcpt, drv, proofs, armedBy, bad>>

Unverify(w) ==
    /\ drv[w].c # 0 /\ ~drv[w].lost
    /\ drv' = [drv EXCEPT ![w].lost = TRUE]
    /\ UNCHANGED <<row, facts, rcpt, busy, proofs, armedBy, bad, hist>>

\* The settlement's effect on the row and receipt, judged from what it WROTE and the facts it sampled.
WroteRight(dd, c) ==
    /\ c = tok /\ st = "claimed" /\ rcpt[c] = "open"
    /\ tok' = tok /\ cancel' = cancel
    /\ \A i \in 1..MaxClaims : i # c => rcpt'[i] = rcpt[i]
    /\ rcpt'[c] = (IF dd = "hold" THEN "left" ELSE dd)
    /\ CASE dd \in Terminal -> st' = dd /\ ~held'
         [] dd = "requeued" -> st' = "pending" /\ ~held'
         [] dd = "parked"   -> st' = "claimed" /\ held' /\ lapsed' = lapsed /\ attempts' = 0
         [] dd = "hold"     -> st' = "claimed" /\ held' /\ ~lapsed' /\ attempts' = attempts
         [] dd = "left"     -> st' = "claimed" /\ ~held' /\ lapsed' = lapsed /\ attempts' = attempts
Judge(dd, c, p) ==
    LET v == Valid(p, c) IN
    (IF cancel /\ rb = "none" /\ ~halted /\ dd \in {"done","parked","requeued"} THEN {"cancelLost"} ELSE {})
    \cup (IF halted /\ dd = "cancelled" THEN {"haltCancelled"} ELSE {})
    \cup (IF cancel /\ ~halted /\ rb # "fail" /\ dd = "failed" THEN {"cancelFailed"} ELSE {})
    \cup (IF dd = "done" /\ (cancel \/ halted \/ rb # "none") THEN {"doneUnclean"} ELSE {})
    \cup (IF dd = "cancelled" /\ ~cancel THEN {"cancelUnasked"} ELSE {})
    \cup (IF dd \in Terminal /\ ((rb = "fail" /\ dd # "failed") \/ (rb = "cancel" /\ dd # "cancelled")) THEN {"wrongTrigger"} ELSE {})
    \cup (IF dd \in {"failed","cancelled"} /\ comp /\ ~(rb # "none" /\ v) THEN {"debtAbandoned"} ELSE {})
    \cup (IF dd \in Terminal /\ rb # "none" /\ ~v THEN {"unproven"} ELSE {})
    \cup (IF p # NoW /\ ~v THEN {"badProofWrote"} ELSE {})
    \cup (IF dd \in Terminal /\ undoLeft > 0 THEN {"undoOwed"} ELSE {})

\* The settlement transaction. A stale claim is fenced out (the drive then probes); the facts are sampled here.
Settle(w) ==
    LET d == drv[w] IN
    /\ d.c # 0 /\ ~d.lost
    /\ IF IF SettleFence THEN d.c # tok \/ rcpt[d.c] # "open" ELSE rcpt[tok] # "open"
       THEN /\ drv' = [drv EXCEPT ![w].lost = TRUE]   \* ErrFencedOut: probe next
            /\ UNCHANGED <<row, facts, rcpt, busy, proofs, armedBy, bad, hist>>
       ELSE \E o \in (IF d.ff THEN {"fallback"} ELSE IF Honest THEN HonestOut(d) ELSE Outcomes), p \in Offers(d) :
              LET f  == IF OneTxn THEN Facts ELSE [Facts EXCEPT !.cancel = d.seen]
                  pr == Accepts(p, d)
                  o2 == IF d.pass = "cancel" /\ o = "poison" THEN "unavailable" ELSE o
                  r  == IF p # NoW /\ ~pr THEN "unknown" ELSE Decide(f, o2, pr)
              IN /\ o = "rolledback" \/ p = NoW
                 /\ (Honest /\ o = "rolledback") => Valid(p, d.c)
                 /\ CASE r = "redirect" /\ d.redirects >= 1 /\ RedirectOnce ->   \* a second redirect: fall back later
                         /\ drv' = [drv EXCEPT ![w].ff = TRUE]
                         /\ UNCHANGED <<row, facts, rcpt, busy, proofs, armedBy, bad, hist>>
                      [] r = "redirect" /\ (d.redirects = 0 \/ ~RedirectOnce) ->   \* one cancellation pass under the same claim
                         /\ drv' = [drv EXCEPT ![w] = [d EXCEPT !.pass = "cancel", !.redirects = d.redirects + 1]]
                         /\ UNCHANGED <<row, facts, rcpt, busy, proofs, armedBy, bad, hist>>
                      [] r = "unknown" ->
                         /\ drv' = [drv EXCEPT ![w] = Idle]
                         /\ UNCHANGED <<row, facts, rcpt, busy, proofs, armedBy, bad, hist>>
                      [] OTHER ->
                         /\ rcpt' = [rcpt EXCEPT ![d.c] = IF r = "hold" THEN "left" ELSE r]
                         /\ st' = CASE r \in Terminal -> r [] r = "requeued" -> "pending" [] OTHER -> "claimed"
                         /\ held' = (r = "parked" \/ (r = "hold" /\ HoldFrees))
                         /\ lapsed' = IF r = "hold" THEN FALSE ELSE lapsed
                         /\ attempts' = IF r = "parked" THEN 0 ELSE attempts
                         /\ drv' = [drv EXCEPT ![w] = Idle]
                         /\ UNCHANGED <<tok, cancel, facts, busy, proofs, armedBy>>
                         /\ bad' = bad \cup Judge(r, d.c, p) \cup (IF WroteRight(r, d.c) THEN {} ELSE {"badWrite"})
                         /\ hist' = hist \cup (IF r = "hold" /\ o = "retry" /\ comp /\ ~fin /\ ~cancel /\ rb = "none" THEN {"retryHold"} ELSE {})
                                         \cup (IF r \in Terminal /\ "heldReclaimed" \in hist THEN {"heldSettled"} ELSE {})
                                         \cup (IF r = "cancelled" /\ d.redirects = 1 /\ ~d.seen /\ jnl THEN {"redirectCancelled"} ELSE {})
                                         \cup (IF r = "left" /\ o = "shutdown" /\ comp /\ ~cancel THEN {"shutdownDebt"} ELSE {})
                                         \cup (IF r = "cancelled" /\ d.pass = "cancel" /\ d.redirects = 0 /\ Valid(p, d.c)
                                                  /\ "cancelWhileLeft" \in hist THEN {"cancelRecovered"} ELSE {})
                                         \cup (IF r = "cancelled" /\ "takeoverUndo" \in hist /\ "cancelAfterDebt" \in hist
                                                  THEN {"takeoverSettled"} ELSE {})

\* After a loss: Superseded only on the drive's own superseded receipt; current or unreadable is Unknown.
Probe(w) ==
    LET d == drv[w]
        r == IF OwnReceipt THEN (IF rcpt[d.c] = "superseded" THEN "superseded" ELSE "unknown")
             ELSE (IF st \in Terminal THEN st ELSE "unknown")
    IN
    /\ d.c # 0 /\ d.lost
    /\ bad' = bad \cup (IF r \notin {"unknown", rcpt[d.c]} THEN {"foreignReport"} ELSE {})
    /\ hist' = hist \cup (IF r = "superseded" THEN {"superseded"} ELSE {})
    /\ drv' = [drv EXCEPT ![w] = Idle]
    /\ UNCHANGED <<row, facts, rcpt, busy, proofs, armedBy>>

Next ==
    \/ Lapse \/ Cancel \/ Slot
    \/ \E w \in Workers : \/ Claim(w) \/ Forward(w) \/ Arm(w) \/ UndoStep(w) \/ ProveSave(w) \/ ProveConfirm(w)
                          \/ Unverify(w) \/ Settle(w) \/ Probe(w)
    \/ UNCHANGED vars   \* bounded runs end

Spec == Init /\ [][Next]_vars

------------------------------------------------------------------------------
(* SAFETY — flags each settlement, write and report computes from what it sampled and wrote.               *)

\* A committed cancellation request before the settlement beats success, park and retry (no halt or rollback).
CancelBeatsSuccess == "cancelLost" \notin bad
\* A committed halt is final: never Cancelled.
HaltBeatsLateCancel == "haltCancelled" \notin bad
\* Each terminal disposition has its cause: a requested cancellation never ends Failed unless halted or rolled back
\* after a failure; Done only for a clean run; Cancelled only on request; a rollback ends as its trigger says.
TerminalCause == bad \cap {"cancelFailed","doneUnclean","cancelUnasked","wrongTrigger"} = {}
\* Compensable work is never dropped: Failed or Cancelled with it only after this claim's valid rollback proof.
NoAbandonWithDebt == "debtAbandoned" \notin bad
\* A run rolling back settles terminally only with a valid proof; a mismatched proof writes nothing.
RollbackSettlesOnlyWithProof == bad \cap {"unproven","badProofWrote"} = {}
\* No terminal settlement with an undo outstanding.
NoTerminalWithRollbackOutstanding == "undoOwed" \notin bad
\* The row and receipt a settlement writes match its disposition; other receipts are untouched.
SettlementWritesMatch == "badWrite" \notin bad
\* Only the current claim writes the journal.
NoStaleWriter == "stale" \notin bad
\* No forward work after the rollback marker.
NoForwardAfterMarker == "fwdAfterMarker" \notin bad
\* A probe reports only its own receipt: Superseded on its own superseded receipt, else Unknown.
ReportIsOwnTransition == "foreignReport" \notin bad
\* A held row occupies no running slot; reclaiming one respects the cap.
CapRespected == ~(busy /\ SlotTaken)
\* At most one redirect per claim. Entry may itself be cancellation-only.
AtMostOneRedirect == \A w \in Workers : drv[w].redirects <= 1

=============================================================================
