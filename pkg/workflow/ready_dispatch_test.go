package workflow

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R3d-2c: queue dispatch of ordinary ready runs, through RunNextResult end to end.

// Factory modes of the dispatch fixture.
const (
	rdReady    = iota // a ready graph: c (compensable), then the wait w, then d
	rdFail            // the factory fails
	rdNil             // the factory returns (nil, nil)
	rdLevel           // the factory builds a level graph
	rdHaltSaga        // a ready graph whose second node fails (a saga halt)
	rdDurable         // a ready graph with durable retries (M26 R4d: a factory change on a non-retry row, held)
)

type rdFix struct {
	t          *testing.T
	clk        *FakeClock
	a, b       *SQLiteStore
	reg        *Registry
	mode       atomic.Int32
	ran, undo  atomic.Int32
	dRan       atomic.Int32
	nodeAction func(context.Context, *WorkflowData) error // optional action of c
	buildTime  time.Duration                              // fake time a build takes
}

func newRDFix(t *testing.T, opts ...SQLiteOption) *rdFix {
	t.Helper()
	q := &rdFix{t: t, clk: NewFakeClock(time.Unix(1000, 0)), reg: NewRegistry()}
	h := openSharedLeaseStores(t, 2, q.clk, opts...)
	q.a, q.b = h[0], h[1]
	require.NoError(t, q.reg.Register("job", func() (*DAG, error) {
		q.clk.Advance(q.buildTime)
		switch q.mode.Load() {
		case rdFail:
			return nil, errors.New("factory down")
		case rdNil:
			return nil, nil
		case rdLevel:
			b := NewWorkflowBuilder()
			b.AddNode("c").WithAction(readyNoop())
			return b.Build()
		case rdDurable:
			b := readyBuilder()
			b.AddNode("c").WithAction(readyNoop()).WithDurableRetry(goodRetryPolicy())
			return b.Build()
		}
		b := readyBuilder()
		c := b.AddNode("c").WithActionFunc(func(ctx context.Context, d *WorkflowData) error {
			q.ran.Add(1)
			if q.nodeAction != nil {
				return q.nodeAction(ctx, d)
			}
			return nil
		})
		c.WithCompensationFunc(func(context.Context, *WorkflowData) error { q.undo.Add(1); return nil })
		if q.mode.Load() == rdHaltSaga {
			b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") }).DependsOn("c")
			return b.Build()
		}
		b.AddWaitForSignal("w", "go").DependsOn("c")
		b.AddNode("d").WithActionFunc(func(context.Context, *WorkflowData) error { q.dRan.Add(1); return nil }).DependsOn("w")
		return b.Build()
	}))
	return q
}

func (q *rdFix) run(s *SQLiteStore, owner string) (DispatchResult, error) {
	q.t.Helper()
	return dispatch(context.Background(), s, q.reg, owner, "", "", defaultMaxAttempts)
}

// parkManaged dispatches "rw" once with the ready graph: c completes (a compensable completion) and the run parks.
func (q *rdFix) parkManaged() {
	q.t.Helper()
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(q.t, err)
	res, err := q.run(q.a, "A")
	require.NoError(q.t, err)
	require.Equal(q.t, DispositionParked, res.Disposition)
	require.EqualValues(q.t, 1, q.ran.Load())
}

// reclaim lapses the lease and dispatches again from handle b.
func (q *rdFix) reclaim() (DispatchResult, error) {
	q.t.Helper()
	q.clk.Advance(10 * time.Second)
	return q.run(q.b, "B")
}

func TestReadyDispatch_ParkThenSignalThenDone(t *testing.T) {
	q := newRDFix(t)
	q.parkManaged()
	assert.EqualValues(t, 1, snapshotQueue(t, q.a, "rw").Compensable)
	require.NoError(t, q.b.DeliverSignal("rw", Signal{ID: "s1", Name: "go"}))
	res, err := q.reclaim()
	require.NoError(t, err)
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.EqualValues(t, 1, q.ran.Load(), "the committed completion is not re-run")
	assert.EqualValues(t, 1, q.dRan.Load())
}

