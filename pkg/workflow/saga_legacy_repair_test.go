package workflow

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sqlited "modernc.org/sqlite"
)

// M26 R5 legacy repair (P5): a level saga whose rollback marker or final rollback state could not be persisted was
// settled terminal by dispatch (dead-lettered, or cancelled) with its rollback unfinished. Such a run is now left
// claimed: a reclaim resumes it from its journal, and only a drive that durably finished the rollback settles it.

// beginFailDriver fails the next n transaction BEGINs (and, after each, the next query: the claim check a bound
// write runs after a failed write, when failQuery is set). Armed from inside an action or a compensation, so it hits
// exactly the writes that follow it.
type beginFailDriver struct {
	skipBegins atomic.Int32 // while failBegins is armed, the next skipBegins BEGINs still pass
	failBegins atomic.Int32
	failQuery  atomic.Bool
	queryArmed atomic.Int32
}

type beginFailConn struct {
	*faultConn
	d *beginFailDriver
}

func (d *beginFailDriver) Open(name string) (driver.Conn, error) {
	c, err := (&sqlited.Driver{}).Open(name)
	if err != nil {
		return nil, err
	}
	return &beginFailConn{&faultConn{real: c}, d}, nil
}

func (c *beginFailConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	for {
		n := c.d.failBegins.Load()
		if n <= 0 {
			break
		}
		if k := c.d.skipBegins.Load(); k > 0 {
			if c.d.skipBegins.CompareAndSwap(k, k-1) {
				break
			}
			continue
		}
		if c.d.failBegins.CompareAndSwap(n, n-1) {
			if c.d.failQuery.Load() {
				c.d.queryArmed.Store(1)
			}
			return nil, errors.New("injected: disk I/O error")
		}
	}
	return c.faultConn.BeginTx(ctx, opts)
}

func (c *beginFailConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.d.queryArmed.CompareAndSwap(1, 0) {
		return nil, errors.New("injected: disk I/O error")
	}
	return c.faultConn.QueryContext(ctx, query, args)
}

// legacySagaQueue opens two handles on one multi-process store through a beginFailDriver, enqueues "wf" of type
// "saga" and returns the handles, the driver and the clock. No heartbeat renews a lease (a lapse is the clock's).
func legacySagaQueue(t *testing.T) (a, b *SQLiteStore, drv *beginFailDriver, clk *FakeClock) {
	t.Helper()
	return legacySagaQueueOn(t, false)
}

// legacySagaQueueOn is legacySagaQueue, on a store with retention enabled before its first open when retain is set.
func legacySagaQueueOn(t *testing.T, retain bool) (a, b *SQLiteStore, drv *beginFailDriver, clk *FakeClock) {
	t.Helper()
	oldHB, oldPoll := leaseHeartbeatIntervalForTest, cancelPollIntervalForTest
	leaseHeartbeatIntervalForTest, cancelPollIntervalForTest = time.Hour, 5*time.Millisecond
	t.Cleanup(func() { leaseHeartbeatIntervalForTest, cancelPollIntervalForTest = oldHB, oldPoll })
	drv = new(beginFailDriver)
	name := fmt.Sprintf("legacyrb%p", drv)
	sql.Register(name, drv)
	clk = NewFakeClock(time.Unix(1000, 0))
	var ss []*SQLiteStore
	if retain {
		path := filepath.Join(t.TempDir(), "retained.db")
		_, err := enableRetention(t.Context(), path, retentionPolicy{})
		require.NoError(t, err)
		for range 2 {
			s, err := NewSQLiteStore(path, WithMultiProcess(), withSQLiteClock(clk), withSQLiteLeaseTTL(5*time.Second),
				withSQLiteDriverName(name))
			require.NoError(t, err)
			t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // cleanup
			ss = append(ss, s)
		}
	} else {
		ss = openSharedLeaseStores(t, 2, clk, withSQLiteDriverName(name))
	}
	_, err := ss[0].Enqueue("wf", "saga", nil)
	require.NoError(t, err)
	return ss[0], ss[1], drv, clk
}

