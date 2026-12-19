----------------------------- MODULE M26NodeRetry -----------------------------
(***************************************************************************)
(* M26 R4c. One single-process direct drive at a time, independent siblings. *)
(* durable_drive.go: reconciliation is the only drive entry. The coordinator *)
(* waits for a FULL confirmation before admitting the worker. A crash loses *)
(* the handle and workers, never the committed reservation. A late host      *)
(* request waits for the next drive unless a live stop supersedes it.        *)
(* durable_time.go: ticks observe ALL rows. In-drive eligibility uses only   *)
(* the fixed monotonic deadline. A rebase preserves the cached minimum.     *)
(* attempt_resolution.go: one key per blocking number. An arbitrary lost   *)
(* reply can be replayed after application, supersession or retirement.     *)
(* attempt_ledger_write.go: each action touching st commits with nst, wait, *)
(* the applicable history entry and request disposition.                    *)
(* See README for the projections, fairness assumptions and control matrix. *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS Nodes, Hard, Budget, D, WMax, MMax, MaxJumps, Forward,
          ResetOnRecovery, InvokeBeforeConfirm, SplitOutcome, NoRebase, ExtendBound,
          InterruptAsFailed, NoSupersede, AnyOrder, DoubleClose, EarlyRetire,
          ReserveAfterStop, EarlyRetry, RepeatRebase, Reapply

ASSUME Nodes \subseteq 1..3 /\ Hard \subseteq Nodes /\ Budget \in 1..3 /\ D \in 1..3

None == 0  \* monotonic deadlines are stored as value + 1
Numbers == 1..Budget
Min(a, b) == IF a < b THEN a ELSE b
States == {"never","open","deferred","succeeded","failed","exhausted","blocking","retained","resolved","closed"}

VARIABLES
    st, used, dec, nxt, reb,       \* ledger summary, reb counts Rebased events for the current number
    nst, wait,                     \* committed journal including the engine retry wait
    req, appliedCount, replay,     \* durable request, Resolved event count, reply observed on a replay
    halted, retired, driving, fl,   \* stop, retirement, coordinator and worker phases
    wall, mono, jumps, leap,       \* a forward jump need not advance mono
    bound, limit,                  \* handle deadline and independent first observation + remaining
    inv, invCount, resvd, conf,    \* invocation history, committed reservation count, confirmed numbers
    closes, lastClose, trail,      \* closing counts, last kind, witness milestones
    badApply, missedRepair, second \* transition checks and ordered witness

journal == <<st, used, dec, nxt, reb, nst, wait>>
host == <<req, appliedCount, replay>>
run == <<halted, retired, driving, fl>>
clocks == <<wall, mono, jumps, leap>>
cache == <<bound, limit>>
history == <<inv, invCount, resvd, conf, closes, lastClose, trail>>
checks == <<badApply, missedRepair, second>>
vars == <<journal, host, run, clocks, cache, history, checks>>

Init ==
    /\ st = [n \in Nodes |-> "never"] /\ used = [n \in Nodes |-> 0]
    /\ dec = [n \in Nodes |-> 0] /\ nxt = dec /\ reb = dec
    /\ nst = [n \in Nodes |-> "pending"] /\ wait = dec
    /\ req = [n \in Nodes |-> "none"] /\ appliedCount = dec /\ replay = req
    /\ halted = FALSE /\ retired = FALSE /\ driving = FALSE /\ fl = [n \in Nodes |-> "idle"]
    /\ wall = 0 /\ mono = 0 /\ jumps = 0 /\ leap = FALSE
    /\ bound = dec /\ limit = dec
    /\ inv = [n \in Nodes |-> {}] /\ invCount = dec /\ resvd = dec /\ conf = inv
    /\ closes = [n \in Nodes |-> [k \in Numbers |-> 0]] /\ lastClose = req /\ trail = req
    /\ badApply = FALSE /\ missedRepair = FALSE /\ second = FALSE

TypeOK ==
    /\ \A n \in Nodes :
        /\ st[n] \in States /\ used[n] \in 0..Budget
        /\ req[n] \in {"none","pending","applied","superseded"}
        /\ fl[n] \in {"idle","committed","confirmed","admitted","invoked","effect"}
        /\ nst[n] \in {"pending","waiting","completed","failed","skipped"}
        /\ bound[n] \in 0..(MMax+D+1) /\ limit[n] \in 0..(MMax+D+1)
    /\ halted \in BOOLEAN /\ retired \in BOOLEAN /\ driving \in BOOLEAN
    /\ wall \in 0..WMax /\ mono \in 0..MMax /\ jumps \in 0..MaxJumps

Quiet == \A n \in Nodes : fl[n] = "idle"
Pending == {n \in Nodes : req[n] = "pending"}
Due(n) == bound[n] # None /\ mono + 1 >= bound[n]
Suspect(n) == wall < dec[n] \/ nxt[n] > wall + D
Sample(n) == mono + 1 + (IF wall >= nxt[n] THEN 0 ELSE Min(D, nxt[n] - wall))
Note(n) == IF bound[n] = None \/ ExtendBound THEN Sample(n) ELSE Min(bound[n], Sample(n))
FirstLimit(n) == IF limit[n] # None THEN limit[n]
                 ELSE mono + 1 + (IF wall <= dec[n] THEN D ELSE IF wall < nxt[n] THEN nxt[n]-wall ELSE 0)

\* Stop cleanup. Only the result's own row and the siblings affected by
\* a stop change. Never + skipped abstracts the inert unlaunched siblings.
StopSt(s) == [n \in Nodes |-> CASE s[n] = "deferred" -> "closed" [] s[n] = "blocking" -> "retained" [] OTHER -> s[n]]
StopReq(s) == [n \in Nodes |-> IF n \in Pending /\ s[n] = "retained" /\ ~NoSupersede THEN "superseded" ELSE req[n]]
StatusOf(s) == CASE s = "succeeded" -> "completed"
                 [] s \in {"failed","exhausted","resolved"} -> "failed"
                 [] s = "deferred" -> "waiting"
                 [] s = "closed" -> "skipped"
                 [] OTHER -> "pending"
Status(s, stop) == IF s = "never" /\ stop THEN "skipped" ELSE StatusOf(s)

\* Reserve is the durable commit, not receipt of its acknowledgement.
Reserve(n) ==
    /\ driving /\ (~halted \/ ReserveAfterStop) /\ ~retired /\ fl[n] = "idle" /\ used[n] < Budget
    /\ st[n] = "never" \/ (st[n] = "deferred" /\ (Due(n) \/ EarlyRetry))
    /\ st' = [st EXCEPT ![n] = "open"] /\ used' = [used EXCEPT ![n] = @ + 1]
    /\ resvd' = [resvd EXCEPT ![n] = @ + 1]
    /\ nst' = [nst EXCEPT ![n] = "pending"] /\ wait' = [wait EXCEPT ![n] = 0]
    /\ fl' = [fl EXCEPT ![n] = "committed"]
    /\ bound' = [bound EXCEPT ![n] = None] /\ limit' = [limit EXCEPT ![n] = None]
    /\ dec' = [dec EXCEPT ![n] = 0] /\ nxt' = [nxt EXCEPT ![n] = 0] /\ reb' = [reb EXCEPT ![n] = 0]
    /\ UNCHANGED <<host, halted, retired, driving, clocks, inv, invCount, conf, closes, lastClose, trail, checks>>

\* The coordinator is synchronous while awaiting the reservation response.
Free == \A n \in Nodes : fl[n] # "committed"
Worker(n) ==
    /\ fl[n] \in {"committed","confirmed","admitted","invoked"}
    /\ LET phase == CASE fl[n] = "committed" -> IF InvokeBeforeConfirm THEN "invoked" ELSE "confirmed"
                      [] fl[n] = "confirmed" -> "admitted"
                      [] fl[n] = "admitted" -> "invoked"
                      [] OTHER -> "effect"
       IN /\ phase = "admitted" => ~halted
          /\ fl' = [fl EXCEPT ![n] = phase]
          /\ conf' = IF phase = "confirmed" THEN [conf EXCEPT ![n] = @ \cup {used[n]}] ELSE conf
          /\ inv' = IF phase = "invoked" THEN [inv EXCEPT ![n] = @ \cup {used[n]}] ELSE inv
          /\ invCount' = IF phase = "invoked" THEN [invCount EXCEPT ![n] = @ + 1] ELSE invCount
    /\ UNCHANGED <<journal, host, halted, retired, driving, clocks, cache, resvd, closes, lastClose, trail, checks>>

\* acceptDurable. A halted worker can be interrupted before admission or
\* drain after admission. The last retryable failure is always Exhausted.
Outcome(n) ==
    /\ fl[n] \in {"confirmed","admitted","invoked","effect"}
    /\ \E r \in {"ok","retry","fail","interrupted"} :
         /\ r # "interrupted" => fl[n] \in {"invoked","effect"}
         /\ LET s1 == CASE r = "ok" -> "succeeded"
                        [] r = "interrupted" -> IF InterruptAsFailed THEN "failed"
                                                ELSE IF halted THEN "retained"
                                                ELSE IF used[n] = Budget THEN "blocking" ELSE "deferred"
                        [] r = "retry" -> IF used[n] = Budget THEN "exhausted"
                                          ELSE IF halted THEN "failed" ELSE "deferred"
                        [] r = "fail" -> "failed"
                stop == halted \/ (s1 \in {"failed","exhausted"} /\ n \in Hard)
                s2 == [st EXCEPT ![n] = s1]
                s3 == IF stop THEN StopSt(s2) ELSE s2
            IN /\ st' = s3 /\ halted' = stop
               /\ req' = IF stop THEN StopReq(s3) ELSE req
               /\ dec' = [m \in Nodes |-> IF s3[m] # "deferred" THEN 0 ELSE IF m = n THEN wall ELSE dec[m]]
               /\ nxt' = [m \in Nodes |-> IF s3[m] # "deferred" THEN 0 ELSE IF m = n THEN wall+D ELSE nxt[m]]
               /\ reb' = [m \in Nodes |-> IF s3[m] # "deferred" THEN 0 ELSE reb[m]]
               /\ bound' = [m \in Nodes |-> IF s3[m] # "deferred" THEN None ELSE IF m = n THEN mono+D+1 ELSE bound[m]]
               /\ limit' = [m \in Nodes |-> IF s3[m] # "deferred" THEN None ELSE IF m = n THEN mono+D+1 ELSE limit[m]]
               /\ closes' = [closes EXCEPT ![n][used[n]] = @ + 1]
               /\ lastClose' = [lastClose EXCEPT ![n] = r]
               /\ trail' = IF used[n] = 1 THEN [trail EXCEPT ![n] = r] ELSE trail
               /\ nst' = [m \in Nodes |-> IF m = n /\ SplitOutcome THEN nst[m] ELSE Status(s3[m], stop)]
               /\ wait' = nxt'
               /\ fl' = [fl EXCEPT ![n] = "idle"]
    /\ UNCHANGED <<used, appliedCount, replay, retired, driving, clocks, inv, invCount, conf, resvd, checks>>

Crash ==
    /\ driving \/ \E n \in Nodes : bound[n] # None
    /\ driving' = FALSE /\ fl' = [n \in Nodes |-> "idle"]
    /\ bound' = [n \in Nodes |-> None] /\ limit' = bound'
    /\ trail' = [n \in Nodes |-> IF fl[n] = "effect" THEN "lostEffect"
                                   ELSE IF fl[n] = "committed" THEN "lostAck" ELSE trail[n]]
    /\ second' = FALSE
    /\ UNCHANGED <<journal, host, halted, retired, clocks, inv, invCount, resvd, conf, closes, lastClose, badApply, missedRepair>>