// A construction failure on a managed run runs nothing; the ready table decides from the durable facts.
func TestReadyDispatch_UnavailableDefinition(t *testing.T) {
	for name, mode := range map[string]int32{"factory error": rdFail, "nil graph": rdNil, "level graph": rdLevel,
		"durable retries": rdDurable} {
		t.Run(name, func(t *testing.T) {
			t.Run("debt is held off the slot", func(t *testing.T) {
				q := newRDFix(t)
				q.parkManaged()
				q.mode.Store(mode)
				pre := snapshotQueue(t, q.a, "rw")
				res, err := q.reclaim()
				require.Error(t, err, "the construction failure is reported")
				assert.Equal(t, DispositionLeftClaimed, res.Disposition)
				assert.False(t, res.Executed)
				post := snapshotQueue(t, q.a, "rw")
				assert.NotZero(t, post.Parked, "held off the running slot")
				assert.Equal(t, wqClaimed, post.State)
				assert.Equal(t, pre.Attempts+1, post.Attempts, "only the reclaim counted")
				assert.EqualValues(t, 1, q.ran.Load())
				assert.Zero(t, q.undo.Load())

				// Repaired and cancelled: the next claim validates the cancellation and undoes the debt once.
				q.mode.Store(rdReady)
				_, err = q.b.CancelRunning("rw")
				require.NoError(t, err)
				res, err = q.reclaim()
				require.ErrorIs(t, err, ErrRolledBack, "the cancellation's rollback is the drive's diagnostic")
				assert.Equal(t, DispositionCancelled, res.Disposition)
				assert.EqualValues(t, 1, q.undo.Load())
			})
			t.Run("a cancellation with a journal is held", func(t *testing.T) {
				q := newRDFix(t)
				q.parkManaged()
				_, err := q.b.CancelRunning("rw")
				require.NoError(t, err)
				q.mode.Store(mode)
				res, _ := q.reclaim() //nolint:errcheck // the disposition is the assertion
				assert.Equal(t, DispositionLeftClaimed, res.Disposition)
				assert.NotZero(t, snapshotQueue(t, q.a, "rw").Parked)
				assert.Zero(t, q.undo.Load(), "never compensated without a validated definition")
			})
		})
	}
}

// A managed run with no journal and no debt: a construction failure fails it; with a cancellation it is cancelled.
func TestReadyDispatch_UnavailableWithoutJournal(t *testing.T) {
	bindNoJournal := func(t *testing.T) *rdFix {
		q := newRDFix(t)
		_, err := q.a.Enqueue("rw", "job", nil)
		require.NoError(t, err)
		_, err = q.a.ClaimSpecific("A", "rw")
		require.NoError(t, err)
		require.NoError(t, bindReady(q.a, "rw", q.a.handleClaim("rw"), readyCapQueue))
		q.mode.Store(rdFail)
		return q
	}
	t.Run("fails", func(t *testing.T) {
		q := bindNoJournal(t)
		res, err := q.reclaim()
		require.Error(t, err)
		assert.Equal(t, DispositionFailed, res.Disposition)
		assert.False(t, res.Executed)
	})
	t.Run("cancelled", func(t *testing.T) {
		q := bindNoJournal(t)
		_, err := q.b.CancelRunning("rw")
		require.NoError(t, err)
		res, _ := q.reclaim() //nolint:errcheck // the disposition is the assertion
		assert.Equal(t, DispositionCancelled, res.Disposition)
	})
}

