package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Re-review blocker: a cancelled run whose owner DIED mid-compensation was terminalized `cancelled` on reclaim —
// compensation never finished and its business key was freed while the uncompensated effects stood. It is now
// reclaimed and resumed: the new owner finishes the rollback, then settles it `cancelled`.
func TestReclaim_CancelledRunMidRollbackIsResumedNotAbandoned(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	b := h[1]
	reg, compCalls := ownerDiesMidRollback(t, clk, h[0], "", false)

	ran, err := RunNext(context.Background(), b, reg, "B")
	require.ErrorIs(t, err, ErrRolledBack, "B resumed and finished the rollback (an operator cancel returns its cause)")
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, ran, "B reclaims the run instead of discarding it")
	require.Equal(t, wqCancelled, wqState(t, b, "wf"), "B finished the rollback, then settled it cancelled")
	require.GreaterOrEqual(t, compCalls.Load(), int32(2), "B ran the compensation the dead owner never finished")
	d, err := b.Load("wf")
	require.NoError(t, err)
	st, ok := d.GetNodeStatus("a")
	require.True(t, ok)
	require.Equal(t, Compensated, st)
}

// Round-3 review blocker: a cancel-set row skipped the cap gate because it was assumed to be cleanup. A mid-rollback
// one is RUN (its compensation finishes), so it needs a slot. Here a lapsed host-bound row gave up its slot, a
// generic run took the only one (Global=1), and the reclaim must wait for it instead of running over the cap.
func TestReclaim_MidRollbackResumeIsCapGated(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk, WithCaps(Caps{Global: 1}))
	b := h[1]
	reg, compCalls := ownerDiesMidRollback(t, clk, h[0], "h1", false)

	_, err := b.Enqueue("other", "job", nil)
	require.NoError(t, err)
	other, err := b.ClaimNext("G", "job") // the lapsed host-bound run holds no slot, so this takes the only one
	require.NoError(t, err)

	ran, err := RunNextForHost(context.Background(), b, reg, "B", "h1")
	require.NoError(t, err)
	require.False(t, ran, "at the cap: the rollback waits for a slot")
	require.EqualValues(t, 1, compCalls.Load(), "no compensation ran over the cap")

	ok, err := b.MarkDone(other.WorkflowID)
	require.NoError(t, err)
	require.True(t, ok)
	ran, err = RunNextForHost(context.Background(), b, reg, "B", "h1")
	require.ErrorIs(t, err, ErrRolledBack)
	require.True(t, ran, "with the slot free it resumes and finishes the rollback")
	require.Equal(t, wqCancelled, wqState(t, b, "wf"))
}

// ownerDiesMidRollback runs saga "wf" (bound to host if non-empty, else keyed "key") on store a as owner A, cancels
// it, and leaves A hung in compensation with its lease lapsed — to the fleet, A died mid-rollback. With sameProcess
// the others share A's in-process drive lock (A is alive and slow, not dead); otherwise they get their own. It
// returns the registry and the count of compensation calls (A's hung call is the first).
func ownerDiesMidRollback(t *testing.T, clk *FakeClock, a *SQLiteStore, host string, sameProcess bool) (*Registry, *atomic.Int32) {
	t.Helper()
	oldHB, oldPoll := leaseHeartbeatIntervalForTest, cancelPollIntervalForTest
	leaseHeartbeatIntervalForTest, cancelPollIntervalForTest = time.Hour, 5*time.Millisecond // A never renews: a dead owner
	t.Cleanup(func() { leaseHeartbeatIntervalForTest, cancelPollIntervalForTest = oldHB, oldPoll })

	compCalls := new(atomic.Int32)
	bStarted, compStarted, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	reg := NewRegistry()
	require.NoError(t, reg.Register("saga", func() (*DAG, error) {
		bld := NewWorkflowBuilder()
		bld.AddNode("a").WithAction(benchNoopAction()).
			WithCompensationFunc(func(context.Context, *WorkflowData) error {
				if compCalls.Add(1) == 1 { // the first owner's compensation hangs: it is about to "die"
					close(compStarted)
					<-release
				}
				return nil
			})
		bld.AddNode("b").WithAction(ActionFunc(func(c context.Context, _ *WorkflowData) error {
			close(bStarted)
			<-c.Done()
			return c.Err()
		})).DependsOn("a")
		return bld.Build()
	}))
	var err error
	if host == "" {
		_, err = a.EnqueueOrJoin(context.Background(), Admission{RequestID: "r-wf", WorkflowID: "wf", Type: "saga", BusinessKey: "key"})
	} else {
		_, err = a.EnqueueForHost("wf", "saga", nil, host)
	}
	require.NoError(t, err)

	doneA := make(chan struct{})
	go func() {
		if host == "" {
			_, _ = RunNext(context.Background(), a, reg, "A") //nolint:errcheck // A is fenced out
		} else {
			_, _ = RunNextForHost(context.Background(), a, reg, "A", host) //nolint:errcheck // A is fenced out
		}
		close(doneA)
	}()
	<-bStarted
	_, err = a.CancelRunning("wf")
	require.NoError(t, err)
	<-compStarted
	// A is a separate process in production: give the others their own in-process locker (A acquired the default
	// one before compStarted closed, so this swap is ordered after A's only read of it). Restored after A exits.
	if !sameProcess {
		prevLocker := defaultLocker
		defaultLocker = NewInProcessLocker()
		t.Cleanup(func() { defaultLocker = prevLocker })
	}
	t.Cleanup(func() { close(release); <-doneA })
	clk.Advance(time.Minute) // A's lease lapses (it never renews)
	return reg, compCalls
}

