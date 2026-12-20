package workflow

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// M26 R5 (crash-equivalent ruling): once a level rollback's marker COMMITTED, the run owes durable saga debt. No path
// replays it forward or terminalizes it before the rollback is confirmed: a later cancel, a factory failure on
// reclaim, a spent attempt budget, process death, an alternate writer, Delete.

type debtSaga struct {
	reg          *Registry
	calls, undos atomic.Int32
	failRounds   int32         // the first failRounds compensations each fail the level and final saves
	block        chan struct{} // when set, the first compensation waits on it (a drive that has died)
}

// newDebtSaga registers "saga": a (compensable) then b, which fails on its first run only — a forward replay would
// complete it, so calls counts any forward re-entry.
func newDebtSaga(t *testing.T, drv *beginFailDriver, failRounds int32, block chan struct{}) *debtSaga {
	t.Helper()
	s := &debtSaga{reg: NewRegistry(), failRounds: failRounds, block: block}
	require.NoError(t, s.reg.Register("saga", func() (*DAG, error) {
		g := NewWorkflowBuilder()
		g.AddNode("a").WithAction(benchNoopAction()).WithCompensationFunc(func(context.Context, *WorkflowData) error {
			n := s.undos.Add(1)
			if n == 1 && s.block != nil {
				<-s.block
			}
			if n <= s.failRounds {
				drv.failBegins.Store(2)
			}
			return nil
		})
		g.AddNode("b").WithAction(ActionFunc(func(context.Context, *WorkflowData) error {
			if s.calls.Add(1) == 1 {
				return errors.New("boom")
			}
			return nil
		})).DependsOn("a")
		return g.Build()
	}))
	return s
}

func requireDebt(t *testing.T, s *SQLiteStore, id string, want bool) {
	t.Helper()
	_, debt, err := sagaJournalState(context.Background(), s.db, id)
	require.NoError(t, err)
	require.Equal(t, want, debt != 0, "saga_debt=%d", debt)
}

// requireAlternateWritersRefused: the engine's raw transitions return the typed refusal, an older binary's raw
// terminal flip aborts (G2: never a silent skip), and Delete is refused (G3).
func requireAlternateWritersRefused(t *testing.T, s *SQLiteStore, id string) {
	t.Helper()
	ok, err := s.MarkFailed(id)
	require.ErrorIs(t, err, errSagaDebtOwed)
	require.False(t, ok)
	for _, st := range []string{wqFailed, wqCancelled} {
		_, err := s.db.Exec(`UPDATE work_queue SET state=? WHERE workflow_id=?`, st, id)
		require.ErrorContains(t, err, sqlSagaDebtMsg, "a raw flip to %s aborts while debt is owed", st)
		require.ErrorIs(t, classifyTxErr("raw", err), errSagaDebtOwed)
		require.Equal(t, wqClaimed, wqState(t, s, id))
	}
	err = s.Delete(id)
	require.ErrorIs(t, err, errSagaDebtOwed)
	require.ErrorIs(t, err, ErrValidation)
}

