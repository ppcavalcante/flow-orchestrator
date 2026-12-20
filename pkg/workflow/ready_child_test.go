package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R3d-2d: queued ready children of a level parent.

const (
	rcDone    = iota // c (compensable), d writes "out"
	rcPark           // c (compensable), then the wait w, then d
	rcFail           // the factory fails
	rcPoison         // a single node that fails
	rcVersion        // builds definition version v2 (the parent pins v1)
)

type rcFix struct {
	t       *testing.T
	clk     *FakeClock
	a, b    *SQLiteStore
	reg     *Registry
	mode    atomic.Int32
	ran     atomic.Int32
	undo    atomic.Int32
	pin     string
	input   map[string]any
	parent  string
	childID string
}

func newRCFix(t *testing.T) *rcFix {
	t.Helper()
	q := &rcFix{t: t, clk: NewFakeClock(time.Unix(1000, 0)), reg: NewRegistry(), parent: "p"}
	h := openSharedLeaseStores(t, 2, q.clk)
	q.a, q.b = h[0], h[1]
	q.childID = SubWorkflowChildID(q.parent, "sub")
	require.NoError(t, q.reg.Register("child", func() (*DAG, error) {
		mode := q.mode.Load()
		if mode == rcFail {
			return nil, errors.New("factory down")
		}
		b := readyBuilder()
		if mode == rcVersion {
			b.WithDefinitionVersion("v2")
		} else if q.pin != "" {
			b.WithDefinitionVersion(q.pin)
		}
		if mode == rcPoison {
			b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") })
			return b.Build()
		}
		b.AddNode("c").WithActionFunc(func(context.Context, *WorkflowData) error { q.ran.Add(1); return nil }).
			WithCompensationFunc(func(context.Context, *WorkflowData) error { q.undo.Add(1); return nil })
		last := "c"
		if mode == rcPark {
			b.AddWaitForSignal("w", "go").DependsOn("c")
			last = "w"
		}
		b.AddNode("d").WithActionFunc(func(_ context.Context, d *WorkflowData) error { d.Set("out", 42); return nil }).WritesKeys("out").DependsOn(last)
		return b.Build()
	}))
	return q
}

// parentRun drives the level parent once (with reg as its registry).
func (q *rcFix) parentRun(reg *Registry) error {
	q.t.Helper()
	pb := NewWorkflowBuilder().WithWorkflowID(q.parent)
	n := pb.AddSubWorkflowQueued("sub", "child").WithResult("res", "out")
	if q.pin != "" {
		n.WithExpectedChildVersion(q.pin)
	}
	if q.input != nil {
		n.WithInput(q.input)
	}
	pdag, err := pb.Build()
	require.NoError(q.t, err)
	pw := newWorkflowForTest(q.a)
	pw.WorkflowID = q.parent
	pw.dag = pdag
	pw.registry = reg
	return pw.Execute(context.Background())
}

func (q *rcFix) dispatch(s *SQLiteStore, owner string) (DispatchResult, error) {
	q.t.Helper()
	return RunNextResult(context.Background(), s, q.reg, owner)
}

func (q *rcFix) managed() bool {
	q.t.Helper()
	m, err := q.a.readQueueChildMeta(q.childID)
	require.NoError(q.t, err)
	require.True(q.t, m.exists)
	return m.capability == readyCapChild
}

func (q *rcFix) wakes() int {
	q.t.Helper()
	var n int
	require.NoError(q.t, q.a.db.QueryRow(`SELECT COUNT(*) FROM signals WHERE workflow_id = ? AND sig_id = ?`,
		q.parent, "subworkflow-complete:"+q.childID).Scan(&n))
	return n
}

func TestReadyChild_DoneCompletesTheParentWithItsResult(t *testing.T) {
	q := newRCFix(t)
	require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended)
	require.True(t, q.managed(), "bound as a queued ready child at its enqueue")
	res, err := q.dispatch(q.b, "B")
	require.NoError(t, err)
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.Equal(t, 1, q.wakes())
	require.NoError(t, q.parentRun(q.reg))
	d, err := q.a.Load(q.parent)
	require.NoError(t, err)
	v, _ := d.Get("res")
	assert.EqualValues(t, 42, v)
}

func TestReadyChild_PoisonFailsTheParent(t *testing.T) {
	q := newRCFix(t)
	q.mode.Store(rcPoison)
	require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended)
	res, _ := q.dispatch(q.b, "B") //nolint:errcheck // the disposition is the assertion
	assert.Equal(t, DispositionFailed, res.Disposition)
	assert.Equal(t, 1, q.wakes())
	err := q.parentRun(q.reg)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrSuspended)
}

// A cancellation before any progress cancels the child with no journal; the parent fails on the queue verdict.
func TestReadyChild_CancelledBeforeProgressFailsTheParent(t *testing.T) {
	q := newRCFix(t)
	require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended)
	_, err := q.b.CancelRunning(q.childID)
	require.NoError(t, err)
	res, _ := q.dispatch(q.b, "B") //nolint:errcheck // the disposition is the assertion
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.Zero(t, q.ran.Load())
	err = q.parentRun(q.reg)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrSuspended)
}

