#!/usr/bin/env bash
#
# run_tlc.sh — model-check the TLA+ capstones with TLC (AUD-046 / V-04).
#
# The formal specs in specs/ were only ever run BY HAND, so they could rot
# relative to the code and tools with nothing to catch it. This runs the
# load-bearing capstones — the level-executor safety+liveness proofs and the
# durable crash-resume algorithm — from CI, against a PINNED tools jar verified
# by SHA-256 (a floating `releases/latest` jar makes a green non-reproducible).
#
# CAPSTONES must pass. NEGATIVES must violate the named property, including
# deliberately inverted witness checks. Unregistered configs are outside this run.
#
# Env:
#   JAVA               java binary (default: `java` on PATH; must be 17+)
#   TLA_TOOLS_JAR      path to a cached tla2tools.jar (skips download if valid)
#   TLA_TOOLS_CACHE    download dir when TLA_TOOLS_JAR is unset (default: .tlacache)
#
# Usage: scripts/formal/run_tlc.sh
set -euo pipefail

# --- pinned tools jar -------------------------------------------------------
# Pin BOTH the version and its content hash. The version selects the release;
# the SHA-256 is the reproducibility gate — a jar that does not match is refused
# rather than silently model-checked with an unknown tool.
#
# Pin a STABLE (non-prerelease) release only. Upstream's `v1.8.0` is a rolling
# prerelease whose jar is rebuilt in place: on 2026-12-13 it was replaced, the
# pinned hash stopped matching, and this gate went red with no change here. The
# capstones were re-run on v1.7.4 and on the previously pinned v1.8.0 jar
# (sha256 ab323b79…c05f): 8/8 pass on both with identical state counts.
TLA_TOOLS_VERSION="v1.7.4"
TLA_TOOLS_SHA256="936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88"
TLA_TOOLS_URL="https://github.com/tlaplus/tlaplus/releases/download/${TLA_TOOLS_VERSION}/tla2tools.jar"

