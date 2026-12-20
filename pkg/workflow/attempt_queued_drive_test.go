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

// M26 R4d-3b: the queued durable drive, end to end except dispatch. "rq" is enqueued and claimed by A on handle a
// (newAQ); each later drive claims it on handle b through the queue scan.

func qdPolicy(max uint32) DurableRetryPolicy {
	return DurableRetryPolicy{MaxAttempts: max, InitialDelay: time.Minute, MaxDelay: time.Minute, Factor: 1,
		PolicyVersion: "v1"}
}

// qdWorkflow builds "rq" with a durable node "a" running fn and a dependent "b".
func qdWorkflow(t *testing.T, s *SQLiteStore, p DurableRetryPolicy, fn func(context.Context, *WorkflowData) error,
	more func(*WorkflowBuilder)) *Workflow {
	t.Helper()
	b := NewWorkflowBuilder().WithWorkflowID("rq").WithExecutionMode(DurableReadyNodes)
	b.AddNode("a").WithAction(ActionFunc(fn)).WithDurableRetry(p)
	b.AddNode("b").WithAction(readyNoop()).DependsOn("a")
	if more != nil {
		more(b)
	}
	return readyWF(t, b, s)
}

func newQD(t *testing.T) *aqFix {
	t.Helper()
	openRetryDispatch(t)
	return newAQ(t)
}

// driveA binds w's run at its first dispatch (prepareQueuedDurable) and drives w (built on handle a) under the
// fixture's first claim.
func (f *aqFix) driveA(w *Workflow, input []byte) queueDriveResult {
	f.t.Helper()
	require.NoError(f.t, prepareQueuedDurable(f.a, w.dag, "rq", f.c, input))
	res, err := w.driveQueuedWith(context.Background(), f.a, f.c, 3, input)
	require.NoError(f.t, err)
	return res
}

// reclaimB claims rq on handle b through the queue scan and drives w (built on b) under that claim.
func (f *aqFix) reclaimB(w *Workflow) queueDriveResult {
	f.t.Helper()
	it, err := f.claim()
	require.NoError(f.t, err)
	require.Equal(f.t, "rq", it.WorkflowID)
	res, err := w.driveQueued(context.Background(), f.b, f.b.handleClaim("rq"), 3)
	require.NoError(f.t, err)
	return res
}

func (f *aqFix) events(node string) []AttemptKind {
	f.t.Helper()
	page, err := f.b.AttemptEvents(context.Background(), "rq", node, 0, 100)
	require.NoError(f.t, err)
	var kinds []AttemptKind
	for _, e := range page.Events {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

func (f *aqFix) active() int {
	return f.count(`SELECT COALESCE((SELECT active FROM attempt_runs WHERE workflow_id = 'rq'), -1)`)
}

func flaky(n *atomic.Int32, failures int32) func(context.Context, *WorkflowData) error {
	return func(context.Context, *WorkflowData) error {
		if n.Add(1) <= failures {
			return errors.New("transient")
		}
		return nil
	}
}

func TestQueuedDurable_SuccessRetiresInItsSettlement(t *testing.T) {
	f := newQD(t)
	var runs atomic.Int32
	res := f.driveA(qdWorkflow(t, f.a, qdPolicy(3), flaky(&runs, 0), nil), nil)
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.True(t, res.Executed)
	assert.EqualValues(t, 1, runs.Load())
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptSucceeded}, f.events("a"))
	assert.Equal(t, 0, f.active(), "retired with the terminal settlement")
}

func TestQueuedDurable_TheInputIsBoundWithTheBinding(t *testing.T) {
	f := newQD(t)
	var got atomic.Value
	fn := func(_ context.Context, d *WorkflowData) error {
		v, _ := d.Get("x")
		got.Store(v)
		return nil
	}
	res := f.driveA(qdWorkflow(t, f.a, qdPolicy(3), fn, nil), []byte(`{"x":"seeded"}`))
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.Equal(t, "seeded", got.Load())
}

func TestQueuedDurable_AReservedInputKeyIsRefusedBeforeBinding(t *testing.T) {
	f := newQD(t)
	w := qdWorkflow(t, f.a, qdPolicy(3), flaky(new(atomic.Int32), 0), nil)
	err := prepareQueuedDurable(f.a, w.dag, "rq", f.c, []byte(`{"`+defDigestKey+`":"x"}`))
	require.ErrorIs(t, err, errBadQueuedInput)
	assert.Equal(t, -1, f.active(), "never bound")
}

