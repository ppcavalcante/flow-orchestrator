package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4b-3c: time repair of durable deferrals.

var dtEpoch = time.Unix(1_800_000_000, 0)

// dtWorkflow builds the durable "rw" (node "a" then "b") on s with a fixed delay, a fake workflow clock at dtEpoch,
// and an action that fails its first failFirst calls.
func dtWorkflow(t *testing.T, s *SQLiteStore, delay time.Duration, failFirst int32, calls *atomic.Int32) (*Workflow, *FakeClock) {
	t.Helper()
	p := ddPolicy(3)
	p.InitialDelay, p.MaxDelay = delay, delay
	w := ddWorkflow(t, s, p, func(context.Context, *WorkflowData) error {
		if calls.Add(1) <= failFirst {
			return errors.New("again")
		}
		return nil
	}, nil)
	clk := NewFakeClock(dtEpoch)
	w.Clock = clk
	return w, clk
}

// dtDeferred drives w once: its first attempt fails and is deferred.
func dtDeferred(t *testing.T, w *Workflow) {
	t.Helper()
	require.ErrorIs(t, w.Execute(context.Background()), ErrSuspended)
}

func dtWait(t *testing.T, s *SQLiteStore, node string) int64 {
	t.Helper()
	d, err := s.Load("rw")
	require.NoError(t, err)
	fire, ok := d.GetWait(node)
	require.True(t, ok, "node %q has its retry wait", node)
	return fire
}

// A regression at entry rebases the deferral once: the summary, its wait and a Rebased event move to now + delay.
func TestDurableTime_RebaseOnce(t *testing.T) {
	s := readySQLite(t)
	var calls atomic.Int32
	w, clk := dtWorkflow(t, s, time.Hour, 1, &calls)
	dtDeferred(t, w)
	before := ddSummary(t, s, "a")
	assert.True(t, before.NextEligible.Equal(dtEpoch.Add(time.Hour)), "deferred from the decision: %v", before.NextEligible)

	clk.Set(dtEpoch.Add(-24 * time.Hour)) // the wall clock went back a day
	require.ErrorIs(t, w.Execute(context.Background()), ErrSuspended)
	after := ddSummary(t, s, "a")
	want := dtEpoch.Add(-24 * time.Hour).Add(time.Hour)
	assert.True(t, after.NextEligible.Equal(want), "rebased from now: %v", after.NextEligible)
	assert.Equal(t, want.UnixNano(), dtWait(t, s, "a"), "the wait follows the summary")
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptRebased}, ddEvents(t, s, "a"))
	assert.Equal(t, before.Used, after.Used, "a rebase consumes no budget")
	assert.EqualValues(t, 1, calls.Load())

	// A second regression for the same attempt writes nothing.
	clk.Set(dtEpoch.Add(-48 * time.Hour))
	require.ErrorIs(t, w.Execute(context.Background()), ErrSuspended)
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptRebased}, ddEvents(t, s, "a"))
	assert.True(t, ddSummary(t, s, "a").NextEligible.Equal(want))
}

// After a regression the wall deadline DueTimers reads is far ahead, but this handle's monotonic bound matures after
// the delay: Tick runs the retry with DueTimers empty, and no rebase is written (the bound made it due).
func TestDurableTime_HandleBoundMaturesWithoutDueTimers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := readySQLite(t)
		var calls atomic.Int32
		w, clk := dtWorkflow(t, s, 150*time.Millisecond, 1, &calls)
		dtDeferred(t, w)
		clk.Set(dtEpoch.Add(-time.Hour))
		now := clk.Now()

		fired, err := w.Tick(context.Background(), now)
		require.NoError(t, err)
		assert.False(t, fired, "not yet due on the handle")
		due, err := w.DueTimers(now)
		require.NoError(t, err)
		require.Empty(t, due)

		time.Sleep(200 * time.Millisecond)
		due, err = w.DueTimers(now)
		require.NoError(t, err)
		require.Empty(t, due, "the wall deadline is still an hour ahead")
		fired, err = w.Tick(context.Background(), now)
		require.NoError(t, err)
		assert.True(t, fired)
		assert.EqualValues(t, 2, calls.Load())
		assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptStarted, AttemptSucceeded}, ddEvents(t, s, "a"))
	})
}

