---------------------------- MODULE M26RetryQueue ----------------------------
(* M26 R4d. The queue boundary of one retry-enabled top-level run. A single
   representative ledger node can reserve twice. A second worker may take
   the same slot after lapse. A competing run may take a slot freed by park.
   Clock and Fair start at committed parks and project away the worker body.
   See README for the projections, mutation controls and fairness premises. *)
EXTENDS Naturals, Sequences

CONSTANTS Mode, Break, Goal
ASSUME Mode \in {"Drive","Resolution","Legacy","Clock","Mixed","Fair"}

Workers == {1,2}
D == 2
NoTime == 20  \* larger than every reachable wall or monotonic value
Min(x,y) == IF x < y THEN x ELSE y
Other(w) == 3-w
Timing == Mode \in {"Clock","Mixed","Fair"}
Mixed == Mode = "Mixed"
MaxClaims == IF Mode = "Drive" THEN 3 ELSE 2

VARIABLES s, stepNo
vars == <<s,stepNo>>
q == s.q
a == s.a
t == s.t

(* Witness configurations restrict Next to an exact prefix of the ordinary
   transition graph. No extra actions, skipped events or out-of-order flags.
   Positive and mutation runs allow every label and keep stepNo at zero. *)
Started == <<"reserve","confirm">>
Called == Started \o <<"admit","invoke">>
Retry == Called \o <<"retry">>
Parked == Retry \o <<"park">>
Route ==
    CASE Goal = "LateRequest" -> <<"recover","request","park","take","resolve","finish">>
      [] Goal = "ParkRequest" -> <<"recover","park","request","take","resolve","finish">>
      [] Goal = "CancelRequest" -> <<"recover","request","park","cancel","take","cleanup","finish">>
      [] Goal = "Handoff" -> Parked \o <<"due","take","back","enter","reserve">>
      [] Goal = "OldToken" -> Parked \o <<"reject">>
      [] Goal = "Takeover" -> Started \o <<"expire","take","reject","recover">>
      [] Goal = "CrashBeforePark" -> Retry \o <<"crash","expire","take","enter","park">>
      [] Goal = "Capacity" -> Parked \o <<"compete","cancel","blocked","free","take","cleanup">>
      [] Goal = "Hold" -> Started \o <<"fault","hold","compete","expire","blocked","free","take","recover">>
      [] Goal = "Legacy" -> <<"legacy","expire","take">>
      [] Goal = "Drain" -> Called \o <<"cancel","success","cleanup","finish">>
      [] Goal = "Refusal" -> Started \o <<"cancel","abandon","finish">>
      [] Goal = "SecondReversal" -> <<"back","observeB","repair","tick","back","observeB","tick","take">>
      [] Goal = "Remaining" -> <<"observeB","back","tick","take">>
      [] Goal = "Frozen" -> <<"observeB","tick","tick","take">>
      [] Goal = "Poll" -> <<"observeB","back","tick","take">>
      [] Goal = "Fair" -> <<"compete","peer","target","peer","tick","tick","blocked","free","take">>
      [] OTHER -> <<>>

Move(label,post) ==
    /\ IF Goal = "None" THEN UNCHANGED stepNo
       ELSE /\ stepNo < Len(Route)
            /\ Route[stepNo+1] = label
            /\ stepNo' = stepNo+1
    /\ s' = post

(* q.seq is the independent receipt sequence. Rows retain the previous
   disposition on park or hold. Only an open receipt becomes superseded. *)
InitialQueue ==
    [place |-> IF Timing THEN "timed" ELSE "slot",
     owner |-> IF Timing THEN 0 ELSE 1, token |-> 1, seq |-> 1,
     expired |-> Timing, tries |-> IF Timing THEN 0 ELSE 1,
     receipt |-> [i \in 1..MaxClaims |-> IF i # 1 THEN "unused"
                   ELSE IF Timing THEN "parked" ELSE "open"],
     cancelled |-> FALSE, retired |-> FALSE]