# --- verified capstone table (cfg -> model module) --------------------------
# Every pair below was run locally on TLC ${TLA_TOOLS_VERSION} and reported
# "No error has been found"; the trailing number is the expected distinct-state
# count (state-space size, published for drift visibility — a large swing means
# the model or a constant changed). The model is the TLC MODULE NAME (no .tla).
CAPSTONES=(
  # M26 R7d terminal-family retirement. Forced isolates token reuse in the lab.
  "MPFencingRetention.cfg                               MPFencingRetention          314"
  "MPFencingRetentionForced.cfg                         MPFencingRetention          308"
  "MCM19CompositionRetention.cfg                        MCM19CompositionRetention   220"
  "WorkQueueRetention.cfg                               WorkQueueRetention          46802"
  "WorkQueueRetentionReplay.cfg                         WorkQueueRetention          4278"
  "WorkQueueRetentionRecovery.cfg                       WorkQueueRetention          880"
  "WorkQueueRetentionSweep.cfg                          WorkQueueRetention          1379"
  "Executor.cfg               MCExecutor              13"
  "ExecutorHardFail.cfg       MCExecutor              14"
  "ExecutorConc1.cfg          MCExecutor              12"
  "DurableExecutorClean.cfg   MCDurableExecutor       426"
  "DurableExecutor.cfg        MCDurableExecutor       426"
  "DurableExecutorHardFail.cfg MCDurableExecutor      318"
  "M10DurableExecutor.cfg     MCM10DurableExecutor    14380"
  "M10FailResume.cfg          MCM10FailResume         915"
  "M26KeyedAdmission.cfg      MCM26KeyedAdmission     27799"
  "WorkQueue.cfg              WorkQueue               26460"
  "M20Scheduling.cfg          M20Scheduling           2464"
  "M20SchedulingOneShot.cfg   M20Scheduling           1008"
  "M20SchedulingHost.cfg      M20Scheduling           4936"
  "M26ReadyNodesPipe.cfg                MCM26ReadyNodes  8685"
  "M26ReadyNodesPipeInterrupt.cfg       MCM26ReadyNodes  54507"
  "M26ReadyNodesHalt.cfg                MCM26ReadyNodes  2109"
  "M26ReadyNodesSaga.cfg                MCM26ReadyNodes  29513"
  "M26ReadyNodesSagaLoss.cfg            MCM26ReadyNodes  29039"
  "M26ReadyNodesSagaInterruptLoss.cfg   MCM26ReadyNodes  21436"
  "M26ReadyNodesSagaCompFail.cfg        MCM26ReadyNodes  29513"
  "M26ReadyNodesChain.cfg               MCM26ReadyNodes  13206"
  "M26ReadyNodesEdges.cfg               MCM26ReadyNodes  1142"
  "M26ReadyNodesChoice.cfg              MCM26ReadyNodes  1329"
  "M26ReadyNodesWide.cfg                MCM26ReadyNodes  2443"
  "M26ReadyNodesSignal.cfg              MCM26ReadyNodes  13510"
  "M26ReadyNodesDeferred.cfg            MCM26ReadyNodes  7436"
  "M26ReadyNodesStrict.cfg              MCM26ReadyNodes  25102"
  "M26ReadyQueue.cfg                    MCM26ReadyQueue 47774"
  "M26ReadyQueueDeep.cfg                MCM26ReadyQueue 29230"
  "M26ReadyQueueNoSaga.cfg              MCM26ReadyQueue 30968"
  "M26ReadyQueueHonest.cfg              MCM26ReadyQueue 69260"
  "M26ReadyParent.cfg                   M26ReadyParent  119"
  "M26NodeRetry.cfg                     M26NodeRetry    354931"
  "M26NodeRetryClock.cfg                M26NodeRetry    17682"
  "M26NodeRetryFair.cfg                 M26NodeRetry    122"
  "M26NodeRetryForward.cfg              M26NodeRetry    11179"
  "M26NodeRetryOrder.cfg                M26NodeRetry    154811"
  # M26 R4d queued durable retries (M26RetryQueue).
  "M26RetryQueue.cfg                    M26RetryQueue   111720"
  "M26RetryQueueClock.cfg               M26RetryQueue   8470"
  "M26RetryQueueFair.cfg                M26RetryQueue   66"
  "M26RetryQueueLegacy.cfg              M26RetryQueue   26"
  "M26RetryQueueMixed.cfg               M26RetryQueue   5106"
  "M26RetryQueueResolution.cfg          M26RetryQueue   3768"
  # M16 multi-process fencing (was only in specs/run_mp_fencing.sh) and M26 R5a's lease heartbeat arm.
  "MPFencing.cfg                        MPFencing           2809"
  "MPFencingHeartbeat.cfg               MPFencingHeartbeat  4609"
  # M26 R5b-F the prepared direct drive (DriveRef): intent, pin, admission, drain, takeover.
  "DirectDrive.cfg                      DirectDrive         202314"
)