// legacySagaReg registers "saga": a (compensable) then b. b fails (failure) or waits for its cancellation (cancel);
// its first run calls onFirst just before returning. a's compensation calls onComp on its first run.
func legacySagaReg(t *testing.T, cancel bool, onFirst, onComp func()) (*Registry, *atomic.Int32, chan struct{}) {
	t.Helper()
	comps, runs := new(atomic.Int32), new(atomic.Int32)
	started := make(chan struct{}, 4)
	reg := NewRegistry()
	require.NoError(t, reg.Register("saga", func() (*DAG, error) {
		bld := NewWorkflowBuilder()
		bld.AddNode("a").WithAction(benchNoopAction()).
			WithCompensationFunc(func(context.Context, *WorkflowData) error {
				if comps.Add(1) == 1 && onComp != nil {
					onComp()
				}
				return nil
			})
		bld.AddNode("b").WithAction(ActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			first := runs.Add(1) == 1
			err := errors.New("boom")
			if cancel {
				started <- struct{}{}
				<-ctx.Done()
				err = ctx.Err()
			}
			if first && onFirst != nil {
				onFirst()
			}
			return err
		})).DependsOn("a")
		return bld.Build()
	}))
	return reg, comps, started
}

func journalStatus(t *testing.T, s *SQLiteStore, node string) NodeStatus {
	t.Helper()
	d, err := s.Load("wf")
	require.NoError(t, err)
	st, _ := d.GetNodeStatus(node)
	return st
}

// (a) A failure-triggered rollback whose marker save fails. Nothing of the failure is durable (the failing level is
// first written by the marker save), so this is the crash window: the run is left claimed, never dead-lettered; the
// reclaim replays from the committed frontier, the failure recurs, and the rollback runs and settles.
func TestLegacyRepair_MarkerSaveFails_Dispatch(t *testing.T) {
	a, b, drv, clk := legacySagaQueue(t)
	reg, comps, _ := legacySagaReg(t, false, func() { drv.failBegins.Store(1) }, nil)

	ran, err := RunNext(context.Background(), a, reg, "A")
	require.True(t, ran)
	require.ErrorContains(t, err, "failed to persist rollback marker")
	require.Equal(t, wqClaimed, wqState(t, a, "wf"), "an unpersisted rollback marker is never a dead-letter")
	require.Zero(t, comps.Load(), "no compensation before the marker is durable")

	clk.Advance(6 * time.Second)
	ran, err = RunNext(context.Background(), b, reg, "B")
	require.True(t, ran)
	require.ErrorIs(t, err, ErrRolledBack)
	require.Equal(t, wqFailed, wqState(t, b, "wf"))
	require.EqualValues(t, 1, comps.Load())
	require.Equal(t, Compensated, journalStatus(t, b, "a"))
}

// (b) A failure-triggered rollback whose level save and final save fail after the compensation ran: the partition is
// not durable (the journal still says a is Completed), so the run is left claimed; the reclaim resumes the rollback
// (never forward) and settles it.
func TestLegacyRepair_FinalSaveFails_Dispatch(t *testing.T) {
	a, b, drv, clk := legacySagaQueue(t)
	reg, comps, _ := legacySagaReg(t, false, nil, func() { drv.failBegins.Store(2) })

	ran, err := RunNext(context.Background(), a, reg, "A")
	require.True(t, ran)
	require.ErrorContains(t, err, "failed to save rollback state")
	require.Equal(t, wqClaimed, wqState(t, a, "wf"), "an unpersisted rollback is never a dead-letter")
	require.Equal(t, Completed, journalStatus(t, a, "a"))

	clk.Advance(6 * time.Second)
	ran, err = RunNext(context.Background(), b, reg, "B")
	require.True(t, ran)
	require.ErrorIs(t, err, ErrRolledBack)
	require.Equal(t, wqFailed, wqState(t, b, "wf"))
	require.EqualValues(t, 2, comps.Load(), "the reclaim re-ran the undo whose outcome was never durable")
	require.Equal(t, Compensated, journalStatus(t, b, "a"))
}

// (b) under an operator cancel: before the repair the run was settled `cancelled` with its partition not durable.
func TestLegacyRepair_FinalSaveFailsUnderCancel_Dispatch(t *testing.T) {
	a, b, drv, clk := legacySagaQueue(t)
	reg, comps, started := legacySagaReg(t, true, nil, func() { drv.failBegins.Store(2) })

	type res struct {
		ran bool
		err error
	}
	done := make(chan res, 1)
	go func() {
		ran, err := RunNext(context.Background(), a, reg, "A")
		done <- res{ran, err}
	}()
	<-started
	_, err := a.CancelRunning("wf")
	require.NoError(t, err)
	r := <-done
	require.True(t, r.ran)
	require.ErrorContains(t, r.err, "failed to save rollback state")
	require.Equal(t, wqClaimed, wqState(t, a, "wf"), "an unpersisted rollback is never settled cancelled")
	require.Equal(t, Completed, journalStatus(t, a, "a"))

	clk.Advance(6 * time.Second)
	ran, err := RunNext(context.Background(), b, reg, "B")
	require.True(t, ran)
	require.ErrorIs(t, err, ErrRolledBack)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, wqCancelled, wqState(t, b, "wf"))
	require.EqualValues(t, 2, comps.Load())
	require.Equal(t, Compensated, journalStatus(t, b, "a"))
}