// A held child (it owes compensation and its factory is down) is not terminal: no wake, and a parent re-poll parks —
// even on a worker whose registry lacks the child type (the parent never needs the child's factory for an existing
// ready child). Repaired and cancelled, the child is compensated and the parent fails on it.
func TestReadyChild_HeldChildKeepsTheParentParked(t *testing.T) {
	q := newRCFix(t)
	q.mode.Store(rcPark)
	require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended)
	res, err := q.dispatch(q.b, "B")
	require.NoError(t, err)
	require.Equal(t, DispositionParked, res.Disposition)
	q.mode.Store(rcFail)
	q.clk.Advance(10 * time.Second)
	res, _ = q.dispatch(q.b, "B") //nolint:errcheck // the disposition is the assertion
	require.Equal(t, DispositionLeftClaimed, res.Disposition, "held")
	assert.Zero(t, q.wakes())
	parentOnly := NewRegistry()
	require.ErrorIs(t, q.parentRun(parentOnly), ErrSuspended, "the parent parks without the child's factory")
	require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended, "and with a broken one")

	q.mode.Store(rcPark)
	_, err = q.b.CancelRunning(q.childID)
	require.NoError(t, err)
	q.clk.Advance(10 * time.Second)
	res, _ = q.dispatch(q.b, "B") //nolint:errcheck // the disposition is the assertion
	require.Equal(t, DispositionCancelled, res.Disposition)
	assert.EqualValues(t, 1, q.undo.Load())
	assert.Equal(t, 1, q.wakes())
	err = q.parentRun(parentOnly)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrSuspended)
}

// A pinned child whose registry now builds another version runs nothing: Failed with its typed error, parent woken.
func TestReadyChild_PinMismatchFails(t *testing.T) {
	q := newRCFix(t)
	q.pin = "v1"
	q.input = map[string]any{"k": 1}
	require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended)
	q.mode.Store(rcVersion)
	res, err := q.dispatch(q.b, "B")
	var vm *ChildVersionMismatchError
	require.ErrorAs(t, err, &vm)
	assert.Equal(t, DispositionFailed, res.Disposition)
	assert.False(t, res.Executed)
	assert.Zero(t, q.ran.Load())
	assert.Equal(t, 1, q.wakes())
	_, err = q.a.Load(q.childID)
	require.ErrorIs(t, err, ErrNotFound, "checked before the seed: nothing written under the wrong definition")
}

// A child id that already has a journal (an earlier direct child, say) is never adopted: the whole enqueue rolls back.
func TestReadyChild_EnqueueRefusesAnExistingJournal(t *testing.T) {
	q := newRCFix(t)
	require.NoError(t, q.a.Save(NewWorkflowData(q.childID)))
	err := q.parentRun(q.reg)
	require.ErrorIs(t, err, ErrValidation)
	m, merr := q.a.readQueueChildMeta(q.childID)
	require.NoError(t, merr)
	assert.False(t, m.exists, "no queue row: the enqueue rolled back")
}

// An existing UNMARKED child row at the same address (an ON CONFLICT winner) is validated, never bound.
func TestReadyChild_ConflictWinnerIsNotBound(t *testing.T) {
	q := newRCFix(t)
	_, err := q.a.EnqueueSubWorkflow(q.childID, "child", nil, q.parent, completionSignalName("sub"), 1)
	require.NoError(t, err)
	require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended)
	assert.False(t, q.managed())
}

// The parent reads the child's queue state FIRST: a non-terminal child whose journal cannot be read parks the
// parent (the journal is never loaded before Done).
func TestReadyChild_ParentReadsStateBeforeTheJournal(t *testing.T) {
	q := newRCFix(t)
	q.mode.Store(rcPark)
	require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended)
	res, err := q.dispatch(q.b, "B")
	require.NoError(t, err)
	require.Equal(t, DispositionParked, res.Disposition)
	require.NoError(t, rawExec(q.a, `UPDATE nodes SET status = 'bad' WHERE workflow_id = ? AND node_name = 'c'`, q.childID))
	require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended)
}

// A durable conflict on an existing ready child (another input) is refused without consulting a factory.
func TestReadyChild_ExistingChildConflictIsRefused(t *testing.T) {
	q := newRCFix(t)
	require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended)
	require.NoError(t, rawExec(q.a, `UPDATE work_queue SET input = x'7b7d' WHERE workflow_id = ?`, q.childID))
	err := q.parentRun(NewRegistry())
	require.ErrorIs(t, err, ErrValidation)
	assert.NotErrorIs(t, err, ErrSuspended)
}

// On replay (the row already exists before the parent's drive), a row that is not this node's child is refused before
// anything is awaited: another parent address — unmarked or a queued ready child — or, for a ready declaration, an
// unmarked row with other input bytes (even though the child's factory ignores its input).
func TestReadyChild_ReplayRefusesAForeignRow(t *testing.T) {
	sig := completionSignalName("sub")
	for name, seed := range map[string]func(q *rcFix) error{
		"top-level run": func(q *rcFix) error { _, err := q.a.Enqueue(q.childID, "child", nil); return err },
		"another parent, unmarked": func(q *rcFix) error {
			_, err := q.a.EnqueueSubWorkflow(q.childID, "child", nil, "another", sig, 1)
			return err
		},
		"another signal, unmarked": func(q *rcFix) error {
			_, err := q.a.EnqueueSubWorkflow(q.childID, "child", nil, q.parent, "subworkflow-complete:other", 1)
			return err
		},
		"other input, unmarked": func(q *rcFix) error {
			_, err := q.a.EnqueueSubWorkflow(q.childID, "child", []byte(`{"other":1}`), q.parent, sig, 1)
			return err
		},
		"another parent, ready child": func(q *rcFix) error {
			_, err := q.a.enqueueSubWorkflow(q.childID, "child", nil, "another", sig, 1, "", nil, true, nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			q := newRCFix(t)
			require.NoError(t, seed(q))
			err := q.parentRun(q.reg)
			require.ErrorIs(t, err, ErrValidation)
			assert.NotErrorIs(t, err, ErrSuspended)
		})
	}
}
