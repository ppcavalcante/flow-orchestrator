package workflow

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// No drive or renewal has noticed B yet. A's settlement transaction is
// the first observer. A's receipt must remain exactly as B closed it.
func TestReviewR5a2_ReclaimAtSettlement(t *testing.T) {
	for _, mode := range []string{"level", "ready", "durable"} {
		t.Run(mode, func(t *testing.T) {
			a, b := lgStores(t, time.Minute, 20*time.Second)
			b.clock = NewFakeClock(time.Now().Add(time.Hour))
			_, err := a.Enqueue("wf", "job", nil)
			require.NoError(t, err)
			invoked := func(context.Context, *WorkflowData) error { return nil }
			reg := ldgRegistry(t, nil, invoked)
			if mode != "level" {
				reg = lqgRegistry(t, mode == "durable", invoked)
			}
			var taken bool
			a.settleFaultForTest = func(stage string) error {
				if stage == "begin" && !taken {
					if err := lqgClaim(b); err != nil {
						return err
					}
					taken = true
				}
				return nil
			}
			res, err := RunNextResult(context.Background(), a, reg, "A")
			require.True(t, taken, "%v", err)
			require.True(t, res.Executed)
			require.Equal(t, DispositionSuperseded, res.Disposition, "%v", err)
			require.Zero(t, lqgExecuted(t, b, res.ClaimSequence))
			require.Zero(t, a.handleClaim("wf").token)
			require.Equal(t, wqClaimed, wqState(t, b, "wf"))
		})
	}
}

// Release retains the token. The legacy released-lease settlement fallback
// cannot apply to a guarded worker.
func TestReviewR5a2_ReleaseBeforeSettlement(t *testing.T) {
	a, b := lgStores(t, time.Minute, 20*time.Second)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	a.settleFaultForTest = func(stage string) error {
		if stage == "begin" {
			return a.Release("wf", a.handleClaim("wf").token)
		}
		return nil
	}
	res, err := RunNextResult(context.Background(), a, ldgRegistry(t, nil, func(context.Context, *WorkflowData) error { return nil }), "A")
	require.ErrorIs(t, err, errLeaseAssuranceLost)
	require.Equal(t, DispositionUnknown, res.Disposition)
	require.Equal(t, wqClaimed, wqState(t, b, "wf"))
	require.Equal(t, DispositionUnknown, ldgReceipt(t, b))
	require.Zero(t, lqgExecuted(t, b, res.ClaimSequence))
}

func TestReviewR5a2_ChildCannotNotifyForSuccessor(t *testing.T) {
	a, b := lgStores(t, time.Minute, 20*time.Second)
	b.clock = NewFakeClock(time.Now().Add(time.Hour))
	_, err := a.EnqueueSubWorkflow("wf", "job", nil, "parent", "finished", 1)
	require.NoError(t, err)
	first, err := a.ClaimNext("A", "job")
	require.NoError(t, err)
	second, err := b.ClaimNext("B", "job")
	require.NoError(t, err)
	done, err := b.MarkDone("wf")
	require.NoError(t, err)
	require.True(t, done)
	count := func() int {
		var n int
		require.NoError(t, b.db.QueryRow("SELECT COUNT(*) FROM signals WHERE workflow_id='parent'").Scan(&n))
		return n
	}
	require.NoError(t, deliverSubWorkflowCompletion(a, first))
	require.Zero(t, count())
	require.NoError(t, deliverSubWorkflowCompletion(a, second))
	require.Equal(t, 1, count())
}

