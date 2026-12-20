------------------------ MODULE WorkQueueRetention ------------------------
(* A queue family and its keyed admission. Project the first (oversized)
   family to its index entry and bounded row probe. Scan races two pruners
   against invalidation. Replay explores ambiguous replies, prior claims
   and incremental GC. Recovery adds a second worker and a lapsed claim.
   Sweep models the next scan with a new watermark and larger budget. *)
EXTENDS WorkQueue
CONSTANTS Scenario, Fault
Scan == Scenario = "Scan"
Recovery == Scenario = "Recovery"
ReplayArm == Scenario = "Replay"
Sweep == Scenario = "Sweep"
Pruners == IF Scan THEN {1,2} ELSE {1}
Budget == 2
LargeCost == 3
SmallCost == 2
Empty == [pos |-> 0, cutoff |-> 0, watermark |-> 0, seq |-> 0, frozen |-> 0, stop |-> FALSE, charged |-> 0]
NoHistory == [t \in Tokens |-> "none"]
VARIABLE r
state == <<vars, r>>
RetInit ==
    /\ Init
    /\ \E source \in (IF Scan THEN {"first","bootstrap","priorUse"} ELSE {"first"}) :
        r = [source |-> source, enrolled |-> source = "first" \/ Fault = "Legacy",
             seq |-> 0, time |-> IF Sweep THEN 3 ELSE 0, minimum |-> 2, trusted |-> TRUE,
             terminal |-> IF Sweep THEN 3 ELSE 0, retainUntil |-> IF Sweep THEN 6 ELSE 2,
             again |-> FALSE, invalid |-> FALSE, staleScan |-> FALSE,
             block |-> "none", pages |-> [i \in Pruners |-> Empty],
             retiredBy |-> {}, large |-> TRUE, raced |-> FALSE,
             history |-> NoHistory, key |-> "created", replay |-> "none",
             lookup |-> NoHistory, readBack |-> FALSE, gc |-> FALSE,
             expired |-> FALSE, same |-> FALSE, retained |-> FALSE]

\* The initial pending row represents successful enqueue. Origin is
\* determined under the writer, including prior use with no surviving row.
\* Claims use the token abstraction from WorkQueue. Page one may run
\* between lapse and takeover, before any terminal proof exists.
BeforeExit ==
    /\ qstate \in {"pending","claimed"}
    /\ (RequestCancel \/ (\E p \in Procs : Claim(p))
        \/ ((ReplayArm \/ Recovery) /\ (LeaseLapse \/ (\E p \in Procs :
             Reclaim(p) \/ Terminalize(p,"parked",FALSE)))))
    /\ UNCHANGED r

\* ReclaimCancels records no terminal receipt and leaves an owner.
\* Publishing here can remove the queue record without a drain.
ScanCancel(p) ==
    /\ (ReplayArm \/ Recovery) /\ ReclaimCancels(p)
    /\ r' = [r EXCEPT !.seq = IF Fault = "Undrained" THEN 2 ELSE 0,
                      !.history = receipt']

\* This scan can only examine the oversized first row. The next
\* invocation takes a fresh watermark, potentially after takeover.
ScanDuringLapse ==
    /\ Recovery /\ qstate = "claimed" /\ leaseLapsed /\ leaseToken = 1
    /\ ~r.staleScan /\ r.seq = 0 /\ receipt[1] = "parked"
    /\ r' = [r EXCEPT !.staleScan = TRUE, !.pages[1].pos = 1,
                      !.pages[1].watermark = 1]
    /\ UNCHANGED vars

Restart ==
    /\ Recovery /\ r.staleScan /\ r.pages[1].watermark = 1
    /\ r.seq > r.pages[1].watermark
    /\ r' = [r EXCEPT !.pages[1] = Empty]
    /\ UNCHANGED vars

