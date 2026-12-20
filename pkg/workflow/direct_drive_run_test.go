package workflow

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func directPeers(t *testing.T, opts ...SQLiteOption) (*SQLiteStore, *SQLiteStore, driveRef) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prepared.db")
	a, b := directTestStore(t, path, opts...), directTestStore(t, path, opts...)
	ref, err := a.prepareDirectDrive(context.Background(), preparedID)
	require.NoError(t, err)
	return a, b, ref
}

func directPass(t *testing.T, w *Workflow, ref driveRef) *directRun {
	t.Helper()
	ctx := context.Background()
	o, err := w.openDirectDrive(ctx, ref)
	require.NoError(t, err)
	require.False(t, o.status.Terminal)
	r := w.newDirectRun(ctx, o)
	t.Cleanup(r.close)
	return r
}

func TestDirectRun_PinBoundaries(t *testing.T) {
	a, _, ref := directPeers(t, WithMultiProcess())
	ctx := context.Background()
	w := directPinWorkflow(t, a, preparedID, false)
	w.Locker = &compositeLocker{local: defaultLocker, outer: &claimLocker{store: a}}
	_, err := w.openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrValidation)
	w.WithMultiProcessLocker("worker")
	o, err := w.openDirectDrive(ctx, ref)
	require.NoError(t, err)
	defer o.unlock()
	// A lapsed lease must still match active_token exactly. Use a
	// different token first, then saturate both counters together.
	_, err = a.db.Exec(`DROP TRIGGER trg_direct_leases_workflow_id_UPDATE;
 UPDATE leases SET fencing_token=2,expiry=0,lease_rev=lease_rev+1`)
	require.NoError(t, err)
	_, err = w.openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, errDirectCorrupt)
	_, err = a.db.Exec(`DROP TRIGGER trg_direct_update;
 UPDATE direct_drives SET active_token=9223372036854775807;
 UPDATE leases SET fencing_token=9223372036854775807,lease_rev=lease_rev+1`)
	require.NoError(t, err)
	_, err = w.openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, errDirectCorrupt)
	sp, _, sref := directPeers(t)
	other := directPinWorkflow(t, sp, preparedID, false)
	prior, err := other.openDirectDrive(ctx, sref)
	require.NoError(t, err)
	prior.unlock()
	_, err = sp.db.Exec("DROP TRIGGER trg_direct_update; UPDATE direct_drives SET epoch=?,active_epoch=?", int64(math.MaxInt64), int64(math.MaxInt64))
	require.NoError(t, err)
	_, err = other.openDirectDrive(ctx, sref)
	require.ErrorIs(t, err, errDirectCorrupt)
}

func TestDirectRun_MissedWake(t *testing.T) {
	a, b, ref := directPeers(t)
	ctx := context.Background()
	w := directPinWorkflow(t, a, preparedID, false)
	r := directPass(t, w, ref)
	require.NoError(t, r.forward(ctx))
	_, err := b.requestCancel(ctx, ref, 7)
	require.NoError(t, err)
	// No watcher, no cancellation notification. Only the admission
	// snapshot can detect the request on the other handle.
	require.NoError(t, r.ctx.Err())
	require.ErrorIs(t, r.forward(ctx), errAdmissionCancelled)
	require.ErrorIs(t, r.runPass(), context.Canceled)
	require.Equal(t, readyCancelled, r.result)
}

