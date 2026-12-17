package workflow

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReviewR4b2_RejectSeedBeforeBinding(t *testing.T) {
	s := readySQLite(t)
	d := NewWorkflowData("rw")
	d.SetNodeStatus("foreign", Pending)
	require.NoError(t, s.Save(d))
	w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil }, nil)
	require.ErrorIs(t, w.Execute(t.Context()), ErrValidation)
	require.NoError(t, s.Delete("rw"), "a refused seed must not be permanently bound")
}

func TestReviewR4b2_HaltAfterBlocking(t *testing.T) {
	s := readySQLite(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	badStarted := make(chan struct{})
	w := ddWorkflow(t, s, ddPolicy(1), func(ctx context.Context, _ *WorkflowData) error {
		<-badStarted
		cancel()
		return ctx.Err()
	}, func(b *WorkflowBuilder) {
		b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error {
			close(badStarted)
			deadline := time.After(2 * time.Second)
			for ddSummaryNow(s) != AttemptStateIndeterminateBlocking {
				select {
				case <-deadline:
					return nil
				case <-time.After(time.Millisecond):
				}
			}
			return errors.New("hard")
		})
	})
	var ee *ExecutionError
	require.ErrorAs(t, w.Execute(ctx), &ee)
	require.Equal(t, AttemptStateIndeterminateRetained, ddSummary(t, s, "a").State)
}

func TestReviewR4b2_InterruptedBeforeHalt(t *testing.T) {
	s := readySQLite(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	w := ddWorkflow(t, s, ddPolicy(1), func(ctx context.Context, _ *WorkflowData) error {
		close(entered)
		<-ctx.Done()
		deadline := time.After(2 * time.Second)
		for statusNow(s, "bad") != Failed {
			select {
			case <-deadline:
				return errors.New("no halt")
			case <-time.After(time.Millisecond):
			}
		}
		return ctx.Err()
	}, func(b *WorkflowBuilder) {
		b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error {
			<-entered
			cancel()
			return errors.New("hard")
		})
	})
	var ee *ExecutionError
	require.ErrorAs(t, w.ExecuteResumable(ctx), &ee)
	require.Equal(t, AttemptStateIndeterminateRetained, ddSummary(t, s, "a").State)
	page, err := s.AttemptEvents(t.Context(), "rw", "a", 0, 10)
	require.NoError(t, err)
	require.Len(t, page.Events, 2)
	require.Equal(t, InterruptHost, page.Events[1].Reason, "the host cancelled first")
}

func TestReviewR4b2_PreInvocationStop(t *testing.T) {
	s, _ := ledgerStore(t, WithSQLiteDurability(SQLiteBatched(3)))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { calls.Add(1); return nil }, nil)
	fullTxRestoreHook = func(ctx context.Context, c *sql.Conn) error {
		var n int
		if err := c.QueryRowContext(ctx, "SELECT COUNT(*) FROM attempt_events WHERE kind=1").Scan(&n); err != nil {
			return err
		}
		if n == 1 {
			cancel()
		}
		_, err := c.ExecContext(ctx, "PRAGMA synchronous=NORMAL")
		return err
	}
	defer func() { fullTxRestoreHook = nil }()
	require.ErrorIs(t, w.Execute(ctx), context.Canceled)
	require.Zero(t, calls.Load())
	require.Equal(t, AttemptStateIndeterminateBlocking, ddSummary(t, s, "a").State)
	require.Equal(t, []AttemptKind{AttemptStarted, AttemptInterrupted}, ddEvents(t, s, "a"))
}

func TestReviewR4b2_LiveDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := readySQLite(t)
		clock := NewFakeClock(time.Now())
		p := ddPolicy(2)
		p.InitialDelay, p.MaxDelay = time.Second, time.Second
		release := make(chan struct{})
		var calls atomic.Int32
		w := ddWorkflow(t, s, p, func(context.Context, *WorkflowData) error {
			if calls.Add(1) == 1 {
				return errors.New("retry")
			}
			close(release)
			return nil
		}, func(b *WorkflowBuilder) {
			b.AddNode("slow").WithActionFunc(func(context.Context, *WorkflowData) error {
				select {
				case <-release:
					return nil
				case <-time.After(3 * time.Second):
					return errors.New("retry never ran despite monotonic maturity")
				}
			})
		})
		w.Clock = clock
		require.NoError(t, w.Execute(t.Context()))
		require.Equal(t, int32(2), calls.Load())
	})
}

