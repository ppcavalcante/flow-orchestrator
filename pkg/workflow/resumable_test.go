package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockOnce blocks its first call until its context ends (returning the context's error) and completes every later
// call at once: a node a host interruption stops, then a resume finishes. entered closes when the first call starts.
func blockOnce(calls *atomic.Int32, entered chan struct{}) func(context.Context, *WorkflowData) error {
	return func(ctx context.Context, _ *WorkflowData) error {
		if calls.Add(1) == 1 {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
}

// interruptAfter runs ExecuteResumable and cancels its context once node has committed and the blocking action has
// started (entered), so the interruption reaches a running action; it returns the drive's error.
func interruptAfter(t *testing.T, w *Workflow, s WorkflowStore, node string, entered <-chan struct{}) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.ExecuteResumable(ctx) }()
	require.Eventually(t, func() bool { return statusNow(s, node) == Completed }, 10*time.Second, 5*time.Millisecond)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the blocking action never started")
	}
	cancel()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupted drive did not return")
		return nil
	}
}

// bounded is a resume's context: a drive that hangs fails the test instead of the suite.
func bounded(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// entering wraps a blocking action so it closes entered as it starts.
func entering(entered chan struct{}, f func(context.Context, *WorkflowData) error) func(context.Context, *WorkflowData) error {
	return func(ctx context.Context, d *WorkflowData) error {
		close(entered)
		return f(ctx, d)
	}
}

// The consumer's acceptance: B and its dependent commit while A runs; the host stops; a restart skips B and resumes A.
func TestResumable_InterruptKeepsCommittedAndResumesTheRest(t *testing.T) {
	s := readySQLite(t)
	var a, b2 atomic.Int32
	entered := make(chan struct{})
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(blockOnce(&a, entered))
	b.AddNode("b1").WithAction(readyNoop())
	b.AddNode("b2").WithActionFunc(func(context.Context, *WorkflowData) error { b2.Add(1); return nil }).DependsOn("b1")
	b.AddNode("after").WithAction(readyNoop()).DependsOn("a", "b2")

	err := interruptAfter(t, readyWF(t, b, s), s, "b2", entered)
	require.ErrorIs(t, err, ErrInterrupted)
	require.ErrorIs(t, err, context.Canceled)
	for n, want := range map[string]NodeStatus{"a": Pending, "b1": Completed, "b2": Completed, "after": Pending} {
		assert.Equal(t, want, readyStatus(t, s, n), n)
	}
	d, lerr := s.Load("rw")
	require.NoError(t, lerr)
	assert.False(t, d.IsRollingBack())

	require.NoError(t, readyWF(t, b, s).ExecuteResumable(bounded(t)))
	assert.Equal(t, int32(2), a.Load(), "the interrupted node runs again")
	assert.Equal(t, int32(1), b2.Load(), "a committed node never runs again")
	assert.Equal(t, Completed, readyStatus(t, s, "after"))
}

// Interruption alone never compensates: the saga keeps its committed step and resumes forward.
func TestResumable_SagaInterruptCompensatesNothing(t *testing.T) {
	s := readySQLite(t)
	var comp, x atomic.Int32
	entered := make(chan struct{})
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp.Add(1); return nil })
	b.AddNode("x").WithActionFunc(blockOnce(&x, entered))

	require.ErrorIs(t, interruptAfter(t, readyWF(t, b, s), s, "a", entered), ErrInterrupted)
	assert.Zero(t, comp.Load())
	d, err := s.Load("rw")
	require.NoError(t, err)
	assert.False(t, d.IsRollingBack())
	assert.Equal(t, Pending, readyStatus(t, s, "x"))

	require.NoError(t, readyWF(t, b, s).ExecuteResumable(bounded(t)))
	assert.Zero(t, comp.Load())
	assert.Equal(t, Completed, readyStatus(t, s, "x"))
}

// A genuine failure during the drain takes precedence over the interruption.
func TestResumable_FailureDuringDrainWins(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	entered := make(chan struct{})
	b.AddNode("done").WithAction(readyNoop())
	b.AddNode("a").WithActionFunc(entering(entered, func(ctx context.Context, _ *WorkflowData) error {
		<-ctx.Done()
		return errors.New("downstream refused the request")
	}))
	err := interruptAfter(t, readyWF(t, b, s), s, "done", entered)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrInterrupted)
	var ee *ExecutionError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, Failed, readyStatus(t, s, "a"))
}

// A node's own timeout is a failure, not an interruption, even under ExecuteResumable.
func TestResumable_OwnTimeoutIsAFailure(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	b.AddNode("a").WithTimeout(20 * time.Millisecond).WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		<-ctx.Done()
		return ctx.Err()
	})
	err := readyWF(t, b, s).ExecuteResumable(context.Background())
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrInterrupted)
	assert.Equal(t, Failed, readyStatus(t, s, "a"))
}

// A drain that settles the run reports that outcome, not an interruption.
func TestResumable_DrainThatSettlesReportsTheOutcome(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	entered := make(chan struct{})
	b.AddNode("first").WithAction(readyNoop())
	b.AddNode("a").WithActionFunc(entering(entered, func(ctx context.Context, _ *WorkflowData) error {
		<-ctx.Done() // finishes its work anyway
		return nil
	}))
	require.NoError(t, interruptAfter(t, readyWF(t, b, s), s, "first", entered))
	assert.Equal(t, Completed, readyStatus(t, s, "a"))
}

