package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A stopped ordinary sibling stays Pending, or Waiting if it parked. Neither runs again.
func TestReviewR4b3b_HaltWithSibling(t *testing.T) {
	for _, tc := range []struct {
		name  string
		saga  bool
		timer bool
	}{
		{"waiting", false, true}, {"waiting-saga", true, true}, {"interrupted", false, false}, {"interrupted-saga", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := readySQLite(t)
			b := readyBuilder()
			started := make(chan struct{})
			if tc.timer {
				b.WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
				b.AddTimer("a", time.Hour)
				close(started)
			} else {
				b.WithExecutionConfig(ExecutionConfig{MaxConcurrency: 2})
				b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { close(started); <-ctx.Done(); return ctx.Err() })
			}
			n := b.AddNode("bad").WithDurableRetry(ddPolicy(1)).WithActionFunc(func(context.Context, *WorkflowData) error { <-started; return errors.New("stop") })
			if tc.saga {
				n.WithCompensation(readyNoop())
			}
			w := readyWF(t, b, s)
			w.durableOptIn = true
			var exec *ExecutionError
			require.ErrorAs(t, w.Execute(context.Background()), &exec)
			if !drRetired(t, s) {
				t.Errorf("halt left binding active with sibling %v", crStatus(t, s, "rw", "a"))
				require.ErrorAs(t, w.Execute(context.Background()), &exec)
				require.True(t, drRetired(t, s), "still active after recovery")
			}
			d, err := s.Load("rw")
			require.NoError(t, err)
			_, armed := d.GetWait("a")
			require.False(t, armed)
		})
	}
}

func TestReviewR4b3b_CancelledSagaWithPending(t *testing.T) {
	s := readySQLite(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var undone atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithDurableRetry(ddPolicy(1)).WithActionFunc(func(context.Context, *WorkflowData) error { cancel(); return nil }).WithCompensationFunc(func(context.Context, *WorkflowData) error { undone.Add(1); return nil })
	b.AddNode("pending").WithAction(readyNoop()).DependsOn("a")
	w := readyWF(t, b, s)
	w.durableOptIn = true
	require.ErrorIs(t, w.Execute(ctx), ErrRolledBack)
	require.EqualValues(t, 1, undone.Load())
	require.True(t, drRetired(t, s), "finished cancellation with never-launched dependent")
}

// A node can return these errors with a live drive context.
func TestReviewR4b3b_ErrorOrigin(t *testing.T) {
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled, ErrAttemptIndeterminate} {
		t.Run(cause.Error(), func(t *testing.T) {
			s := readySQLite(t)
			w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { return cause }, nil)
			var exec *ExecutionError
			require.ErrorAs(t, w.Execute(context.Background()), &exec)
			require.Equal(t, AttemptStateExhausted, ddSummary(t, s, "a").State)
			require.True(t, drRetired(t, s), "the error came from the action")
		})
	}
}

func TestReviewR4b3b_FailedFinalRollbackSave(t *testing.T) {
	for _, partial := range []bool{false, true} {
		name := "clean"
		if partial {
			name = "partial"
		}
		t.Run(name, func(t *testing.T) {
			s := readySQLite(t)
			var undos atomic.Int32
			b := readyBuilder()
			b.AddNode("a").WithDurableRetry(ddPolicy(1)).WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error {
				undos.Add(1)
				if partial {
					return errors.New("undo")
				}
				return nil
			})
			b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("stop") }).DependsOn("a")
			w := readyWF(t, b, s)
			w.durableOptIn = true
			// The last level save persisted the undo. Only the authoritative full save replaces that row again.
			_, err := s.db.Exec(`CREATE TRIGGER stop_final BEFORE DELETE ON nodes WHEN OLD.node_name='a' AND OLD.status IN ('compensated','compensation_failed')
    BEGIN SELECT RAISE(ABORT,'final save refused'); END`)
			require.NoError(t, err)
			err = w.Execute(context.Background())
			require.ErrorContains(t, err, "final save refused")
			require.False(t, drRetired(t, s), "a failed authoritative write cannot retire")
			_, err = s.db.Exec("DROP TRIGGER stop_final")
			require.NoError(t, err)
			require.Error(t, w.Execute(context.Background()))
			require.True(t, drRetired(t, s))
			require.EqualValues(t, 1, undos.Load())
		})
	}
}

func TestReviewR4b3b_SuccessRecoveryCannotUndo(t *testing.T) {
	s := readySQLite(t)
	var undos atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithDurableRetry(ddPolicy(1)).WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { undos.Add(1); return nil })
	w := readyWF(t, b, s)
	w.durableOptIn = true
	_, err := s.db.Exec(`CREATE TRIGGER stop_retire BEFORE UPDATE ON attempt_runs WHEN NEW.active=0 BEGIN SELECT RAISE(ABORT,'retire refused'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, w.Execute(context.Background()), "retire refused")
	require.Equal(t, Completed, crStatus(t, s, "rw", "a"))
	_, err = s.db.Exec("DROP TRIGGER stop_retire")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = w.Execute(ctx)
	require.Zero(t, undos.Load(), "recovery must not roll back an already completed saga")
	require.NoError(t, err)
	require.True(t, drRetired(t, s))
}
