------------------------- MODULE MCM26ReadyQueue -------------------------
(* Model-checking harness for M26ReadyQueue and its reachability witnesses.  *)
(* A witness is the NEGATION of a situation that must be reachable; its      *)
(* config lists it as an invariant and TLC must report it violated. The       *)
(* witness configs use Honest = TRUE (real drive histories).                 *)
EXTENDS Naturals, FiniteSets

CONSTANTS Saga, Honest, MaxClaims, MaxAttempts, MaxRev, OneTxn, HaltFirst, DebtGuard, ProofRequired, ProofClaim,
          ProofTrig, ProofRev, UnavailableHold, UnavailableCancel, Fence, SettleFence, OwnReceipt, HoldCap, HoldFrees,
          RedirectOnce, MarkerStops

VARIABLES st, held, tok, attempts, lapsed, cancel, jnl, comp, fin, halted, rb, undoLeft, rev, rcpt, busy, drv, proofs,
          armedBy, bad, hist

INSTANCE M26ReadyQueue WITH Workers <- {"w1", "w2"}

\* A real hold (retries exhausted with compensable work unfinished: LeftClaimed, parked) is reclaimed after its
\* expiry and settles terminally.
NotHoldThenSettle == "heldSettled" \notin hist
\* While a held row's expiry has passed, another run takes the freed slot (the reclaim then waits for it).
NotHeldSlotBlocked == "heldBlocked" \notin hist
\* A real redirect: the forward drive's settlement redirects, and its cancellation pass settles Cancelled.
NotRedirectCancels == "redirectCancelled" \notin hist
\* An old claim's caller learns Superseded from its own receipt.
NotSuperseded == "superseded" \notin hist
\* Shutdown with committed debt (LeftClaimed, no cancellation yet) -> a cancellation while the claim is left -> a
\* later claim enters cancellation-only (no redirect) and settles Cancelled with its own valid proof.
NotShutdownCancelRecovery == "cancelRecovered" \notin hist
\* Compensable work committed before the cancellation; a later claim finishes the undo an earlier claim armed
\* (takeover after the marker) and settles Cancelled.
NotTakeoverMidRollback == "takeoverSettled" \notin hist
\* A final save taken over before its confirmation; a later claim re-proves and its proof is issued.
NotReproved == "reproved" \notin hist
=============================================================================
