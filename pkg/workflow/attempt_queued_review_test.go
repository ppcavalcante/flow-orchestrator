package workflow

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReviewR4d3b_PreflightBeforeBinding(t *testing.T) {
	f := newQD(t)
	b := NewWorkflowBuilder().WithWorkflowID("rq").WithExecutionMode(DurableReadyNodes)
	b.AddWaitForSignal("sig", "go")
	b.AddNode("a").WithAction(readyNoop()).WithDurableRetry(qdPolicy(1)).WritesKeys(IdempotencyKey(NewWorkflowData("rq"), "sig"))
	w := readyWF(t, b, f.a)
	item := WorkItem{WorkflowID: "rq", Type: "job", Input: []byte(`{"x":"seed"}`)}
	res, err := dispatchFirstDurable(context.Background(), f.a, NewRegistry(),
		DispatchResult{WorkflowID: "rq", Claimed: true}, item, f.c, 3, w.dag)
	require.ErrorIs(t, err, ErrValidation)
	require.Equal(t, DispositionFailed, res.Disposition)
	require.False(t, res.Executed)
	require.Equal(t, -1, f.active())
	require.Zero(t, f.count("SELECT count(*) FROM ready_runs"))
	require.Zero(t, f.count("SELECT count(*) FROM workflows"))
}

func TestReviewR4d3b_AlreadyInterruptedAtGate(t *testing.T) {
	// Simulate the watcher interrupting after Started but before the worker gets CPU.
	var runs, checks atomic.Int32
	p := qdPolicy(1)
	n := &Node{name: "a", action: ActionFunc(flaky(&runs, 0)), durableRetry: &p}
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errQueueCancelObserved)
	res := readyAttempts(ctx, n, NewWorkflowData("rq"), nil, nil, true, nil, func(context.Context) error { checks.Add(1); return errAdmissionCancelled })
	require.EqualValues(t, 1, checks.Load())
	require.True(t, res.gated && res.refused)
	require.Zero(t, runs.Load())
}

func TestReviewR4d3b_FailedCheckpointHolds(t *testing.T) {
	for _, name := range []string{"open", "cancel cleanup"} {
		t.Run(name, func(t *testing.T) {
			f := newQD(t)
			var runs atomic.Int32
			w := qdWorkflow(t, f.a, qdPolicy(2), flaky(&runs, 1), nil)
			require.NoError(t, prepareQueuedDurable(f.a, w.dag, "rq", f.c, nil))
			s, c := f.a, f.c
			if name == "cancel cleanup" {
				r, err := w.driveQueued(context.Background(), s, c, 3)
				require.NoError(t, err)
				require.Equal(t, DispositionParked, r.Disposition)
				_, err = f.b.CancelRunning("rq")
				require.NoError(t, err)
				_, err = f.claim()
				require.NoError(t, err)
				s, c = f.b, f.b.handleClaim("rq")
				w = qdWorkflow(t, s, qdPolicy(2), flaky(&runs, 1), nil)
				require.NoError(t, rawExec(s, `CREATE TRIGGER skip_cleanup BEFORE UPDATE ON node_attempts BEGIN SELECT RAISE(IGNORE); END`))
			} else {
				require.NoError(t, rawExec(s, `CREATE TRIGGER skip_close BEFORE INSERT ON attempt_events WHEN NEW.kind <> 1 BEGIN SELECT RAISE(IGNORE); END`))
			}
			r, err := w.driveQueued(context.Background(), s, c, 3)
			require.NoError(t, err)
			require.ErrorIs(t, r.Err, ErrCorruptData)
			require.Equal(t, DispositionLeftClaimed, r.Disposition)
			park := f.park()
			require.True(t, park.parked)
			require.NotEmpty(t, park.owner)
			require.Equal(t, 1, park.attempts)
			require.Equal(t, 1, f.active())
			ob, err := f.obligations()
			require.NoError(t, err)
			require.True(t, ob.any())
		})
	}
}

