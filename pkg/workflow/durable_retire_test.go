package workflow

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4b-3b: a durable direct drive that reaches a final outcome retires its binding in one more ledger write.

func drActive(t *testing.T, s *SQLiteStore) (active int, found bool) {
	t.Helper()
	err := s.db.QueryRow(`SELECT active FROM attempt_runs WHERE workflow_id = 'rw'`).Scan(&active)
	if err != nil {
		return 0, false
	}
	return active, true
}

func drRetired(t *testing.T, s *SQLiteStore) bool {
	t.Helper()
	active, found := drActive(t, s)
	require.True(t, found, "bound")
	return active == 0
}

// drEntries runs every direct drive entry on w and requires each to refuse the retired id.
func drEntriesRefuse(t *testing.T, w *Workflow) {
	t.Helper()
	require.ErrorIs(t, w.Execute(context.Background()), ErrAttemptRunBound, "Execute")
	require.ErrorIs(t, w.ExecuteResumable(context.Background()), ErrAttemptRunBound, "ExecuteResumable")
	_, err := w.Tick(context.Background(), time.Now())
	require.ErrorIs(t, err, ErrAttemptRunBound, "Tick with nothing due")
}

func TestDurableRetire_Success(t *testing.T) {
	s := readySQLite(t)
	var calls atomic.Int32
	w := ddWorkflow(t, s, ddPolicy(2), func(context.Context, *WorkflowData) error { calls.Add(1); return nil }, nil)
	require.NoError(t, w.Execute(context.Background()))
	require.True(t, drRetired(t, s))
	drEntriesRefuse(t, w)
	assert.EqualValues(t, 1, calls.Load(), "a retired run never runs again")

	// The history stays readable, and the run leaves AttemptRuns.
	assert.Equal(t, AttemptStateSucceeded, ddSummary(t, s, "a").State)
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptSucceeded}, ddEvents(t, s, "a"))
	d, err := s.Load("rw")
	require.NoError(t, err)
	st, _ := d.GetNodeStatus("b")
	assert.Equal(t, Completed, st)
	runs, err := s.AttemptRuns(context.Background(), "", 10)
	require.NoError(t, err)
	assert.Empty(t, runs)
}

func TestDurableRetire_HardFailure(t *testing.T) {
	s := readySQLite(t)
	w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { return errors.New("nope") }, nil)
	var exec *ExecutionError
	require.ErrorAs(t, w.Execute(context.Background()), &exec)
	require.True(t, drRetired(t, s))
	assert.Equal(t, AttemptStateExhausted, ddSummary(t, s, "a").State)
	drEntriesRefuse(t, w)
}

// A halt that retains a blocking unknown still retires: Retained is final.
func TestDurableRetire_HaltWithRetainedUnknown(t *testing.T) {
	s := readySQLite(t)
	w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil }, func(b *WorkflowBuilder) {
		b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("hard") })
	})
	ddOpenReservation(t, s, w, 1) // a's last attempt was left open: it reconciles to a blocking unknown
	var exec *ExecutionError
	require.ErrorAs(t, w.Execute(context.Background()), &exec)
	assert.Equal(t, AttemptStateIndeterminateRetained, ddSummary(t, s, "a").State)
	require.True(t, drRetired(t, s))
}

func TestDurableRetire_FinishedRollback(t *testing.T) {
	s := readySQLite(t)
	var undo atomic.Int32
	w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil }, func(b *WorkflowBuilder) {
		b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("hard") }).DependsOn("b")
	})
	w.dag.nodes["a"].compensation = ActionFunc(func(context.Context, *WorkflowData) error { undo.Add(1); return nil })
	err := w.Execute(context.Background())
	require.ErrorIs(t, err, ErrRolledBack)
	require.EqualValues(t, 1, undo.Load())
	require.True(t, drRetired(t, s))
	drEntriesRefuse(t, w)
}

