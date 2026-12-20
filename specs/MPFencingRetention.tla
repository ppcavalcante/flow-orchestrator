------------------------ MODULE MPFencingRetention ------------------------
(* One first-seen ID. cut is the largest surviving lease token elsewhere at
   offline activation. procToken also represents delayed, already-issued
   operations. A release must not make their tokens reusable. *)
EXTENDS MPFencing
CONSTANTS Fault, ForceReuse
VARIABLES phase, cut, floor, removed, earlier, marker, mail, payload, reply
meta == <<phase, cut, floor, removed, earlier, marker, mail, payload, reply>>
state == <<vars, meta>>

RetInit ==
    /\ Init
    /\ phase = "fresh" /\ cut \in {0, 2}
    /\ floor = IF Fault = "Bootstrap" THEN 0 ELSE cut
    /\ removed = 0 /\ earlier = "none" /\ marker = FALSE /\ mail = FALSE /\ payload = "absent" /\ reply = "none"

\* At cutover, inject an old, delayed operation into the allocator
\* test. The external writer remembers a token but this ID has no lease
\* row. This stress case does not assume an undrained worker is allowed.
Seed(p, t) ==
    /\ phase = "fresh" /\ ~ForceReuse /\ t \in 1..cut
    /\ phase' = "seeded" /\ earlier' = p
    /\ procToken' = [procToken EXCEPT ![p] = t]
    /\ UNCHANGED <<leaseOwner, leaseToken, journal, maxWritten, leaseLapsed,
                   cut, floor, removed, marker, mail, payload, reply>>

\* Both absent-row allocators must start strictly above the durable floor.
\* ForceReuse is laboratory-only. Both arms bypass the permanent marker
\* exactly once, even though no production caller may do that.
Allocate(p) ==
    /\ phase = "fresh" \/ (phase = "seeded" /\ p # earlier) \/ (ForceReuse /\ phase = "expired" /\ p # earlier)
    /\ floor < MaxToken
    /\ leaseOwner' = p /\ leaseToken' = floor + 1
    /\ procToken' = [procToken EXCEPT ![p] = floor + 1]
    /\ phase' = IF phase = "fresh" THEN "live" ELSE "reuse"
    /\ UNCHANGED <<leaseLapsed, journal, maxWritten, cut, floor, removed, earlier, marker, mail, payload, reply>>

Live ==
    /\ phase = "live"
    /\ (LeaseLapse \/ (\E p \in Procs : (leaseToken < MaxToken - 1 /\ Claim(p)) \/ Checkpoint(p, 0)))
    /\ UNCHANGED meta

\* A lapsed owner cannot be pruned. Only its proven final exit releases.
Release ==
    /\ phase = "live" /\ journal[0] = leaseToken
    /\ phase' = "released" /\ earlier' = leaseOwner
    /\ leaseOwner' = "none" /\ leaseLapsed' = FALSE
    /\ UNCHANGED <<leaseToken, procToken, journal, maxWritten, cut, floor, removed, marker, mail, payload, reply>>

Retire ==
    /\ phase = "released"
    /\ marker' = TRUE
    /\ phase' = "retired" /\ removed' = leaseToken
    /\ floor' = IF Fault = "Floor" THEN floor ELSE
                   IF leaseToken > floor THEN leaseToken ELSE floor
    /\ leaseToken' = 0 /\ journal' = [l \in Levels |-> 0]
    /\ maxWritten' = [l \in Levels |-> 0]
    /\ UNCHANGED <<leaseOwner, procToken, leaseLapsed, cut, earlier, mail, payload, reply>>

Expire ==
    /\ phase = "retired" /\ phase' = "expired"
    /\ marker' = (Fault # "Marker")
    /\ UNCHANGED <<vars, cut, floor, removed, earlier, mail, payload, reply>>

\* An id-only signal has no fencing token. Expiring its refusal together
\* with the replay payload would turn delayed delivery into early mail.
LateSignal ==
    /\ phase = "expired" /\ ~marker /\ mail' = TRUE
    /\ UNCHANGED <<vars, phase, cut, floor, removed, earlier, marker, payload, reply>>

\* Make a NEW checkpoint before any delayed attempt in the fault lab.
NewWrite ==
    /\ phase = "reuse"
    /\ Checkpoint(leaseOwner, 0)
    /\ phase' = "written" /\ payload' = "successor"
    /\ UNCHANGED <<cut, floor, removed, earlier, marker, mail, reply>>

Delayed ==
    /\ phase = (IF ForceReuse \/ removed = 0 THEN "written" ELSE "expired") /\ reply = "none"
    /\ (\/ Checkpoint(earlier, 0) /\ payload' = "delayed" /\ reply' = "accepted"
        \/ procToken[earlier] # leaseToken /\ UNCHANGED <<vars, payload>> /\ reply' = "fenced")
    /\ UNCHANGED <<phase, cut, floor, removed, earlier, marker, mail>>

RetNext ==
    \/ \E p \in Procs, t \in 1..cut : Seed(p, t)
    \/ \E p \in Procs : Allocate(p)
    \/ Live \/ Release \/ Retire \/ Expire \/ LateSignal \/ NewWrite \/ Delayed
    \/ (reply # "none" /\ UNCHANGED state)

RetSpec == RetInit /\ [][RetNext]_state

AboveCutover == phase \in {"live","reuse"} => leaseToken > cut
NoResurrection == ~mail
\* The inherited maxWritten oracle cannot distinguish two identical token
\* numbers. Track the issuing incarnation of the overwriter independently.
NoOldIncarnationWrite == payload # "delayed"
NotSeeded == ~(phase = "written" /\ removed = 0 /\ cut = 2 /\ reply = "fenced")
NotDelayed == ~(phase = "expired" /\ cut = 2 /\ removed > cut /\ reply = "fenced")
NotForced == ~(phase = "written" /\ cut = 0 /\ removed = 1 /\
               journal[0] > removed /\ reply = "fenced")
=============================================================================