// (b) under an operator cancel on a store with retention: the reclaim is driven although its cancel was requested
// before the claim, and must still finish the rollback and settle cancelled. A drive context cancelled at the claim
// was refused by retention's entry checks before finishRollback, leaving the run claimed on every reclaim. This
// guards against cancelling the drive context early (335007f); it does not bite executeLocked's cancelled-at-claim
// check (a rolling-back run returns before it): TestLegacyDebt_InlineChild/parent-cancel does.
func TestLegacyRepair_FinalSaveFailsUnderCancel_Retained(t *testing.T) {
	a, b, drv, clk := legacySagaQueueOn(t, true)
	reg, comps, started := legacySagaReg(t, true, nil, func() { drv.failBegins.Store(2) })

	done := make(chan error, 1)
	go func() {
		_, err := RunNext(context.Background(), a, reg, "A")
		done <- err
	}()
	<-started
	_, err := a.CancelRunning("wf")
	require.NoError(t, err)
	require.ErrorContains(t, <-done, "failed to save rollback state")
	require.Equal(t, wqClaimed, wqState(t, a, "wf"))

	clk.Advance(6 * time.Second)
	next, err := RunNextResult(context.Background(), b, reg, "B")
	require.ErrorIs(t, err, ErrRolledBack)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, DispositionCancelled, next.Disposition)
	require.Equal(t, wqCancelled, wqState(t, b, "wf"))
	require.EqualValues(t, 2, comps.Load())
	require.Equal(t, Compensated, journalStatus(t, b, "a"))
}

// (a) under an operator cancel: CRASH-EQUIVALENT by ruling (M26 R5). With no durable marker nothing of the rollback
// was committed, so the outcome is exactly a crash's at the same point: ClaimNext's reclaim cancel gate terminalizes
// the cancel-set row `cancelled` with a's effect not undone (the M18 cancel gate never resumes a level row without a
// marker). Documented in docs (saga crash semantics); pinned so a change to it is deliberate.
func TestLegacyRepair_MarkerSaveFailsUnderCancel_CrashEquivalent(t *testing.T) {
	a, b, drv, clk := legacySagaQueue(t)
	reg, comps, started := legacySagaReg(t, true, func() { drv.failBegins.Store(1) }, nil)

	done := make(chan error, 1)
	go func() {
		_, err := RunNext(context.Background(), a, reg, "A")
		done <- err
	}()
	<-started
	_, err := a.CancelRunning("wf")
	require.NoError(t, err)
	require.ErrorContains(t, <-done, "failed to persist rollback marker")
	require.Equal(t, wqClaimed, wqState(t, a, "wf"), "the drive itself no longer settles it")
	clk.Advance(6 * time.Second)
	ran, err := RunNext(context.Background(), b, reg, "B")
	require.NoError(t, err)
	require.False(t, ran, "the reclaim cancel gate terminalizes it without a drive")
	require.Equal(t, wqCancelled, wqState(t, b, "wf"))
	require.Zero(t, comps.Load(), "crash-equivalent: an uncommitted marker under cancel is a crash before the rollback")
	require.Equal(t, Completed, journalStatus(t, b, "a"))
}

// (c) The drive's claim cannot be verified after a failed level save mid-compensation (it may have been taken
// over). With the retry budget spent the run was dead-lettered mid-rollback; it is now left claimed and the reclaim
// finishes the rollback.
func TestLegacyRepair_ClaimUnverifiedMidRollback_Dispatch(t *testing.T) {
	a, b, drv, clk := legacySagaQueue(t)
	cancelPollIntervalForTest = time.Hour // no watcher query may take the injected claim-check failure
	_, err := a.db.Exec(`UPDATE work_queue SET attempts=5 WHERE workflow_id='wf'`)
	require.NoError(t, err)
	reg, comps, _ := legacySagaReg(t, false, nil, func() { drv.failQuery.Store(true); drv.failBegins.Store(1) })

	ran, err := RunNext(context.Background(), a, reg, "A")
	require.True(t, ran)
	require.ErrorIs(t, err, errClaimUnverified)
	require.Equal(t, wqClaimed, wqState(t, a, "wf"), "an unverified claim mid-rollback is never a dead-letter")
	drv.failQuery.Store(false)

	clk.Advance(6 * time.Second)
	ran, err = RunNext(context.Background(), b, reg, "B")
	require.True(t, ran)
	require.ErrorIs(t, err, ErrRolledBack)
	require.Equal(t, wqFailed, wqState(t, b, "wf"))
	require.EqualValues(t, 2, comps.Load())
	require.Equal(t, Compensated, journalStatus(t, b, "a"))
}