// A fresh rollback context ignores the host's forward cancellation but
// must observe guard loss while a compensation is already running.
func TestReviewR5a2_InterruptRunningUndo(t *testing.T) {
	a, b := lgStores(t, time.Minute, 20*time.Second)
	jump := lgJump(a)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	result := make(chan error, 1)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		bl := NewWorkflowBuilder().WithExecutionMode(DurableReadyNodes)
		bl.AddNode("a").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return nil })).
			WithCompensation(ActionFunc(func(ctx context.Context, _ *WorkflowData) error {
				jump()
				_ = ownershipGate(ctx) //nolint:errcheck // force synchronous expiry even with a delayed watchdog
				select {
				case <-ctx.Done():
					result <- context.Cause(ctx)
				case <-time.After(time.Second):
					result <- errors.New("compensation missed loss")
				}
				return ctx.Err()
			}))
		bl.AddNode("b").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("stop") })).DependsOn("a")
		return bl.Build()
	}))
	res, err := RunNextResult(context.Background(), a, reg, "A")
	select {
	case cause := <-result:
		require.ErrorIs(t, cause, errLeaseAssuranceLost)
	case <-time.After(2 * time.Second):
		t.Fatalf("missing undo result: %v", err)
	}
	require.ErrorIs(t, err, errLeaseAssuranceLost)
	require.Equal(t, DispositionUnknown, res.Disposition)
	require.Equal(t, DispositionUnknown, ldgReceipt(t, b))
	require.Equal(t, string(Completed), lgStatus(t, b, "a"))
}

func TestReviewR5a2_HoldExpiry(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	f.owe()
	before := f.state()
	f.a.guardEvery = f.a.leaseTTL / 3
	g := newLeaseGuard(f.a, "rq", "A", f.c.token, f.a.monoNow(), func(error) {}, nil)
	g.seq = f.c.seq
	f.c.guard = g
	f.clk.Set(time.Unix(0, math.MaxInt64-1))
	d, err := f.settle(readyUnavailable)
	require.ErrorIs(t, err, errLeaseAssuranceLost)
	require.Equal(t, DispositionUnknown, d)
	require.Equal(t, before, f.state())
}

// The renewal returned its failure after settlement was requested. Settlement
// must see that result even if the worker has already dropped the SQL lock.
func TestReviewR5a2_JoinBeforeQueueSettlement(t *testing.T) {
	a, b := lgStores(t, time.Minute, 10*time.Millisecond)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	_, err = a.ClaimNext("A", "job")
	require.NoError(t, err)
	c := a.handleClaim("wf")
	require.NoError(t, a.bindReadyForDispatch("wf", c))
	started := make(chan struct{})
	g := newLeaseGuard(a, "wf", "A", c.token, a.monoNow(), func(error) {}, func(_ context.Context, g *leaseGuard, _ time.Duration) error {
		close(started)
		select {
		case <-g.renewStop:
		case <-time.After(2 * time.Second):
		}
		return errLeaseUncertain
	})
	g.seq = c.seq
	c.guard = g
	qa := &queueAuthority{claim: c, guard: g}
	run := &queueRun{s: a, id: "wf", a: qa}
	g.start(g.now())
	defer g.stopAndJoin()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("missing renewal")
	}
	w := &Workflow{}
	d, err := w.settleUnder(run, readySettle{outcome: readySucceeded, maxAttempts: 3})
	require.ErrorIs(t, err, ErrFencedOut)
	require.ErrorIs(t, g.check(), errLeaseUncertain)
	require.Equal(t, DispositionUnknown, d)
	require.Equal(t, DispositionUnknown, ldgReceipt(t, b))
}

func TestReviewR5a2_ReadBudgetAndOwnershipLoss(t *testing.T) {
	a, b := lgStores(t, time.Minute, 20*time.Second)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	_, err = a.ClaimNext("A", "job")
	require.NoError(t, err)
	c := a.handleClaim("wf")
	g := newLeaseGuard(a, "wf", "A", c.token, a.monoNow(), func(error) {}, nil)
	g.seq = c.seq
	c.guard = g
	require.NoError(t, a.bindReadyForDispatch("wf", c))
	qa := &queueAuthority{claim: c, guard: g}
	f := claimedFence("wf", c.token, nil)
	f.queue, f.guard = qa, g
	// Reproduce expiry between BEGIN and the exact claim observation.
	check := func(ctx context.Context) error {
		a.mu.Lock()
		defer a.mu.Unlock()
		tx, err := a.db.BeginTx(context.Background(), nil)
		if err != nil {
			return err
		}
		err = a.checkQueueAuthorityLocked(ctx, tx, "wf", f, true, nil)
		require.NoError(t, tx.Rollback())
		return err
	}
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	require.ErrorIs(t, check(expired), context.DeadlineExceeded)
	require.True(t, qa.usable(), "an expired read budget cannot poison the retry")
	require.NoError(t, a.renewQueuedGuarded(context.Background(), qa, f, g, time.Second))
	b.clock = NewFakeClock(time.Now().Add(time.Hour))
	require.NoError(t, lqgClaim(b))
	require.ErrorIs(t, check(context.Background()), ErrFencedOut)
	require.True(t, qa.lost.Load())
	require.ErrorIs(t, g.check(), errLeaseAssuranceLost, "wake running work before releasing the store mutex")
}