InitialAttempt ==
    [st |-> IF Timing THEN "deferred" ELSE "never", used |-> IF Timing THEN 1 ELSE 0,
     closed |-> IF Timing THEN 1 ELSE 0, request |-> "none", stopped |-> FALSE]
EmptyBounds == [w \in Workers |-> NoTime]
Delay ==
    [dec |-> 3, next |-> 3+D, wait |-> 3+D, wake |-> 3+D, rebases |-> 0,
     poll |-> IF Mixed THEN 4 ELSE NoTime, rev |-> 1, retryRev |-> 1,
     bound |-> EmptyBounds, limit |-> EmptyBounds, pollBound |-> EmptyBounds]
Initial(wallSample) ==
    /\ stepNo = 0
    /\ s = [q |-> InitialQueue, a |-> IF Mode = "Resolution"
                 THEN [InitialAttempt EXCEPT !.st = "open", !.used = 2, !.closed = 1]
                 ELSE InitialAttempt, t |-> Delay, peer |-> Delay,
            phase |-> IF Timing THEN "idle" ELSE IF Mode = "Resolution" THEN "entry" ELSE "ready",
            old |-> 0, rejected |-> 0, staleWrite |-> 0,
            slot |-> "free", blocked |-> FALSE,
            wall |-> wallSample, mono |-> 0, jumps |-> 0,
            plan |-> [who |-> 0, token |-> 0, seq |-> 0, rev |-> 0, retryRev |-> 0],
            cursor |-> 1, pages |-> 0, seen |-> {}, offer |-> FALSE]

Init == IF Mode = "Clock" THEN \E wallSample \in {3,4} : Initial(wallSample)
        ELSE Initial(IF Mode = "Fair" THEN 2 ELSE 3)