// (c) A real takeover mid-compensation: the old owner's level save is fenced, it settles nothing, and the new owner
// resumes and finishes the rollback. Already correct before the repair (R3a's fence stop); kept as the baseline.
func TestLegacyRepair_TakeoverMidCompensation_Dispatch(t *testing.T) {
	a, b, _, clk := legacySagaQueue(t)
	var stealErr error
	reg, comps, _ := legacySagaReg(t, false, nil, func() {
		clk.Advance(6 * time.Second)
		_, stealErr = b.Claim(context.Background(), "wf", "B") // the lapsed claim is taken over
	})

	ran, err := RunNext(context.Background(), a, reg, "A")
	require.NoError(t, stealErr)
	require.True(t, ran)
	require.ErrorIs(t, err, ErrFencedOut)
	require.Equal(t, wqClaimed, wqState(t, a, "wf"))
	require.Equal(t, Completed, journalStatus(t, a, "a"))

	clk.Advance(6 * time.Second)
	ran, err = RunNext(context.Background(), b, reg, "B")
	require.True(t, ran)
	require.ErrorIs(t, err, ErrRolledBack)
	require.Equal(t, wqFailed, wqState(t, b, "wf"))
	require.EqualValues(t, 2, comps.Load())
}

// legacyFlakyStore fails its next n Saves.
type legacyFlakyStore struct {
	*InMemoryStore
	fail atomic.Int32
}

func (s *legacyFlakyStore) Save(d *WorkflowData) error {
	if s.fail.Add(-1) >= 0 {
		return fmt.Errorf("%w: injected save failure", ErrIO)
	}
	s.fail.Store(0)
	return s.InMemoryStore.Save(d)
}

// Direct Execute, (a) and (b): the result says the rollback is unsettled (the dispatcher's classification), and the
// next drive finishes it from the journal.
func TestLegacyRepair_DirectExecute(t *testing.T) {
	for _, tc := range []struct {
		name       string
		marker     bool // fail the marker save, else the level and final saves
		wantComps  int32
		wantFinish NodeStatus
	}{
		{"marker", true, 1, Compensated},
		{"final", false, 2, Compensated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &legacyFlakyStore{InMemoryStore: NewInMemoryStore()}
			var comps atomic.Int32
			bld := NewWorkflowBuilder()
			bld.AddNode("a").WithAction(benchNoopAction()).WithCompensationFunc(func(context.Context, *WorkflowData) error {
				if comps.Add(1) == 1 && !tc.marker {
					s.fail.Store(2)
				}
				return nil
			})
			first := true
			bld.AddNode("b").WithAction(ActionFunc(func(context.Context, *WorkflowData) error {
				if first && tc.marker {
					s.fail.Store(1)
				}
				first = false
				return errors.New("boom")
			})).DependsOn("a")
			dag, err := bld.Build()
			require.NoError(t, err)
			w := &Workflow{dag: dag, WorkflowID: "wf", Store: s}

			err = w.Execute(context.Background())
			require.Error(t, err)
			require.True(t, rollbackUnsettled(err), "the result is classified unsettled: %v", err)
			var xe *ExecutionError
			require.ErrorAs(t, err, &xe, "the public error shape is unchanged")

			err = w.Execute(context.Background())
			require.ErrorIs(t, err, ErrRolledBack)
			require.False(t, rollbackUnsettled(err))
			require.Equal(t, tc.wantComps, comps.Load())
			d, lerr := s.Load("wf")
			require.NoError(t, lerr)
			st, _ := d.GetNodeStatus("a")
			require.Equal(t, tc.wantFinish, st)
		})
	}
}

// An inline child's unsettled rollback is its parent node's failure, not the parent's own unsettled state.
func TestLegacyRepair_UnsettledIsNotReadThroughANodeFailure(t *testing.T) {
	child := fmt.Errorf("x: %w", errRollbackUnproven)
	parent := newExecutionError([]NodeError{{NodeName: "sub", Err: child}})
	require.False(t, rollbackUnsettled(parent))
	require.False(t, rollbackUnsettled(fmt.Errorf("%w: %w", ErrRolledBack, parent)))
	require.True(t, rollbackUnsettled(fmt.Errorf("%w (additionally: %w)", parent, child)))
	require.True(t, rollbackUnsettled(&SagaError{Cause: errors.Join(parent, child)}))
}