// A host that is already gone (here a passed deadline) starts nothing.
func TestResumable_ExpiredContextRunsNothing(t *testing.T) {
	s := readySQLite(t)
	var calls atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { calls.Add(1); return nil })
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	err := readyWF(t, b, s).ExecuteResumable(ctx)
	require.ErrorIs(t, err, ErrInterrupted)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Zero(t, calls.Load())
	require.NoError(t, readyWF(t, b, s).ExecuteResumable(bounded(t)))
	assert.Equal(t, int32(1), calls.Load())
}

// A level graph keeps Execute's semantics: ExecuteResumable refuses it before it acquires anything.
func TestResumable_RefusesALevelGraph(t *testing.T) {
	ctx := context.Background()
	mp := mkFaultStore(t, WithMultiProcess())
	var calls atomic.Int32
	b := NewWorkflowBuilder().WithWorkflowID("rw")
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { calls.Add(1); return nil })
	require.ErrorIs(t, readyWF(t, b, mp).WithMultiProcessLocker("A").ExecuteResumable(ctx), ErrValidation)
	assert.Zero(t, calls.Load())
	tok, err := mp.Claim(ctx, "rw", "B")
	require.NoError(t, err)
	assert.Equal(t, int64(1), int64(tok), "refused before the locker took a claim")
}

// A run whose rollback started only resumes the rollback, even when the host is already gone.
func TestResumable_RollingBackRunOnlyResumesRollback(t *testing.T) {
	s := readySQLite(t)
	var comp, x atomic.Int32
	entered := make(chan struct{})
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp.Add(1); return nil })
	b.AddNode("x").WithActionFunc(blockOnce(&x, entered))
	require.ErrorIs(t, interruptAfter(t, readyWF(t, b, s), s, "a", entered), ErrInterrupted)

	d, err := s.Load("rw")
	require.NoError(t, err)
	d.SetRollingBack(true)
	d.SetTriggerCause(TriggerCanceled)
	require.NoError(t, s.Save(d))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, readyWF(t, b, s).ExecuteResumable(ctx), ErrRolledBack)
	assert.Equal(t, int32(1), comp.Load())
	assert.Equal(t, int32(1), x.Load(), "nothing runs forward")
}

// Only the drive ExecuteResumable started is resumable: a ready saga an action drives with Execute keeps Execute's
// caller-cancel behaviour (it rolls back), while the outer run is interrupted.
func TestResumable_NestedDriveKeepsItsOwnSemantics(t *testing.T) {
	s := readySQLite(t)
	var innerComp atomic.Int32
	ib := NewWorkflowBuilder().WithWorkflowID("inner").WithExecutionMode(DurableReadyNodes)
	ib.AddNode("step").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error {
		innerComp.Add(1)
		return nil
	})
	ib.AddNode("wait").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { <-ctx.Done(); return ctx.Err() })
	inner := readyWF(t, ib, s)

	var innerErr error
	b := readyBuilder()
	b.AddNode("first").WithAction(readyNoop())
	b.AddNode("outer").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		innerErr = inner.Execute(ctx)
		return innerErr
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- readyWF(t, b, s).ExecuteResumable(ctx) }()
	require.Eventually(t, func() bool {
		d, err := s.Load("inner")
		if err != nil {
			return false
		}
		st, _ := d.GetNodeStatus("step")
		return st == Completed
	}, 10*time.Second, 5*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, ErrInterrupted)
	require.ErrorIs(t, innerErr, ErrRolledBack)
	assert.Equal(t, int32(1), innerComp.Load())
}

// What the drained results settle without running anything is committed: a tolerated failure during the drain
// skips its success-only dependent, so the run is settled, not interrupted.
func TestResumable_DrainSettlementIsCommitted(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	entered := make(chan struct{})
	b.AddNode("first").WithAction(readyNoop())
	b.AddNode("a").WithContinueOnError().WithActionFunc(entering(entered, func(ctx context.Context, _ *WorkflowData) error {
		<-ctx.Done()
		return errors.New("a tolerated failure")
	}))
	b.AddNode("s").WithAction(readyNoop()).DependsOnSuccess("a")
	require.NoError(t, interruptAfter(t, readyWF(t, b, s), s, "first", entered))
	assert.Equal(t, Failed, readyStatus(t, s, "a"))
	assert.Equal(t, Skipped, readyStatus(t, s, "s"))
}

// ctxLocker is a contended lock: it gives up when the caller's context ends.
type ctxLocker struct{}

func (ctxLocker) Acquire(ctx context.Context, _ string) (func(), error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A host that leaves while the drive waits for its lock is an interruption: nothing ran or changed.
func TestResumable_HostGoneWhileWaitingForTheLock(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	w := readyWF(t, b, s)
	w.Locker = ctxLocker{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := w.ExecuteResumable(ctx)
	require.ErrorIs(t, err, ErrInterrupted)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, lerr := s.Load("rw")
	require.ErrorIs(t, lerr, ErrNotFound)
}

// The interruption's checkpoint proves ownership even when it has nothing to write: here the journal already holds
// the drive's state, and a claim stolen during the drain still fails the interruption with ErrFencedOut.
func TestResumable_EmptyInterruptCheckpointStillChecksTheClaim(t *testing.T) {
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
	w := readyWF(t, b, ss[0]).WithMultiProcessLocker("worker")
	seed := NewWorkflowData("rw")
	seed.setReserved(defDigestKey, w.dag.DefinitionDigest())
	seed.SetNodeStatus("a", Pending)
	require.NoError(t, ss[0].Save(seed))

	err := w.ExecuteResumable(host)
	require.NoError(t, claimErr)
	assert.ErrorIs(t, err, ErrFencedOut)
	assert.NotErrorIs(t, err, ErrInterrupted)
}