func TestLegacyDebt_CommittedNeverForwardOrTerminal(t *testing.T) {
	ctx := context.Background()
	t.Run("cancel", func(t *testing.T) {
		a, b, drv, clk := legacySagaQueue(t)
		s := newDebtSaga(t, drv, 1, nil)
		first, err := RunNextResult(ctx, a, s.reg, "A")
		require.ErrorContains(t, err, "failed to save rollback state")
		require.Equal(t, DispositionLeftClaimed, first.Disposition)
		requireDebt(t, a, "wf", true)
		requireAlternateWritersRefused(t, a, "wf")
		_, err = a.CancelRunning("wf")
		require.NoError(t, err)
		clk.Advance(6 * time.Second)
		next, err := RunNextResult(ctx, b, s.reg, "B")
		require.ErrorIs(t, err, ErrRolledBack)
		require.Equal(t, DispositionFailed, next.Disposition, "settled only after the rollback, with its failure cause")
		require.EqualValues(t, 1, s.calls.Load(), "never replayed forward")
		require.EqualValues(t, 2, s.undos.Load())
		require.Equal(t, Compensated, journalStatus(t, b, "a"))
		requireDebt(t, b, "wf", false)
		require.NoError(t, b.Delete("wf"), "a confirmed rollback may be deleted")
	})
	t.Run("factory", func(t *testing.T) {
		a, b, drv, clk := legacySagaQueue(t)
		s := newDebtSaga(t, drv, 1, nil)
		_, err := RunNextResult(ctx, a, s.reg, "A")
		require.ErrorContains(t, err, "failed to save rollback state")
		fault := errors.New("unavailable")
		bad := NewRegistry()
		require.NoError(t, bad.Register("saga", func() (*DAG, error) { return nil, fault }))
		nilDAG := NewRegistry()
		require.NoError(t, nilDAG.Register("saga", func() (*DAG, error) { return nil, nil }))
		for i, r := range []*Registry{bad, nilDAG} {
			clk.Advance(6 * time.Second)
			next, err := RunNextResult(ctx, b, r, "B")
			require.Error(t, err, "registry %d", i)
			require.False(t, next.Executed)
			require.Equal(t, DispositionLeftClaimed, next.Disposition, "registry %d: %v", i, err)
			require.Equal(t, wqClaimed, wqState(t, b, "wf"))
		}
		clk.Advance(6 * time.Second)
		last, err := RunNextResult(ctx, a, s.reg, "C")
		require.ErrorIs(t, err, ErrRolledBack)
		require.Equal(t, DispositionFailed, last.Disposition)
		require.EqualValues(t, 1, s.calls.Load())
		require.EqualValues(t, 2, s.undos.Load())
	})
	t.Run("budget", func(t *testing.T) {
		a, b, drv, clk := legacySagaQueue(t)
		s := newDebtSaga(t, drv, 3, nil) // the first two reclaims fail their saves too
		_, err := a.db.Exec(`UPDATE work_queue SET attempts=10 WHERE workflow_id='wf'`)
		require.NoError(t, err)
		for i, owner := range []string{"A", "B", "C"} {
			next, err := RunNextResult(ctx, []*SQLiteStore{a, b}[i%2], s.reg, owner)
			require.ErrorContains(t, err, "failed to save rollback state", "round %d", i)
			require.Equal(t, DispositionLeftClaimed, next.Disposition, "round %d: a spent budget is never a dead-letter", i)
			requireDebt(t, a, "wf", true)
			clk.Advance(6 * time.Second)
		}
		last, err := RunNextResult(ctx, b, s.reg, "D")
		require.ErrorIs(t, err, ErrRolledBack)
		require.Equal(t, DispositionFailed, last.Disposition)
		require.EqualValues(t, 1, s.calls.Load())
		require.EqualValues(t, 4, s.undos.Load())
		requireDebt(t, b, "wf", false)
	})
	t.Run("death", func(t *testing.T) {
		// Process death right after the marker committed, mid-compensation: the committed database at that instant
		// is snapshotted (VACUUM INTO) while the drive is blocked, and a fresh store recovers from the snapshot.
		a, _, drv, clk := legacySagaQueue(t)
		cancelPollIntervalForTest = time.Hour
		release := make(chan struct{})
		s := newDebtSaga(t, drv, 0, release)
		done := make(chan error, 1)
		go func() {
			_, err := RunNextResult(ctx, a, s.reg, "A")
			done <- err
		}()
		require.Eventually(t, func() bool { return s.undos.Load() == 1 }, 5*time.Second, time.Millisecond)
		snap := filepath.Join(t.TempDir(), "dead.db")
		_, err := a.db.Exec(`VACUUM INTO ?`, snap)
		require.NoError(t, err)
		close(release)
		<-done // the dead process's later writes went to the original file only
		fresh, err := NewSQLiteStore(snap, WithMultiProcess(), withSQLiteClock(clk), withSQLiteLeaseTTL(5*time.Second))
		require.NoError(t, err)
		t.Cleanup(func() { _ = fresh.Close() }) //nolint:errcheck // cleanup
		requireDebt(t, fresh, "wf", true)
		require.Equal(t, Completed, journalStatus(t, fresh, "a"))
		clk.Advance(6 * time.Second)
		next, err := RunNextResult(ctx, fresh, s.reg, "B")
		require.ErrorIs(t, err, ErrRolledBack)
		require.Equal(t, DispositionFailed, next.Disposition)
		require.EqualValues(t, 1, s.calls.Load(), "the successor only undoes")
		require.EqualValues(t, 2, s.undos.Load())
		require.Equal(t, Compensated, journalStatus(t, fresh, "a"))
		requireDebt(t, fresh, "wf", false)
	})
}

