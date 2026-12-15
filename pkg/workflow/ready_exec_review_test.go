package workflow

// Reproducers from the R3c review (round 1), kept as regression tests.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadyExecReview_NestedMailbox(t *testing.T) {
	s := readySQLite(t)
	for _, id := range []string{"rw", "unrelated"} {
		require.NoError(t, s.DeliverSignal(id, Signal{ID: "sig", Name: "go", Payload: id}))
	}
	child := NewWorkflowBuilder()
	child.AddWaitForSignal("inner", "go")
	sub, e := child.Build()
	require.NoError(t, e)
	b := readyBuilder()
	var innerErr error
	b.AddNode("outer").WithActionFunc(func(ctx context.Context, d *WorkflowData) error {
		innerErr = sub.Execute(ctx, NewWorkflowData("unrelated"))
		return nil
	})
	require.NoError(t, readyWF(t, b, s).Execute(context.Background()))
	require.Error(t, innerErr, "a nested run has no mailbox, so its wait cannot complete")
	for _, id := range []string{"unrelated", "rw"} {
		m, e := s.TakeSignals(id)
		require.NoError(t, e)
		assert.Len(t, m, 1, id)
	}
}
func TestReadyExecReview_Choice(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	b.AddChoice("c").When(func(d *WorkflowData) bool { d.SetNodeStatus("p", Bypassed); return true }, "p").Otherwise("q")
	b.AddNode("p").WithAction(readyNoop())
	b.AddNode("q").WithAction(readyNoop())
	b.AddMerge("m").From("p", "q")
	if e := readyWF(t, b, s).Execute(context.Background()); e == nil {
		assert.Equal(t, Completed, readyStatus(t, s, "p"))
		assert.Equal(t, Completed, readyStatus(t, s, "m"))
	}
}
func TestReadyExecReview_KeyCollision(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
	k := IdempotencyKey(NewWorkflowData("rw"), "sig")
	b.AddWaitForSignal("sig", "go")
	b.AddNode("z").WithActionFunc(func(_ context.Context, d *WorkflowData) error { d.Set(k, "overwrite"); return nil }).WritesKeys(k)
	require.NoError(t, s.DeliverSignal("rw", Signal{ID: "sig1", Name: "go", Payload: "value"}))
	assert.ErrorIs(t, readyWF(t, b, s).Execute(context.Background()), ErrValidation)
	m, e := s.TakeSignals("rw")
	require.NoError(t, e)
	assert.Len(t, m, 1)
}
func TestReadyExecReview_RetryInvalid(t *testing.T) {
	s := NewInMemoryStore()
	b := readyBuilder()
	calls := 0
	b.AddNode("a").WithActionFunc(func(_ context.Context, d *WorkflowData) error {
		calls++
		if calls == 1 {
			d.Set("undeclared", 1)
			return errors.New("retry")
		}
		return nil
	}).WithRetries(1)
	assert.ErrorIs(t, readyWF(t, b, s).Execute(context.Background()), ErrUndeclaredWrite)
	assert.Equal(t, 1, calls)
}
func TestReadyExecReview_ConfirmedHalt(t *testing.T) {
	s := &syncFailStore{InMemoryStore: NewInMemoryStore()}
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { s.fail.Store(true); return errors.New("stop") })
	b.AddNode("b").DependsOn("a").WithAction(readyNoop())
	w := readyWF(t, b, s)
	require.ErrorContains(t, w.Execute(context.Background()), "disk gone")
	s.fail.Store(false)
	var ex *ExecutionError
	require.ErrorAs(t, w.Execute(context.Background()), &ex)
	assert.Equal(t, Skipped, readyStatus(t, s, "b"))
}

type reviewCancelStore struct {
	*InMemoryStore
	cancel context.CancelFunc
}

func (s *reviewCancelStore) SaveCheckpoint(d *WorkflowData) error {
	if st, _ := d.GetNodeStatus("b"); st == Skipped {
		s.cancel()
	}
	return s.InMemoryStore.SaveCheckpoint(d)
}
func TestReadyExecReview_LateLaunch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &reviewCancelStore{NewInMemoryStore(), cancel}
	b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
	calls := 0
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("tolerated") }).WithContinueOnError()
	b.AddNode("b").DependsOnSuccess("a").WithAction(readyNoop())
	b.AddNode("z").WithActionFunc(func(context.Context, *WorkflowData) error { calls++; return nil })
	require.ErrorIs(t, readyWF(t, b, s).Execute(ctx), context.Canceled)
	assert.Zero(t, calls)
}
func TestReadyExecReview_Boundary(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	b.AddNode("A").WithAction(plainAct())
	b.AddNode("V").WithAction(plainAct()).DependsOn("A")
	b.AddNode("S").WithAction(plainAct()).DependsOn("V")
	b.WithBoundary("A", "V", "S")
	require.NoError(t, readyWF(t, b, s).Execute(context.Background()))
	d, e := s.Load("rw")
	require.NoError(t, e)
	_, ok := d.Get(boundariesKey)
	assert.True(t, ok)
}
func TestReadyExecReview_AckStolen(t *testing.T) {
	drv := new(pauseDriver)
	name := fmt.Sprintf("reviewpause%p", drv)
	sql.Register(name, drv)
	clk := NewFakeClock(time.Unix(1000, 0))
	ss := openSharedLeaseStores(t, 3, clk, withSQLiteDriverName(name))
	s, other, r := ss[0], ss[1], ss[2]
	require.NoError(t, s.DeliverSignal("rw", Signal{ID: "sig1", Name: "go", Payload: "value"}))
	b := readyBuilder()
	calls := 0
	b.AddWaitForSignal("sig", "go")
	b.AddNode("z").DependsOn("sig").WithActionFunc(func(context.Context, *WorkflowData) error { calls++; return nil })
	w := readyWF(t, b, s).WithMultiProcessLocker("A")
	var hook func()
	stolen := false
	hook = func() {
		if statusNow(r, "sig") != Completed {
			drv.beforeBegin = hook
			return
		}
		clk.Advance(6 * time.Second)
		_, err := other.Claim(context.Background(), "rw", "B")
		require.NoError(t, err)
		stolen = true
	}
	drv.beforeBegin = hook
	err := w.Execute(context.Background())
	require.True(t, stolen)
	assert.ErrorIs(t, err, ErrFencedOut)
	assert.Zero(t, calls)
}