// A rebase never moves a live bound later: the regressed entry comes 400ms after the decision, so a bound restarted
// there would mature at 1000ms; the bound kept from the decision matures at 600ms, and Tick runs the retry at 700ms
// while the rebased wall deadline (frozen clock) is still ahead.
func TestDurableTime_RebaseKeepsTheBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := readySQLite(t)
		var calls atomic.Int32
		w, clk := dtWorkflow(t, s, 600*time.Millisecond, 1, &calls)
		dtDeferred(t, w)
		time.Sleep(400 * time.Millisecond)
		clk.Set(dtEpoch.Add(-time.Hour))
		require.ErrorIs(t, w.Execute(context.Background()), ErrSuspended, "the entry rebases, nothing is due yet")
		assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptRebased}, ddEvents(t, s, "a"))

		time.Sleep(300 * time.Millisecond)
		now := clk.Now() // frozen: the rebased wall deadline is still 600ms ahead
		due, err := w.DueTimers(now)
		require.NoError(t, err)
		require.Empty(t, due)
		fired, err := w.Tick(context.Background(), now)
		require.NoError(t, err)
		assert.True(t, fired, "the bound from the decision matured")
		assert.EqualValues(t, 2, calls.Load())
	})
}

// A deferral rebased at a drive's entry keeps its live deadline in that drive: while a sibling runs, the retry
// matures and launches in the same drive.
func TestDurableTime_RebasedRetryRunsInTheSameDrive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := readySQLite(t)
		var aCalls, sCalls atomic.Int32
		pa := ddPolicy(3)
		pa.InitialDelay, pa.MaxDelay = 300*time.Millisecond, 300*time.Millisecond
		ps := ddPolicy(3)
		ps.InitialDelay, ps.MaxDelay = 50*time.Millisecond, 50*time.Millisecond
		b := readyBuilder()
		b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
			if aCalls.Add(1) == 1 {
				return errors.New("again")
			}
			return nil
		}).WithDurableRetry(pa)
		b.AddNode("s").WithActionFunc(func(context.Context, *WorkflowData) error {
			if sCalls.Add(1) == 1 {
				return errors.New("again") // deferred 50ms: the first drive parks; due when the next one starts
			}
			time.Sleep(600 * time.Millisecond) // the sibling still runs when a's bound matures
			return nil
		}).WithDurableRetry(ps)
		w := readyWF(t, b, s)
		w.durableOptIn = true
		clk := NewFakeClock(dtEpoch)
		w.Clock = clk
		require.ErrorIs(t, w.Execute(context.Background()), ErrSuspended)
		time.Sleep(80 * time.Millisecond)

		clk.Set(dtEpoch.Add(-time.Hour)) // a is rebased at entry; s is due on its bound
		require.NoError(t, w.Execute(context.Background()), "a's retry launched in this drive while s ran")
		assert.EqualValues(t, 2, aCalls.Load())
		page, err := s.AttemptEvents(context.Background(), "rw", "a", 0, 100)
		require.NoError(t, err)
		var kinds []AttemptKind
		for _, e := range page.Events {
			kinds = append(kinds, e.Kind)
		}
		assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptRebased, AttemptStarted, AttemptSucceeded}, kinds)
	})
}

// A fresh handle has no bound: Tick finds nothing due, and RepairDeferred rebases (no action runs).
func TestDurableTime_FreshHandleRepairs(t *testing.T) {
	path := t.TempDir() + "/fresh.db"
	s1, err := NewSQLiteStore(path)
	require.NoError(t, err)
	var calls atomic.Int32
	w, clk := dtWorkflow(t, s1, time.Hour, 1, &calls)
	dtDeferred(t, w)
	require.NoError(t, s1.Close())

	s2, err := NewSQLiteStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { s2.Close() }) //nolint:errcheck,gosec // test cleanup
	w.Store = s2
	clk.Set(dtEpoch.Add(-time.Hour))
	fired, err := w.Tick(context.Background(), clk.Now())
	require.NoError(t, err)
	assert.False(t, fired)

	repaired, err := w.RepairDeferred(context.Background())
	require.NoError(t, err)
	assert.True(t, repaired)
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptRebased}, ddEvents(t, s2, "a"))
	assert.EqualValues(t, 1, calls.Load(), "maintenance runs no action")

	repaired, err = w.RepairDeferred(context.Background())
	require.NoError(t, err)
	assert.False(t, repaired, "already rebased for this attempt: nothing to write")
}