// A held run gives its running slot back: under a global cap of one, unrelated work runs while it waits.
func TestReadyDispatch_HeldRunReleasesItsSlot(t *testing.T) {
	q := newRDFix(t, WithCaps(Caps{Global: 1}))
	q.parkManaged()
	q.mode.Store(rdFail)
	res, _ := q.reclaim() //nolint:errcheck // the disposition is the assertion
	require.Equal(t, DispositionLeftClaimed, res.Disposition)

	var other atomic.Int32
	require.NoError(t, q.reg.Register("other", func() (*DAG, error) {
		b := NewWorkflowBuilder()
		b.AddNode("x").WithActionFunc(func(context.Context, *WorkflowData) error { other.Add(1); return nil })
		return b.Build()
	}))
	_, err := q.a.Enqueue("o1", "other", nil)
	require.NoError(t, err)
	res, err = q.run(q.a, "C")
	require.NoError(t, err)
	assert.Equal(t, "o1", res.WorkflowID, "the held run does not take the slot first")
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.EqualValues(t, 1, other.Load())
}

// A first dispatch never adopts a run that already has a journal: left claimed, unmanaged, recoverable.
func TestReadyDispatch_FirstBindRefusesExistingJournal(t *testing.T) {
	q := newRDFix(t)
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	d := NewWorkflowData("rw")
	d.SetNodeStatus("c", Completed)
	require.NoError(t, q.a.Save(d))
	res, err := q.run(q.a, "A")
	require.ErrorIs(t, err, ErrValidation)
	assert.Equal(t, DispositionLeftClaimed, res.Disposition)
	assert.False(t, res.Executed)
	managed, merr := isReadyManaged(context.Background(), q.a.db, "rw")
	require.NoError(t, merr)
	assert.False(t, managed)
	assert.Zero(t, q.ran.Load())
}

// An UNMARKED child (the public EnqueueSubWorkflow, or one enqueued before R3d-2d) whose factory builds a ready graph
// stays refused before any bind, seed or drive: only an enqueue-time bind makes a ready child.
func TestReadyDispatch_UnmarkedChildStillRefused(t *testing.T) {
	q := newRDFix(t)
	_, err := q.a.EnqueueSubWorkflow("child", "job", []byte(`{"k":1}`), "parent", "done", 1)
	require.NoError(t, err)
	res, err := q.run(q.a, "A")
	require.ErrorIs(t, err, errReadyExecutionUnavailable)
	assert.Equal(t, DispositionLeftClaimed, res.Disposition)
	managed, merr := isReadyManaged(context.Background(), q.a.db, "child")
	require.NoError(t, merr)
	assert.False(t, managed)
	_, err = q.a.Load("child")
	require.ErrorIs(t, err, ErrNotFound, "no seed")
}

// A capability-2 row (a ready child) is skipped by a capability-1 (R3d-2c) worker and claimed by this one.
func TestReadyDispatch_SkipsCapabilityTwoBelowItsCapability(t *testing.T) {
	q := newRDFix(t)
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	_, err = q.a.ClaimSpecific("A", "rw")
	require.NoError(t, err)
	require.NoError(t, bindReady(q.a, "rw", q.a.handleClaim("rw"), readyCapChild))
	q.clk.Advance(10 * time.Second)
	_, err = q.b.claimNext("B", "", "", []string{"job"}, readyCapQueue)
	require.ErrorIs(t, err, ErrNoWork, "a capability-1 worker skips it")
	_, err = q.b.claimNext("B", "", "", []string{"job"}, readyDispatchCapability)
	require.NoError(t, err, "a capability-2 worker claims it")
}

// Input carrying a reserved engine key is refused before the seed: poison, nothing executed, no journal.
func TestReadyDispatch_ReservedInputKeyIsPoison(t *testing.T) {
	q := newRDFix(t)
	_, err := q.a.Enqueue("rw", "job", []byte(`{"`+defDigestKey+`":"forged"}`))
	require.NoError(t, err)
	res, err := q.run(q.a, "A")
	require.ErrorIs(t, err, ErrValidation)
	assert.Equal(t, DispositionFailed, res.Disposition)
	assert.False(t, res.Executed)
	assert.Zero(t, q.ran.Load())
	_, err = q.a.Load("rw")
	require.ErrorIs(t, err, ErrNotFound)
}