func TestReviewR4d3b_DueAtClaimSurvivesReversal(t *testing.T) {
	f := newQD(t)
	var runs atomic.Int32
	require.Equal(t, DispositionParked, f.driveA(qdWorkflow(t, f.a, qdPolicy(2), flaky(&runs, 1), nil), nil).Disposition)
	f.clk.Advance(time.Minute)
	_, err := f.claim()
	require.NoError(t, err)
	f.clk.Advance(-2 * time.Minute)
	w := qdWorkflow(t, f.b, qdPolicy(2), flaky(&runs, 1), nil)
	res, err := w.driveQueued(context.Background(), f.b, f.b.handleClaim("rq"), 3)
	require.NoError(t, err)
	require.Equal(t, DispositionDone, res.Disposition)
	require.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptStarted, AttemptSucceeded}, f.events("a"))
}

func TestReviewR4d3b_LostBindReply(t *testing.T) {
	f := newQD(t)
	var runs atomic.Int32
	build := func(s *SQLiteStore) *Workflow {
		return qdWorkflow(t, s, qdPolicy(2), func(_ context.Context, d *WorkflowData) error {
			runs.Add(1)
			if x, _ := d.Get("seed"); x != "first" {
				return ErrValidation
			}
			return nil
		}, nil)
	}
	require.NoError(t, prepareQueuedDurable(f.a, build(f.a).dag, "rq", f.c, []byte(`{"seed":"first"}`)))
	// Lose A after the durable bind. The replacement drive has no seed to give it.
	f.clk.Advance(time.Minute)
	result := f.reclaimB(build(f.b))
	require.Equal(t, DispositionDone, result.Disposition)
	require.EqualValues(t, 1, runs.Load())
	require.Equal(t, []AttemptKind{AttemptStarted, AttemptSucceeded}, f.events("a"))
}

func TestReviewR4d3b_AdmissionLatchesFailure(t *testing.T) {
	f := newQD(t)
	w := qdWorkflow(t, f.a, qdPolicy(1), flaky(new(atomic.Int32), 0), nil)
	require.NoError(t, prepareQueuedDurable(f.a, w.dag, "rq", f.c, nil))
	fence := claimedFence("rq", f.c.token, nil)
	fence.queue = &queueAuthority{claim: f.c, durable: true}
	f.clk.Advance(time.Minute)
	_, err := f.claim()
	require.NoError(t, err)
	_, err = f.a.admitQueuedDurable("rq", fence)
	require.ErrorIs(t, err, ErrFencedOut)
	require.False(t, fence.queue.usable(), "publish the loss before releasing the store lock")
}

func TestReviewR4d3b_ResolutionVsCancellation(t *testing.T) {
	for _, order := range []string{"resolution first", "cancel first"} {
		t.Run(order, func(t *testing.T) {
			cancelFirst := order == "cancel first"
			f := newQD(t)
			var runs atomic.Int32
			b := NewWorkflowBuilder().WithWorkflowID("rq").WithExecutionMode(DurableReadyNodes)
			for _, name := range []string{"a", "b", "c"} {
				b.AddNode(name).WithAction(ActionFunc(flaky(&runs, 0))).WithDurableRetry(qdPolicy(1))
			}
			w := readyWF(t, b, f.a)
			require.NoError(t, prepareQueuedDurable(f.a, w.dag, "rq", f.c, nil))
			fence := claimedFence("rq", f.c.token, nil)
			fence.queue = &queueAuthority{claim: f.c, durable: true, factsOf: func(d *WorkflowData) (bool, bool) { return readyFactsOf(w.dag, d) }}
			qr := &queueRun{s: f.a, id: "rq", fence: fence, a: fence.queue}
			fence.queue.run = qr
			o, err := w.openQueuedDurable(qr, fence)
			require.NoError(t, err)
			defer o.data.endDeltaCapture()
			for _, name := range []string{"a", "b", "c"} {
				o.data.SetNodeStatus(name, Pending)
				o.l.add(ledgerOp{kind: opReserve, node: name, expect: o.l.rows[name], at: f.now()})
			}
			require.NoError(t, o.l.commit(o.data))
			for _, name := range []string{"a", "b"} {
				o.l.add(ledgerOp{kind: opClose, node: name, expect: o.l.rows[name], at: f.now(), event: AttemptInterrupted, reason: InterruptHost, next: AttemptStateIndeterminateBlocking})
			}
			require.NoError(t, o.l.commit(o.data))
			request := func() ResolutionState {
				rec, err := f.b.RequestAttemptResolution(context.Background(), "rq", "a", 1, ResolveFailed, "key")
				require.NoError(t, err)
				return rec.State
			}
			require.Equal(t, ResolutionPending, request())
			if !cancelFirst {
				// Stop after reconcile commits, before settlement. The later cancel cannot replace the halt.
				next, err := w.openQueuedDurable(qr, fence)
				require.NoError(t, err)
				defer next.data.endDeltaCapture()
				require.NoError(t, w.reconcileDurable(next.data, next.l, next.rebase))
			}
			ok, err := f.b.CancelRunning("rq")
			require.NoError(t, err)
			require.True(t, ok)
			r, err := w.driveQueued(context.Background(), f.a, f.c, 3)
			require.NoError(t, err)
			if cancelFirst {
				require.Equal(t, DispositionCancelled, r.Disposition)
				require.Equal(t, ResolutionSuperseded, request())
			} else {
				require.Equal(t, DispositionFailed, r.Disposition)
				require.Equal(t, ResolutionApplied, request())
			}
			require.Zero(t, runs.Load())
			require.Equal(t, 2, f.count("SELECT count(*) FROM node_attempts WHERE node_name IN ('b','c') AND state=?", AttemptStateIndeterminateRetained))
			require.Equal(t, []AttemptKind{AttemptStarted, AttemptInterrupted}, f.events("c"))
			require.Zero(t, f.active())
		})
	}
}