Debt == a.st \in {"open","deferred","blocking"} \/ a.request = "pending"
Active == q.place = "slot" /\ q.owner # 0 /\ q.receipt[q.seq] = "open"
Eligible(w) == q.cancelled \/ (a.request = "pending" /\ Break # "DropRequest")
             \/ s.wall >= t.wake \/ s.wall >= t.poll
             \/ (s.mono >= t.bound[w] /\ (Break # "SuspectOnly" \/ s.wall < t.dec))
             \/ (s.mono >= t.pollBound[w] /\ Break # "DropPoll")
CanReclaim(w) ==
    IF q.place = "timed"
    THEN /\ q.owner = 0 /\ q.expired /\ q.tries = 0 /\ q.receipt[q.seq] = "parked"
         /\ Eligible(w) \/ (Break = "LeaseShortcut" /\ q.expired)
    ELSE q.place \in {"slot","hold","legacy"} /\ q.owner # 0
         /\ (q.expired \/ (Break = "EarlyHold" /\ q.place = "hold")
                       \/ (Break = "EarlyLegacy" /\ q.place = "legacy"))

(* Cap-one competitor. A live takeover replaces its own occupied slot.
   A released row takes a new slot even when cancellation is the wake. *)
Compete ==
    /\ q.place \in {"timed","hold","legacy"} /\ s.slot = "free"
    /\ Move("compete",[s EXCEPT !.slot = "busy"])
Free ==
    /\ s.slot = "busy"
    /\ Move("free",[s EXCEPT !.slot = "done"])
Blocked(w) ==
    /\ s.slot = "busy" /\ CanReclaim(w) /\ q.seq < MaxClaims /\ ~s.blocked
    /\ Move("blocked",[s EXCEPT !.blocked = TRUE])
Expire ==
    /\ q.owner # 0 /\ ~q.expired /\ ~q.retired
    /\ Move("expire",[s EXCEPT !.q.expired = TRUE])

(* The claim's observed wall or cached maturity is retained even if the
   wall reverses between Claim and Reserve. The drive consumes the offer. *)
Claim(w) ==
    /\ q.seq < MaxClaims /\ CanReclaim(w)
    /\ s.plan.who # w   \* the same handle serializes its repair and claim
    /\ s.slot # "busy" \/ Break = "NoCap"
    /\ Move("take",[s EXCEPT
          !.old = IF q.place = "slot" /\ s.phase # "dead" THEN q.token ELSE s.old,
          !.q.place = "slot", !.q.owner = w, !.q.expired = FALSE,
          !.q.token = IF Break = "ReuseToken" THEN @ ELSE @+1, !.q.seq = @+1,
          !.q.receipt[q.seq] = IF @ = "open" THEN "superseded" ELSE @,
          !.q.receipt[q.seq+1] = "open", !.q.tries = @+1,
          !.phase = "entry", !.t.wake = NoTime, !.t.poll = NoTime,
          !.offer = Break # "DropOffer" /\ a.st = "deferred" /\ (s.wall >= t.next \/ s.mono >= t.bound[w])])
Take == \E w \in Workers : Claim(w)

(* A saved claim may still be presented after park or a hostile takeover.
   Test the authority again, including owner and open receipt on release
   where token equality alone still holds. An accepted stale checkpoint
   would advance the committed journal revision. *)
OldWorker ==
    /\ s.old # 0 /\ s.rejected # s.old /\ s.staleWrite = 0
    /\ IF (Break = "StaleWriter" /\ Active) \/ (s.old = q.token /\ (Active \/ Break = "TokenOnly"))
       THEN Move("stale",[s EXCEPT !.staleWrite = s.old, !.t.rev = @+1])
       ELSE Move("reject",[s EXCEPT !.rejected = s.old])

Cancel ==
    /\ ~q.cancelled /\ ~q.retired
    /\ Move("cancel",[s EXCEPT !.q.cancelled = TRUE])
Request ==
    /\ a.st = "blocking" /\ a.request = "none" /\ ~q.cancelled /\ ~q.retired
    /\ Move("request",[s EXCEPT !.a.request = "pending"])
Crash ==
    /\ Active /\ s.phase \notin {"dead","fault"}
    /\ Move("crash",[s EXCEPT !.phase = "dead"])

(* Entry reconciliation precedes any ready work. A recovered unknown at
   the limit blocks. A live pending request can arrive after this snapshot. *)
Enter ==
    /\ Active /\ s.phase = "entry" /\ ~q.cancelled
    /\ CASE a.st = "open" ->
              Move("recover",[s EXCEPT !.phase = "ready", !.a.closed = @+1,
                  !.a.st = IF a.used = 2 THEN "blocking" ELSE "deferred",
                  !.t = [Delay EXCEPT !.next = s.wall+D, !.wait = s.wall+D, !.dec = s.wall]])
         [] a.request = "pending" ->
              Move("resolve",[s EXCEPT !.phase = "ready", !.a.st = "resolved", !.a.request = "applied"])
         [] OTHER -> Move("enter",[s EXCEPT !.phase = "ready"])
Reserve ==
    /\ Active /\ s.phase = "ready" /\ ~a.stopped /\ a.used < 2
    /\ ~q.cancelled \/ Break = "ReserveCancelled"
    /\ a.st = "never" \/ (a.st = "deferred" /\ (s.offer \/ s.wall >= t.next))
    /\ Move("reserve",[s EXCEPT !.phase = "started", !.a.used = @+1,
          !.a.st = "open", !.offer = FALSE, !.t.wait = NoTime])
Confirm ==
    /\ Active /\ s.phase = "started"
    /\ Move("confirm",[s EXCEPT !.phase = "confirmed"])
Admit ==
    /\ Active /\ s.phase = "confirmed"
    /\ ~q.cancelled \/ Break = "AdmitCancelled"
    /\ Move("admit",[s EXCEPT !.phase = "admitted"])
Invoke ==
    /\ Active /\ s.phase = "admitted"
    /\ Move("invoke",[s EXCEPT !.phase = "invoked"])
Outcome ==
    /\ Active /\ s.phase = "invoked"
    /\ \/ Move("success",[s EXCEPT !.phase = "ready", !.a.st = "success", !.a.closed = @+1])
       \/ /\ a.used = 1
          /\ Move("retry",[s EXCEPT !.phase = "ready", !.a.st = "deferred", !.a.closed = @+1,
                       !.t = [Delay EXCEPT !.next = s.wall+D, !.wait = s.wall+D, !.dec = s.wall]])

\* Admitted work can finish during a cancellation. Cleanup follows drain.
Cleanup ==
    /\ Active /\ q.cancelled /\ ~a.stopped /\ s.phase \in {"entry","ready","confirmed"}
    /\ LET st == CASE a.st = "deferred" -> IF Break = "MissCleanup" THEN "deferred" ELSE "closed"
                   [] a.st = "blocking" -> "retained"
                   [] a.st = "open" -> IF s.phase = "confirmed" THEN "abandoned" ELSE "retained"
                   [] OTHER -> a.st
           extra == IF a.st = "open" \/ (Break = "CloseAgain" /\ a.st = "deferred") THEN 1 ELSE 0
       IN Move(IF st = "abandoned" THEN "abandon" ELSE "cleanup",
            [s EXCEPT !.a.st = st, !.a.stopped = TRUE, !.phase = "ready", !.a.closed = @+extra,
                !.a.request = IF @ = "pending" THEN "superseded" ELSE @, !.t.wait = NoTime])

(* Failure to publish an outcome or an unavailable definition with debt.
   Settlement retains the TTL and attempt count on a protected hold. *)
Fault ==
    /\ Active /\ Debt /\ s.phase \in {"entry","ready","started","confirmed","invoked"}
    /\ Move("fault",[s EXCEPT !.phase = "fault"])
Hold ==
    /\ Active /\ s.phase = "fault" /\ Debt
    /\ Move("hold",[s EXCEPT !.q.place = "hold", !.q.receipt[q.seq] = "left",
               !.q.owner = IF Break = "ReleaseHold" THEN 0 ELSE @, !.q.expired = FALSE,
               !.phase = "idle", !.old = q.token])
Finish ==
    /\ Active
    /\ \/ /\ s.phase = "ready" /\ ~Debt
          /\ IF q.cancelled THEN a.stopped ELSE a.st \in {"success","resolved"}
       \/ /\ Break = "TerminalOpen" /\ s.phase = "fault" /\ a.st = "open"
    /\ Move("finish",[s EXCEPT !.q.place = "end", !.q.retired = TRUE, !.phase = "idle",
                !.q.receipt[q.seq] = IF q.cancelled THEN "cancelled" ELSE "terminal"])

Park ==
    /\ Active /\ s.phase = "ready" /\ ~q.cancelled
    /\ a.st = "blocking" \/ (a.st = "deferred" /\ ~s.offer /\ s.wall < t.next)
    /\ Move("park",[s EXCEPT !.q.place = "timed", !.phase = "idle",
             !.q.owner = IF Break = "KeepOwner" THEN @ ELSE 0, !.q.expired = TRUE,
             !.q.receipt[q.seq] = "parked", !.q.tries = 0, !.old = q.token,
             !.t.wake = IF a.st = "deferred" /\ Break # "LoseWake" THEN t.wait ELSE NoTime])
LegacyPark ==
    /\ Active /\ s.phase = "ready"
    /\ Move("legacy",[s EXCEPT !.q.place = "legacy", !.phase = "idle",
              !.q.receipt[q.seq] = "parked", !.q.tries = 0,
              !.q.owner = IF Break = "ReleaseLegacy" THEN 0 ELSE @])
Due ==
    /\ a.st = "deferred" /\ s.wall < t.next
    /\ Move("due",[s EXCEPT !.wall = t.next])

(* Integer clock projection. Workers are distinct long-lived handles.
   Observe all intervals, including a non-suspect first observation and an
   external poll. limit records the unmodified observation history. *)
Remaining(x,at) == IF s.wall >= at THEN 0 ELSE Min(x,at-s.wall)
ObserveRow(r,w) ==
    LET due == s.mono + Remaining(D,r.next)
        poll == IF r.poll = NoTime THEN NoTime ELSE s.mono + Remaining(1,r.poll)
    IN [r EXCEPT !.bound[w] = Min(@,IF Break = "FullDelay" THEN s.mono+D ELSE due),
                   !.limit[w] = Min(@,due),
                   !.pollBound[w] = Min(@,poll)]
Needs(r,w) == s.wall < r.dec /\ r.bound[w] > s.mono /\ (r.rebases = 0 \/ Break = "RebaseTwice")
Rebase(r,w) ==
    [r EXCEPT !.dec = s.wall, !.next = s.wall+D, !.wake = s.wall+D,
       !.wait = IF Break = "SkipWait" THEN @ ELSE s.wall+D,
       !.rebases = @+1, !.rev = @+1, !.retryRev = @+1,
       !.bound[w] = IF Break = "ResetBound" THEN s.mono+D ELSE @]
Closed == q.place = "timed" /\ q.receipt[q.seq] = "parked" /\ q.owner = 0 /\ q.expired
Stamp(w) == [who |-> w, token |-> q.token, seq |-> q.seq, rev |-> t.rev, retryRev |-> t.retryRev]
Observe(w) ==
    /\ Closed /\ s.plan.who = 0
    /\ LET row == ObserveRow(t,w)
       IN Move(IF w = 2 THEN "observeB" ELSE "observeA",[s EXCEPT !.t = row,
             !.plan = IF Needs(row,w) /\ ~q.cancelled THEN Stamp(w) ELSE @])
Apply ==
    /\ s.plan.who # 0
    /\ LET w == s.plan.who
           ok == Closed /\ s.plan = Stamp(w) /\ ~q.cancelled /\ Needs(t,w)
           write == ok \/ (Break = "StaleRepair" /\ ~Closed)
       IN Move(IF write THEN "repair" ELSE "skip",
              [s EXCEPT !.t = IF write THEN Rebase(t,w) ELSE @, !.plan.who = 0])
Back ==
    /\ Closed \/ (Active /\ s.phase = "entry" /\ s.offer)
    /\ s.jumps < 2
    /\ Move("back",[s EXCEPT !.wall = @-1, !.jumps = @+1])
Tick ==
    /\ s.mono < 4
    /\ Move("tick",[s EXCEPT !.mono = @+1])

(* One row per page in a two-run frozen-wall suffix. A page may revisit
   a previously repaired row. This projection keeps the competing slot
   independent of the maintenance cursor and the two released leases.
   Worker 2 has a compatible factory for the target. *)
Visit(r) == LET o == ObserveRow(r,2) IN IF Needs(o,2) THEN Rebase(o,2) ELSE o
Page ==
    /\ Closed
    /\ Move(IF s.cursor = 1 THEN "peer" ELSE "target",
        [s EXCEPT !.peer = IF s.cursor = 1 THEN Visit(@) ELSE @,
                  !.t = IF s.cursor = 2 THEN Visit(@) ELSE @,
                  !.pages = Min(2,@+1), !.seen = @ \cup {s.cursor},
                  !.cursor = IF Break = "StuckCursor" THEN @ ELSE Other(@)])
\* Start the bounded elapsed-time suffix at the second page. Tick cannot
\* run out of clock values before both page observations.
FairTick == s.pages = 2 /\ Tick
FairTake == Claim(2)
FairNext == Page \/ FairTick \/ Compete \/ Free \/ Blocked(2) \/ FairTake

DriveNext ==
    \/ Expire \/ Take \/ Cancel \/ Crash \/ Enter \/ Reserve \/ Confirm \/ Admit
    \/ Invoke \/ Outcome \/ Cleanup \/ Fault \/ Hold \/ Finish \/ Park \/ Due
    \/ (Active /\ s.offer /\ s.jumps = 0 /\ Back)
    \/ Request \/ OldWorker \/ Compete \/ Free \/ Blocked(2)
ClockNext ==
    \/ (\E w \in Workers : Observe(w)) \/ Apply \/ Back \/ Tick \/ Take
    \/ (Closed /\ Cancel)
Next == CASE Mode \in {"Drive","Resolution"} -> DriveNext
          [] Mode = "Legacy" -> LegacyPark \/ Expire \/ Take \/ Compete \/ Free \/ Blocked(2)
          [] Mode = "Fair" -> FairNext
          [] OTHER -> ClockNext
Spec == Init /\ [][Next]_vars
FairSpec == Spec /\ WF_vars(Page) /\ WF_vars(FairTick) /\ WF_vars(Free) /\ WF_vars(FairTake)

(* State checks use independently recorded facts. Transition properties
   judge the committed change against the PRE-state of the operation. *)
NoTerminalDebt == q.retired => ~Debt
StopClean == a.stopped => ~Debt
ClosureCount == a.closed + (IF a.st = "open" THEN 1 ELSE 0) = a.used
NoStaleWrite == s.staleWrite = 0
CapOne == ~(q.place = "slot" /\ s.slot = "busy")
WakeStored == (Closed /\ a.st = "deferred") => t.wake = t.next
RepairAtomic == \A r \in {t,s.peer} : r.rebases > 0 =>
    r.wait = r.next /\ r.next = r.dec+D /\ r.rev = r.rebases+1 /\ r.retryRev = r.rev
RebaseOnce == t.rebases <= 1 /\ s.peer.rebases <= 1
DeadlineBound == \A r \in {t,s.peer} : \A w \in Workers : r.bound[w] <= r.limit[w]
MaturityOffWall == Closed => \A w \in Workers : s.mono >= t.limit[w] => Eligible(w)
PendingWakes == (Closed /\ a.request = "pending") => (\A w \in Workers : Eligible(w))
PollWakes == (Closed /\ Mixed) => (\A w \in Workers : s.mono >= t.pollBound[w] => Eligible(w))
TwoPages == s.pages = 2 => s.seen = {1,2} /\ s.peer.rebases = 1 /\ t.rebases = 1
FairClaim == <>(q.place = "slot" /\ q.seq = 2)

NoEarlyClaim == [][(q.place = "timed" /\ q'.seq > q.seq) =>
    (q.cancelled \/ a.request = "pending" \/ (a.st = "deferred" /\
     (s.wall >= t.next \/ s.mono >= t.limit[q'.owner])) \/
     (Mixed /\ (s.wall >= t.poll \/ s.mono >= t.pollBound[q'.owner])))]_vars
CarryDue == [][(q.place = "timed" /\ q'.seq > q.seq /\ a.st = "deferred" /\
                  (s.wall >= t.next \/ s.mono >= t.limit[q'.owner])) => s'.offer]_vars
FreshClaim == [][q'.seq > q.seq =>
    (q'.token = q.token+1 /\ q'.tries = q.tries+1 /\ q'.receipt[q'.seq] = "open"
     /\ q'.receipt[q.seq] = (IF q.receipt[q.seq] = "open" THEN "superseded" ELSE q.receipt[q.seq]))]_vars
ReleaseOnPark == [][(q.place = "slot" /\ q'.place = "timed") =>
    (q.owner # 0 /\ q'.owner = 0 /\ q'.expired /\ q'.token = q.token /\
     q'.seq = q.seq /\ q'.receipt[q.seq] = "parked" /\ q'.tries = 0)]_vars
HoldKeepsLease == [][(q.place = "slot" /\ q'.place = "hold") =>
    (q'.owner = q.owner /\ ~q'.expired /\ q'.receipt[q.seq] = "left" /\ q'.tries = q.tries)]_vars
LegacyKeepsLease == [][(q.place = "slot" /\ q'.place = "legacy") =>
    (q'.owner = q.owner /\ q'.expired = q.expired /\ q'.tries = 0 /\ q'.receipt[q.seq] = "parked")]_vars
LapseRequired == [][(q.place \in {"hold","legacy","slot"} /\ q'.seq > q.seq) => q.expired]_vars
NoLateReserve == [][q.cancelled => a'.used = a.used]_vars
NoLateAdmission == [][(s.phase = "confirmed" /\ s'.phase = "admitted") => ~q.cancelled]_vars
ClosedRepair == [][t'.rebases > t.rebases =>
    (Closed /\ ~q.cancelled /\ q' = q /\ t'.poll = t.poll /\ a' = a)]_vars

(* Each witness checks both its entire ordered prefix and its endpoint. *)
Reached == stepNo = Len(Route)
WokeOnRequest == q.retired /\ q.token = 2 /\ q.receipt[1] = "parked" /\
                 a.request = "applied" /\ a.st = "resolved" /\ a.closed = 2
NotLateRequest == ~(Reached /\ WokeOnRequest)
NotParkRequest == ~(Reached /\ WokeOnRequest)
NotCancelRequest == ~(Reached /\ q.retired /\ q.token = 2 /\ q.receipt[2] = "cancelled" /\
                      a.request = "superseded" /\ a.st = "retained" /\ a.closed = 2)
NotHandoff == ~(Reached /\ q.owner = 2 /\ s.wall < t.next /\ a.used = 2 /\ a.st = "open")
NotOldToken == ~(Reached /\ Closed /\ s.rejected = q.token /\ s.staleWrite = 0)
NotTakeover == ~(Reached /\ q.owner = 2 /\ q.token = 2 /\ s.rejected = 1 /\
                  q.receipt[1] = "superseded" /\ a.closed = 1 /\ a.st = "deferred")
NotCrashBeforePark == ~(Reached /\ Closed /\ q.token = 2 /\ q.owner = 0 /\
                          q.receipt[1] = "superseded" /\ t.wake = 3+D /\ a.used = 1)
NotCapacity == ~(Reached /\ s.blocked /\ s.slot = "done" /\ q.owner = 2 /\ q.token = 2 /\
                  q.tries = 1 /\ q.cancelled /\ a.st = "closed" /\ a.closed = 1)
NotHold == ~(Reached /\ s.blocked /\ q.owner = 2 /\ q.tries = 2 /\ q.receipt[1] = "left" /\ a.closed = 1)
NotLegacy == ~(Reached /\ q.owner = 2 /\ q.token = 2 /\ q.tries = 1 /\ q.receipt[1] = "parked")
NotDrain == ~(Reached /\ q.retired /\ a.st = "success" /\ q.receipt[1] = "cancelled")
NotRefusal == ~(Reached /\ q.retired /\ a.st = "abandoned" /\ a.used = 1 /\ a.closed = 1)
NotSecondReversal == ~(Reached /\ s.jumps = 2 /\ t.rebases = 1 /\ s.wall < t.dec /\
                        q.owner = 2 /\ t.bound[2] = s.mono /\ s.offer)
NotRemaining == ~(Reached /\ s.wall = 3 /\ s.mono = 1 /\ q.owner = 2 /\ t.bound[2] = 1 /\ s.offer)
NotFrozen == ~(Reached /\ s.jumps = 0 /\ s.wall = 3 /\ q.owner = 2 /\ s.offer)
NotPoll == ~(Reached /\ s.wall = 2 /\ s.mono = 1 /\ q.owner = 2 /\ ~s.offer /\ t.pollBound[2] = 1)
NotFair == ~(Reached /\ s.seen = {1,2} /\ s.cursor = 2 /\ s.blocked /\
              s.peer.rebases = 1 /\ t.rebases = 1 /\ s.offer /\ q.token = 2)
=============================================================================
