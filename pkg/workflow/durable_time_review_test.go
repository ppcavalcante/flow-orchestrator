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

// The workflow's time is years behind system time, even under synctest.
func TestReviewR4b3c_RepairClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := readySQLite(t)
		var calls atomic.Int32
		w, clk := dtWorkflow(t, s, time.Hour, 1, &calls)
		clk.Set(time.Unix(100000, 0))
		dtDeferred(t, w)
		repaired, err := w.RepairDeferred(t.Context())
		require.NoError(t, err)
		require.False(t, repaired)
		fired, err := w.Tick(t.Context(), clk.Now())
		require.NoError(t, err)
		require.False(t, fired, "repair cannot turn system time into proof of maturity")
		require.EqualValues(t, 1, calls.Load())
	})
}

func TestReviewR4b3c_RepairRegression(t *testing.T) {
	s := readySQLite(t)
	var calls atomic.Int32
	w, clk := dtWorkflow(t, s, time.Hour, 1, &calls)
	clk.Set(time.Unix(100000, 0))
	dtDeferred(t, w)
	clk.Advance(-time.Hour)
	repaired, err := w.RepairDeferred(t.Context())
	require.NoError(t, err)
	require.True(t, repaired)
	require.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptRebased}, ddEvents(t, s, "a"))
	require.Equal(t, clk.Now().Add(time.Hour).UnixNano(), dtWait(t, s, "a"))
}

// Tick must reject a different retry policy even when nothing is due yet.
func TestReviewR4b3c_TickChecksDefinition(t *testing.T) {
	s := readySQLite(t)
	var calls atomic.Int32
	w, clk := dtWorkflow(t, s, time.Hour, 1, &calls)
	dtDeferred(t, w)
	other, _ := dtWorkflow(t, s, 2*time.Hour, 1, &calls)
	fired, err := other.Tick(t.Context(), clk.Now())
	require.ErrorIs(t, err, ErrDefinitionChanged)
	require.False(t, fired)
	require.EqualValues(t, 1, calls.Load())
}

// The first Tick on a fresh handle observes a minute remaining. Later polls cannot extend that bound.
func TestReviewR4b3c_FirstTickBoundsRemaining(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := t.TempDir() + "/test.db"
		s, err := NewSQLiteStore(path)
		require.NoError(t, err)
		var calls atomic.Int32
		w, clk := dtWorkflow(t, s, time.Hour, 1, &calls)
		dtDeferred(t, w)
		require.NoError(t, s.Close())
		s, err = NewSQLiteStore(path)
		require.NoError(t, err)
		t.Cleanup(func() { s.Close() }) //nolint:errcheck,gosec // test cleanup
		w.Store = s
		clk.Advance(59 * time.Minute)
		fired, err := w.Tick(t.Context(), clk.Now())
		require.NoError(t, err)
		require.False(t, fired)
		clk.Advance(-59 * time.Minute)
		repaired, err := w.RepairDeferred(t.Context())
		require.NoError(t, err)
		require.False(t, repaired)
		time.Sleep(time.Minute)
		fired, err = w.Tick(t.Context(), clk.Now())
		require.NoError(t, err)
		require.True(t, fired)
		require.EqualValues(t, 2, calls.Load())
	})
}

type reviewClock3c struct {
	calls  atomic.Int32
	behind int32
}

func (c *reviewClock3c) Now() time.Time {
	if c.calls.Add(1) <= c.behind {
		return dtEpoch.Add(-time.Nanosecond)
	}
	return dtEpoch
}

// Crossing decided_at between observation and reconciliation is not corruption.
func TestReviewR4b3c_ClockCatchesUp(t *testing.T) {
	for name, behind := range map[string]int32{"one read": 1, "two reads": 2} {
		t.Run(name, func(t *testing.T) {
			s := readySQLite(t)
			var calls atomic.Int32
			w, _ := dtWorkflow(t, s, time.Hour, 1, &calls)
			dtDeferred(t, w)
			w.Clock = &reviewClock3c{behind: behind}
			require.ErrorIs(t, w.Execute(t.Context()), ErrSuspended)
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

// A cleanup error after committed retirement must still evict other observed keys of this ID.
func TestReviewR4b3c_RetireCleanup(t *testing.T) {
	s, _ := ledgerStore(t, WithSQLiteDurability(SQLiteBatched(3)))
	var calls atomic.Int32
	w, _ := dtWorkflow(t, s, time.Hour, 0, &calls)
	stale := deferKey{id: "rw", node: "a", gen: 1, used: 1}
	s.bounds.note(stale, SystemClock().Now().Add(time.Hour))
	var injected bool
	fullTxRestoreHook = func(ctx context.Context, c *sql.Conn) error {
		var active int
		if err := c.QueryRowContext(ctx, "SELECT active FROM attempt_runs WHERE workflow_id='rw'").Scan(&active); err == nil && active == 0 {
			injected = true
			return errors.New("retirement committed")
		}
		_, err := c.ExecContext(ctx, "PRAGMA synchronous=NORMAL")
		return err
	}
	defer func() { fullTxRestoreHook = nil }()
	require.NoError(t, w.Execute(t.Context()))
	require.True(t, injected)
	require.True(t, drRetired(t, s))
	_, kept := s.bounds.bound(stale)
	require.False(t, kept)
}

// A Tick offered to a different workflow is not evidence that this retry is due.
func TestReviewR4b3c_NestedClock(t *testing.T) {
	s := readySQLite(t)
	var calls atomic.Int32
	inner, clk := dtWorkflow(t, s, time.Hour, 1, &calls)
	dtDeferred(t, inner)
	b := readyBuilder().WithWorkflowID("outer")
	b.AddTimer("timer", 2*time.Hour)
	nested := make(chan error, 1)
	b.AddNode("drive").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { nested <- inner.Execute(ctx); return nil }).DependsOn("timer")
	outer := readyWF(t, b, s)
	outer.Clock = clk
	require.ErrorIs(t, outer.Execute(t.Context()), ErrSuspended)
	fired, err := outer.Tick(t.Context(), clk.Now().Add(2*time.Hour))
	require.NoError(t, err)
	require.True(t, fired)
	select {
	case err := <-nested:
		require.ErrorIs(t, err, ErrSuspended)
	default:
		t.Fatal("outer action was not invoked")
	}
	require.EqualValues(t, 1, calls.Load())
}