func TestQueuedDurable_ARetryParksReleasedAndRunsAgainOnlyWhenDue(t *testing.T) {
	f := newQD(t)
	var runs atomic.Int32
	res := f.driveA(qdWorkflow(t, f.a, qdPolicy(3), flaky(&runs, 1), nil), nil)
	require.Equal(t, DispositionParked, res.Disposition)
	r := f.park()
	assert.True(t, r.parked)
	assert.Equal(t, int64(parkRetry), r.reason.Int64)
	assert.Equal(t, f.now()+int64(time.Minute), r.wakeAt.Int64, "the deferred retry's wake")
	assert.Empty(t, r.owner, "released")
	assert.Equal(t, 1, f.active())

	_, err := f.claim()
	require.ErrorIs(t, err, ErrNoWork, "not due")
	f.clk.Advance(time.Minute)
	res = f.reclaimB(qdWorkflow(t, f.b, qdPolicy(3), flaky(&runs, 1), nil))
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.EqualValues(t, 2, runs.Load())
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptStarted, AttemptSucceeded}, f.events("a"))
	assert.Equal(t, 0, f.active())
}

func TestQueuedDurable_ACancellationDuringBackoffClosesTheRetryWithNoEvent(t *testing.T) {
	f := newQD(t)
	var runs atomic.Int32
	require.Equal(t, DispositionParked, f.driveA(qdWorkflow(t, f.a, qdPolicy(3), flaky(&runs, 1), nil), nil).Disposition)
	requested, err := f.b.CancelRunning("rq")
	require.NoError(t, err)
	require.True(t, requested)
	res := f.reclaimB(qdWorkflow(t, f.b, qdPolicy(3), flaky(&runs, 1), nil))
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.EqualValues(t, 1, runs.Load(), "never run again")
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying}, f.events("a"), "the close adds no event")
	assert.Equal(t, int(AttemptStateClosed), f.count(`SELECT state FROM node_attempts WHERE workflow_id = 'rq' AND node_name = 'a'`))
	assert.Equal(t, 0, f.active())
}

func TestQueuedDurable_ACancellationWithCompensationRollsBackUnderTheClaim(t *testing.T) {
	f := newQD(t)
	var runs, undone atomic.Int32
	more := func(b *WorkflowBuilder) {
		b.AddNode("c").WithAction(readyNoop()).WithCompensation(ActionFunc(counting(&undone, nil)))
		b.AddNode("a2").WithAction(readyNoop()).DependsOn("c", "a")
	}
	require.Equal(t, DispositionParked, f.driveA(qdWorkflow(t, f.a, qdPolicy(3), flaky(&runs, 1), more), nil).Disposition)
	_, err := f.b.CancelRunning("rq")
	require.NoError(t, err)
	res := f.reclaimB(qdWorkflow(t, f.b, qdPolicy(3), flaky(&runs, 1), more))
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.EqualValues(t, 1, undone.Load(), "the completed step is compensated")
	assert.EqualValues(t, 1, runs.Load())
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying}, f.events("a"))
	rb, tc := 0, 0
	require.NoError(t, f.b.db.QueryRow(`SELECT rolling_back, trigger_cause FROM workflows WHERE id = 'rq'`).Scan(&rb, &tc))
	assert.Equal(t, []int{1, int(TriggerCanceled)}, []int{rb, tc})
	assert.Equal(t, 0, f.active())
}

func TestQueuedDurable_AReservationAfterACancellationIsRefusedInItsTransaction(t *testing.T) {
	f := newQD(t)
	var runs atomic.Int32
	b := NewWorkflowBuilder().WithWorkflowID("rq").WithExecutionMode(DurableReadyNodes)
	b.AddNode("p").WithActionFunc(func(context.Context, *WorkflowData) error {
		_, err := f.b.CancelRunning("rq")
		return err
	})
	b.AddNode("a").WithAction(ActionFunc(flaky(&runs, 0))).WithDurableRetry(qdPolicy(3)).DependsOn("p")
	res := f.driveA(readyWF(t, b, f.a), nil)
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.EqualValues(t, 0, runs.Load(), "never invoked")
	assert.Empty(t, f.events("a"), "never reserved")
	assert.Equal(t, int(AttemptStateNever), f.count(`SELECT state FROM node_attempts WHERE workflow_id = 'rq' AND node_name = 'a'`))
}