// T8: only the final save fails (the per-level save committed a's Compensated): held, and the reclaim confirms
// without compensating again.
func TestLegacyDebt_IsolatedFinalSaveFault(t *testing.T) {
	a, b, drv, clk := legacySagaQueue(t)
	reg, undos, _ := legacySagaReg(t, false, nil, func() { drv.skipBegins.Store(1); drv.failBegins.Store(1) })
	first, err := RunNextResult(context.Background(), a, reg, "A")
	require.ErrorContains(t, err, "failed to save rollback state")
	require.Equal(t, DispositionLeftClaimed, first.Disposition)
	require.Equal(t, Compensated, journalStatus(t, a, "a"))
	requireDebt(t, a, "wf", true)
	clk.Advance(6 * time.Second)
	next, err := RunNextResult(context.Background(), b, reg, "B")
	require.ErrorIs(t, err, ErrRolledBack)
	require.Equal(t, DispositionFailed, next.Disposition)
	require.EqualValues(t, 1, undos.Load())
	requireDebt(t, b, "wf", false)
}

// T9: a compensation fails (a partial SagaError) and the final save fails: held; the reclaim reconstructs the
// partition and settles it failed.
func TestLegacyDebt_PartialSagaFinalSaveFault(t *testing.T) {
	a, b, drv, clk := legacySagaQueue(t)
	var undos atomic.Int32
	reg := NewRegistry()
	require.NoError(t, reg.Register("saga", func() (*DAG, error) {
		g := NewWorkflowBuilder()
		g.AddNode("a").WithAction(benchNoopAction()).WithCompensationFunc(func(context.Context, *WorkflowData) error {
			if undos.Add(1) == 1 {
				drv.failBegins.Store(2)
			}
			return errors.New("undo failed")
		})
		g.AddNode("b").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") }).DependsOn("a")
		return g.Build()
	}))
	first, err := RunNextResult(context.Background(), a, reg, "A")
	require.ErrorContains(t, err, "failed to save rollback state")
	require.Equal(t, DispositionLeftClaimed, first.Disposition)
	requireDebt(t, a, "wf", true)
	clk.Advance(6 * time.Second)
	next, err := RunNextResult(context.Background(), b, reg, "B")
	var se *SagaError
	require.ErrorAs(t, err, &se)
	require.Equal(t, DispositionFailed, next.Disposition)
	requireDebt(t, b, "wf", false)
}

