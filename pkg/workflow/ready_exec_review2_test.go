package workflow

// Reproducers from the R3c review (round 2), kept as regression tests.

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadyExecReview2_ChoiceOutput(t *testing.T) {
	s := NewInMemoryStore()
	b := readyBuilder()
	b.AddChoice("c").When(func(d *WorkflowData) bool { d.SetOutput("c", "forged"); return true }, "p").Otherwise("q")
	b.AddNode("p").WithAction(readyNoop())
	b.AddNode("q").WithAction(readyNoop())
	b.AddMerge("m").From("p", "q")
	err := readyWF(t, b, s).Execute(context.Background())
	assert.Error(t, err)
	d, e := s.Load("rw")
	require.NoError(t, e)
	v, ok := d.GetOutput("c")
	assert.False(t, ok, "choice published %v", v)
}
func TestReadyExecReview2_MigrationBeforeValidation(t *testing.T) {
	s := readySQLite(t)
	d := NewWorkflowData("rw")
	d.setReserved(defDigestKey, "old")
	require.NoError(t, s.Save(d))
	b := readyBuilder()
	runs := 0
	b.AddNode("a").WithActionFunc(func(_ context.Context, d *WorkflowData) error {
		runs++
		v, _ := d.Get("k")
		t.Logf("ran with k=%v", v)
		return nil
	})
	w := readyWF(t, b, s).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error { d.Set("k", math.NaN()); return nil })
	require.ErrorIs(t, w.Execute(context.Background()), ErrValidation)
	persisted, e := s.Load("rw")
	require.NoError(t, e)
	got, _ := persisted.Get(defDigestKey)
	assert.Equal(t, "old", got)
	assert.ErrorIs(t, w.Execute(context.Background()), ErrValidation)
	assert.Zero(t, runs)
}
func TestReadyExecReview2_JSONKeys(t *testing.T) {
	s, e := NewJSONFileStore(t.TempDir())
	require.NoError(t, e)
	b := readyBuilder()
	for n, k := range map[string]string{"a": "k\xfe", "b": "k\xff"} {
		b.AddNode(n).WritesKeys(k).WithActionFunc(func(_ context.Context, d *WorkflowData) error { d.Set(k, n); return nil })
	}
	w, e := FromBuilder(b.WithStore(s))
	if errors.Is(e, ErrValidation) {
		return
	}
	require.NoError(t, e)
	err := w.Execute(context.Background())
	if errors.Is(err, ErrValidation) {
		return
	}
	require.NoError(t, err)
	d, e := s.Load("rw")
	require.NoError(t, e)
	t.Logf("persisted keys=%q", d.Keys())
	for n, k := range map[string]string{"a": "k\xfe", "b": "k\xff"} {
		v, _ := d.Get(k)
		assert.Equal(t, n, v)
	}
}
func TestReadyExecReview2_CancelledSagaTimer(t *testing.T) {
	s := readySQLite(t)
	clk := NewFakeClock(time.Unix(1000, 0))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
	b.AddTimer("b", time.Hour)
	b.AddNode("z").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { cancel(); return ctx.Err() })
	w := readyWF(t, b, s).WithClock(clk)
	require.ErrorIs(t, w.Execute(ctx), ErrRolledBack)
	now := clk.Now().Add(2 * time.Hour)
	due, e := w.DueTimers(now)
	require.NoError(t, e)
	assert.Empty(t, due)
	fired, e := w.Tick(context.Background(), now)
	assert.False(t, fired)
	assert.NoError(t, e)
}
func TestReadyExecReview2_NaNOutput(t *testing.T) {
	s := NewInMemoryStore()
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(_ context.Context, d *WorkflowData) error { d.SetOutput("a", math.NaN()); return nil })
	err := readyWF(t, b, s).Execute(context.Background())
	assert.ErrorIs(t, err, ErrValidation)
	d, e := s.Load("rw")
	require.NoError(t, e)
	v, ok := d.GetOutput("a")
	assert.False(t, ok, "published %v", v)
}
func TestReadyExecReview2_PinnedReaderMarker(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	ss := openSharedLeaseStores(t, 2, clk, SQLiteBatched(10))
	s := ss[0]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
	comp := 0
	pinWAL(t, s, ss[1])
	_, fail := countBarriers(t)
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp++; return nil })
	b.AddNode("b").WithActionFunc(func(ctx context.Context, d *WorkflowData) error {
		*fail = errors.New("marker barrier")
		cancel()
		return ctx.Err()
	})
	w := readyWF(t, b, s).WithMultiProcessLocker("A")
	err := w.Execute(ctx)
	require.ErrorIs(t, err, ErrIO)
	require.Zero(t, comp)
	*fail = nil
	d, e := s.Load("rw")
	require.NoError(t, e)
	assert.True(t, d.IsRollingBack())
	assert.Equal(t, TriggerCanceled, d.TriggerCause())
	require.ErrorIs(t, w.Execute(context.Background()), ErrRolledBack)
	assert.Equal(t, 1, comp)
}

func TestReadyExecReview2_JSONNodeName(t *testing.T) {
	s, e := NewJSONFileStore(t.TempDir())
	require.NoError(t, e)
	b := readyBuilder()
	calls := 0
	b.AddNode("n\xff").WithActionFunc(func(context.Context, *WorkflowData) error { calls++; return nil })
	w, e := FromBuilder(b.WithStore(s))
	if errors.Is(e, ErrValidation) {
		return
	}
	require.NoError(t, e)
	err := w.Execute(context.Background())
	if errors.Is(err, ErrValidation) && calls == 0 {
		return
	}
	require.NoError(t, err)
	require.NoError(t, w.Execute(context.Background()))
	assert.Equal(t, 1, calls)
}
func TestReadyExecReview2_JSONString(t *testing.T) {
	s, e := NewJSONFileStore(t.TempDir())
	require.NoError(t, e)
	b := readyBuilder()
	var immediate, immediateOut any
	b.AddNode("a").WritesKeys("k").WithActionFunc(func(_ context.Context, d *WorkflowData) error {
		d.Set("k", "v\xfe")
		d.SetOutput("a", "o\xff")
		return nil
	})
	b.AddNode("b").DependsOn("a").WithActionFunc(func(_ context.Context, d *WorkflowData) error {
		immediate, _ = d.Get("k")
		immediateOut, _ = d.GetOutput("a")
		return nil
	})
	err := readyWF(t, b, s).Execute(context.Background())
	if errors.Is(err, ErrValidation) && immediate == nil {
		return
	}
	require.NoError(t, err)
	d, e := s.Load("rw")
	require.NoError(t, e)
	durable, _ := d.Get("k")
	durableOut, _ := d.GetOutput("a")
	assert.Equal(t, durable, immediate)
	assert.Equal(t, durableOut, immediateOut)
}

type reviewPrecommit struct {
	*InMemoryStore
	fail bool
}

func (s *reviewPrecommit) SaveCheckpoint(d *WorkflowData) error {
	if s.fail {
		return ErrIO
	}
	return s.InMemoryStore.SaveCheckpoint(d)
}
func TestReadyExecReview2_PrecommitEffectReplays(t *testing.T) {
	s := &reviewPrecommit{NewInMemoryStore(), true}
	calls := 0
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { calls++; return nil })
	w := readyWF(t, b, s)
	require.ErrorIs(t, w.Execute(context.Background()), ErrIO)
	s.fail = false
	require.NoError(t, w.Execute(context.Background()))
	assert.Equal(t, 2, calls)
}