func TestReviewR5a2_AdmissionChecksCapturedOwner(t *testing.T) {
	a, _ := lgStores(t, time.Minute, 20*time.Second)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	_, err = a.ClaimNext("A", "job")
	require.NoError(t, err)
	c := a.handleClaim("wf")
	require.NoError(t, a.bindReadyForDispatch("wf", c))
	g := newLeaseGuard(a, "wf", "B", c.token, a.monoNow(), func(error) {}, nil)
	g.seq = c.seq
	c.guard = g
	qa := &queueAuthority{claim: c, guard: g}
	f := claimedFence("wf", c.token, nil)
	f.queue, f.guard = qa, g
	r := &queueRun{s: a, id: "wf", a: qa, fence: f}
	require.ErrorIs(t, r.admit(context.Background()), ErrFencedOut)
	require.ErrorIs(t, g.check(), errLeaseAssuranceLost)
}

func TestReviewR5a2_GrantStartsAfterMaintenance(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	f.owe()
	d, err := f.settle(readyParked)
	require.NoError(t, err)
	require.Equal(t, DispositionParked, d)
	_, err = f.a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	f.a.guardEvery = f.a.leaseTTL / 3
	var calls atomic.Int32
	f.a.monoForTest = func() time.Time {
		// A previous park was observed one hour before this grant.
		if calls.Add(1) == 1 {
			return time.Now().Add(-time.Hour)
		}
		return time.Now()
	}
	reg := ldgRegistry(t, nil, func(context.Context, *WorkflowData) error { return nil })
	ran, err := RunSpecific(context.Background(), f.a, reg, "C", "wf")
	require.NoError(t, err)
	require.True(t, ran)
	require.Equal(t, "rq", f.a.repairCursor)
	require.Equal(t, DispositionDone, ldgReceipt(t, f.b))
}

func TestReviewR5a2_GuardedParkAndReclaim(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk, WithLeaseHeartbeat(0))
	var calls atomic.Int32
	reg := lqgRegistry(t, true, flaky(&calls, 1))
	_, err := h[0].Enqueue("wf", "job", nil)
	require.NoError(t, err)
	first, err := RunNextResult(context.Background(), h[0], reg, "A")
	require.NoError(t, err)
	require.Equal(t, DispositionParked, first.Disposition)
	owner, token, rev := lgLease(t, h[1])
	require.Empty(t, owner)
	early, err := RunNextResult(context.Background(), h[1], reg, "B")
	require.NoError(t, err)
	require.False(t, early.Claimed)
	require.Equal(t, rev, ldgLeaseRev(t, h[1]))
	clk.Advance(time.Minute)
	final, err := RunNextResult(context.Background(), h[1], reg, "B")
	require.NoError(t, err)
	require.Equal(t, DispositionDone, final.Disposition)
	_, next, _ := lgLease(t, h[0])
	require.Greater(t, next, token)
	require.EqualValues(t, 2, calls.Load())
}

func TestReviewR5a2_FullSettlementCutoff(t *testing.T) {
	a, b := lgStores(t, time.Minute, 20*time.Second)
	jump := lgJump(a)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	a.settleFaultForTest = func(stage string) error {
		if stage == "commit" {
			a.barrierOwed = true
			jump()
		}
		return nil
	}
	res, err := RunNextResult(context.Background(), a, lqgRegistry(t, true, func(context.Context, *WorkflowData) error { return nil }), "A")
	require.ErrorIs(t, err, errLeaseAssuranceLost)
	require.Equal(t, DispositionUnknown, res.Disposition)
	require.True(t, a.barrierOwed)
	require.Equal(t, DispositionUnknown, ldgReceipt(t, b))
	require.Equal(t, wqClaimed, wqState(t, b, "wf"))
	var active int
	require.NoError(t, b.db.QueryRow("SELECT active FROM attempt_runs WHERE workflow_id='wf'").Scan(&active))
	require.Equal(t, 1, active)
}