func TestQueuedDurable_AnInvocationAfterACancellationIsAbandoned(t *testing.T) {
	f := newQD(t)
	var runs atomic.Int32
	queuedAdmitHookForTest = func() {
		_, err := f.b.CancelRunning("rq")
		assert.NoError(t, err)
	}
	t.Cleanup(func() { queuedAdmitHookForTest = nil })
	res := f.driveA(qdWorkflow(t, f.a, qdPolicy(3), flaky(&runs, 0), nil), nil)
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.EqualValues(t, 0, runs.Load(), "refused at its admission")
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptAbandoned}, f.events("a"), "its number consumed")
	assert.Equal(t, int(AttemptStateClosed), f.count(`SELECT state FROM node_attempts WHERE workflow_id = 'rq' AND node_name = 'a'`))
	assert.Equal(t, 0, f.active())
}

func TestQueuedDurable_ThroughDispatchParksThenRunsWhenDue(t *testing.T) {
	openRetryDispatch(t)
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	reg := NewRegistry()
	var runs atomic.Int32
	var saw atomic.Value
	require.NoError(t, reg.Register("qd", func() (*DAG, error) {
		b := NewWorkflowBuilder().WithExecutionMode(DurableReadyNodes)
		b.AddNode("a").WithAction(ActionFunc(func(ctx context.Context, d *WorkflowData) error {
			v, _ := d.Get("x")
			saw.Store(v)
			return flaky(&runs, 1)(ctx, d)
		})).WithDurableRetry(qdPolicy(3))
		return b.Build()
	}))
	_, err := h[0].Enqueue("rq", "qd", []byte(`{"x":"in"}`))
	require.NoError(t, err)
	res, err := dispatch(context.Background(), h[0], reg, "A", "", "", defaultMaxAttempts)
	require.NoError(t, err)
	require.Equal(t, DispositionParked, res.Disposition)
	assert.Equal(t, "in", saw.Load(), "the input is the run's seed")

	early, err := dispatch(context.Background(), h[1], reg, "B", "", "", defaultMaxAttempts)
	require.NoError(t, err)
	assert.False(t, early.Claimed, "not due")
	clk.Advance(time.Minute)
	res, err = dispatch(context.Background(), h[1], reg, "B", "", "", defaultMaxAttempts)
	require.NoError(t, err)
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.EqualValues(t, 2, runs.Load())
	page, err := h[1].AttemptEvents(context.Background(), "rq", "a", 0, 10)
	require.NoError(t, err)
	var kinds []AttemptKind
	for _, e := range page.Events {
		kinds = append(kinds, e.Kind)
	}
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptStarted, AttemptSucceeded}, kinds)
}

func TestQueuedDurable_ATakeoverBetweenStartedAndAdmissionInvokesNothing(t *testing.T) {
	f := newQD(t)
	var runs atomic.Int32
	queuedAdmitHookForTest = func() {
		queuedAdmitHookForTest = nil
		f.clk.Advance(time.Minute) // A's lease lapses, B takes the run over
		it, err := f.claim()
		assert.NoError(t, err)
		assert.Equal(t, "rq", it.WorkflowID)
	}
	t.Cleanup(func() { queuedAdmitHookForTest = nil })
	require.NoError(t, prepareQueuedDurable(f.a, qdWorkflow(t, f.a, qdPolicy(3), flaky(&runs, 0), nil).dag, "rq", f.c, nil))
	old, err := qdWorkflow(t, f.a, qdPolicy(3), flaky(&runs, 0), nil).driveQueued(context.Background(), f.a, f.c, 3)
	require.NoError(t, err)
	require.Equal(t, DispositionSuperseded, old.Disposition)
	assert.EqualValues(t, 0, runs.Load(), "the stale claimant never invokes")
	assert.Equal(t, []AttemptKind{AttemptStarted}, f.events("a"), "no close by a stale claimant")
	assert.Equal(t, int(AttemptStateOpen), f.count(`SELECT state FROM node_attempts WHERE workflow_id = 'rq' AND node_name = 'a'`))

	// B's drive closes the orphaned reservation once, Interrupted{crash}, and defers its retry.
	res, err := qdWorkflow(t, f.b, qdPolicy(3), flaky(&runs, 0), nil).driveQueued(context.Background(), f.b, f.b.handleClaim("rq"), 3)
	require.NoError(t, err)
	assert.Equal(t, DispositionParked, res.Disposition)
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptInterrupted}, f.events("a"))
	assert.EqualValues(t, 0, runs.Load())
}