// A Tick whose instant makes the retry due runs it even though the live workflow clock regressed: initial
// eligibility is Tick's, and no contradictory rebase is written.
func TestDurableTime_WallDueTickAheadOfTheLiveClock(t *testing.T) {
	s := readySQLite(t)
	var calls atomic.Int32
	w, clk := dtWorkflow(t, s, time.Hour, 1, &calls)
	dtDeferred(t, w)
	clk.Set(dtEpoch.Add(-24 * time.Hour))
	fired, err := w.Tick(context.Background(), dtEpoch.Add(2*time.Hour))
	require.NoError(t, err)
	assert.True(t, fired)
	assert.EqualValues(t, 2, calls.Load())
	assert.NotContains(t, ddEvents(t, s, "a"), AttemptRebased)
}

func TestDurableTime_RepairDeferredRefusals(t *testing.T) {
	t.Run("unbound id is never bound", func(t *testing.T) {
		s := readySQLite(t)
		var calls atomic.Int32
		w, _ := dtWorkflow(t, s, time.Hour, 0, &calls)
		_, err := w.RepairDeferred(context.Background())
		require.ErrorIs(t, err, ErrNotFound)
		var n int
		require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM attempt_runs`).Scan(&n))
		assert.Zero(t, n)
	})
	t.Run("retired", func(t *testing.T) {
		s := readySQLite(t)
		var calls atomic.Int32
		w, _ := dtWorkflow(t, s, time.Hour, 0, &calls)
		require.NoError(t, w.Execute(context.Background()))
		_, err := w.RepairDeferred(context.Background())
		require.ErrorIs(t, err, ErrAttemptRunBound)
	})
	t.Run("nothing to repair writes nothing", func(t *testing.T) {
		s := readySQLite(t)
		var calls atomic.Int32
		w, _ := dtWorkflow(t, s, time.Hour, 1, &calls)
		dtDeferred(t, w)
		rev, err := s.journalRevision("rw")
		require.NoError(t, err)
		repaired, err := w.RepairDeferred(context.Background())
		require.NoError(t, err)
		assert.False(t, repaired)
		after, err := s.journalRevision("rw")
		require.NoError(t, err)
		assert.Equal(t, rev, after)
	})
	t.Run("a crash's open reservation closes without invocation", func(t *testing.T) {
		s := readySQLite(t)
		var calls atomic.Int32
		w, _ := dtWorkflow(t, s, time.Hour, 0, &calls)
		ddOpenReservation(t, s, w, 1)
		repaired, err := w.RepairDeferred(context.Background())
		require.NoError(t, err)
		assert.True(t, repaired)
		assert.Equal(t, AttemptStateDeferred, ddSummary(t, s, "a").State)
		assert.Zero(t, calls.Load())
	})
	t.Run("graph without a durable node", func(t *testing.T) {
		s := readySQLite(t)
		b := readyBuilder()
		b.AddNode("a").WithAction(readyNoop())
		w := readyWF(t, b, s)
		_, err := w.RepairDeferred(context.Background())
		require.ErrorIs(t, err, ErrValidation)
	})
}

// The rebase operation itself: once per attempt, only while the clock contradicts the deferral, CAS on the timing.
func TestDurableTime_RebaseOpValidation(t *testing.T) {
	row := attemptRow{state: AttemptStateDeferred, used: 1, maxAttempts: 3, gen: 2, decidedAt: 1000,
		delay: int64(time.Second), nextEligible: 1000 + int64(time.Second)}
	op := ledgerOp{kind: opRebase, node: "a", expect: row}
	op.at = 500 // before its decision
	require.NoError(t, op.validate())
	op.at = 1000 + int64(time.Second)/2 // plausible: not suspect
	require.ErrorIs(t, op.validate(), ErrCorruptData)
	op.at = 500
	op.expect.rebasedFor = 1 // already rebased for attempt 1
	require.ErrorIs(t, op.validate(), ErrCorruptData)
	op.expect.rebasedFor = 0
	op.expect.nextEligible++ // a broken equation
	require.ErrorIs(t, op.validate(), ErrCorruptData)
	r := ledgerOp{kind: opRebase, node: "a", expect: row, at: 500}.result()
	assert.Equal(t, attemptRow{state: AttemptStateDeferred, used: 1, maxAttempts: 3, gen: 3, decidedAt: 500,
		delay: int64(time.Second), nextEligible: 500 + int64(time.Second), rebasedFor: 1}, r)
}