// Not final: a park, an unknown outcome and an unfinished rollback keep the binding active.
func TestDurableRetire_NotFinal(t *testing.T) {
	t.Run("park", func(t *testing.T) {
		s := readySQLite(t)
		p := ddPolicy(2)
		p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
		w := ddWorkflow(t, s, p, func(context.Context, *WorkflowData) error { return errors.New("again") }, nil)
		require.ErrorIs(t, w.Execute(context.Background()), ErrSuspended)
		assert.False(t, drRetired(t, s))
	})
	t.Run("unknown", func(t *testing.T) {
		s := readySQLite(t)
		w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil }, nil)
		ddOpenReservation(t, s, w, 1)
		require.ErrorIs(t, w.Execute(context.Background()), ErrAttemptIndeterminate)
		assert.False(t, drRetired(t, s))
	})
	t.Run("rollback stopped", func(t *testing.T) {
		s := readySQLite(t)
		w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil }, func(b *WorkflowBuilder) {
			b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("hard") }).DependsOn("b")
		})
		w.dag.nodes["a"].compensation = ActionFunc(func(context.Context, *WorkflowData) error { return nil })
		_, err := s.db.Exec(`CREATE TRIGGER stop_undo BEFORE INSERT ON nodes WHEN NEW.node_name = 'a'
			AND NEW.status = 'compensated' BEGIN SELECT RAISE(ABORT, 'fail save'); END`)
		require.NoError(t, err)
		err = w.Execute(context.Background())
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrRolledBack)
		assert.False(t, drRetired(t, s), "a rollback level save failed: the undo is unfinished")
		_, err = s.db.Exec(`DROP TRIGGER stop_undo`)
		require.NoError(t, err)
		require.ErrorIs(t, w.Execute(context.Background()), ErrRolledBack, "the next drive finishes the rollback")
		assert.True(t, drRetired(t, s))
	})
}

// A crash before the retire commit (here: a refused retirement) leaves the run active; the next drive runs nothing
// and retires it, reporting the same final outcome.
func TestDurableRetire_CrashBeforeRetirement(t *testing.T) {
	for name, fail := range map[string]bool{"success": false, "hard failure": true} {
		t.Run(name, func(t *testing.T) {
			s := readySQLite(t)
			var calls atomic.Int32
			w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error {
				calls.Add(1)
				if fail {
					return errors.New("nope")
				}
				return nil
			}, nil)
			_, err := s.db.Exec(`CREATE TRIGGER no_retire BEFORE UPDATE ON attempt_runs WHEN NEW.active = 0
				BEGIN SELECT RAISE(ABORT, 'crash before retirement'); END`)
			require.NoError(t, err)
			err = w.Execute(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "retire the attempt ledger")
			if fail {
				var exec *ExecutionError
				require.ErrorAs(t, err, &exec, "the drive's own outcome is kept beside the retirement failure")
			}
			assert.False(t, drRetired(t, s))
			_, err = s.db.Exec(`DROP TRIGGER no_retire`)
			require.NoError(t, err)

			err = w.Execute(context.Background())
			if fail {
				var exec *ExecutionError
				require.ErrorAs(t, err, &exec)
			} else {
				require.NoError(t, err)
			}
			assert.True(t, drRetired(t, s))
			assert.EqualValues(t, 1, calls.Load(), "the recovering drive ran nothing")
		})
	}
}

// A retired id whose journal was deleted is still refused as retired on every entry, never as corrupt data.
func TestDurableRetire_DeleteAfterRetirement(t *testing.T) {
	s := readySQLite(t)
	w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil }, nil)
	require.NoError(t, w.Execute(context.Background()))
	require.True(t, drRetired(t, s))
	require.NoError(t, s.Delete("rw"))
	_, err := s.Load("rw")
	require.ErrorIs(t, err, ErrNotFound)
	drEntriesRefuse(t, w)
	assert.Equal(t, AttemptStateSucceeded, ddSummary(t, s, "a").State, "the attempt history outlives the journal")
}

// A retirement whose commit is confirmed but whose connection cleanup failed is retired, and the drive reports its own
// outcome (nil here), not a failure.
func TestDurableRetire_ConfirmedWithCleanupFailure(t *testing.T) {
	s, _ := ledgerStore(t, WithSQLiteDurability(SQLiteBatched(3))) // a batched store restores its mode after a FULL write
	w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil }, nil)
	fullTxRestoreHook = func(ctx context.Context, c *sql.Conn) error {
		var active int
		if err := c.QueryRowContext(ctx, `SELECT active FROM attempt_runs WHERE workflow_id = 'rw'`).Scan(&active); err == nil &&
			active == 0 {
			return errors.New("restore failed after the retirement committed")
		}
		_, err := c.ExecContext(ctx, "PRAGMA synchronous=NORMAL")
		return err
	}
	defer func() { fullTxRestoreHook = nil }()
	require.NoError(t, w.Execute(context.Background()))
	fullTxRestoreHook = nil
	require.True(t, drRetired(t, s))
	drEntriesRefuse(t, w)
}