// T4 (crash-equivalent): every write fails from the failure on — the marker, the settlement. The row is never
// terminal; once writes recover the reclaim resumes forward like after a crash.
func TestLegacyDebt_PersistentWriteFailureIsACrash(t *testing.T) {
	a, b, drv, clk := legacySagaQueue(t)
	var calls atomic.Int32
	reg := NewRegistry()
	require.NoError(t, reg.Register("saga", func() (*DAG, error) {
		g := NewWorkflowBuilder()
		g.AddNode("a").WithAction(benchNoopAction()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
		g.AddNode("b").WithActionFunc(func(context.Context, *WorkflowData) error {
			if calls.Add(1) == 1 {
				drv.failBegins.Store(1 << 20)
				return errors.New("boom")
			}
			return nil
		}).DependsOn("a")
		return g.Build()
	}))
	_, err := RunNextResult(context.Background(), a, reg, "A")
	require.Error(t, err)
	drv.failBegins.Store(0)
	require.Equal(t, wqClaimed, wqState(t, a, "wf"))
	clk.Advance(6 * time.Second)
	next, err := RunNextResult(context.Background(), b, reg, "B")
	require.NoError(t, err)
	require.Equal(t, DispositionDone, next.Disposition)
	require.EqualValues(t, 2, calls.Load())
}

// inlineDebtParent registers "saga" as a parent whose node "sub" runs the legacySagaReg child inline.
func inlineDebtParent(t *testing.T, child *Registry, coe bool, retries int) *Registry {
	t.Helper()
	entry, ok := child.lookup("saga")
	require.True(t, ok)
	reg := NewRegistry()
	require.NoError(t, reg.Register("saga", func() (*DAG, error) {
		sub, err := entry.build(nil)
		if err != nil {
			return nil, err
		}
		g := NewWorkflowBuilder()
		nb := g.AddSubWorkflow("sub", sub)
		if coe {
			nb.WithContinueOnError()
		}
		if retries > 0 {
			nb.WithRetries(retries)
		}
		return g.Build()
	}))
	return reg
}

// T14 + G2/G3 on a parent whose ONLY debt is its inline child's (rolling_back=0): the parent node stays non-terminal
// under continue-on-error and under a parent cancel, alternate writers and Delete are refused, and the reclaim
// discharges the child before settling.
func TestLegacyDebt_InlineChild(t *testing.T) {
	ctx := context.Background()
	id := SubWorkflowChildID("wf", "sub")
	t.Run("continue-on-error", func(t *testing.T) {
		a, b, drv, clk := legacySagaQueue(t)
		child, undos, _ := legacySagaReg(t, false, nil, func() { drv.failBegins.Store(2) })
		reg := inlineDebtParent(t, child, true, 0)
		first, err := RunNextResult(ctx, a, reg, "A")
		require.ErrorContains(t, err, "owe")
		require.Equal(t, DispositionLeftClaimed, first.Disposition)
		pd, err := a.Load("wf")
		require.NoError(t, err)
		require.False(t, pd.IsRollingBack())
		st, _ := pd.GetNodeStatus("sub")
		require.False(t, isTerminalStatus(st), "the parent node is %s while its child owes", st)
		requireDebt(t, a, "wf", true)
		requireAlternateWritersRefused(t, a, "wf")
		// The parent's only debt is its child's (rolling_back=0): a factory failure on reclaim holds it too.
		bad := NewRegistry()
		require.NoError(t, bad.Register("saga", func() (*DAG, error) { return nil, errors.New("unavailable") }))
		clk.Advance(6 * time.Second)
		held, err := RunNextResult(ctx, b, bad, "B0")
		require.Error(t, err)
		require.Equal(t, DispositionLeftClaimed, held.Disposition)
		require.Equal(t, wqClaimed, wqState(t, b, "wf"))
		clk.Advance(6 * time.Second)
		next, err := RunNextResult(ctx, b, reg, "B")
		require.NoError(t, err, "continue-on-error: the child's confirmed failure is tolerated")
		require.Equal(t, DispositionDone, next.Disposition)
		cd, err := b.Load(id)
		require.NoError(t, err)
		st, _ = cd.GetNodeStatus("a")
		require.Equal(t, Compensated, st)
		require.EqualValues(t, 2, undos.Load())
		requireDebt(t, b, "wf", false)
	})
	// A retried sub node (WithRetries) must not mask the obligation as the cancel's ctx.Err() (review blocker 1).
	for _, retries := range []int{0, 1} {
		t.Run(fmt.Sprint("parent-cancel/retries=", retries), func(t *testing.T) { inlineChildParentCancel(t, retries, false) })
	}
	// On a retention store the child's undo runs SQL on the drive context (liveEntry, pinFamily): a cancel watcher
	// polling every 1ns would cancel it before the undo and hold the run on every reclaim. It settles after ONE.
	for _, retries := range []int{0, 1} {
		t.Run(fmt.Sprint("parent-cancel-retained/retries=", retries), func(t *testing.T) { inlineChildParentCancel(t, retries, true) })
	}
}

// inlineChildParentCancel: a parent cancel lands while the inline child is compensating, and the child's final save
// fails. The parent records the child's debt and the reclaim discharges it. retain runs it on a retention store with
// B's cancel watcher polling every 1ns; otherwise B's watcher never polls.
func inlineChildParentCancel(t *testing.T, retries int, retain bool) {
	ctx := context.Background()
	id := SubWorkflowChildID("wf", "sub")
	a, b, drv, clk := legacySagaQueueOn(t, retain)
	child, undos, started := legacySagaReg(t, true, nil, func() { drv.failBegins.Store(2) })
	reg := inlineDebtParent(t, child, false, retries)
	done := make(chan error, 1)
	var first DispatchResult
	go func() {
		var err error
		first, err = RunNextResult(ctx, a, reg, "A")
		done <- err
	}()
	<-started
	_, err := a.CancelRunning("wf")
	require.NoError(t, err)
	require.Error(t, <-done)
	require.Equal(t, DispositionLeftClaimed, first.Disposition)
	requireDebt(t, a, "wf", true)
	// B's cancel watcher never polls during its drive (a starved watcher under load, the CI flake): the cancel the
	// reclaim already read must stop the run by itself, never run the parent node forward and settle it failed.
	cancelPollIntervalForTest = time.Hour // restored by legacySagaQueue's cleanup
	if retain {
		cancelPollIntervalForTest = time.Nanosecond
	}
	clk.Advance(6 * time.Second)
	next, err := RunNextResult(ctx, b, reg, "B")
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, DispositionCancelled, next.Disposition)
	require.Equal(t, wqCancelled, wqState(t, b, "wf"))
	cd, err := b.Load(id)
	require.NoError(t, err)
	st, _ := cd.GetNodeStatus("a")
	require.Equal(t, Compensated, st)
	require.EqualValues(t, 2, undos.Load())
	requireDebt(t, b, "wf", false)
	requireDebt(t, b, id, false)
}