func TestReviewR4d3b_DrainAndFinalProof(t *testing.T) {
	f := newQD(t)
	var attempts, retries, undone atomic.Int32
	started := make(chan struct{})
	build := func(s *SQLiteStore) *Workflow {
		b := NewWorkflowBuilder().WithWorkflowID("rq").WithExecutionMode(DurableReadyNodes).WithExecutionConfig(ExecutionConfig{MaxConcurrency: 2})

		b.AddNode("b").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			if attempts.Add(1) == 1 {
				return ErrIO
			}
			close(started)
			select {
			case <-ctx.Done():
				return nil // admitted completion after the reserve refusal
			case <-time.After(5 * time.Second):
				return ErrIO
			}
		}).WithDurableRetry(qdPolicy(2)).WithCompensation(ActionFunc(counting(&undone, nil)))
		b.AddNode("z").WithAction(ActionFunc(flaky(&retries, 1))).WithDurableRetry(qdPolicy(2))
		return readyWF(t, b, s)
	}
	require.Equal(t, DispositionParked, f.driveA(build(f.a), nil).Disposition)
	f.clk.Advance(time.Minute)
	prev := queueFinalSaveFaultForTest
	prevReserve := queuedReserveHookForTest
	t.Cleanup(func() { queuedReserveHookForTest = prevReserve; queueFinalSaveFaultForTest = prev })
	// Both retries are due. Cancel the second reservation once b has passed admission.
	reserves := 0
	queuedReserveHookForTest = func() {
		reserves++
		if reserves == 1 {
			return
		}
		select {
		case <-started:
			_, err := f.a.CancelRunning("rq")
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("sibling did not start")
		}
	}
	queueFinalSaveFaultForTest = func() error { return ErrIO }
	r := f.reclaimB(build(f.b))
	require.Equal(t, DispositionLeftClaimed, r.Disposition)
	require.Equal(t, 1, f.active())
	require.EqualValues(t, 1, undone.Load())
	require.EqualValues(t, 1, retries.Load())
	require.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying}, f.events("z"))
	require.Equal(t, 1, f.count("SELECT COUNT(*) FROM workflows WHERE trigger_cause=?", TriggerCanceled))
	queueFinalSaveFaultForTest = prev
	queuedReserveHookForTest = prevReserve
	f.clk.Advance(time.Minute)
	require.Equal(t, DispositionCancelled, f.reclaimB(build(f.b)).Disposition)
	require.EqualValues(t, 1, undone.Load(), "the committed undo is never repeated")
	require.Zero(t, f.active())
}
