package workflow_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppcavalcante/flow-orchestrator/pkg/workflow"
	"github.com/stretchr/testify/require"
)

const driveID = "wf-drive-order-42"

func driveStore(t *testing.T, path string, opts ...workflow.SQLiteOption) *workflow.SQLiteStore {
	t.Helper()
	s, err := workflow.NewSQLiteStore(path, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

func driveBuilder(s *workflow.SQLiteStore) *workflow.WorkflowBuilder {
	return workflow.NewWorkflowBuilder().WithStore(s).WithWorkflowID(driveID).
		WithExecutionMode(workflow.DurableReadyNodes)
}

func buildDrive(t *testing.T, b *workflow.WorkflowBuilder) *workflow.Workflow {
	t.Helper()
	w, err := workflow.FromBuilder(b)
	require.NoError(t, err)
	return w
}

func TestPreparedDrive_SettleAndReplay(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "order.db")
	s := driveStore(t, path)
	ref, err := s.PrepareDrive(ctx, driveID)
	require.NoError(t, err)
	require.NotEqual(t, workflow.DriveRef{}, ref)
	require.Equal(t, driveID, ref.WorkflowID())
	require.Equal(t, driveID, fmt.Sprintf("%v", ref))
	require.Equal(t, driveID, fmt.Sprintf("%+v", ref))
	initial, err := s.DriveStatus(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, workflow.DriveStatus{Ref: ref}, initial)

	var calls atomic.Int32
	action := func(context.Context, *workflow.WorkflowData) error { calls.Add(1); return nil }
	b := driveBuilder(s)
	b.AddNode("charge").WithActionFunc(action)
	w := buildDrive(t, b)
	require.ErrorIs(t, w.Execute(ctx), workflow.ErrDirectDriveBound)
	done, err := w.ExecuteDrive(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, workflow.DriveStatus{Ref: ref, Epoch: 1, Terminal: true, Outcome: workflow.DriveSucceeded}, done)

	// A new handle and a different definition still see the immutable exit.
	peer := driveStore(t, path)
	again, err := peer.PrepareDrive(ctx, driveID)
	require.NoError(t, err)
	require.Equal(t, ref, again)
	changed := driveBuilder(peer)
	changed.AddNode("ship").WithActionFunc(action)
	replay, err := buildDrive(t, changed).ExecuteDrive(ctx, again)
	require.NoError(t, err)
	require.Equal(t, done, replay)
	late, err := peer.RequestCancel(ctx, ref, 9)
	require.NoError(t, err)
	require.Equal(t, done, late)
	require.EqualValues(t, 1, calls.Load())
}

func TestPreparedDrive_CancelBeforeLaunch(t *testing.T) {
	ctx := t.Context()
	s := driveStore(t, filepath.Join(t.TempDir(), "cancel.db"))
	ref, err := s.PrepareDrive(ctx, driveID)
	require.NoError(t, err)
	first, err := s.RequestCancel(ctx, ref, 0)
	require.NoError(t, err)
	require.Equal(t, workflow.DriveStatus{Ref: ref, CancelRequested: true}, first)
	duplicate, err := s.RequestCancel(ctx, ref, 9)
	require.NoError(t, err)
	require.Equal(t, first, duplicate)

	var calls atomic.Int32
	b := driveBuilder(s)
	b.AddNode("charge").WithActionFunc(func(context.Context, *workflow.WorkflowData) error { calls.Add(1); return nil })
	w := buildDrive(t, b)
	st, err := w.ExecuteDrive(ctx, ref)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, workflow.DriveStatus{Ref: ref, Epoch: 1, DrainedEpoch: 1,
		CancelRequested: true, Drained: true, Terminal: true, Outcome: workflow.DriveCancelled}, st)
	replay, err := w.ExecuteDrive(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, st, replay)
	require.Zero(t, calls.Load())
}

type driveResult struct {
	st  workflow.DriveStatus
	err error
}