# --- seeded-break negative controls (cfg -> model -> property that MUST be violated) ---
# Each config switches ONE guard off; the run passes only if TLC reports exactly the named
# property violated. Any other outcome — no error, a parse error, a different property — fails,
# so a guard that stops mattering (or a model that stops parsing) cannot pass silently.
NEGATIVES=(
  # M26 R7d. Break* removes a guard. W* negates a reachable history.
  "MPFencingRetentionBreakBootstrap.cfg                 MPFencingRetention          NoOldIncarnationWrite"
  "MPFencingRetentionBreakFloor.cfg                     MPFencingRetention          NoOldIncarnationWrite"
  "MPFencingRetentionBreakMarker.cfg                    MPFencingRetention          NoResurrection"
  "MPFencingRetentionWForced.cfg                        MPFencingRetention          NotForced"
  "MPFencingRetentionWDelayed.cfg                       MPFencingRetention          NotDelayed"
  "MPFencingRetentionWSeeded.cfg                        MPFencingRetention          NotSeeded"
  "MCM19CompositionRetentionBreakChildOnly.cfg          MCM19CompositionRetention   LiveEdge"
  "MCM19CompositionRetentionBreakStale.cfg              MCM19CompositionRetention   Discharged"
  "MCM19CompositionRetentionBreakUndelivered.cfg        MCM19CompositionRetention   Discharged"
  "MCM19CompositionRetentionWConsumed.cfg               MCM19CompositionRetention   NotConsumed"
  "MCM19CompositionRetentionWFailed.cfg                 MCM19CompositionRetention   NotFailed"
  "MCM19CompositionRetentionWEarly.cfg                  MCM19CompositionRetention   NotEarly"
  "MCM19CompositionRetentionWVolatile.cfg               MCM19CompositionRetention   NotVolatile"
  "WorkQueueRetentionBreakLegacy.cfg                    WorkQueueRetention          Origin"
  "WorkQueueRetentionBreakBudget.cfg                    WorkQueueRetention          Bounded"
  "WorkQueueRetentionBreakTwice.cfg                     WorkQueueRetention          Once"
  "WorkQueueRetentionBreakCancel.cfg                    WorkQueueRetention          CancelledPageSafe"
  "WorkQueueRetentionBreakProof.cfg                     WorkQueueRetention          CurrentProof"
  "WorkQueueRetentionBreakReference.cfg                 WorkQueueRetention          NoLiveReferenceLost"
  "WorkQueueRetentionBreakClock.cfg                     WorkQueueRetention          TrustedOnly"
  "WorkQueueRetentionBreakWindow.cfg                    WorkQueueRetention          FloorKept"
  "WorkQueueRetentionWRetired.cfg                       WorkQueueRetention          NotRetired"
  "WorkQueueRetentionWProgress.cfg                      WorkQueueRetention          NotProgress"
  "WorkQueueRetentionWRace.cfg                          WorkQueueRetention          NotRace"
  "WorkQueueRetentionReplayBreakExpiryClock.cfg         WorkQueueRetention          GCTrusted"
  "WorkQueueRetentionReplayBreakEarlyGC.cfg             WorkQueueRetention          GCAllowed"
  "WorkQueueRetentionReplayBreakLoseHistory.cfg         WorkQueueRetention          ReceiptHistory"
  "WorkQueueRetentionReplayBreakReplay.cfg              WorkQueueRetention          ReplayStable"
  "WorkQueueRetentionReplayWReplay.cfg                  WorkQueueRetention          NotReplay"
  "WorkQueueRetentionReplayWExpired.cfg                 WorkQueueRetention          NotExpired"
  "WorkQueueRetentionRecoveryBreakOwner.cfg             WorkQueueRetention          Released"
  "WorkQueueRetentionRecoveryBreakUndrained.cfg         WorkQueueRetention          Released"
  "WorkQueueRetentionRecoveryWReclaimed.cfg             WorkQueueRetention          NotReclaimed"
  "WorkQueueRetentionSweepBreakWiden.cfg                WorkQueueRetention          CutoffKept"
  "WorkQueueRetentionSweepBreakPromise.cfg              WorkQueueRetention          PromiseKept"
  "WorkQueueRetentionSweepWReconsidered.cfg             WorkQueueRetention          NotReconsidered"
  "WorkQueueRetentionSweepWRediscovered.cfg             WorkQueueRetention          NotRediscovered"
  # M26 R5b-F: one guard off each; W* are negated reachability witnesses.
  "DirectDriveBreakAdmit.cfg              DirectDrive NoResumeAfterCancel"
  "DirectDriveBreakSettle.cfg             DirectDrive NoSuccessOverIntent"
  "DirectDriveBreakStale.cfg              DirectDrive NoStaleOwnerWrite"
  "DirectDriveBreakIntentLost.cfg         DirectDrive IntentDurable"
  "DirectDriveBreakEarlyDrain.cfg         DirectDrive DrainHonest"
  "DirectDriveWLateSuccessUndone.cfg      DirectDrive NotLateSuccessUndone"
  "DirectDriveWTerminalFirst.cfg          DirectDrive NotTerminalFirst"
  "DirectDriveWIntentAfterAllResults.cfg  DirectDrive NotIntentAfterAllResults"
  "DirectDriveWRecoveryDrain.cfg          DirectDrive NotRecoveryDrain"
  "DirectDriveWSuccessorDrainUnknown.cfg  DirectDrive NotSuccessorDrainUnknown"
  "M26KeyedAdmissionBreakSplit.cfg     MCM26KeyedAdmission AtMostOneActivePerKey"
  "M26KeyedAdmissionBreakLapse.cfg     MCM26KeyedAdmission AtMostOneActivePerKey"
  "M26KeyedAdmissionBreakReplay.cfg    MCM26KeyedAdmission ReceiptsStable"
  "M26KeyedAdmissionBreakOldPoller.cfg MCM26KeyedAdmission AtMostOneActivePerKey"
  "M26KeyedAdmissionBreakTrigger.cfg   MCM26KeyedAdmission RequiredAdmitsNoUnkeyed"
  "M26KeyedAdmissionBreakCapOrder.cfg  MCM26KeyedAdmission NoCapBlockWhileJoinable"
  "M26KeyedAdmissionBreakClaimCap.cfg  MCM26KeyedAdmission CapNeverExceeded"
  "WorkQueueBreakF1.cfg                WorkQueue           NoSupersededTerminalize"
  "WorkQueueBreakC2.cfg                WorkQueue           NoReclaimOfTerminal"
  "WorkQueueBreakLostWork.cfg          WorkQueue           NoLostWork"
  "WorkQueueBreakWriter.cfg            WorkQueue           AtMostOneClaimedWriter"
  "WorkQueueBreakCancel.cfg            WorkQueue           NoResumeAfterCancel"
  "WorkQueueBreakIgnoredWrite.cfg      WorkQueue           ReportIsOwnTransition"
  "WorkQueueBreakSupersededFallback.cfg WorkQueue          ReportIsOwnTransition"
  "M20SchedulingBreak.cfg              M20Scheduling       NoDoubleFire"
  "M20SchedulingBreakHostRevision.cfg  M20Scheduling       ExactlyOneDecisionPerConsumedSlot"
  "M20SchedulingBreakLateDecision.cfg  M20Scheduling       ExactlyOneDecisionPerConsumedSlot"
  # M26 R3e ready-node execution (M26ReadyNodes) and queue settlement (M26ReadyQueue): each Break* switches ONE
  # guard off; each W* is a reachability witness whose "property" negates the situation TLC must reach.
  "M26ReadyNodesWPipelineResume.cfg             MCM26ReadyNodes NotPipelineResume"
  "M26ReadyNodesWPrepublicationReplay.cfg       MCM26ReadyNodes NotPrepublicationReplay"
  "M26ReadyNodesWInterruptFailRollback.cfg      MCM26ReadyNodes NotInterruptFailRollback"
  "M26ReadyNodesWLateSuccessUndone.cfg          MCM26ReadyNodes NotLateSuccessUndone"
  "M26ReadyNodesWInterruptResume.cfg            MCM26ReadyNodes NotInterruptResume"
  "M26ReadyNodesWHaltSurvivesSyncFail.cfg       MCM26ReadyNodes NotHaltSurvivesSyncFail"
  "M26ReadyNodesWFinalBarrierStops.cfg          MCM26ReadyNodes NotFinalBarrierStops"
  "M26ReadyNodesWLostTailReplay.cfg             MCM26ReadyNodes NotLostTailReplay"
  "M26ReadyNodesWCrashBeforeAck.cfg             MCM26ReadyNodes NotCrashBeforeAck"
  "M26ReadyNodesWCrashAfterAck.cfg              MCM26ReadyNodes NotCrashAfterAck"
  "M26ReadyNodesWWaitAlongside.cfg              MCM26ReadyNodes NotWaitAlongside"
  "M26ReadyNodesWOrderedUndo.cfg                MCM26ReadyNodes NotOrderedUndo"
  "M26ReadyNodesWUnsavedUndoReplay.cfg          MCM26ReadyNodes NotUnsavedUndoReplay"
  "M26ReadyNodesWEdges.cfg                      MCM26ReadyNodes NotEdges"
  "M26ReadyNodesWMerge.cfg                      MCM26ReadyNodes NotMerge"
  "M26ReadyNodesBreakSyncBarrier.cfg            MCM26ReadyNodes LaunchOnlyOnSyncedPrereqs"
  "M26ReadyNodesBreakBaselineBarrier.cfg        MCM26ReadyNodes LaunchOnlyOnSyncedPrereqs"
  "M26ReadyNodesBreakDurableHalt.cfg            MCM26ReadyNodes NoLaunchAfterDurableHalt"
  "M26ReadyNodesBreakAckAfterSync.cfg           MCM26ReadyNodes AckImpliesConfirmed"
  "M26ReadyNodesBreakNoInterruptUndo.cfg        MCM26ReadyNodes NoCompensationForInterruption"
  "M26ReadyNodesBreakAtomicGroup.cfg            MCM26ReadyNodes AtomicGroups"
  "M26ReadyNodesBreakMarkerWithHalt.cfg         MCM26ReadyNodes HaltMarkerAgree"
  "M26ReadyNodesBreakClosureGuard.cfg           MCM26ReadyNodes DependencyClosure"
  "M26ReadyNodesBreakPrivateDelta.cfg           MCM26ReadyNodes NoPublicationOfInFlightDelta"
  "M26ReadyNodesBreakKBound.cfg                 MCM26ReadyNodes BoundedConcurrency"
  "M26ReadyNodesBreakMarkerConfirmed.cfg        MCM26ReadyNodes UndoOnlyAfterConfirmedMarker"
  "M26ReadyNodesBreakResumeSkip.cfg             MCM26ReadyNodes NoDoubleConfirmedCompletion"
  "M26ReadyNodesBreakOrderGuard.cfg             MCM26ReadyNodes ReverseOrder"
  "M26ReadyNodesBreakHonestComp.cfg             MCM26ReadyNodes HonestPartition"
  "M26ReadyQueueWHoldThenSettle.cfg             MCM26ReadyQueue NotHoldThenSettle"
  "M26ReadyQueueWHeldSlotBlocked.cfg            MCM26ReadyQueue NotHeldSlotBlocked"
  "M26ReadyQueueWRedirectCancels.cfg            MCM26ReadyQueue NotRedirectCancels"
  "M26ReadyQueueWSuperseded.cfg                 MCM26ReadyQueue NotSuperseded"
  "M26ReadyQueueWShutdownCancelRecovery.cfg     MCM26ReadyQueue NotShutdownCancelRecovery"
  "M26ReadyQueueWTakeoverMidRollback.cfg        MCM26ReadyQueue NotTakeoverMidRollback"
  "M26ReadyQueueWReproved.cfg                   MCM26ReadyQueue NotReproved"
  "M26ReadyQueueBreakOneTxn.cfg                 MCM26ReadyQueue CancelBeatsSuccess"
  "M26ReadyQueueBreakHaltFirst.cfg              MCM26ReadyQueue HaltBeatsLateCancel"
  "M26ReadyQueueBreakDebtGuard.cfg              MCM26ReadyQueue NoAbandonWithDebt"
  "M26ReadyQueueBreakProofRequired.cfg          MCM26ReadyQueue NoTerminalWithRollbackOutstanding"
  "M26ReadyQueueBreakProofClaim.cfg             MCM26ReadyQueue RollbackSettlesOnlyWithProof"
  "M26ReadyQueueBreakProofTrig.cfg              MCM26ReadyQueue RollbackSettlesOnlyWithProof"
  "M26ReadyQueueBreakProofRev.cfg               MCM26ReadyQueue RollbackSettlesOnlyWithProof"
  "M26ReadyQueueBreakUnavailableHold.cfg        MCM26ReadyQueue RollbackSettlesOnlyWithProof"
  "M26ReadyQueueBreakUnavailableCancel.cfg      MCM26ReadyQueue TerminalCause"
  "M26ReadyQueueBreakFence.cfg                  MCM26ReadyQueue NoStaleWriter"
  "M26ReadyQueueBreakSettleFence.cfg            MCM26ReadyQueue SettlementWritesMatch"
  "M26ReadyQueueBreakOwnReceipt.cfg             MCM26ReadyQueue ReportIsOwnTransition"
  "M26ReadyQueueBreakHoldCap.cfg                MCM26ReadyQueue CapRespected"
  "M26ReadyQueueBreakHoldFrees.cfg              MCM26ReadyQueue SettlementWritesMatch"
  "M26ReadyQueueBreakRedirectOnce.cfg           MCM26ReadyQueue AtMostOneRedirect"
  "M26ReadyQueueBreakMarkerStops.cfg            MCM26ReadyQueue NoForwardAfterMarker"
  "M26ReadyParentBreakStateFirst.cfg            M26ReadyParent ParentVerdictMatchesChild"
  "M26ReadyParentBreakWinnerCheck.cfg           M26ReadyParent ParentVerdictMatchesChild"
  "M26ReadyParentWCompletes.cfg                 M26ReadyParent NotCompletes"
  "M26ReadyParentWRefusesForeign.cfg            M26ReadyParent NotRefusesForeign"
  # M26 R4c durable node retries on a direct drive (M26NodeRetry).
  "M26NodeRetryBreakAnyOrder.cfg                M26NodeRetry StopBeatsResolution"
  "M26NodeRetryBreakDoubleClose.cfg             M26NodeRetry OneOutcomePerNumber"
  "M26NodeRetryBreakEarlyRetire.cfg             M26NodeRetry NoRetireWithObligations"
  "M26NodeRetryBreakEarlyRetry.cfg              M26NodeRetry NoEarlyRetry"
  "M26NodeRetryBreakExtendBound.cfg             M26NodeRetry BoundedEligibility"
  "M26NodeRetryBreakInterruptAsFailed.cfg       M26NodeRetry NoFailureFromInterruption"
  "M26NodeRetryBreakInvokeBeforeConfirm.cfg     M26NodeRetry InvokedOnlyReserved"
  "M26NodeRetryBreakNoRebase.cfg                M26NodeRetry StoredDelayBound"
  "M26NodeRetryBreakNoSupersede.cfg             M26NodeRetry RequestOnlyWhileBlocking"
  "M26NodeRetryBreakReapply.cfg                 M26NodeRetry ResolutionOnce"
  "M26NodeRetryBreakRepeatRebase.cfg            M26NodeRetry StoredDelayBound"
  "M26NodeRetryBreakReserveAfterStop.cfg        M26NodeRetry NoReserveAfterStop"
  "M26NodeRetryBreakResetOnRecovery.cfg         M26NodeRetry WithinBudget"
  "M26NodeRetryBreakSplitOutcome.cfg            M26NodeRetry AtomicHistory"
  "M26NodeRetryWDrain.cfg                       M26NodeRetry NotDrain"
  "M26NodeRetryWForwardDue.cfg                  M26NodeRetry NotForwardDue"
  "M26NodeRetryWHiddenSuspect.cfg               M26NodeRetry NotHiddenSuspect"
  "M26NodeRetryWInterruptThenSucceed.cfg        M26NodeRetry NotInterruptThenSucceed"
  "M26NodeRetryWLostAckReplay.cfg               M26NodeRetry NotLostAckReplay"
  "M26NodeRetryWLostConfirm.cfg                 M26NodeRetry NotLostConfirm"
  "M26NodeRetryWRebasedThenSucceed.cfg          M26NodeRetry NotRebasedThenSucceed"
  "M26NodeRetryWResolved.cfg                    M26NodeRetry NotResolved"
  "M26NodeRetryWRetiredAfterStop.cfg            M26NodeRetry NotRetiredAfterStop"
  "M26NodeRetryWRetryThenSucceed.cfg            M26NodeRetry NotRetryThenSucceed"
  "M26NodeRetryWSecondRegressionDue.cfg         M26NodeRetry NotSecondRegressionDue"
  "M26NodeRetryWSuperseded.cfg                  M26NodeRetry NotSuperseded"
  "M26NodeRetryWTwoSuspects.cfg                 M26NodeRetry NotTwoSuspects"
  # M26 R4d queued durable retries (M26RetryQueue).
  "M26RetryQueueBreakAdmitCancelled.cfg         M26RetryQueue NoLateAdmission"
  "M26RetryQueueBreakCloseAgain.cfg             M26RetryQueue ClosureCount"
  "M26RetryQueueBreakDropOffer.cfg              M26RetryQueue CarryDue"
  "M26RetryQueueBreakDropPoll.cfg               M26RetryQueue PollWakes"
  "M26RetryQueueBreakDropRequest.cfg            M26RetryQueue PendingWakes"
  "M26RetryQueueBreakEarlyHold.cfg              M26RetryQueue LapseRequired"
  "M26RetryQueueBreakEarlyLegacy.cfg            M26RetryQueue LapseRequired"
  "M26RetryQueueBreakFullDelay.cfg              M26RetryQueue DeadlineBound"
  "M26RetryQueueBreakKeepOwner.cfg              M26RetryQueue ReleaseOnPark"
  "M26RetryQueueBreakLeaseShortcut.cfg          M26RetryQueue NoEarlyClaim"
  "M26RetryQueueBreakLoseWake.cfg               M26RetryQueue WakeStored"
  "M26RetryQueueBreakMissCleanup.cfg            M26RetryQueue StopClean"
  "M26RetryQueueBreakNoCap.cfg                  M26RetryQueue CapOne"
  "M26RetryQueueBreakRebaseTwice.cfg            M26RetryQueue RebaseOnce"
  "M26RetryQueueBreakReleaseHold.cfg            M26RetryQueue HoldKeepsLease"
  "M26RetryQueueBreakReleaseLegacy.cfg          M26RetryQueue LegacyKeepsLease"
  "M26RetryQueueBreakReserveCancelled.cfg       M26RetryQueue NoLateReserve"
  "M26RetryQueueBreakResetBound.cfg             M26RetryQueue DeadlineBound"
  "M26RetryQueueBreakReuseToken.cfg             M26RetryQueue FreshClaim"
  "M26RetryQueueBreakSkipWait.cfg               M26RetryQueue RepairAtomic"
  "M26RetryQueueBreakStaleRepair.cfg            M26RetryQueue ClosedRepair"
  "M26RetryQueueBreakStaleWriter.cfg            M26RetryQueue NoStaleWrite"
  "M26RetryQueueBreakStuckCursor.cfg            M26RetryQueue TwoPages"
  "M26RetryQueueBreakSuspectOnly.cfg            M26RetryQueue MaturityOffWall"
  "M26RetryQueueBreakTerminalOpen.cfg           M26RetryQueue NoTerminalDebt"
  "M26RetryQueueBreakTokenOnly.cfg              M26RetryQueue NoStaleWrite"
  "M26RetryQueueWCancelRequest.cfg              M26RetryQueue NotCancelRequest"
  "M26RetryQueueWCapacity.cfg                   M26RetryQueue NotCapacity"
  "M26RetryQueueWCrashBeforePark.cfg            M26RetryQueue NotCrashBeforePark"
  "M26RetryQueueWDrain.cfg                      M26RetryQueue NotDrain"
  "M26RetryQueueWFair.cfg                       M26RetryQueue NotFair"
  "M26RetryQueueWFrozen.cfg                     M26RetryQueue NotFrozen"
  "M26RetryQueueWHandoff.cfg                    M26RetryQueue NotHandoff"
  "M26RetryQueueWHold.cfg                       M26RetryQueue NotHold"
  "M26RetryQueueWLateRequest.cfg                M26RetryQueue NotLateRequest"
  "M26RetryQueueWLegacy.cfg                     M26RetryQueue NotLegacy"
  "M26RetryQueueWOldToken.cfg                   M26RetryQueue NotOldToken"
  "M26RetryQueueWParkRequest.cfg                M26RetryQueue NotParkRequest"
  "M26RetryQueueWPoll.cfg                       M26RetryQueue NotPoll"
  "M26RetryQueueWRefusal.cfg                    M26RetryQueue NotRefusal"
  "M26RetryQueueWRemaining.cfg                  M26RetryQueue NotRemaining"
  "M26RetryQueueWSecondReversal.cfg             M26RetryQueue NotSecondReversal"
  "M26RetryQueueWTakeover.cfg                   M26RetryQueue NotTakeover"
  # M16 multi-process fencing and M26 R5a's lease heartbeat (MPFencingHeartbeat).
  "MPFencingBreak.cfg                           MPFencing NoStaleOverwrite"
  "MPFencingHeartbeatBreakRenew.cfg             MPFencingHeartbeat NoStaleRenewal"
  "MPFencingHeartbeatBreakLoss.cfg              MPFencingHeartbeat NoUseAfterLoss"
  "MPFencingHeartbeatBreakWrite.cfg             MPFencingHeartbeat NoStaleOverwrite"
  "MPFencingHeartbeatReject.cfg                 MPFencingHeartbeat NoRejectedOld"
  "MPFencingHeartbeatRevive.cfg                 MPFencingHeartbeat NoRenewAfterLapse"
  "MPFencingHeartbeatCutoff.cfg                 MPFencingHeartbeat NoLiveCutoff"
)

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
SPECS_DIR="${REPO_ROOT}/specs"
JAVA="${JAVA:-java}"