// A saga halt dispatched end to end: rolled back with proof, Failed, compensated once.
func TestReadyDispatch_SagaHaltRollsBack(t *testing.T) {
	q := newRDFix(t)
	q.mode.Store(rdHaltSaga)
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	res, err := q.run(q.a, "A")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRolledBack)
	assert.Equal(t, DispositionFailed, res.Disposition)
	assert.EqualValues(t, 1, q.undo.Load())
}

// The cancel watcher interrupts a running forward drive; the settlement redirects to one cancellation pass, which
// undoes the completed work.
func TestReadyDispatch_WatcherDivertsToCancellation(t *testing.T) {
	old := cancelPollIntervalForTest
	cancelPollIntervalForTest = 10 * time.Millisecond
	t.Cleanup(func() { cancelPollIntervalForTest = old })
	q := newRDFix(t)
	q.nodeAction = func(ctx context.Context, _ *WorkflowData) error {
		if _, err := q.b.CancelRunning("rw"); err != nil {
			return err
		}
		return nil
	}
	q.mode.Store(rdReady)
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	res, err := q.run(q.a, "A")
	require.ErrorIs(t, err, ErrRolledBack)
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.EqualValues(t, 1, q.undo.Load())
	assert.Zero(t, q.dRan.Load())
}

// leaseRevOf reads the run's lease revision (safe off the test goroutine: no assertions).
func leaseRevOf(s *SQLiteStore, id string) (rev int64, err error) {
	err = s.db.QueryRow(`SELECT lease_rev FROM leases WHERE workflow_id = ?`, id).Scan(&rev)
	return rev, err
}

// awaitLeaseRev waits (in real time, briefly) until the lease revision passes rev.
func awaitLeaseRev(s *SQLiteStore, id string, rev int64) error {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if r, err := leaseRevOf(s, id); err != nil || r > rev {
			return err
		}
		time.Sleep(time.Millisecond)
	}
	return errors.New("no renewal observed")
}

// A node that waits on its context is interrupted once the drive's heartbeat finds its claim taken over.
func TestReadyDispatch_HeartbeatLossInterrupts(t *testing.T) {
	old := leaseHeartbeatIntervalForTest
	leaseHeartbeatIntervalForTest = 10 * time.Millisecond
	t.Cleanup(func() { leaseHeartbeatIntervalForTest = old })
	q := newRDFix(t)
	q.nodeAction = func(ctx context.Context, _ *WorkflowData) error {
		// A heartbeat can renew between the advance and the claim; advance again until the takeover lands.
		var err error
		for range 100 {
			q.clk.Advance(10 * time.Second)
			if _, err = q.b.claimNext("B", "", "rw", nil, readyCapQueue); err == nil {
				break
			}
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("the heartbeat never interrupted the drive")
		}
	}
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	res, err := q.run(q.a, "A")
	require.ErrorIs(t, err, ErrFencedOut, "the loss is the drive's diagnostic")
	assert.Equal(t, DispositionSuperseded, res.Disposition)
	assert.True(t, res.Executed)
}