// Keep the host context separate from the operator request and join the
// driver before closing either handle, even if a test assertion fails.
func startDrive(t *testing.T, ctx context.Context, w *workflow.Workflow, ref workflow.DriveRef) <-chan driveResult {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	result := make(chan driveResult, 1)
	go func() {
		defer close(result)
		st, err := w.ExecuteDrive(ctx, ref)
		result <- driveResult{st, err}
	}()
	t.Cleanup(func() { cancel(); <-result })
	return result
}

func TestPreparedDrive_CancelDuringAction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "drain.db")
	s, operator := driveStore(t, path), driveStore(t, path)
	ref, err := s.PrepareDrive(ctx, driveID)
	require.NoError(t, err)
	started, interrupted, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	b := driveBuilder(s)
	b.AddNode("charge").WithActionFunc(func(c context.Context, _ *workflow.WorkflowData) error {
		close(started)
		<-c.Done()
		close(interrupted)
		select {
		case <-release:
			return c.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	done := startDrive(t, ctx, buildDrive(t, b), ref)
	select {
	case <-started:
	case early := <-done:
		t.Fatalf("driver returned before launch: %+v", early)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	request, err := operator.RequestCancel(ctx, ref, 42)
	require.NoError(t, err)
	require.True(t, request.Active && request.CancelRequested && !request.Drained)
	select {
	case <-interrupted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	during, err := operator.DriveStatus(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, request, during)
	close(release)
	out := <-done
	require.ErrorIs(t, out.err, context.Canceled)
	require.Equal(t, workflow.DriveStatus{Ref: ref, Epoch: 1, DrainedEpoch: 1, Reason: 42,
		CancelRequested: true, Drained: true, Terminal: true, Outcome: workflow.DriveCancelled}, out.st)
	confirmed, err := operator.DriveStatus(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, out.st, confirmed)
}

func TestPreparedDrive_Heartbeat(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "heartbeat.db")
	const ttl = 2 * time.Second
	s := driveStore(t, path, workflow.WithMultiProcess(), workflow.WithLeaseTTL(ttl), workflow.WithLeaseHeartbeat(150*time.Millisecond))
	peer := driveStore(t, path, workflow.WithMultiProcess(), workflow.WithLeaseTTL(ttl))
	ref, err := s.PrepareDrive(ctx, driveID)
	require.NoError(t, err)
	started, release := make(chan struct{}), make(chan struct{})
	b := driveBuilder(s)
	b.AddNode("charge").WithActionFunc(func(c context.Context, _ *workflow.WorkflowData) error {
		close(started)
		select {
		case <-release:
			return nil
		case <-c.Done():
			return c.Err()
		}
	})
	w := buildDrive(t, b).WithMultiProcessLocker("worker-a")
	done := startDrive(t, ctx, w, ref)
	select {
	case <-started:
	case early := <-done:
		t.Fatalf("driver returned before launch: %+v", early)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Wait for a recorded renewal beyond the original grant's lifetime.
	after := time.Now().Add(ttl)
	require.Eventually(t, func() bool {
		st, e := peer.DriveStatus(ctx, ref)
		return e == nil && st.Active && st.Epoch == 1 && st.LastRenewal.After(after)
	}, 7*time.Second, 50*time.Millisecond)
	other := driveBuilder(peer)
	other.AddNode("charge").WithActionFunc(func(context.Context, *workflow.WorkflowData) error { return nil })
	_, err = buildDrive(t, other).WithMultiProcessLocker("worker-b").ExecuteDrive(ctx, ref)
	require.ErrorIs(t, err, workflow.ErrClaimLost)
	close(release)
	out := <-done
	require.NoError(t, out.err)
	require.True(t, out.st.Terminal && !out.st.Active && out.st.LastRenewal.IsZero())
	require.Equal(t, workflow.DriveSucceeded, out.st.Outcome)
}

func TestPreparedDrive_ReferenceErrors(t *testing.T) {
	ctx := t.Context()
	s := driveStore(t, filepath.Join(t.TempDir(), "a.db"))
	other := driveStore(t, filepath.Join(t.TempDir(), "b.db"))
	ref, err := s.PrepareDrive(ctx, driveID)
	require.NoError(t, err)
	_, err = s.DriveStatus(ctx, workflow.DriveRef{})
	require.ErrorIs(t, err, workflow.ErrDriveRefStale)
	require.ErrorIs(t, err, workflow.ErrValidation)
	_, err = other.DriveStatus(ctx, ref)
	require.ErrorIs(t, err, workflow.ErrDriveStoreMismatch)
	own, err := other.PrepareDrive(ctx, driveID)
	require.NoError(t, err)
	_, err = other.RequestCancel(ctx, ref, 3)
	require.ErrorIs(t, err, workflow.ErrDriveStoreMismatch)
	b := driveBuilder(other)
	b.AddNode("charge").WithActionFunc(func(context.Context, *workflow.WorkflowData) error { return errors.New("unexpected call") })
	_, err = buildDrive(t, b).ExecuteDrive(ctx, ref)
	require.ErrorIs(t, err, workflow.ErrDriveStoreMismatch)
	st, err := other.DriveStatus(ctx, own)
	require.NoError(t, err)
	require.Equal(t, workflow.DriveStatus{Ref: own}, st)

	wait := driveBuilder(s)
	wait.AddWaitForSignal("wait", "ack")
	park, err := buildDrive(t, wait).ExecuteDrive(ctx, ref)
	require.ErrorIs(t, err, workflow.ErrSuspended)
	require.False(t, park.Terminal || park.Active)
	changed := driveBuilder(s)
	changed.AddWaitForSignal("other", "ack")
	_, err = buildDrive(t, changed).ExecuteDrive(ctx, ref)
	require.ErrorIs(t, err, workflow.ErrDefinitionChanged)
	st, err = s.DriveStatus(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, park, st)
}

func TestPreparedDrive_UnsupportedRetryBeforeAcquisition(t *testing.T) {
	ctx := t.Context()
	s := driveStore(t, filepath.Join(t.TempDir(), "retry.db"), workflow.WithMultiProcess())
	ref, err := s.PrepareDrive(ctx, driveID)
	require.NoError(t, err)
	b := driveBuilder(s)
	var calls atomic.Int32
	b.AddNode("charge").WithActionFunc(func(context.Context, *workflow.WorkflowData) error {
		calls.Add(1)
		return nil
	}).WithDurableRetry(workflow.DurableRetryPolicy{
		MaxAttempts: 2, InitialDelay: time.Second, MaxDelay: time.Second, Factor: 1, PolicyVersion: "v1",
	})
	_, err = buildDrive(t, b).WithMultiProcessLocker("host").ExecuteDrive(ctx, ref)
	require.ErrorIs(t, err, workflow.ErrValidation)
	st, err := s.DriveStatus(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, workflow.DriveStatus{Ref: ref}, st)
	require.Zero(t, calls.Load())
}

func TestPreparedDrive_FailureOutcomes(t *testing.T) {
	ctx := t.Context()
	for _, want := range []workflow.DriveOutcome{workflow.DriveFailed, workflow.DriveCompensationFailed} {
		s := driveStore(t, filepath.Join(t.TempDir(), "failed.db"))
		ref, err := s.PrepareDrive(ctx, driveID)
		require.NoError(t, err)
		b := driveBuilder(s)
		first := b.AddNode("charge").WithActionFunc(func(context.Context, *workflow.WorkflowData) error { return nil })
		if want == workflow.DriveCompensationFailed {
			first.WithCompensationFunc(func(context.Context, *workflow.WorkflowData) error { return errors.New("refund failed") })
		}
		b.AddNode("ship").DependsOn("charge").WithActionFunc(func(context.Context, *workflow.WorkflowData) error {
			return errors.New("shipment failed")
		})
		w := buildDrive(t, b)
		st, err := w.ExecuteDrive(ctx, ref)
		require.Error(t, err)
		require.Equal(t, workflow.DriveStatus{Ref: ref, Epoch: 1, Terminal: true, Outcome: want}, st)
		replay, err := w.ExecuteDrive(ctx, ref)
		require.NoError(t, err)
		require.Equal(t, st, replay)
	}
}

func TestPreparedDrive_HostInterruption(t *testing.T) {
	s := driveStore(t, filepath.Join(t.TempDir(), "host.db"))
	ref, err := s.PrepareDrive(t.Context(), driveID)
	require.NoError(t, err)
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	var calls atomic.Int32
	b := driveBuilder(s)
	b.AddNode("charge").WithActionFunc(func(c context.Context, _ *workflow.WorkflowData) error {
		if calls.Add(1) == 1 {
			interrupt()
			return c.Err()
		}
		return nil
	})
	w := buildDrive(t, b)
	st, err := w.ExecuteDrive(ctx, ref)
	require.ErrorIs(t, err, workflow.ErrInterrupted)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, st.Terminal)
	require.Equal(t, workflow.DriveStatus{Ref: ref, Epoch: 1}, st)
	stored, err := s.DriveStatus(t.Context(), ref)
	require.NoError(t, err)
	require.Equal(t, st, stored)

	resumed, err := w.ExecuteDrive(t.Context(), ref)
	require.NoError(t, err)
	require.Equal(t, workflow.DriveStatus{Ref: ref, Epoch: 2, Terminal: true, Outcome: workflow.DriveSucceeded}, resumed)
	require.EqualValues(t, 2, calls.Load())
}

// Restore a closed database to a point before a second preparation. Both
// references are genuine, but only the first exists in the restored image.
func TestPreparedDrive_UnknownRefSameDatabase(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "orders.db")
	s, err := workflow.NewSQLiteStore(path)
	require.NoError(t, err)
	first, err := s.PrepareDrive(ctx, driveID)
	require.NoError(t, s.Close())
	require.NoError(t, err)
	image, err := os.ReadFile(path)
	require.NoError(t, err)

	s, err = workflow.NewSQLiteStore(path)
	require.NoError(t, err)
	const laterID = "wf-drive-order-43"
	later, err := s.PrepareDrive(ctx, laterID)
	require.NoError(t, s.Close())
	require.NoError(t, err)

	restoredPath := filepath.Join(dir, "restored.db")
	require.NoError(t, os.WriteFile(restoredPath, image, 0o600))
	restored := driveStore(t, restoredPath)
	known, err := restored.DriveStatus(ctx, first)
	require.NoError(t, err)
	require.Equal(t, first, known.Ref)
	_, err = restored.DriveStatus(ctx, later)
	require.ErrorIs(t, err, workflow.ErrDriveRefStale)
	require.NotErrorIs(t, err, workflow.ErrDriveStoreMismatch)
	_, err = restored.RequestCancel(ctx, later, 1)
	require.ErrorIs(t, err, workflow.ErrDriveRefStale)
}

func TestPreparedDrive_ResolveRetry(t *testing.T) {
	ctx := t.Context()
	s := driveStore(t, filepath.Join(t.TempDir(), "resolve.db"))
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	b := driveBuilder(s)
	b.AddNode("charge").WithActionFunc(func(ctx context.Context, _ *workflow.WorkflowData) error { cancel(); return ctx.Err() }).WithDurableRetry(workflow.DurableRetryPolicy{
		MaxAttempts: 1, InitialDelay: time.Second, MaxDelay: time.Second, Factor: 1, PolicyVersion: "v1",
	})
	ref, e := s.PrepareDrive(ctx, driveID)
	require.NoError(t, e)
	w := buildDrive(t, b)
	st, e := w.ExecuteDrive(run, ref)
	require.Error(t, e)
	require.True(t, st.Indeterminate)
	require.False(t, st.Terminal)
	rec, e := s.RequestDriveAttemptResolution(ctx, ref, "charge", 1, workflow.ResolveFailed, "order-123")
	require.NoError(t, e)
	require.Equal(t, workflow.ResolutionPending, rec.State)
	st, e = w.ExecuteDrive(ctx, ref)
	require.Error(t, e)
	require.True(t, st.Terminal)
	require.Equal(t, workflow.DriveFailed, st.Outcome)
	require.False(t, st.Indeterminate)
	rec, e = s.RequestDriveAttemptResolution(ctx, ref, "charge", 1, workflow.ResolveFailed, "order-123")
	require.NoError(t, e)
	require.Equal(t, workflow.ResolutionApplied, rec.State)
}