func TestDirectRun_ChoiceAndComposite(t *testing.T) {
	for _, choice := range []bool{false, true} {
		a, b, ref := directPeers(t)
		var late atomic.Bool
		cancel := func() error {
			_, err := b.requestCancel(context.Background(), ref, 99)
			return err
		}
		g := readyBuilder().WithWorkflowID(preparedID)
		if choice {
			g.AddChoice("c").When(func(*WorkflowData) bool { return cancel() != nil }, "p").When(func(*WorkflowData) bool { late.Store(true); return true }, "q")
			g.AddNode("p").WithAction(readyNoop())
			g.AddNode("q").WithAction(readyNoop())
		} else {
			g.AddNode("n").WithAction(NewCompositeAction(
				ActionFunc(func(context.Context, *WorkflowData) error { return cancel() }),
				ActionFunc(func(context.Context, *WorkflowData) error { late.Store(true); return nil })))
		}
		r := directPass(t, readyWF(t, g, a), ref)
		require.ErrorIs(t, r.runPass(), context.Canceled)
		require.False(t, late.Load())
		require.Equal(t, readyCancelled, r.result)
	}
}

func TestDirectRun_CancelThenHaltRecovery(t *testing.T) {
	a, b, ref := directPeers(t)
	g := readyBuilder().WithWorkflowID(preparedID)
	var calls atomic.Int32
	g.AddNode("n").WithActionFunc(func(context.Context, *WorkflowData) error {
		calls.Add(1)
		if _, err := b.requestCancel(context.Background(), ref, 13); err != nil {
			return err
		}
		return errors.New("late hard failure")
	})
	w := readyWF(t, g, a)
	r := directPass(t, w, ref)
	require.ErrorIs(t, r.runPass(), context.Canceled)
	require.Equal(t, directStopping, r.status.State)
	require.Equal(t, directStopCancel, r.status.StopTrigger)
	r.close()
	changed := directPinWorkflow(t, b, preparedID, true).WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { panic("migration on stop") })
	_, err := changed.openDirectDrive(context.Background(), ref)
	require.ErrorIs(t, err, ErrDefinitionChanged)
	w.WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { panic("migration on stop") })
	recovered := directPass(t, w, ref)
	require.ErrorIs(t, recovered.runPass(), context.Canceled)
	require.Equal(t, readyCancelled, recovered.result)
	st, _ := recovered.data.GetNodeStatus("n")
	require.Equal(t, Failed, st)
	require.EqualValues(t, 1, calls.Load())
}

func TestDirectRun_RetryWait(t *testing.T) {
	a, b, ref := directPeers(t)
	g := readyBuilder().WithWorkflowID(preparedID)
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	g.AddNode("n").WithAction(NewRetryableAction(ActionFunc(func(context.Context, *WorkflowData) error {
		calls.Add(1)
		started <- struct{}{}
		return errors.New("retry")
	}), 1, time.Minute))
	r := directPass(t, readyWF(t, g, a), ref)
	done := make(chan error, 1)
	go func() { done <- r.runPass() }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no admission")
	}
	_, err := b.requestCancel(context.Background(), ref, 0)
	require.NoError(t, err)
	select {
	case err = <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("backoff not interrupted")
	}
	require.EqualValues(t, 1, calls.Load())
}

func TestDirectRun_AtomicMarker(t *testing.T) {
	a, b, ref := directPeers(t)
	g := readyBuilder().WithWorkflowID(preparedID)
	var undone atomic.Int32
	g.AddNode("a").WithAction(readyNoop()).WithCompensation(ActionFunc(func(context.Context, *WorkflowData) error { undone.Add(1); return nil }))
	g.AddNode("b").DependsOn("a").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("halt") })
	r := directPass(t, readyWF(t, g, a), ref)
	_, err := b.db.Exec(`CREATE TRIGGER suppress_marker BEFORE UPDATE ON workflows WHEN NEW.rolling_back=1 BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	require.Error(t, r.runPass())
	require.Zero(t, r.result)
	require.Zero(t, undone.Load())
	st, err := b.driveStatus(context.Background(), ref)
	require.NoError(t, err)
	require.Zero(t, st.StopTrigger)
	d, err := b.Load(preparedID)
	require.NoError(t, err)
	require.False(t, d.IsRollingBack())
	status, _ := d.GetNodeStatus("b")
	require.NotEqual(t, Failed, status)
}