// The heartbeat keeps a long node's lease: a node outliving several TTLs is never reclaimed meanwhile. Each step waits
// for an observed renewal before advancing the fake clock by less than a lease.
func TestReadyDispatch_HeartbeatKeepsALongNode(t *testing.T) {
	old := leaseHeartbeatIntervalForTest
	leaseHeartbeatIntervalForTest = 20 * time.Millisecond
	t.Cleanup(func() { leaseHeartbeatIntervalForTest = old })
	q := newRDFix(t)
	q.nodeAction = func(context.Context, *WorkflowData) error {
		for range 4 {
			rev, err := leaseRevOf(q.a, "rw")
			if err != nil {
				return err
			}
			if err := awaitLeaseRev(q.a, "rw", rev); err != nil {
				return err
			}
			q.clk.Advance(3 * time.Second) // more than the 5s TTL in total, never past one renewal
			_, err = q.b.claimNext("B", "", "rw", nil, readyCapQueue)
			for busy := 0; errors.Is(err, ErrBusy) && busy < 50; busy++ { // the heartbeat holds the write lock: ask again
				_, err = q.b.claimNext("B", "", "rw", nil, readyCapQueue)
			}
			var refused *RunRefusedError
			if !errors.As(err, &refused) { // a live owner
				return fmt.Errorf("the run was reclaimable while its node ran: %v", err)
			}
		}
		return nil
	}
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	res, err := q.run(q.a, "A")
	require.NoError(t, err)
	assert.Equal(t, DispositionParked, res.Disposition)
}

// The watcher interrupts a node that is still running when a cancellation is requested (not only at settlement).
func TestReadyDispatch_WatcherInterruptsARunningNode(t *testing.T) {
	old := cancelPollIntervalForTest
	cancelPollIntervalForTest = 10 * time.Millisecond
	t.Cleanup(func() { cancelPollIntervalForTest = old })
	q := newRDFix(t)
	var interrupted atomic.Bool
	q.nodeAction = func(ctx context.Context, _ *WorkflowData) error {
		if _, err := q.b.CancelRunning("rw"); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			interrupted.Store(true)
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return nil
		}
	}
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	res, _ := q.run(q.a, "A") //nolint:errcheck // the disposition is the assertion
	assert.True(t, interrupted.Load(), "the running node saw the interruption")
	assert.Equal(t, DispositionCancelled, res.Disposition)
}

// A slow build does not leave the drive on a nearly lapsed lease: the drive renews its claim before it runs anything.
func TestReadyDispatch_RenewsAfterASlowBuild(t *testing.T) {
	old := leaseHeartbeatIntervalForTest
	leaseHeartbeatIntervalForTest = time.Hour // only the start renewal
	t.Cleanup(func() { leaseHeartbeatIntervalForTest = old })
	q := newRDFix(t)
	q.buildTime = 4 * time.Second // of a 5s lease
	q.nodeAction = func(context.Context, *WorkflowData) error {
		q.clk.Advance(2 * time.Second) // past the claim's original expiry
		var refused *RunRefusedError
		if _, err := q.b.claimNext("B", "", "rw", nil, readyCapQueue); !errors.As(err, &refused) {
			return fmt.Errorf("the run was reclaimable while its node ran: %v", err)
		}
		return nil
	}
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	res, err := q.run(q.a, "A")
	require.NoError(t, err)
	assert.Equal(t, DispositionParked, res.Disposition)
}

// A level run whose claim a successor takes over — and binds as a queued ready run — while it executes is aborted as
// superseded and counted once: disposeExecErr counts it, and its settlement's supersession probe (R3d-2c) does not
// count it again.
func TestReadyDispatch_LevelRunSupersededByABindCountsOnce(t *testing.T) {
	m := NewDispatchMetrics()
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk, WithDispatchMetrics(m))
	a, b := h[0], h[1]
	_, err := a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	item, err := a.ClaimSpecific("A", "rw")
	require.NoError(t, err)
	old := claimRef{token: item.Token, seq: item.claimSeq}
	clk.Advance(10 * time.Second)
	_, err = b.ClaimSpecific("B", "rw")
	require.NoError(t, err)
	require.NoError(t, bindReady(b, "rw", b.handleClaim("rw"), readyCapQueue))
	d, serr, note := disposeExecErr(a, "rw", old, 3, fmt.Errorf("checkpoint: %w", ErrFencedOut))
	require.NoError(t, serr)
	require.NoError(t, note)
	assert.Equal(t, DispositionSuperseded, d)
	assert.EqualValues(t, 1, m.SupersededAborts())
}