Exit(p, d, lost) ==
    /\ qstate = "claimed" /\ receipt[leaseToken] = "open"
    /\ d \in Terminal /\ (d = "cancelled" => cancel_requested)
    /\ Settle(p,d,lost)
    /\ leaseOwner' = (IF Fault = "Owner" THEN leaseOwner ELSE "none") /\ leaseLapsed' = FALSE
    /\ UNCHANGED <<leaseToken, procToken, cancel_requested, resumedAfterCancel>>
    /\ r' = [r EXCEPT !.seq = IF r.enrolled /\ (\A t \in Tokens : receipt'[t] # "superseded")
                              THEN 2 ELSE 0,
                      !.history = receipt']

\* One time unit represents a day. Only Sweep uses nonzero T. Trusted N
\* and cutoff freeze together for this sweep. The original two-day
\* promise includes the receipt window. A later floor can only increase.
Tick ==
    /\ r.seq > 0 /\ r.time < (IF Sweep THEN 7 ELSE 3)
    /\ r' = [r EXCEPT !.time = @ + 1]
    /\ UNCHANGED vars
Raise ==
    /\ r.seq > 0 /\ r.minimum = 2
    /\ ((Scan /\ r.retiredBy = {}) \/ (ReplayArm /\ r.retiredBy # {} /\ ~r.gc))
    /\ r' = [r EXCEPT !.minimum = 3]
    /\ UNCHANGED vars

\* Freeze C=min(FinishedBefore,N) and the upper sequence together.
\* The second sweep starts at the beginning with a raised row budget.
Limit == IF r.again THEN LargeCost ELSE Budget
PageOne(i) ==
    /\ r.seq > 0 /\ r.retiredBy = {} /\ r.pages[i].pos = 0
    /\ r.time >= (IF Scan THEN 1 ELSE 2)
    /\ LET fits == LargeCost <= Limit \/ Fault = "Budget" IN
       \E before \in (IF Sweep THEN {r.terminal, 8} ELSE {8}) :
       r' = [r EXCEPT !.pages[i].pos = 1, !.pages[i].frozen = r.time,
                      !.pages[i].cutoff = IF before < r.time THEN before ELSE r.time,
                      !.pages[i].watermark = r.seq,
                      !.large = ~fits,
                      !.pages[i].charged = IF fits THEN LargeCost ELSE 0]
    /\ UNCHANGED vars

Select(i) ==
    /\ r.pages[i].pos = 1 /\ r.seq > 1 /\ r.seq <= r.pages[i].watermark
    /\ r.retiredBy = {}
    /\ r' = [r EXCEPT !.pages[i].pos = 2, !.pages[i].seq = r.seq]
    /\ UNCHANGED vars

\* A late replacement proof can carry an earlier verified terminal time.
\* The previous absolute promise of day six survives even if the original
\* three-day duration applied to T=2 would now allow day five.
Invalidate ==
    /\ Sweep /\ r.seq = 2 /\ r.pages[1].pos = 2 /\ ~r.again
    /\ r' = [r EXCEPT !.seq = 0, !.invalid = TRUE]
    /\ UNCHANGED vars
Republish ==
    /\ Sweep /\ r.invalid
    /\ r' = [r EXCEPT !.seq = 3, !.invalid = FALSE, !.terminal = 2,
                      !.retainUntil = IF Fault = "Promise" THEN 5 ELSE r.retainUntil]
    /\ UNCHANGED vars
NewSweep ==
    /\ Sweep /\ ~r.again /\ r.pages[1].pos = 3 /\ r.seq = 3 /\ r.large
    /\ r.retiredBy = {}
    /\ r' = [r EXCEPT !.again = TRUE, !.pages[1] = Empty]
    /\ UNCHANGED vars

\* This is cancellation of a maintenance call AFTER selection. A
\* cancelled plan leaves no destructive progress. Queue cancellation
\* is independently driven through RequestCancel and Exit above.
CancelPage(i) ==
    /\ Scan /\ r.pages[i].pos = 2 /\ ~r.pages[i].stop
    /\ r' = [r EXCEPT !.pages[i].stop = TRUE]
    /\ UNCHANGED vars