func TestQueuedDurable_ATimerAndARetryParkOnTheStoreClock(t *testing.T) {
	f := newQD(t)
	var runs atomic.Int32
	timer := func(b *WorkflowBuilder) { b.AddTimer("t", 2*time.Minute) }
	start := f.now()
	require.Equal(t, DispositionParked, f.driveA(qdWorkflow(t, f.a, qdPolicy(3), flaky(&runs, 1), timer), nil).Disposition)
	r := f.park()
	assert.Equal(t, int64(parkRetry), r.reason.Int64, "a timer is not an external wait")
	assert.Equal(t, start+int64(time.Minute), r.wakeAt.Int64, "the earlier of the retry and the timer, on the store clock")

	f.clk.Advance(time.Minute)
	res := f.reclaimB(qdWorkflow(t, f.b, qdPolicy(3), flaky(&runs, 1), timer))
	require.Equal(t, DispositionParked, res.Disposition, "the timer still waits")
	assert.Equal(t, start+int64(2*time.Minute), f.park().wakeAt.Int64)
	f.clk.Advance(time.Minute)
	res = f.reclaimB(qdWorkflow(t, f.b, qdPolicy(3), flaky(&runs, 1), timer))
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.EqualValues(t, 2, runs.Load())
}

func TestQueuedDurable_AnExhaustedNodeHaltsAndRetiresInItsSettlement(t *testing.T) {
	f := newQD(t)
	var runs atomic.Int32
	res := f.driveA(qdWorkflow(t, f.a, qdPolicy(1), flaky(&runs, 5), nil), nil)
	assert.Equal(t, DispositionFailed, res.Disposition)
	assert.EqualValues(t, 1, runs.Load())
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptExhausted}, f.events("a"))
	assert.Equal(t, 0, f.active(), "retired by the settlement, not by the drive")
}

func TestQueuedDurable_ARefusedDueRetryKeepsItsShapeForTheCancellation(t *testing.T) {
	f := newQD(t)
	var runs atomic.Int32
	require.Equal(t, DispositionParked, f.driveA(qdWorkflow(t, f.a, qdPolicy(3), flaky(&runs, 1), nil), nil).Disposition)
	f.clk.Advance(time.Minute)
	queuedReserveHookForTest = func() {
		queuedReserveHookForTest = nil
		_, err := f.b.CancelRunning("rq")
		require.NoError(t, err)
	}
	t.Cleanup(func() { queuedReserveHookForTest = nil })
	res := f.reclaimB(qdWorkflow(t, f.b, qdPolicy(3), flaky(&runs, 1), nil))
	assert.Equal(t, DispositionCancelled, res.Disposition, "drained, then the cancellation pass closed the deferral")
	assert.EqualValues(t, 1, runs.Load())
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying}, f.events("a"), "no reservation, one close")
	assert.Equal(t, int(AttemptStateClosed), f.count(`SELECT state FROM node_attempts WHERE workflow_id = 'rq' AND node_name = 'a'`))
}

func TestQueuedDurable_AnOwnTimeoutThatWonBeforeTheCancellationIsAFailure(t *testing.T) {
	f := newQD(t)
	var runs atomic.Int32
	queuedAdmitHookForTest = func() {
		queuedAdmitHookForTest = nil
		_, err := f.b.CancelRunning("rq")
		assert.NoError(t, err)
	}
	t.Cleanup(func() { queuedAdmitHookForTest = nil })
	w := qdWorkflow(t, f.a, qdPolicy(3), flaky(&runs, 0), nil)
	w.dag.nodes["a"].timeout = time.Nanosecond // already expired when WithTimeoutCause returns
	res := f.driveA(w, nil)
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.EqualValues(t, 0, runs.Load())
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying}, f.events("a"), "the timeout's failure, not Abandoned")
}

func TestQueuedDurable_AnOperatorCancellationOfARunningAttemptIsInterruptedCancel(t *testing.T) {
	f := newQD(t)
	prevPoll := cancelPollIntervalForTest
	cancelPollIntervalForTest = 5 * time.Millisecond
	t.Cleanup(func() { cancelPollIntervalForTest = prevPoll })
	var runs atomic.Int32
	fn := func(ctx context.Context, _ *WorkflowData) error {
		runs.Add(1)
		_, err := f.b.CancelRunning("rq")
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return ErrIO
		}
	}
	res := f.driveA(qdWorkflow(t, f.a, qdPolicy(3), fn, nil), nil)
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.EqualValues(t, 1, runs.Load())
	page, err := f.b.AttemptEvents(context.Background(), "rq", "a", 0, 10)
	require.NoError(t, err)
	require.Len(t, page.Events, 2)
	assert.Equal(t, AttemptInterrupted, page.Events[1].Kind)
	assert.Equal(t, InterruptCancel, page.Events[1].Reason, "the operator's cancellation, not a host shutdown")
}