\* A maintenance-only drive can yield immediately. A subsequent drive has
\* to re-enter even if no ledger changes were needed.
Yield ==
    /\ driving /\ Quiet /\ driving' = FALSE
    /\ UNCHANGED <<journal, host, halted, retired, fl, clocks, cache, history, checks>>

\* Entry samples all deferrals. The common wall sample abstracts a stable
\* entry through the recheck. An already due row never needs repair.
Reconcile ==
    /\ ~driving /\ ~retired /\ driving' = TRUE
    /\ LET cand(n) == n \in Pending /\ st[n] = "blocking" /\ ~halted
           afterHard(n) == \E m \in Hard : m < n /\ cand(m)
           applied == {n \in Nodes : cand(n) /\ (AnyOrder \/ ~afterHard(n))}
           stopping == halted \/ (applied \cap Hard # {})
           s1 == [n \in Nodes |->
                   IF n \in applied THEN "resolved"
                   ELSE IF st[n] # "open" THEN st[n]
                   ELSE IF InterruptAsFailed THEN "failed"
                   ELSE IF stopping THEN "retained"
                   ELSE IF used[n] < Budget THEN "deferred" ELSE "blocking"]
           s2 == IF stopping THEN StopSt(s1) ELSE s1
           newDefer(n) == st[n] = "open" /\ s2[n] = "deferred"
           needs(n) == st[n] = "deferred" /\ s2[n] = "deferred" /\ Suspect(n) /\ ~Due(n)
           rebase(n) == needs(n) /\ (reb[n] = 0 \/ RepeatRebase) /\ ~NoRebase
       IN /\ st' = s2
          /\ req' = [n \in Nodes |-> IF n \in applied THEN "applied" ELSE StopReq(s2)[n]]
          /\ appliedCount' = [n \in Nodes |-> IF n \in applied THEN appliedCount[n] + 1 ELSE appliedCount[n]]
          /\ halted' = stopping
          /\ badApply' = (badApply \/ \E n \in Nodes : req[n] # "applied" /\ req'[n] = "applied" /\
                         (halted \/ \E m \in Pending \cap Hard : m < n))
          /\ dec' = [n \in Nodes |-> IF s2[n] # "deferred" THEN 0
                                       ELSE IF newDefer(n) \/ rebase(n) THEN wall ELSE dec[n]]
          /\ nxt' = [n \in Nodes |-> IF s2[n] # "deferred" THEN 0
                                       ELSE IF newDefer(n) \/ rebase(n) THEN wall+D ELSE nxt[n]]
          /\ reb' = [n \in Nodes |-> IF s2[n] # "deferred" THEN 0 ELSE IF rebase(n) THEN reb[n]+1 ELSE reb[n]]
          /\ missedRepair' = (missedRepair \/ \E n \in Nodes :
                 st[n] = "deferred" /\ s2[n] = "deferred" /\ reb[n] = 0 /\ ~Due(n) /\ nxt'[n] > wall+D)
          /\ second' = (second \/ \E n \in Nodes : needs(n) /\ reb[n] = 1)
          /\ nst' = [n \in Nodes |-> Status(s2[n], stopping)] /\ wait' = nxt'
          /\ closes' = [n \in Nodes |-> IF st[n] = "open" THEN [closes[n] EXCEPT ![used[n]] = @ + 1] ELSE closes[n]]
          /\ lastClose' = [n \in Nodes |-> IF st[n] = "open" THEN "interrupted" ELSE lastClose[n]]
          /\ trail' = [n \in Nodes |-> IF rebase(n) THEN "rebased" ELSE trail[n]]
          /\ bound' = [n \in Nodes |-> IF s2[n] # "deferred" THEN None
                                        ELSE IF newDefer(n) THEN mono+D+1 ELSE Note(n)]
          /\ limit' = [n \in Nodes |-> IF s2[n] # "deferred" THEN None
                                        ELSE IF newDefer(n) THEN mono+D+1 ELSE FirstLimit(n)]
    /\ UNCHANGED <<used, replay, retired, clocks, fl, inv, invCount, resvd, conf>>

