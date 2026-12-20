package workflow

import (
	"context"
	"fmt"
	"time"
)

var (
	// ErrDriveRefStale reports a zero, unknown or mismatched drive reference,
	// including a workflow ID or generation mismatch. It matches ErrValidation.
	ErrDriveRefStale = errDriveRefStale

	// ErrDriveStoreMismatch reports a reference issued by another SQLite
	// database. It matches ErrValidation. A copy retains its source identity.
	ErrDriveStoreMismatch = fmt.Errorf("%w: direct drive belongs to another database", ErrValidation)

	// ErrDirectDriveBound reports an operation excluded by a prepared drive,
	// such as raw Execute or Delete. It matches ErrValidation.
	ErrDirectDriveBound = errDirectDriveBound
)

// DriveRef identifies one logical run in a SQLite database across restarts
// and changes of owner. It is opaque and comparable. Keep the workflow ID
// for recovery and call [SQLiteStore.PrepareDrive] again on the same store.
// The zero value is invalid. The host must authorize access to the run.
type DriveRef struct {
	ref driveRef
}

// WorkflowID returns the ID supplied to [SQLiteStore.PrepareDrive].
// It returns the empty string for a zero reference.
func (r DriveRef) WorkflowID() string { return r.ref.WorkflowID }

// String returns only the workflow ID, omitting the database identity and generation.
func (r DriveRef) String() string { return r.WorkflowID() }

// DriveOutcome describes a settled drive. Zero means no outcome yet.
type DriveOutcome int64

const (
	// DriveSucceeded means the forward run completed successfully.
	DriveSucceeded DriveOutcome = DriveOutcome(directSuccess)
	// DriveCancelled means the cancellation request won the race to stop.
	DriveCancelled DriveOutcome = DriveOutcome(directCancelled)
	// DriveFailed means a hard failure stopped the run before cancellation.
	DriveFailed DriveOutcome = DriveOutcome(directFailure)
	// DriveCompensationFailed means at least one compensation failed.
	DriveCompensationFailed DriveOutcome = DriveOutcome(directCompensationFailed)
)

// DriveStatus is a point-in-time snapshot. Changing it has no effect on the
// stored drive. Check Terminal and Outcome even when ExecuteDrive returns an error.
type DriveStatus struct {
	Ref DriveRef
	// Epoch counts execution incarnations. It starts at zero before the first
	// acquisition. Active means that epoch has no recorded exit yet.
	Epoch  int64
	Active bool
	// Reason is the first accepted cancellation reason, including zero.
	// It is meaningful only when CancelRequested is true.
	CancelRequested bool
	Reason          uint16
	// Terminal means Outcome is final. A parked or interrupted run can resume.
	Terminal bool
	Outcome  DriveOutcome
	// Drained acknowledges cancellation only for DrainedEpoch. The engine
	// joined its calls and recorded checkpoint and compensation results.
	// Inspect Outcome for compensation failure.
	Drained      bool
	DrainedEpoch int64
	// PredecessorUnknown stays true after takeover of an epoch without a
	// confirmed exit. Drained cannot certify that predecessor's effects.
	PredecessorUnknown bool
	// LastRenewal is the active epoch's latest recorded lease renewal or
	// zero if none. This timestamp cannot establish ownership.
	LastRenewal time.Time
	// NextWake is the earliest stored timer or retry deadline, or zero.
	// An external input or cancellation may wake the drive sooner.
	NextWake time.Time
	// Indeterminate means a blocking or retained unknown exists. Inspect
	// AttemptSummary even after settlement to reconcile external effects.
	Indeterminate bool
}

func (s directStatus) publicStatus() DriveStatus {
	return DriveStatus{
		Ref: DriveRef{s.Ref}, Epoch: s.Epoch, Active: s.Active,
		CancelRequested: s.CancelRequested, Reason: s.Reason,
		Terminal: s.Terminal, Outcome: DriveOutcome(s.Outcome),
		Drained: s.Drained, DrainedEpoch: s.DrainedEpoch,
		PredecessorUnknown: s.PredecessorUnknown, LastRenewal: s.LastRenewal, NextWake: s.NextWake, Indeterminate: s.Indeterminate,
	}
}

// PrepareDrive reserves a fresh, unqueued workflow ID beginning with
// "wf-drive-" followed by a nonempty suffix. Repeating it returns the same
// reference even after settlement. Use a fresh ID for new work. Early signals
// are allowed. A prepared ID requires [Workflow.ExecuteDrive] for execution.
//
// The first successful preparation installs persistent database-wide write
// guards. Every write to a guarded engine table incurs overhead, including
// writes for ordinary IDs. Upgrade all writers before preparing the first drive.
func (s *SQLiteStore) PrepareDrive(ctx context.Context, id string) (DriveRef, error) {
	ref, err := s.prepareDirectDrive(ctx, id)
	return DriveRef{ref}, err
}

// ExecuteDrive runs or resumes a prepared [DurableReadyNodes] workflow on
// its concrete [SQLiteStore]. Multi-process drives require [Workflow.WithMultiProcessLocker]
// on that store. [NodeBuilder.WithDurableRetry] requires single-process SQLite.
// A parked retry drive with no due work returns its status and [ErrRunNotDue]
// without advancing Epoch. Resume it after NextWake or external input.
// The first acquisition binds the definition. An incompatible resume returns
// [ErrDefinitionChanged]. A settled replay returns the stored status and nil
// without executing or reconstructing the previous error.
//
// A park ([ErrSuspended]) or host interruption ([ErrInterrupted]) can be
// resumed with the same ref. Use [SQLiteStore.RequestCancel] for durable
// cancellation. Only st.Terminal && st.Outcome == DriveCancelled identifies
// a completed operator cancellation. Otherwise check [ErrInterrupted] first.
// Cancelling the host context during an action can produce an error matching
// both ErrInterrupted and [context.Canceled]. An operator cancellation can
// also match context.Canceled. Loss of ownership or assurance matches
// [ErrFencedOut]. If the exit is uncertain, read [SQLiteStore.DriveStatus].
//
// Calls admitted before cancellation can still run. An undo that ignores
// cancellation can delay return indefinitely while an enabled heartbeat
// continues renewing the held lease.
func (w *Workflow) ExecuteDrive(ctx context.Context, ref DriveRef) (DriveStatus, error) {
	st, err := w.executeDrive(ctx, ref.ref)
	return st.publicStatus(), err
}

// RequestCancel records the first request and its reason before the driver
// observes it. Repeats and requests after settlement return current status.
// Running work is interrupted cooperatively. A request does not start a
// driver. If no driver is running, call [Workflow.ExecuteDrive] to drain.
// Use [SQLiteStore.DriveStatus] to check for a confirmed drain.
func (s *SQLiteStore) RequestCancel(ctx context.Context, ref DriveRef, reason uint16) (DriveStatus, error) {
	st, err := s.requestCancel(ctx, ref.ref, reason)
	return st.publicStatus(), err
}

// DriveStatus reads the prepared drive without acquiring it or starting work.
func (s *SQLiteStore) DriveStatus(ctx context.Context, ref DriveRef) (DriveStatus, error) {
	st, err := s.driveStatus(ctx, ref.ref)
	return st.publicStatus(), err
}