\* Interference after the page read. The live external dependency is
\* checked in the writer, independent of the family index. A descendant
\* can also re-enter and publish a fresh proof above the watermark.
Interfere ==
    /\ Scan /\ r.retiredBy = {} /\ r.seq = 2 /\ r.block = "none"
    /\ \E i \in Pruners : r.pages[i].pos = 2
    /\ (\/ \E b \in {"delivery","pin","debt"} :
              r' = [r EXCEPT !.block = b]
        \/ r' = [r EXCEPT !.seq = 3]
        \/ r' = [r EXCEPT !.trusted = FALSE])
    /\ UNCHANGED vars

\* A late competing writer gets a benign miss, never another count.
Permit(i) ==
    LET page == r.pages[i] IN
       /\ (r.retiredBy = {} \/ Fault = "Twice")
       /\ (~page.stop \/ Fault = "Cancel")
       /\ (r.seq = page.seq \/ Fault = "Proof")
       /\ (r.block = "none" \/ (Fault = "Reference" /\ r.block = "delivery"))
       /\ (r.trusted \/ Fault = "Clock")
       /\ r.terminal < (IF Fault = "Widen" THEN r.time ELSE page.cutoff)
       /\ page.frozen >= r.retainUntil
       /\ page.frozen >= r.terminal + (IF Fault = "Window" THEN 2 ELSE r.minimum)
       /\ SmallCost <= Limit

\* Drop the live queue record and lease in one writer. The exact dispatch
\* receipts and keyed decision are independent of the live record.
Retire(i) ==
    /\ r.pages[i].pos = 2
    /\ IF Permit(i) THEN
          /\ qstate' = "removed" /\ leaseToken' = 0
          /\ UNCHANGED <<leaseOwner, procToken, leaseLapsed, terminalWriter,
                         everTerminal, cancel_requested, resumedAfterCancel, rep>>
          /\ receipt' = IF Fault = "LoseHistory" THEN NoHistory ELSE receipt
          /\ r' = [r EXCEPT !.pages[i].pos = 3, !.pages[i].charged = SmallCost,
                            !.retiredBy = @ \union {i}]
       ELSE
          /\ UNCHANGED vars
          /\ r' = [r EXCEPT !.pages[i].pos = 3,
                            !.raced = @ \/ (r.retiredBy # {} /\ ~r.pages[i].stop /\
                                r.pages[i].frozen >= r.minimum)]

SuspendGC ==
    /\ ReplayArm /\ r.retiredBy # {} /\ ~r.gc /\ r.trusted
    /\ r' = [r EXCEPT !.trusted = FALSE]
    /\ UNCHANGED vars

\* Expire a dependent at a time. Never forget the permanent refusal.
\* A raised store minimum is checked again by GC.
Expire ==
    /\ ReplayArm /\ r.retiredBy # {} /\ ~r.expired
    /\ (r.trusted \/ Fault = "ExpiryClock")
    /\ (r.time >= r.minimum \/ Fault = "EarlyGC")
    /\ UNCHANGED <<qstate, leaseOwner, leaseToken, procToken, leaseLapsed,
                   terminalWriter, everTerminal, cancel_requested, resumedAfterCancel, rep>>
    /\ IF receipt # NoHistory THEN
          /\ \E t \in Tokens : receipt[t] # "none" /\ receipt' = [receipt EXCEPT ![t] = "none"]
          /\ r' = [r EXCEPT !.gc = TRUE]
       ELSE
          /\ UNCHANGED receipt
          /\ r' = [r EXCEPT !.gc = TRUE, !.expired = TRUE, !.key = "none"]

\* Same request and fingerprint with a fresh proposed ID must still
\* return the OLD winner. A changed fingerprint remains a conflict.
\* After GC it is safe to create a different ID. Reuse stays refused.
Replay(same, fresh) ==
    /\ ReplayArm /\ r.retiredBy # {} /\ r.replay = "none"
    /\ LET observed == IF r.key # "none" /\ ~(Fault = "Replay" /\ same /\ fresh)
                       THEN IF same THEN r.key ELSE "conflict"
                       ELSE IF fresh THEN "new" ELSE "refused"
       IN r' = [r EXCEPT !.replay = observed,
                         !.same = same, !.retained = r.key # "none"]
    /\ UNCHANGED vars