log() { printf '%s\n' "$*" >&2; }

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | awk '{print $1}'
  else shasum -a 256 "$1" | awk '{print $1}'; fi
}

# resolve_jar echoes a path to a tla2tools.jar whose SHA-256 matches the pin,
# downloading it once into the cache if necessary. Refuses a mismatch.
resolve_jar() {
  local jar="${TLA_TOOLS_JAR:-}"
  if [[ -n "$jar" && -f "$jar" ]]; then
    local got; got="$(sha256_of "$jar")"
    if [[ "$got" != "$TLA_TOOLS_SHA256" ]]; then
      log "FATAL: TLA_TOOLS_JAR $jar sha256 $got != pinned $TLA_TOOLS_SHA256"; exit 3
    fi
    printf '%s' "$jar"; return 0
  fi
  local cache="${TLA_TOOLS_CACHE:-${REPO_ROOT}/.tlacache}"
  mkdir -p "$cache"
  jar="${cache}/tla2tools-${TLA_TOOLS_VERSION}.jar"
  if [[ ! -f "$jar" || "$(sha256_of "$jar")" != "$TLA_TOOLS_SHA256" ]]; then
    log "Fetching TLA+ tools ${TLA_TOOLS_VERSION} ..."
    curl -fsSL -o "$jar" "$TLA_TOOLS_URL"
    local got; got="$(sha256_of "$jar")"
    if [[ "$got" != "$TLA_TOOLS_SHA256" ]]; then
      log "FATAL: downloaded jar sha256 $got != pinned $TLA_TOOLS_SHA256"; rm -f "$jar"; exit 3
    fi
  fi
  printf '%s' "$jar"
}