func TestReviewR4b2_StrictUndoDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := readySQLite(t)
		var early atomic.Int32
		b := readyBuilder()
		b.AddNode("early").WithAction(readyNoop()).WithDurableRetry(ddPolicy(1)).WithCompensationFunc(func(context.Context, *WorkflowData) error { early.Add(1); return nil })
		b.AddNode("late").WithAction(readyNoop()).DependsOn("early").WithCompensationFunc(func(ctx context.Context, _ *WorkflowData) error { <-ctx.Done(); return ctx.Err() })
		b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("stop") }).DependsOn("late")
		w := readyWF(t, b, s).WithRollbackTimeout(time.Second)
		w.durableOptIn = true
		require.Error(t, w.Execute(t.Context()))
		require.Zero(t, early.Load())
		require.Equal(t, Completed, statusNow(s, "early"), "an undo that never started must stay recoverable")
		require.Error(t, w.Execute(t.Context()))
		require.Equal(t, int32(1), early.Load())
	})
}

func TestReviewR4b2_RollbackPersistence(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		name := "aborted"
		if cleanup {
			name = "committed"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := ledgerStore(t, WithSQLiteDurability(SQLiteBatched(3)))
			var early, late atomic.Int32
			b := readyBuilder()
			b.AddNode("early").WithAction(readyNoop()).WithDurableRetry(ddPolicy(1)).WithCompensationFunc(func(context.Context, *WorkflowData) error { early.Add(1); return nil })
			b.AddNode("late").WithAction(readyNoop()).DependsOn("early").WithCompensationFunc(func(context.Context, *WorkflowData) error { late.Add(1); return nil })
			b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("stop") }).DependsOn("late")
			w := readyWF(t, b, s)
			w.durableOptIn = true
			if cleanup {
				fullTxRestoreHook = func(ctx context.Context, c *sql.Conn) error {
					if late.Load() > 0 {
						return errors.New("restore failed")
					}
					_, err := c.ExecContext(ctx, "PRAGMA synchronous=NORMAL")
					return err
				}
				defer func() { fullTxRestoreHook = nil }()
			} else {
				_, err := s.db.Exec("CREATE TRIGGER stop_undo BEFORE INSERT ON nodes WHEN NEW.node_name='late' AND NEW.status='compensated' BEGIN SELECT RAISE(ABORT,'fail save'); END")
				require.NoError(t, err)
			}
			err := w.Execute(t.Context())
			require.ErrorIs(t, err, errRollbackUnproven)
			require.Zero(t, early.Load())
			require.Equal(t, int32(1), late.Load())
			if cleanup {
				require.ErrorIs(t, err, errFullTxCleanup)
				fullTxRestoreHook = nil
				require.Equal(t, Compensated, statusNow(s, "late"))
			} else {
				_, err = s.db.Exec("DROP TRIGGER stop_undo")
				require.NoError(t, err)
				require.Equal(t, Completed, statusNow(s, "late"))
			}
			require.Error(t, w.Execute(t.Context()))
			require.Equal(t, int32(1), early.Load())
			want := int32(2)
			if cleanup {
				want = 1
			}
			require.Equal(t, want, late.Load())
		})
	}
}

func TestReviewR4b2_BlockedWithWakes(t *testing.T) {
	s := readySQLite(t)
	w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { return errors.New("not runnable") }, func(b *WorkflowBuilder) {
		b.AddTimer("timer", time.Hour)
		b.AddWaitForSignal("signal", "test")
	})
	ddOpenReservation(t, s, w, 1)
	err := w.Execute(t.Context())
	require.ErrorIs(t, err, ErrSuspended)
	require.ErrorIs(t, err, ErrAttemptIndeterminate)
	require.Equal(t, Pending, statusNow(s, "b"))
	require.Equal(t, Waiting, statusNow(s, "timer"))
	require.Equal(t, Waiting, statusNow(s, "signal"))
	require.NoError(t, w.DeliverSignal(Signal{ID: "first", Name: "test"}))
	fired, err := w.Tick(t.Context(), time.Now().Add(2*time.Hour))
	require.True(t, fired)
	require.ErrorIs(t, err, ErrAttemptIndeterminate)
	require.NotErrorIs(t, err, ErrSuspended)
	require.Equal(t, Completed, statusNow(s, "timer"))
	require.Equal(t, Completed, statusNow(s, "signal"))
}