Observe ==
    /\ ~driving /\ ~retired
    /\ bound' = [n \in Nodes |-> IF st[n] = "deferred" THEN Note(n) ELSE None]
    /\ limit' = [n \in Nodes |-> IF st[n] = "deferred" THEN FirstLimit(n) ELSE None]
    /\ bound' # bound
    /\ UNCHANGED <<journal, host, run, clocks, history, checks>>

\* Model every initial request as having a lost reply. Replay reads the
\* disposition, including after retirement. No second application is needed.
Request(n) ==
    /\ st[n] = "blocking" /\ req[n] = "none" /\ ~retired
    /\ req' = [req EXCEPT ![n] = "pending"]
    /\ UNCHANGED <<journal, appliedCount, replay, run, clocks, cache, history, checks>>

Replay(n) ==
    /\ req[n] # "none" /\ replay[n] # req[n]
    /\ replay' = [replay EXCEPT ![n] = req[n]]
    /\ appliedCount' = IF Reapply /\ req[n] = "applied" THEN [appliedCount EXCEPT ![n] = @ + 1] ELSE appliedCount
    /\ UNCHANGED <<journal, req, run, clocks, cache, history, checks>>

Retire ==
    /\ driving /\ Quiet /\ ~retired
    /\ EarlyRetire \/ (\A n \in Nodes : st[n] \notin {"open","deferred","blocking"} /\ req[n] # "pending")
    /\ \A n \in Nodes : st[n] = "never" => halted
    /\ retired' = TRUE /\ driving' = FALSE
    /\ UNCHANGED <<journal, host, halted, fl, clocks, cache, history, checks>>

ForgetBudget(n) ==
    /\ ResetOnRecovery /\ ~driving /\ st[n] = "deferred" /\ used[n] > 0
    /\ used' = [used EXCEPT ![n] = 0]
    /\ UNCHANGED <<st, dec, nxt, reb, nst, wait, host, run, clocks, cache, history, checks>>

Duplicate(n) ==
    /\ DoubleClose /\ used[n] > 0 /\ closes[n][used[n]] = 1
    /\ closes' = [closes EXCEPT ![n][used[n]] = @ + 1]
    /\ UNCHANGED <<journal, host, run, clocks, cache, inv, invCount, resvd, conf, lastClose, trail, checks>>

\* Monotonic time advances with or without a wall step. One independent
\* forward jump can accelerate the NEXT entry, never an in-drive deadline.
Step ==
    /\ mono < MMax /\ mono' = mono + 1 /\ wall' \in wall..Min(WMax,wall+1)
    /\ UNCHANGED <<journal, host, run, jumps, leap, cache, history, checks>>

JumpBack ==
    /\ jumps < MaxJumps /\ wall > 0
    /\ wall' \in 0..(wall-1) /\ jumps' = jumps + 1
    /\ UNCHANGED <<journal, host, run, mono, leap, cache, history, checks>>

JumpAhead ==
    /\ Forward /\ ~leap /\ wall < WMax
    /\ wall' \in (wall+1)..WMax /\ leap' = TRUE
    /\ UNCHANGED <<journal, host, run, mono, jumps, cache, history, checks>>

Work(n) == (Free /\ (Reserve(n) \/ Outcome(n))) \/ Worker(n)

Next ==
    \/ \E n \in Nodes : Work(n) \/ Request(n) \/ Replay(n) \/ ForgetBudget(n) \/ Duplicate(n)
    \/ Crash \/ Reconcile \/ Yield \/ Observe \/ Retire \/ Step \/ JumpBack \/ JumpAhead

Spec == Init /\ [][Next]_vars

WithinBudget == \A n \in Nodes : invCount[n] <= Budget /\ invCount[n] = Cardinality(inv[n])
ReservationHistory == \A n \in Nodes : resvd[n] = used[n] /\ resvd[n] <= Budget
InvokedOnlyReserved == \A n \in Nodes : inv[n] \subseteq conf[n] /\ conf[n] \subseteq 1..resvd[n]
OneOutcomePerNumber == \A n \in Nodes : \A k \in Numbers : closes[n][k] <= 1

\* Committed rows agree even with a sibling running. An open number has
\* no closing outcome. Every other reserved number has exactly one.
AtomicHistory ==
    \A n \in Nodes :
        /\ nst[n] = Status(st[n], halted)
        /\ wait[n] = (IF st[n] = "deferred" THEN nxt[n] ELSE 0)
        /\ \A k \in Numbers :
              closes[n][k] = (IF k <= resvd[n] /\ ~(k = resvd[n] /\ st[n] = "open") THEN 1 ELSE 0)

NoFailureFromInterruption ==
    /\ \A n \in Nodes : st[n] \in {"failed","exhausted"} => lastClose[n] \in {"fail","retry"}
    /\ halted => \E n \in Hard : st[n] \in {"failed","exhausted","resolved"}

StoredDelayBound ==
    /\ ~missedRepair
    /\ \A n \in Nodes : st[n] = "deferred" => nxt[n] = dec[n]+D /\ reb[n] <= 1

BoundedEligibility ==
    \A n \in Nodes : st[n] = "deferred" /\ limit[n] # None =>
        bound[n] # None /\ bound[n] <= limit[n] /\ (mono+1 >= limit[n] => Due(n))

\* In the forward-only fixture each D spent buys one more reservation.
\* The whole wall jump can supply at most one extra, regardless of size.
NoBurst == Forward => \A n \in Nodes : resvd[n]*D <= mono + D + (IF leap THEN D ELSE 0)
RequestOnlyWhileBlocking == \A n \in Pending : st[n] = "blocking"
ResolutionOnce == \A n \in Nodes : appliedCount[n] = (IF req[n] = "applied" THEN 1 ELSE 0)
StopBeatsResolution == ~badApply
NoRetireWithObligations == retired => Quiet /\ Pending = {} /\ \A n \in Nodes : st[n] \notin {"open","deferred","blocking"}
StopCleanup == halted => Pending = {} /\ \A n \in Nodes : st[n] \notin {"deferred","blocking"}

\* Check transitions, allowing an already admitted sibling to drain.
NoAdmissionAfterStop == [][halted => \A n \in Nodes : fl[n] # "confirmed" \/ fl'[n] # "admitted"]_vars
NoReserveAfterStop == [][halted => UNCHANGED resvd]_vars
NoEarlyRetry == [][\A n \in Nodes : (st[n] = "deferred" /\ st'[n] = "open") =>
                    bound[n] # None /\ mono + 1 >= bound[n]]_vars
DeadlineStable == [][\A n \in Nodes : (st[n] = "deferred" /\ st'[n] = "deferred" /\ bound[n] # None /\ bound'[n] # None)
                    => bound'[n] <= bound[n]]_vars

\* Single-node, two-attempt fixtures for causally ordered time witnesses.
NotRetryThenSucceed == ~\E n \in Nodes : st[n] = "succeeded" /\ used[n] = 2 /\ trail[n] = "retry"
NotInterruptThenSucceed == ~\E n \in Nodes : st[n] = "succeeded" /\ used[n] = 2 /\ trail[n] = "lostEffect"
NotLostConfirm == ~(st[1] = "blocking" /\ trail[1] = "lostAck" /\ invCount[1] = 0)
NotResolved == ~\E n \in Nodes : req[n] = "applied"
NotSuperseded == ~\E n \in Nodes : req[n] = "superseded"
NotRebasedThenSucceed == ~(st[1] = "succeeded" /\ used[1] = 2 /\ trail[1] = "rebased")
NotSecondRegressionDue == [][~(second /\ st[1] = "deferred" /\ reb[1] = 1 /\ wall < dec[1] /\
                                 Due(1) /\ st'[1] = "open")]_vars
NotRetiredAfterStop == ~(retired /\ halted)
NotLostAckReplay == [][~(retired /\ replay[1] = "none" /\ replay'[1] = "applied" /\ appliedCount'[1] = 1)]_vars
NotDrain == [][~(halted /\ st[2] = "open" /\ st'[2] = "exhausted")]_vars
NotForwardDue == ~(leap /\ mono = 0 /\ st[1] = "open" /\ used[1] = 2)
NotHiddenSuspect == [][~(st[1] = "deferred" /\ st[2] = "deferred" /\ nxt[1] < nxt[2] /\
                           ~Suspect(1) /\ Suspect(2) /\ reb[2] = 0 /\ reb'[2] = 1)]_vars
NotTwoSuspects == [][~(\A n \in Nodes : st[n] = "deferred" /\ Suspect(n) /\ reb[n] = 0 /\ reb'[n] = 1)]_vars

\* A fair fault-free suffix from two crashed deferrals with a frozen,
\* regressed wall clock. Both exhausted or interrupted final attempts
\* settle or block. Hold the drive through dispatch, with a slot for each.
Recovery ==
    /\ st = [n \in Nodes |-> "deferred"] /\ used = [n \in Nodes |-> 1]
    /\ dec = used /\ nxt = [n \in Nodes |-> 1+D] /\ reb = [n \in Nodes |-> 0]
    /\ nst = [n \in Nodes |-> "waiting"] /\ wait = nxt
    /\ req = [n \in Nodes |-> "none"] /\ appliedCount = reb /\ replay = req
    /\ halted = FALSE /\ retired = FALSE /\ driving = FALSE /\ fl = [n \in Nodes |-> "idle"]
    /\ wall = 0 /\ mono = 0 /\ jumps = 0 /\ leap = FALSE
    /\ bound = reb /\ limit = reb
    /\ inv = [n \in Nodes |-> {1}] /\ invCount = used /\ resvd = used /\ conf = inv
    /\ closes = [n \in Nodes |-> [k \in Numbers |-> IF k = 1 THEN 1 ELSE 0]]
    /\ lastClose = [n \in Nodes |-> "retry"] /\ trail = lastClose
    /\ badApply = FALSE /\ missedRepair = FALSE /\ second = FALSE

FairStep == driving /\ Step
FairNext == Reconcile \/ FairStep \/ Observe \/ (\E n \in Nodes : Work(n))
FairSpec == Recovery /\ [][FairNext]_vars /\ WF_vars(Reconcile) /\ WF_vars(FairStep)
            /\ (\A n \in Nodes : WF_vars(Work(n)))
Settled == <>[](\A n \in Nodes : st[n] \notin {"open","deferred"})
=============================================================================