ReadHistory ==
    /\ ReplayArm /\ r.retiredBy # {} /\ ~r.gc /\ ~r.readBack
    /\ r' = [r EXCEPT !.lookup = receipt, !.readBack = TRUE]
    /\ UNCHANGED vars

RetNext ==
    \/ BeforeExit \/ ScanDuringLapse \/ Restart
    \/ \E p \in Procs : ScanCancel(p)
    \/ Invalidate \/ Republish \/ NewSweep \/ SuspendGC
    \/ \E p \in Procs, d \in Terminal, lost \in (IF ReplayArm THEN BOOLEAN ELSE {FALSE}) : Exit(p,d,lost)
    \/ Tick \/ Raise \/ Interfere
    \/ \E i \in Pruners : PageOne(i) \/ Select(i) \/ CancelPage(i) \/ Retire(i)
    \/ Expire \/ ReadHistory
    \/ \E a,b \in BOOLEAN : Replay(a,b)
    \/ (qstate \in Terminal \union {"removed"} \/ leaseToken = MaxToken) /\ UNCHANGED state

RetSpec == RetInit /\ [][RetNext]_state

Gone == r.retiredBy # {}
Origin == Gone => r.source = "first"
Bounded == (r.large \/ r.again) /\ \A i \in Pruners : r.pages[i].charged <= Limit
\* The actual owner and terminal claim receipt survive as the oracle.
\* After GC history retains a ghost snapshot of the commit.
Released ==
    Gone => (leaseOwner = "none" /\ terminalWriter \in Tokens /\
             r.history[terminalWriter] \in Terminal /\
             (r.gc \/ receipt[terminalWriter] = r.history[terminalWriter]))
ReportBeforeGC == ~r.gc => ReportIsOwnTransition
OpenBeforeGC == ~r.gc => OnlyTheCurrentClaimIsOpen
Once == Cardinality(r.retiredBy) <= 1
CancelledPageSafe == \A i \in r.retiredBy : ~r.pages[i].stop
CurrentProof == \A i \in r.retiredBy : r.pages[i].seq = r.seq
NoLiveReferenceLost == Gone => r.block = "none"
TrustedOnly == (Scan /\ Gone) => r.trusted
GCTrusted == r.gc => r.trusted
CutoffKept == \A i \in r.retiredBy : r.terminal < r.pages[i].cutoff
PromiseKept == (Sweep /\ Gone) => r.pages[1].frozen >= 6
WindowKept == \A i \in r.retiredBy : r.pages[i].frozen >= 2
FloorKept == (Scan /\ Gone) => \A i \in r.retiredBy : r.pages[i].frozen >= r.minimum
GCAllowed == r.gc => r.time >= r.minimum
ReceiptHistory == (Gone /\ ~r.gc => receipt = r.history) /\ (r.readBack => r.lookup = r.history)
ReplayStable == r.retained => r.replay = (IF r.same THEN "created" ELSE "conflict")

NotReconsidered == ~(r.again /\ ~r.large /\ r.pages[1].charged = LargeCost)
NotRediscovered == ~(r.again /\ Gone /\ r.pages[1].seq = 3 /\ r.pages[1].watermark = 3)
NotReclaimed ==
    ~(Recovery /\ r.staleScan /\ Gone /\ terminalWriter = 2 /\
      (\E p \in Procs : procToken[p] = 1) /\ r.history[1] = "parked")
NotRetired == ~(Gone /\ cancel_requested /\ r.history[terminalWriter] = "cancelled")
NotProgress == ~(Gone /\ r.large /\ r.pages[1].pos = 3 /\ 1 \in r.retiredBy)
NotRace == ~(Gone /\ r.raced /\ Cardinality(r.retiredBy) = 1)
NotReplay == ~(r.replay = "created" /\ r.readBack /\ ~r.gc /\
               r.lookup[1] = "parked" /\ r.lookup[2] = "done" /\
               (\E p \in Procs : rep[p].d = "unknown" /\ rep[p].t = 2))
NotExpired == ~(r.expired /\ receipt = NoHistory /\ r.replay = "refused")
=============================================================================