// Round-4 review blockers: a run requeued to PENDING mid-rollback (MarkForRetry after a retryable error) (a) skipped
// the cap gate because only claimed rows were checked, and (b) could be cancelled by CancelPending — from either
// engine version — with its completed nodes uncompensated and its key freed.
func TestRequeuedMidRollback_IsCapGatedAndNotCancelledPending(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk, WithCaps(Caps{Global: 1}))
	b := h[1]
	reg, compCalls := ownerDiesMidRollback(t, clk, h[0], "", false)

	it, err := b.ClaimNext("B", "saga") // reclaim the dead owner's run...
	require.NoError(t, err)
	requeued, err := b.MarkForRetry(it.WorkflowID, 5) // ...and hit a retryable error: back to pending, mid-rollback
	require.NoError(t, err)
	require.True(t, requeued)
	require.Equal(t, wqPending, wqState(t, b, "wf"))

	cancelled, err := b.CancelPending("wf")
	require.ErrorIs(t, err, errSagaDebtOwed, "M26 R5: the refusal is typed, not a bare false")
	require.False(t, cancelled, "a pending run mid-rollback is not cancelled before it is compensated")
	// 74d5e28 CancelPending shape. The run owes saga debt (R5), so the older binary's write aborts.
	_, err = b.db.Exec(`UPDATE work_queue SET state='cancelled' WHERE workflow_id='wf' AND state='pending'`)
	require.ErrorContains(t, err, sqlSagaDebtMsg)
	require.Equal(t, wqPending, wqState(t, b, "wf"), "nor by an older binary")

	_, err = b.Enqueue("other", "job", nil)
	require.NoError(t, err)
	other, err := b.ClaimNext("G", "job") // takes the only slot
	require.NoError(t, err)
	ran, err := RunNext(context.Background(), b, reg, "B")
	require.NoError(t, err)
	require.False(t, ran, "the requeued rollback waits for a slot")
	require.EqualValues(t, 1, compCalls.Load())

	ok, err := b.MarkDone(other.WorkflowID)
	require.NoError(t, err)
	require.True(t, ok)
	ran, err = RunNext(context.Background(), b, reg, "B")
	require.ErrorIs(t, err, ErrRolledBack)
	require.True(t, ran)
	require.Equal(t, wqCancelled, wqState(t, b, "wf"), "compensated, then cancelled")
	d, err := b.Load("wf")
	require.NoError(t, err)
	st, _ := d.GetNodeStatus("a")
	require.Equal(t, Compensated, st)

	_, err = b.Enqueue("plain", "job", nil)
	require.NoError(t, err)
	cancelled, err = b.CancelPending("plain")
	require.NoError(t, err)
	require.True(t, cancelled, "an ordinary pending cancel is unchanged")
}