main() {
  if ! "$JAVA" -version >/dev/null 2>&1; then
    log "FATAL: no working java (\$JAVA=$JAVA). TLC needs a 17+ JRE."; exit 2
  fi
  local jar; jar="$(resolve_jar)"
  log "TLC jar: $jar (${TLA_TOOLS_VERSION})"
  log "java:    $("$JAVA" -version 2>&1 | head -1)"

  local summary="${TLC_SUMMARY:-${REPO_ROOT}/tlc-summary.txt}"
  : > "$summary"
  local failures=0 n=0

  cd "$SPECS_DIR"
  for row in "${CAPSTONES[@]}"; do
    # shellcheck disable=SC2086
    set -- $row; local cfg="$1" model="$2" want="${3:-}"
    n=$((n + 1))
    # A UNIQUE metadir per run is load-bearing: back-to-back TLC runs against the
    # same module in one dir collide on the default states/ dir and throw
    # StringIndexOutOfBoundsException (an empty metadir path). Isolate every run.
    local md; md="$(mktemp -d)"
    local out rc=0
    out="$("$JAVA" -cp "$jar" tlc2.TLC -metadir "$md" -config "$cfg" "$model" 2>&1)" || rc=$?
    rm -rf "$md"

    # The FINAL distinct-state count is the LAST unformatted summary line
    # ("<N> states generated, <M> distinct states found, ..."). Progress lines
    # carry thousands separators (14,380) and intermediate counts, so a naive
    # grep|head grabs a comma-mangled snapshot, not the deterministic final.
    local states; states="$(printf '%s' "$out" \
      | grep -E '^[0-9]+ states generated, [0-9]+ distinct states found' \
      | tail -1 | sed -E 's/^[0-9]+ states generated, ([0-9]+) distinct states found.*/\1/')"
    if printf '%s' "$out" | grep -q "No error has been found"; then
      local note=""
      if [[ -n "$want" && -n "$states" && "$states" != "$want" ]]; then
        note=" (state-count drift: got ${states}, table says ${want})"
      fi
      printf 'PASS  %-28s %-22s states=%s%s\n' "$cfg" "$model" "${states:-?}" "$note" | tee -a "$summary" >&2
    else
      failures=$((failures + 1))
      printf 'FAIL  %-28s %-22s rc=%s\n' "$cfg" "$model" "$rc" | tee -a "$summary" >&2
      printf '%s\n' "$out" | grep -iE 'error|violat|exception' | head -5 >&2 || true
    fi
  done

  for row in "${NEGATIVES[@]}"; do
    # shellcheck disable=SC2086
    set -- $row; local cfg="$1" model="$2" prop="$3"
    n=$((n + 1))
    local md; md="$(mktemp -d)"
    local out rc=0
    out="$("$JAVA" -cp "$jar" tlc2.TLC -metadir "$md" -config "$cfg" "$model" 2>&1)" || rc=$?
    rm -rf "$md"
    if printf '%s' "$out" | grep -qE "^Error: (Invariant|Action property|Temporal properties?) ${prop} (is|was|were) violated"; then
      printf 'PASS  %-28s %-22s violates %s (seeded break)\n' "$cfg" "$model" "$prop" | tee -a "$summary" >&2
    else
      failures=$((failures + 1))
      printf 'FAIL  %-28s %-22s expected %s violated, rc=%s\n' "$cfg" "$model" "$prop" "$rc" | tee -a "$summary" >&2
      printf '%s\n' "$out" | grep -iE 'error|violat|exception' | head -5 >&2 || true
    fi
  done

  log ""
  log "TLC capstones + seeded breaks: $((n - failures))/${n} passed  (summary: $summary)"
  [[ "$failures" -eq 0 ]]
}

main "$@"
