---------------------- MODULE MPFencingHeartbeat ----------------------
\* M26 R5a lease heartbeat. Extends MPFencing without changing its original configs.
\* One worker stands for one live drive. A later Claim by that worker replaces
\* its local incarnation. Different workers may still remember stale tokens.
EXTENDS MPFencing

CONSTANTS CheckRenewToken, CheckLocal
ASSUME CheckRenewToken \in BOOLEAN /\ CheckLocal \in BOOLEAN

VARIABLES lost, badRenew, afterLoss, rejectedOld, revived, cutOff

extra == <<lost, badRenew, afterLoss, rejectedOld, revived, cutOff>>
allVars == <<vars, extra>>

HBInit ==
    /\ Init
    /\ lost = {}
    /\ badRenew = FALSE
    /\ afterLoss = FALSE
    /\ rejectedOld = FALSE
    /\ revived = FALSE
    /\ cutOff = FALSE

Current(p) == leaseOwner # "none" /\ procToken[p] = leaseToken
CanUse(p) == procToken[p] > 0 /\ (CheckLocal => p \notin lost)

Take(p) ==
    /\ Claim(p)
    /\ lost' = lost \ {p}
    /\ UNCHANGED <<badRenew, afterLoss, rejectedOld, revived, cutOff>>

\* Lapse makes a claim possible. An unchanged token can still renew.
\* A successful stale renewal would extend the successor's lease even if
\* no journal write ever follows. Record success against the pre-state.
Renew(p) ==
    /\ CanUse(p)
    /\ leaseOwner # "none"
    /\ (CheckRenewToken => procToken[p] = leaseToken)
    /\ leaseLapsed' = FALSE
    /\ badRenew' = (badRenew \/ procToken[p] # leaseToken)
    /\ afterLoss' = (afterLoss \/ p \in lost)
    /\ revived' = (revived \/ (leaseLapsed /\ Current(p)))
    /\ UNCHANGED <<leaseOwner, leaseToken, procToken, journal, maxWritten,
                   lost, rejectedOld, cutOff>>

RejectOld(p) ==
    /\ CanUse(p)
    /\ CheckRenewToken
    /\ leaseOwner \in (Procs \ {p})
    /\ procToken[p] < leaseToken
    /\ lost' = lost \union {p}
    /\ rejectedOld' = TRUE
    /\ UNCHANGED <<vars, badRenew, afterLoss, revived, cutOff>>

\* Deadline expiry is independent of wall time, takeover and DB availability.
\* Retries and failed observations before the cutoff abstract to stuttering.
Uncertain(p) ==
    /\ Current(p) /\ p \notin lost /\ ~leaseLapsed
    /\ lost' = lost \union {p}
    /\ cutOff' = TRUE
    /\ UNCHANGED <<vars, badRenew, afterLoss, rejectedOld, revived>>

\* MPFencing.Checkpoint also leaves leaseLapsed unchanged. Spell out its
\* two row assignments here because an R5 checkpoint refreshes expiry.
Save(p, lvl) ==
    /\ CanUse(p)
    /\ leaseOwner # "none"
    /\ (Fencing => procToken[p] = leaseToken)
    /\ journal' = [journal EXCEPT ![lvl] = procToken[p]]
    /\ maxWritten' = [maxWritten EXCEPT ![lvl] =
            IF procToken[p] > maxWritten[lvl] THEN procToken[p] ELSE maxWritten[lvl]]
    /\ leaseLapsed' = FALSE
    /\ afterLoss' = (afterLoss \/ p \in lost)
    /\ UNCHANGED <<leaseOwner, leaseToken, procToken, lost, badRenew,
                   rejectedOld, revived, cutOff>>

\* A clean release forgets this local token and keeps the durable counter.
\* No release after uncertainty. A successor can take over on lapse.
Release(p) ==
    /\ CanUse(p) /\ Current(p)
    /\ leaseOwner' = "none" /\ leaseLapsed' = FALSE
    /\ procToken' = [procToken EXCEPT ![p] = 0]
    /\ afterLoss' = (afterLoss \/ p \in lost)
    /\ UNCHANGED <<leaseToken, journal, maxWritten, lost, badRenew,
                   rejectedOld, revived, cutOff>>

HBNext ==
    \/ \E p \in Procs : Take(p) \/ Renew(p) \/ RejectOld(p) \/ Uncertain(p) \/ Release(p)
    \/ \E p \in Procs, lvl \in Levels : Save(p, lvl)
    \/ LeaseLapse /\ UNCHANGED extra
    \/ leaseToken = MaxToken /\ UNCHANGED allVars

HBSpec == HBInit /\ [][HBNext]_allVars
HBTypeOK ==
    /\ TypeOK /\ lost \subseteq Procs
    /\ {badRenew, afterLoss, rejectedOld, revived, cutOff} \subseteq BOOLEAN
NoStaleRenewal == ~badRenew
NoUseAfterLoss == ~afterLoss

\* Deliberately false only at the named historical witness.
NoRejectedOld == ~rejectedOld
NoRenewAfterLapse == ~revived
NoLiveCutoff == ~cutOff
=====================================================================
