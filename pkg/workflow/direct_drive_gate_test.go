package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Run a real prepared attempt without runPass's watcher. The other handle
// commits intent silently, so only a new admission can stop the next call.
// Keep the inner result separate from the already admitted outer success.
func preparedAttemptProbe(t *testing.T, probe func(context.Context, func() error) error) error {
	t.Helper()
	a, b, ref := directPeers(t)
	var result, requestErr error
	var requests int
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("n").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		result = probe(ctx, func() error {
			requests++
			_, requestErr = b.requestCancel(context.Background(), ref, 7)
			if requestErr == nil {
				requestErr = ctx.Err()
			}
			return requestErr
		})
		return nil
	})
	r := directPass(t, readyWF(t, g, a), ref)
	require.Nil(t, r.ctx.Value(preparedGateKey{}))
	require.NoError(t, r.runForward())
	require.Equal(t, 1, requests)
	require.NoError(t, requestErr)
	r.close()
	return result
}

// A request between a failure and the predicate must prevent the
// predicate itself. A separate probe cancels *inside* the predicate,
// so the next attempt needs its own fresh observation.
func probeRetryPredicate(t *testing.T, wrap func(Action, func(error) bool) Action) {
	t.Helper()
	var calls, predicates int
	err := preparedAttemptProbe(t, func(ctx context.Context, request func() error) error {
		a := wrap(ActionFunc(func(context.Context, *WorkflowData) error {
			calls++
			if calls > 1 {
				return nil
			}
			if e := request(); e != nil {
				return e
			}
			return ErrExecutionFailed
		}), func(error) bool { predicates++; return true })
		return a.Execute(ctx, NewWorkflowData(preparedID))
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
	require.Zero(t, predicates)
}

func probeRetryAttempt(t *testing.T, wrap func(Action, func(error) bool) Action) {
	t.Helper()
	var calls atomic.Int32
	var predicates int
	err := preparedAttemptProbe(t, func(ctx context.Context, request func() error) error {
		a := wrap(ActionFunc(counting(&calls, ErrExecutionFailed)), func(error) bool {
			predicates++
			return request() == nil
		})
		return a.Execute(ctx, NewWorkflowData(preparedID))
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, predicates)
	require.EqualValues(t, 1, calls.Load())
}

func gateRetryable(a Action, predicate func(error) bool) Action {
	return NewRetryableAction(a, 1, 0).WithRetryIf(predicate)
}

func gateConditional(a Action, predicate func(error) bool) Action {
	return ConditionalRetryMiddleware(1, 0, predicate)(a)
}

func TestDirectGate_RetryPredicate(t *testing.T)       { probeRetryPredicate(t, gateRetryable) }
func TestDirectGate_RetryAttempt(t *testing.T)         { probeRetryAttempt(t, gateRetryable) }
func TestDirectGate_ConditionalPredicate(t *testing.T) { probeRetryPredicate(t, gateConditional) }
func TestDirectGate_ConditionalAttempt(t *testing.T)   { probeRetryAttempt(t, gateConditional) }

func TestDirectGate_FinalFailure(t *testing.T) {
	for _, middleware := range []bool{false, true} {
		var predicates int
		last := errors.New("last attempt")
		err := preparedAttemptProbe(t, func(ctx context.Context, request func() error) error {
			predicate := func(error) bool { predicates++; return true }
			base := ActionFunc(func(context.Context, *WorkflowData) error {
				if e := request(); e != nil {
					return e
				}
				return last
			})
			var a Action = NewRetryableAction(base, 0, 0).WithRetryIf(predicate)
			if middleware {
				a = ConditionalRetryMiddleware(0, 0, predicate)(base)
			}
			return a.Execute(ctx, NewWorkflowData(preparedID))
		})
		require.ErrorIs(t, err, last)
		require.Zero(t, predicates)
	}
}

func TestDirectGate_Merge(t *testing.T) {
	var calls atomic.Int32
	err := preparedAttemptProbe(t, func(ctx context.Context, request func() error) error {
		a := &mergeAction{userAction: ActionFunc(counting(&calls, nil))}
		if e := request(); e != nil {
			return e
		}
		return a.Execute(ctx, NewWorkflowData(preparedID))
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, calls.Load())
}

func TestDirectGate_Timeout(t *testing.T) {
	var calls atomic.Int32
	err := preparedAttemptProbe(t, func(ctx context.Context, request func() error) error {
		a := TimeoutMiddleware(time.Second)(ActionFunc(counting(&calls, nil)))
		if e := request(); e != nil {
			return e
		}
		return a.Execute(ctx, NewWorkflowData(preparedID))
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, calls.Load())
}

func TestDirectGate_Composite(t *testing.T) {
	var calls atomic.Int32
	err := preparedAttemptProbe(t, func(ctx context.Context, request func() error) error {
		a := NewCompositeAction(ActionFunc(func(context.Context, *WorkflowData) error { return request() }),
			ActionFunc(counting(&calls, nil)))
		return a.Execute(ctx, NewWorkflowData(preparedID))
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, calls.Load())
}

// WithoutCancel retains values, including the outer admission. A new
// ordinary DAG must be able to run both steps under its own authority.
func TestDirectGate_NestedDAG(t *testing.T) {
	var calls atomic.Int32
	nb := NewWorkflowBuilder()
	nb.AddStartNode("x").WithAction(NewCompositeAction(
		ActionFunc(counting(&calls, nil)), ActionFunc(counting(&calls, nil))))
	nested, err := nb.Build()
	require.NoError(t, err)
	err = preparedAttemptProbe(t, func(ctx context.Context, request func() error) error {
		if e := request(); e != nil {
			return e
		}
		return nested.Execute(context.WithoutCancel(ctx), NewWorkflowData("other"))
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, calls.Load())
}

func TestDirectGate_NestedExecute(t *testing.T) {
	var detached context.Context
	require.NoError(t, preparedAttemptProbe(t, func(ctx context.Context, request func() error) error {
		detached = context.WithoutCancel(ctx)
		return request()
	}))
	// The parent has closed. Its stale gate would now report errLeaseClosed.
	require.ErrorIs(t, admitPrepared(detached), errLeaseClosed)
	var calls atomic.Int32
	g := readyBuilder()
	g.AddNode("n").WithAction(NewCompositeAction(
		ActionFunc(counting(&calls, nil)), ActionFunc(counting(&calls, nil))))
	w := readyWF(t, g, readySQLite(t)).WithLocker(review2bLocker(func(ctx context.Context) (func(), error) {
		if err := admitPrepared(ctx); err != nil {
			return nil, err
		}
		return func() {}, nil
	}))
	require.NoError(t, w.Execute(detached))
	require.EqualValues(t, 2, calls.Load())
}

func TestDirectGate_NestedQueue(t *testing.T) {
	q := newQueueFix(t)
	var calls atomic.Int32
	g := readyBuilder()
	g.AddNode("n").WithAction(NewCompositeAction(
		ActionFunc(counting(&calls, nil)), ActionFunc(counting(&calls, nil))))
	w := readyWF(t, g, q.a)
	var res queueDriveResult
	err := preparedAttemptProbe(t, func(ctx context.Context, request func() error) error {
		if e := request(); e != nil {
			return e
		}
		var e error
		res, e = w.driveQueuedWith(context.WithoutCancel(ctx), q.a, q.c, 3, nil)
		return e
	})
	require.NoError(t, err)
	require.Equal(t, DispositionDone, res.Disposition)
	require.EqualValues(t, 2, calls.Load())
}

func TestDirectGate_TransientRead(t *testing.T) {
	s := mkFaultStore(t)
	ref, err := s.prepareDirectDrive(context.Background(), preparedID)
	require.NoError(t, err)
	r := directPass(t, directPinWorkflow(t, s, preparedID, false), ref)
	p := &faultPlan{kind: "query", sqlSubstr: "JOIN direct_pin_receipts", err: errFaultInjected}
	disarm := armFault(p)
	defer disarm()
	require.NoError(t, r.forward(r.ctx))
	require.True(t, p.fired)
	require.NoError(t, r.check())
}