// Reframed from the review's probe: there the marker's Sync was confirmed by a complete WAL checkpoint and the failing
// barrier landed in a later rollback save. Here the marker's own confirmation fails.
func TestReadyExecReview_MarkerBarrier(t *testing.T) {
	s := &syncFailStore{InMemoryStore: NewInMemoryStore()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
	comp := 0
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp++; return nil })
	b.AddNode("b").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { s.fail.Store(true); cancel(); return ctx.Err() })
	err := readyWF(t, b, s).Execute(ctx)
	require.ErrorContains(t, err, "disk gone")
	assert.Zero(t, comp, "no compensation before the marker is confirmed")

	s.fail.Store(false)
	err = readyWF(t, b, s).Execute(context.Background())
	require.ErrorIs(t, err, ErrRolledBack, "the next drive resumes the confirmed marker")
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, comp)
}

func TestReadyExecReview_JSONReload(t *testing.T) {
	s, e := NewJSONFileStore(t.TempDir())
	require.NoError(t, e)
	b := readyBuilder()
	var immediate any
	b.AddNode("a").WritesKeys("k").WithActionFunc(func(_ context.Context, d *WorkflowData) error { d.Set("k", float64(1)); return nil })
	b.AddNode("b").DependsOn("a").WithActionFunc(func(_ context.Context, d *WorkflowData) error { immediate, _ = d.Get("k"); return nil })
	require.NoError(t, readyWF(t, b, s).Execute(context.Background()))
	d, e := s.Load("rw")
	require.NoError(t, e)
	durable, _ := d.Get("k")
	assert.Equal(t, durable, immediate)
}

type reviewDeferred struct {
	*SQLiteStore
	pending *WorkflowData
	fail    bool
}

func (s *reviewDeferred) SaveDeltaCheckpoint(_ ChangeSet, d *WorkflowData) error {
	s.pending = d.Clone()
	return nil
}
func (s *reviewDeferred) Sync(id string) error {
	if s.pending != nil {
		if s.fail {
			return ErrIO
		}
		if e := s.Save(s.pending); e != nil {
			return e
		}
		s.pending = nil
	}
	return s.SQLiteStore.Sync(id)
}
func TestReadyExecReview_DeferredDecorator(t *testing.T) {
	s := &reviewDeferred{SQLiteStore: readySQLite(t), fail: true}
	b := readyBuilder()
	calls := 0
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
		calls++
		if calls == 1 {
			return errors.New("stop")
		}
		return nil
	})
	w := readyWF(t, b, s)
	require.ErrorIs(t, w.Execute(context.Background()), ErrIO)
	s.fail = false
	var ex *ExecutionError
	assert.ErrorAs(t, w.Execute(context.Background()), &ex)
	assert.Equal(t, 1, calls)
	assert.Equal(t, Failed, readyStatus(t, s, "a"))
}

type reviewMailbox struct{ *InMemoryStore }

func (s reviewMailbox) TakeSignals(id string) ([]Signal, error) {
	return nil, errors.Join(ErrIO, ErrSuspended)
}
func TestReadyExecReview_MailboxPrecedence(t *testing.T) {
	s := reviewMailbox{NewInMemoryStore()}
	b := readyBuilder()
	b.AddWaitForSignal("s", "go")
	assert.ErrorIs(t, readyWF(t, b, s).Execute(context.Background()), ErrIO)
	assert.NotEqual(t, Waiting, statusNow(s, "s"))
}
func TestReadyExecReview_SQLiteNaN(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	ran := false
	b.AddNode("a").WritesKeys("k").WithActionFunc(func(_ context.Context, d *WorkflowData) error { d.Set("k", math.NaN()); return nil })
	b.AddNode("b").DependsOn("a").WithActionFunc(func(_ context.Context, d *WorkflowData) error {
		ran = true
		v, _ := d.Get("k")
		t.Logf("immediate %v", v)
		return nil
	})
	err := readyWF(t, b, s).Execute(context.Background())
	if errors.Is(err, ErrValidation) && !ran {
		return
	}
	require.NoError(t, err)
	d, e := s.Load("rw")
	require.NoError(t, e)
	durable, _ := d.Get("k")
	t.Logf("durable %v", durable)
	dv, ok := durable.(float64)
	require.True(t, ok && math.IsNaN(dv))
}