// A rolled-back child whose every node is terminal and none Failed (a Compensated, b Skipped) is not a completed
// child: the inline fast path must not read it as success.
func TestLegacyDebt_RolledBackChildIsNotComplete(t *testing.T) {
	store := NewInMemoryStore()
	cb := NewWorkflowBuilder()
	cb.AddNode("a").WithAction(benchNoopAction()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
	cb.AddNode("b").WithAction(benchNoopAction()).DependsOn("a")
	child, err := cb.Build()
	require.NoError(t, err)
	pb := NewWorkflowBuilder()
	pb.AddSubWorkflow("sub", child)
	parent, err := pb.Build()
	require.NoError(t, err)

	cd := NewWorkflowData(SubWorkflowChildID("wf", "sub"))
	cd.SetNodeStatus("a", Compensated)
	cd.SetNodeStatus("b", Skipped)
	cd.SetRollingBack(true)
	cd.SetTriggerCause(TriggerCanceled)
	require.NoError(t, store.Save(cd))

	err = (&Workflow{dag: parent, WorkflowID: "wf", Store: store}).Execute(context.Background())
	require.Error(t, err, "the rolled-back child is the parent node's failure")
	pd, lerr := store.Load("wf")
	require.NoError(t, lerr)
	st, _ := pd.GetNodeStatus("sub")
	require.Equal(t, Failed, st)
}

// Fan-out (M26 R5): a branch child cannot owe saga debt. driveBranch drives exactly the DAG fanOutAction.branch
// builds, and branchDAGFromAction is its only constructor (AddFanOut, WithBranchRetries): one start node and no
// compensation. Without a compensation executeLocked never reaches rollBackAfter, so a branch never commits a
// marker or debt. This pins that premise: a branch that could compensate needs the inline child's obligation.
func TestLegacyDebt_FanOutBranchCannotOweDebt(t *testing.T) {
	undo := ActionFunc(func(context.Context, *WorkflowData) error { return nil })
	for _, retries := range []int{0, 2} {
		b := NewWorkflowBuilder()
		b.AddNode("a").WithAction(benchNoopAction()).WithCompensation(undo)
		nb := b.AddFanOut("fan", func(context.Context, *WorkflowData) ([]interface{}, error) { return []interface{}{1, 2}, nil },
			ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") })).DependsOn("a")
		if retries > 0 {
			nb.WithBranchRetries(retries, time.Millisecond)
		}
		dag, err := b.Build()
		require.NoError(t, err)
		fan, ok := dag.nodes["fan"].action.(*fanOutAction)
		require.True(t, ok)
		for idx := 0; idx < 2; idx++ {
			branch := fan.branch(idx, idx)
			require.False(t, (&Workflow{dag: branch, WorkflowID: FanOutChildID("wf", "fan", idx)}).hasCompensations(),
				"retries=%d: a fan-out branch must not declare a compensation", retries)
		}
	}

	// And end to end: a parent rollback after a failed fan-out leaves no branch journal rolling back or owing.
	s := NewInMemoryStore()
	b := NewWorkflowBuilder()
	b.AddNode("a").WithAction(benchNoopAction()).WithCompensation(undo)
	b.AddFanOut("fan", func(context.Context, *WorkflowData) ([]interface{}, error) { return []interface{}{1, 2}, nil },
		ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") })).DependsOn("a")
	dag, err := b.Build()
	require.NoError(t, err)
	require.Error(t, (&Workflow{dag: dag, WorkflowID: "wf", Store: s}).Execute(context.Background()))
	for idx := 0; idx < 2; idx++ {
		d, err := s.Load(FanOutChildID("wf", "fan", idx))
		if errors.Is(err, ErrNotFound) {
			continue
		}
		require.NoError(t, err)
		require.False(t, d.IsRollingBack())
		require.Zero(t, d.sagaDebtBits())
	}
}

// JSON and FlatBuffers snapshots carry saga debt (M26 R5), and a run without debt encodes byte-identically.
func TestLegacyDebt_SnapshotStoresPersistDebt(t *testing.T) {
	dir := t.TempDir()
	js, err := NewJSONFileStore(filepath.Join(dir, "json"))
	require.NoError(t, err)
	fb, err := NewFlatBuffersStore(filepath.Join(dir, "fb"))
	require.NoError(t, err)
	for name, s := range map[string]WorkflowStore{"json": js, "flatbuffers": fb} {
		d := NewWorkflowData("owed")
		d.SetNodeStatus("a", Completed)
		d.SetRollingBack(true)
		d.setSagaDebt(sagaDebtOwn|sagaDebtChild, true)
		require.NoError(t, s.Save(d), name)
		got, err := s.Load("owed")
		require.NoError(t, err, name)
		require.Equal(t, sagaDebtOwn|sagaDebtChild, got.sagaDebtBits(), name)
		got.setSagaDebt(sagaDebtOwn|sagaDebtChild, false)
		require.NoError(t, s.Save(got), name)
		again, err := s.Load("owed")
		require.NoError(t, err, name)
		require.Zero(t, again.sagaDebtBits(), name)
	}
	plain := NewWorkflowData("plain")
	plain.SetNodeStatus("a", Completed)
	before, err := plain.createSnapshot()
	require.NoError(t, err)
	require.NotContains(t, string(before), "saga_debt", "no debt: the JSON snapshot is unchanged")
}

// The incremental store's shadow frontier keeps the debt across a clone (review minor).
func TestLegacyDebt_ShadowCloneKeepsDebt(t *testing.T) {
	d := NewWorkflowData("owed")
	d.setSagaDebt(sagaDebtChild, true)
	sh, err := shadowFromData(d)
	require.NoError(t, err)
	require.EqualValues(t, sagaDebtChild, sh.clone().sagaDebt)
}

// A FlatBuffers record without debt encodes byte-identically to the pre-R5 layout (vtable of 11 fields): the sha is
// pinned from 64fcf9e's encoder for the same record. One node and one key keep the encoding order deterministic.
func TestLegacyDebt_FlatBuffersNoDebtIsByteIdentical(t *testing.T) {
	record := func() *WorkflowData {
		d := NewWorkflowData("plain")
		d.SetNodeStatus("a", Completed)
		d.Set("k", int64(7))
		d.SetRollingBack(true)
		d.SetTriggerCause(TriggerFailure)
		return d
	}
	buf, _, err := buildFullStateBuffer(record())
	require.NoError(t, err)
	require.Len(t, buf, 144)
	require.Equal(t, "4833bcc7933e9b0b8c666c78dd005ab077b36045730b16a445e9208fb95cf9bb", fmt.Sprintf("%x", sha256.Sum256(buf)))
	owed := record()
	owed.setSagaDebt(sagaDebtOwn, true)
	debt, _, err := buildFullStateBuffer(owed)
	require.NoError(t, err)
	require.NotEqual(t, buf, debt, "a run with debt carries field 11")
}

// sagaDebtGuardState reports whether the saga-debt guard and its feature bit are present (M26 R5).
func sagaDebtGuardState(t *testing.T, q interface {
	QueryRow(string, ...any) *sql.Row
}) (guard, feature bool) {
	t.Helper()
	require.NoError(t, q.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND name='trg_wq_saga_debt_not_terminal'),
 EXISTS(SELECT 1 FROM engine_features WHERE name=?)`, featureSagaDebt).Scan(&guard, &feature))
	return guard, feature
}

// The guard costs every work_queue state UPDATE, so it is installed lazily: by the first write that records debt, in
// that transaction, through each of the three journal writers. A store that never owes has neither guard nor
// feature, and its open installs nothing. An open of an enabled store reinstalls a missing guard.
func TestLegacyDebt_GuardIsLazy(t *testing.T) {
	writers := map[string]func(s *SQLiteStore, d *WorkflowData) error{
		"full":        func(s *SQLiteStore, d *WorkflowData) error { return s.Save(d) },
		"incremental": func(s *SQLiteStore, d *WorkflowData) error { return s.saveIncremental(d, driveFence{}) },
		"delta":       func(s *SQLiteStore, d *WorkflowData) error { return s.saveDelta(ChangeSet{}, d, driveFence{}) },
	}
	for name, write := range writers {
		for _, mp := range []bool{false, true} {
			t.Run(fmt.Sprint(name, "/multiprocess=", mp), func(t *testing.T) {
				var opts []SQLiteOption
				if mp {
					opts = append(opts, WithMultiProcess())
				}
				path := filepath.Join(t.TempDir(), "lazy.db")
				s, err := NewSQLiteStore(path, opts...)
				require.NoError(t, err)
				t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // cleanup
				d := NewWorkflowData("wf")
				require.NoError(t, s.Save(d))
				require.NoError(t, write(s, d))
				guard, feature := sagaDebtGuardState(t, s.db)
				require.False(t, guard, "a store that never owed has no guard")
				require.False(t, feature)

				d.setSagaDebt(sagaDebtOwn, true)
				require.NoError(t, write(s, d))
				guard, feature = sagaDebtGuardState(t, s.db)
				require.True(t, guard, "the first debt installs the guard")
				require.True(t, feature)
				var ddl string
				require.NoError(t, s.db.QueryRow(`SELECT sql FROM sqlite_schema WHERE name='trg_wq_saga_debt_not_terminal'`).Scan(&ddl))
				require.Contains(t, ddl, "saga_debt <> 0")
				require.Contains(t, ddl, "RAISE(ABORT")

				_, err = s.db.Exec("DROP TRIGGER trg_wq_saga_debt_not_terminal")
				require.NoError(t, err)
				peer, err := NewSQLiteStore(path, opts...)
				require.NoError(t, err)
				require.NoError(t, peer.Close())
				guard, _ = sagaDebtGuardState(t, s.db)
				require.True(t, guard, "an open of an enabled store reinstalls the guard")
			})
		}
	}
	t.Run("never-owed-open", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "plain.db")
		s, err := NewSQLiteStore(path)
		require.NoError(t, err)
		require.NoError(t, s.Close())
		s, err = NewSQLiteStore(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // cleanup
		guard, feature := sagaDebtGuardState(t, s.db)
		require.False(t, guard)
		require.False(t, feature)
	})
}

// An open of a store that owes debt checks its guard by reading: it must not queue for the write lock behind a
// claiming fleet (as TestDirectSchema_OpenDoesNotQueueBehindAWriter for the direct-drive guards).
func TestDirectSchema_SagaDebtOpenDoesNotQueueBehindAWriter(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "owed.db")
	s, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // cleanup
	d := NewWorkflowData("wf")
	d.setSagaDebt(sagaDebtOwn, true)
	require.NoError(t, s.Save(d))
	guard, _ := sagaDebtGuardState(t, s.db)
	require.True(t, guard)
	c, err := s.db.Conn(ctx)
	require.NoError(t, err)
	_, err = c.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = c.ExecContext(context.Background(), "ROLLBACK") //nolint:errcheck // release the lock
		_ = c.Close()                                          //nolint:errcheck // cleanup
	})
	start := time.Now()
	peer, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err, "an open of an installed guard must not need the write lock")
	require.Less(t, time.Since(start), 2*time.Second, "the open queued for the write lock")
	require.NoError(t, peer.Close())
}

// depth2DebtReg nests the saga registry's graph as grandchild G under child C ("mid") under parent P ("sub"). extra
// adds P's other nodes.
func depth2DebtReg(t *testing.T, g *Registry, extra func(pb *WorkflowBuilder)) *Registry {
	t.Helper()
	entry, ok := g.lookup("saga")
	require.True(t, ok)
	reg := NewRegistry()
	require.NoError(t, reg.Register("saga", func() (*DAG, error) {
		gd, err := entry.build(nil)
		if err != nil {
			return nil, err
		}
		cb := NewWorkflowBuilder()
		cb.AddSubWorkflow("mid", gd)
		cd, err := cb.Build()
		if err != nil {
			return nil, err
		}
		pb := NewWorkflowBuilder()
		sub := pb.AddSubWorkflow("sub", cd)
		if extra != nil {
			pb.AddNode("p0").WithAction(benchNoopAction()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
			sub.DependsOn("p0")
			extra(pb)
		}
		return pb.Build()
	}))
	return reg
}

// Depth >= 2 (review blocker 2): grandchild G's rollback is unproven, so child C records bit 2 without rolling back,
// and parent P records bit 2. P's next drive must finish G's undo through C (undo-only: C never runs forward from
// the discharge) and clear each level's debt only after the level below reloads clean: whether P then rolls back
// (a sibling failed), is re-driven under its cancel, or runs forward.
func TestLegacyDebt_InlineGrandchild(t *testing.T) {
	ctx := context.Background()
	cID := SubWorkflowChildID("wf", "sub")
	gID := SubWorkflowChildID(cID, "mid")
	settled := func(t *testing.T, s *SQLiteStore, undos *atomic.Int32) {
		t.Helper()
		require.EqualValues(t, 2, undos.Load(), "G's owed compensation re-runs (at-least-once) before P settles")
		for _, id := range []string{"wf", cID, gID} {
			requireDebt(t, s, id, false)
		}
		gd, err := s.Load(gID)
		require.NoError(t, err)
		st, _ := gd.GetNodeStatus("a")
		require.Equal(t, Compensated, st)
	}
	t.Run("parent-rolls-back", func(t *testing.T) {
		a, b, drv, clk := legacySagaQueue(t)
		compStarted := make(chan struct{})
		g, undos, _ := legacySagaReg(t, false, nil, func() { drv.failBegins.Store(2); close(compStarted) })
		reg := depth2DebtReg(t, g, func(pb *WorkflowBuilder) {
			pb.AddNode("x").WithAction(ActionFunc(func(context.Context, *WorkflowData) error {
				<-compStarted
				time.Sleep(200 * time.Millisecond)
				return errors.New("x boom")
			})).DependsOn("p0")
		})
		first, err := RunNextResult(ctx, a, reg, "A")
		require.ErrorContains(t, err, "owe")
		require.Equal(t, DispositionLeftClaimed, first.Disposition)
		requireDebt(t, a, "wf", true)
		requireDebt(t, a, cID, true)
		clk.Advance(6 * time.Second)
		next, err := RunNextResult(ctx, b, reg, "B")
		require.ErrorIs(t, err, ErrRolledBack)
		require.Equal(t, DispositionFailed, next.Disposition)
		settled(t, b, undos)
	})
	t.Run("cancelled-parent", func(t *testing.T) {
		a, b, drv, clk := legacySagaQueue(t)
		g, undos, started := legacySagaReg(t, true, nil, func() { drv.failBegins.Store(2) })
		reg := depth2DebtReg(t, g, nil)
		done := make(chan error, 1)
		var first DispatchResult
		go func() {
			var err error
			first, err = RunNextResult(ctx, a, reg, "A")
			done <- err
		}()
		<-started
		_, err := a.CancelRunning("wf")
		require.NoError(t, err)
		require.Error(t, <-done)
		require.Equal(t, DispositionLeftClaimed, first.Disposition)
		requireDebt(t, a, cID, true)
		clk.Advance(6 * time.Second)
		next, err := RunNextResult(ctx, b, reg, "B")
		require.Error(t, err)
		require.Equal(t, DispositionCancelled, next.Disposition)
		settled(t, b, undos)
	})
	t.Run("forward", func(t *testing.T) {
		a, b, drv, clk := legacySagaQueue(t)
		g, undos, _ := legacySagaReg(t, false, nil, func() { drv.failBegins.Store(2) })
		reg := depth2DebtReg(t, g, nil)
		first, err := RunNextResult(ctx, a, reg, "A")
		require.ErrorContains(t, err, "owe")
		require.Equal(t, DispositionLeftClaimed, first.Disposition)
		requireDebt(t, a, cID, true)
		clk.Advance(6 * time.Second)
		// P is not rolling back: after the discharge it runs forward, and its sub node re-drives C, whose mid node
		// now reads G's confirmed rollback as a failure.
		next, err := RunNextResult(ctx, b, reg, "B")
		require.Error(t, err)
		require.Equal(t, DispositionFailed, next.Disposition)
		settled(t, b, undos)
	})
}
