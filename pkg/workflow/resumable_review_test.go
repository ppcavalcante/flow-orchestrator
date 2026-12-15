package workflow

// Reproducers from the R3d-1 review (round 1), kept as regression tests.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResumableReview_SoleInterruptedNode(t *testing.T) {
	for _, seed := range []bool{false, true} {
		s := readySQLite(t)
		b := readyBuilder()
		host, cancel := context.WithCancel(context.Background())
		defer cancel()
		b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { cancel(); return ctx.Err() })
		w := readyWF(t, b, s)
		if seed {
			d := NewWorkflowData("rw")
			d.setReserved(defDigestKey, w.dag.DefinitionDigest())
			d.SetNodeStatus("a", Running)
			require.NoError(t, s.Save(d))
		}
		require.ErrorIs(t, w.ExecuteResumable(host), ErrInterrupted)
		assert.Equal(t, Pending, readyStatus(t, s, "a"), "seeded running = %v", seed)
	}
}
func TestResumableReview_FailedInterruptSync(t *testing.T) {
	s := &syncFailStore{InMemoryStore: NewInMemoryStore()}
	b := readyBuilder()
	host, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { s.fail.Store(true); cancel(); return ctx.Err() })
	err := readyWF(t, b, s).ExecuteResumable(host)
	assert.NotErrorIs(t, err, ErrInterrupted)
	assert.ErrorContains(t, err, "disk gone")
}
func TestResumableReview_StolenDuringInterrupt(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	ss := openSharedLeaseStores(t, 2, clk)
	b := readyBuilder()
	host, cancel := context.WithCancel(context.Background())
	defer cancel()
	var claimErr error
	b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		clk.Advance(6 * time.Second)
		_, claimErr = ss[1].Claim(context.Background(), "rw", "other")
		cancel()
		return ctx.Err()
	})
	err := readyWF(t, b, ss[0]).WithMultiProcessLocker("worker").ExecuteResumable(host)
	require.NoError(t, claimErr)
	assert.ErrorIs(t, err, ErrFencedOut)
	assert.NotErrorIs(t, err, ErrInterrupted)
}
func TestResumableReview_TimeoutDuringDrainWithRetries(t *testing.T) {
	s := NewInMemoryStore()
	b := readyBuilder()
	host, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.AddNode("a").WithRetries(1).WithTimeout(20 * time.Millisecond).WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		<-ctx.Done()
		cancel()
		return ctx.Err()
	})
	err := readyWF(t, b, s).ExecuteResumable(host)
	var ee *ExecutionError
	assert.ErrorAs(t, err, &ee)
	assert.NotErrorIs(t, err, ErrInterrupted)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, Failed, readyStatus(t, s, "a"))
}
func TestResumableReview_CustomCause(t *testing.T) {
	for _, lock := range []bool{false, true} {
		s := NewInMemoryStore()
		b := readyBuilder()
		shutdown := errors.New("host shutting down")
		host, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { cancel(shutdown); return context.Cause(ctx) })
		w := readyWF(t, b, s)
		if lock {
			w.Locker = ctxLocker{}
			cancel(shutdown)
		}
		err := w.ExecuteResumable(host)
		require.ErrorIs(t, err, ErrInterrupted)
		require.ErrorIs(t, err, shutdown)
		assert.ErrorIs(t, err, context.Canceled)
	}
}
func TestResumableReview_InterruptedParkWithSuccessor(t *testing.T) {
	s := NewInMemoryStore()
	b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
	host, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.AddWaitForSignal("a", "go")
	b.AddNode("b").DependsOn("a").WithAction(readyNoop())
	b.AddNode("z").WithActionFunc(func(context.Context, *WorkflowData) error { cancel(); return nil })
	err := readyWF(t, b, s).ExecuteResumable(host)
	require.Equal(t, Waiting, readyStatus(t, s, "a"))
	require.Equal(t, Completed, readyStatus(t, s, "z"))
	assert.ErrorIs(t, err, ErrSuspended)
	assert.NotErrorIs(t, err, ErrInterrupted)
}
func TestResumableReview_InterruptedBeforeWake(t *testing.T) {
	s := NewInMemoryStore()
	b := readyBuilder()
	b.AddWaitForSignal("a", "go")
	w := readyWF(t, b, s)
	require.ErrorIs(t, w.ExecuteResumable(context.Background()), ErrSuspended)
	require.NoError(t, w.DeliverSignal(Signal{ID: "sig", Name: "go", Payload: "ok"}))
	host, cancel := context.WithCancel(context.Background())
	cancel()
	err := w.ExecuteResumable(host)
	assert.ErrorIs(t, err, ErrInterrupted)
	assert.NotErrorIs(t, err, ErrSuspended)
	require.NoError(t, w.ExecuteResumable(context.Background()))
}

func TestResumableReview_ChildInterruptionIsNotParentInterruption(t *testing.T) {
	s := NewInMemoryStore()
	ib := readyBuilder().WithWorkflowID("inner")
	childCtx, stopChild := context.WithCancel(context.Background())
	defer stopChild()
	ib.AddNode("child").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { stopChild(); return ctx.Err() })
	inner := readyWF(t, ib, s)
	b := readyBuilder()
	comp := 0
	b.AddNode("step").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp++; return nil })
	b.AddNode("caller").DependsOn("step").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { return inner.ExecuteResumable(childCtx) })
	err := readyWF(t, b, s).ExecuteResumable(context.Background())
	require.ErrorIs(t, err, ErrRolledBack)
	require.Equal(t, 1, comp)
	require.Equal(t, Failed, readyStatus(t, s, "caller"))
	assert.NotErrorIs(t, err, ErrInterrupted)
}
func TestResumableReview_CauseMatchingSuspended(t *testing.T) {
	s := NewInMemoryStore()
	b := readyBuilder()
	comp := 0
	host, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cause := errors.Join(errors.New("host parking"), ErrSuspended)
	b.AddNode("step").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp++; return nil })
	b.AddNode("a").DependsOn("step").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { cancel(cause); return context.Cause(ctx) })
	err := readyWF(t, b, s).ExecuteResumable(host)
	assert.ErrorIs(t, err, ErrInterrupted)
	assert.NotErrorIs(t, err, ErrRolledBack)
	assert.Zero(t, comp)
	assert.Equal(t, Pending, readyStatus(t, s, "a"))
}