// Round-5 review blocker: the owner is ALIVE and still compensating (its lease lapsed in the same process), and the
// replacement C waits for its in-process drive lock. C's cancel watcher (the run is cancel-requested) aborted that
// wait (since M26 R5 a run cancelled at its claim runs no watcher; the test interrupts C with a caller cancel), and disposeExecErr took the context.Canceled for a finished cancel: it settled the run cancelled and freed
// its key mid-compensation. Now an unfinished rollback is never settled by a drive that did not finish it.
func TestMidRollback_ReplacementInterruptedWhileWaitingDoesNotSettle(t *testing.T) {
	for _, requeue := range []bool{false, true} {
		t.Run(map[bool]string{false: "direct reclaim", true: "after requeue"}[requeue], func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1000, 0))
			h := openSharedLeaseStores(t, 3, clk)
			b, c := h[1], h[2]
			reg, compCalls := ownerDiesMidRollback(t, clk, h[0], "", true)
			if requeue {
				it, err := b.ClaimNext("B", "saga")
				require.NoError(t, err)
				ok, err := b.MarkForRetry(it.WorkflowID, 5)
				require.NoError(t, err)
				require.True(t, ok)
			}

			// The run was cancelled before C's claim, so C runs no cancel watcher: a caller cancel (a shutdown)
			// interrupts its wait instead.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			time.AfterFunc(200*time.Millisecond, cancel)
			began := time.Now()
			ran, err := RunNext(ctx, c, reg, "C")
			require.ErrorIs(t, err, context.Canceled, "C gave up waiting for the lock")
			require.GreaterOrEqual(t, time.Since(began), 150*time.Millisecond,
				"C waited on the lock until the caller cancelled (no watcher released it early)")
			require.True(t, ran)
			require.Equal(t, wqClaimed, wqState(t, c, "wf"), "not settled: the rollback is unfinished")
			require.EqualValues(t, 1, compCalls.Load(), "only A's (still running) compensation")
			joined := admitType(t, c, "r2", "new", "saga", "key")
			require.False(t, joined.Created, "the key is still held")
			require.Equal(t, "wf", joined.WorkflowID)
		})
	}
}

func admitType(t *testing.T, s *SQLiteStore, req, id, typ, key string) AdmissionResult {
	t.Helper()
	res, err := s.EnqueueOrJoin(context.Background(), Admission{RequestID: req, WorkflowID: id, Type: typ, BusinessKey: key})
	require.NoError(t, err)
	return res
}

// Round-6 review: a rollback that COMPLETED must settle the run, whatever cancelled the drive — otherwise every
// reclaim reconstructs the same result from the journal, attempts climb forever and the business key stays held.
func TestFinishedRollback_SettlesTheRun(t *testing.T) {
	cases := []struct {
		name        string
		compErr     error
		operator    bool // CancelRunning (operator intent) vs a parent-context shutdown
		wantState   string
		wantSagaErr bool
	}{
		{"operator cancel, a compensation failed", errors.New("compensation failed"), true, wqCancelled, true},
		{"shutdown, compensation succeeded", nil, false, wqFailed, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1000, 0))
			h := openSharedLeaseStores(t, 2, clk)
			a, b := h[0], h[1]
			var calls atomic.Int32
			started := make(chan struct{})
			reg := NewRegistry()
			require.NoError(t, reg.Register("saga", func() (*DAG, error) {
				bld := NewWorkflowBuilder()
				bld.AddNode("a").WithAction(benchNoopAction()).
					WithCompensationFunc(func(context.Context, *WorkflowData) error { calls.Add(1); return tc.compErr })
				bld.AddNode("b").WithAction(ActionFunc(func(c context.Context, _ *WorkflowData) error {
					close(started)
					<-c.Done()
					return c.Err()
				})).DependsOn("a")
				return bld.Build()
			}))
			require.True(t, admitType(t, a, "r1", "wf", "saga", "key").Created)

			drive, stop := context.WithCancel(context.Background())
			defer stop()
			done := make(chan error, 1)
			go func() { _, e := RunNext(drive, a, reg, "A"); done <- e }()
			<-started
			if tc.operator {
				_, err := b.CancelRunning("wf")
				require.NoError(t, err)
			} else {
				stop()
			}
			err := <-done
			require.ErrorIs(t, err, context.Canceled)
			var se *SagaError
			require.Equal(t, tc.wantSagaErr, errors.As(err, &se))

			require.Equal(t, tc.wantState, wqState(t, b, "wf"), "the finished rollback settled the run")
			require.EqualValues(t, 1, calls.Load())
			require.True(t, admitType(t, b, "r2", "fresh", "saga", "key").Created, "and freed its key")
		})
	}
}

// Round-7 review: a FENCED settle is not a dead-letter. A finished its rollback, but B reclaimed the run before A
// disposed of the result; A's MarkFailed is a 0-row no-op, so the dead-letter count must not move.
func TestFinishedRollback_FencedSettleIsNotADeadLetter(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	dm := NewDispatchMetrics()
	h := openSharedLeaseStores(t, 2, clk, WithDispatchMetrics(dm))
	a, b := h[0], h[1]
	require.True(t, admitType(t, a, "r1", "wf", "saga", "key").Created)
	_, err := a.ClaimNext("A", "saga")
	require.NoError(t, err)
	clk.Advance(time.Minute)
	_, err = b.ClaimNext("B", "saga")
	require.NoError(t, err)

	_ = disposeErr(a, "wf", 3, errors.Join(ErrRolledBack, context.Canceled)) //nolint:errcheck // the result is the input
	require.Equal(t, wqClaimed, wqState(t, b, "wf"), "B still owns the run")
	require.Zero(t, dm.DeadLetters())
}