func TestReviewR4b2_LongTick(t *testing.T) {
	s := readySQLite(t)
	clock := NewFakeClock(time.Unix(1700000000, 0))
	p := ddPolicy(3)
	p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
	w := ddWorkflow(t, s, p, func(ctx context.Context, _ *WorkflowData) error {
		n, _, _ := CurrentAttempt(ctx)
		if n == 2 {
			clock.Advance(10 * time.Minute)
		}
		return errors.New("try again")
	}, nil)
	w.Clock = clock
	require.ErrorIs(t, w.Execute(t.Context()), ErrSuspended)
	clock.Advance(time.Hour)
	fired, err := w.Tick(t.Context(), clock.Now())
	require.True(t, fired)
	require.ErrorIs(t, err, ErrSuspended)
	require.Equal(t, clock.Now().Add(time.Hour).UnixNano(), ddSummary(t, s, "a").NextEligible.UnixNano())
}

func TestReviewR4b2_LiveForwardJump(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := ledgerStore(t, WithSQLiteDurability(SQLiteBatched(3)))
		clock := NewFakeClock(time.Now())
		p := ddPolicy(3)
		p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
		fullTxRestoreHook = func(ctx context.Context, c *sql.Conn) error {
			var n int
			if err := c.QueryRowContext(ctx, "SELECT COUNT(*) FROM node_attempts WHERE state=?", AttemptStateDeferred).Scan(&n); err != nil {
				return err
			}
			if n != 0 {
				clock.Advance(24 * time.Hour)
			}
			_, err := c.ExecContext(ctx, "PRAGMA synchronous=NORMAL")
			return err
		}
		defer func() { fullTxRestoreHook = nil }()
		var calls atomic.Int32
		w := ddWorkflow(t, s, p, func(context.Context, *WorkflowData) error { calls.Add(1); return errors.New("retry") }, nil)
		w.Clock = clock
		require.ErrorIs(t, w.Execute(t.Context()), ErrSuspended)
		require.Equal(t, int32(1), calls.Load())
	})
}

func TestReviewR4b2_Saturation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := readySQLite(t)
		p := ddPolicy(2)
		p.InitialDelay, p.MaxDelay = time.Second, time.Second
		var calls atomic.Int32
		var done atomic.Bool
		b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
		b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
			if calls.Add(1) == 1 {
				return errors.New("transient")
			}
			if !done.Load() {
				return errors.New("dispatched before slot available")
			}
			return nil
		}).WithDurableRetry(p)
		b.AddNode("slow").WithActionFunc(func(context.Context, *WorkflowData) error {
			time.Sleep(2 * time.Second)
			done.Store(true)
			return nil
		})
		w := readyWF(t, b, s)
		w.durableOptIn = true
		require.NoError(t, w.Execute(t.Context()))
		require.Equal(t, int32(2), calls.Load())
	})
}

func TestReviewR4b2_MarkerBoundary(t *testing.T) {
	for _, after := range []bool{false, true} {
		name := "before"
		if after {
			name = "after"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := ledgerStore(t, WithSQLiteDurability(SQLiteBatched(3)))
			var undo atomic.Int32
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := ddPolicy(2)
			p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
			b := readyBuilder()
			b.AddNode("first").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { undo.Add(1); return nil })
			b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { cancel(); return ctx.Err() }).DependsOn("first").WithDurableRetry(p)
			w := readyWF(t, b, s)
			w.durableOptIn = true
			if after {
				fullTxRestoreHook = func(ctx context.Context, c *sql.Conn) error {
					var n int
					if err := c.QueryRowContext(ctx, "SELECT rolling_back FROM workflows WHERE id='rw'").Scan(&n); err != nil {
						return err
					}
					if n == 1 {
						return errors.New("post-marker fault")
					}
					_, err := c.ExecContext(ctx, "PRAGMA synchronous=NORMAL")
					return err
				}
				defer func() { fullTxRestoreHook = nil }()
			} else {
				_, err := s.db.Exec("CREATE TRIGGER stop_marker BEFORE UPDATE ON workflows WHEN NEW.rolling_back=1 BEGIN SELECT RAISE(ABORT,'abort marker'); END")
				require.NoError(t, err)
			}
			require.Error(t, w.Execute(ctx))
			require.Zero(t, undo.Load())
			d, err := s.Load("rw")
			require.NoError(t, err)
			require.Equal(t, after, d.IsRollingBack())
			_, armed := d.GetWait("a")
			require.Equal(t, !after, armed)
			if after {
				fullTxRestoreHook = nil
				require.Equal(t, AttemptStateClosed, ddSummary(t, s, "a").State)
				require.Error(t, w.Execute(t.Context()))
				require.Equal(t, int32(1), undo.Load())
			} else {
				require.Equal(t, AttemptStateDeferred, ddSummary(t, s, "a").State)
				require.ErrorIs(t, w.Execute(t.Context()), ErrSuspended)
				require.Zero(t, undo.Load())
			}
			require.Equal(t, []AttemptKind{AttemptStarted, AttemptInterrupted}, ddEvents(t, s, "a"))
		})
	}
}

func TestReviewR4b2_InheritedTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := readySQLite(t)
		inner := ddWorkflow(t, s, ddPolicy(1), func(ctx context.Context, _ *WorkflowData) error {
			<-ctx.Done()
			return ctx.Err()
		}, nil)
		b := readyBuilder().WithWorkflowID("outer")
		b.AddNode("drive").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { return inner.Execute(ctx) }).WithTimeout(time.Second)
		outer := readyWF(t, b, s)
		require.Error(t, outer.Execute(t.Context()))
		require.Equal(t, []AttemptKind{AttemptStarted, AttemptInterrupted}, ddEvents(t, s, "a"))
		require.Equal(t, AttemptStateIndeterminateBlocking, ddSummary(t, s, "a").State)
	})
}

func TestReviewR4b2_ReserveCleanupStops(t *testing.T) {
	s, _ := ledgerStore(t, WithSQLiteDurability(SQLiteBatched(3)))
	var calls atomic.Int32
	w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { calls.Add(1); return nil }, nil)
	fullTxRestoreHook = func(ctx context.Context, c *sql.Conn) error {
		var n int
		if err := c.QueryRowContext(ctx, "SELECT COUNT(*) FROM attempt_events WHERE kind=1").Scan(&n); err != nil {
			return err
		}
		if n == 1 {
			return errors.New("restore failed")
		}
		_, err := c.ExecContext(ctx, "PRAGMA synchronous=NORMAL")
		return err
	}
	defer func() { fullTxRestoreHook = nil }()
	require.ErrorIs(t, w.Execute(t.Context()), errFullTxCleanup)
	fullTxRestoreHook = nil
	require.Equal(t, AttemptStateOpen, ddSummary(t, s, "a").State)
	require.ErrorIs(t, w.Execute(t.Context()), ErrAttemptIndeterminate)
	require.Zero(t, calls.Load())
	require.Equal(t, []AttemptKind{AttemptStarted, AttemptInterrupted}, ddEvents(t, s, "a"))
}

func TestReviewR4b2_OwnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := readySQLite(t)
		b := readyBuilder()
		b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { <-ctx.Done(); return ctx.Err() }).WithTimeout(time.Second).WithDurableRetry(ddPolicy(1))
		w := readyWF(t, b, s)
		w.durableOptIn = true
		var ee *ExecutionError
		require.ErrorAs(t, w.Execute(t.Context()), &ee)
		require.Equal(t, AttemptStateExhausted, ddSummary(t, s, "a").State)
	})
}
