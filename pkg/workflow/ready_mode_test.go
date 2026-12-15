package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readyBuilder() *WorkflowBuilder {
	return NewWorkflowBuilder().WithWorkflowID("rw").WithExecutionMode(DurableReadyNodes)
}

func readyNoop() Action { return benchNoopAction() }

func TestReadyMode_UnknownModeFailsBuild(t *testing.T) {
	b := NewWorkflowBuilder().WithExecutionMode(ExecutionMode(7))
	b.AddNode("a").WithAction(readyNoop())
	_, err := b.Build()
	require.ErrorIs(t, err, ErrValidation)
}

func TestReadyMode_ReadyDeclarationsRequireReadyMode(t *testing.T) {
	b := NewWorkflowBuilder()
	b.AddNode("a").WithAction(readyNoop())
	b.AddNode("b").WithAction(readyNoop()).DependsOnSuccess("a")
	_, err := b.Build()
	require.ErrorIs(t, err, ErrValidation)

	b = NewWorkflowBuilder()
	b.AddNode("a").WithAction(readyNoop()).WritesKeys("k")
	_, err = b.Build()
	require.ErrorIs(t, err, ErrValidation)
}

func TestReadyMode_RefusesUnsupportedConstructs(t *testing.T) {
	child := func(t *testing.T) *DAG {
		cb := NewWorkflowBuilder()
		cb.AddNode("x").WithAction(readyNoop())
		d, err := cb.Build()
		require.NoError(t, err)
		return d
	}
	cases := map[string]func(*testing.T, *WorkflowBuilder){
		"fan-out": func(_ *testing.T, b *WorkflowBuilder) {
			b.AddFanOut("f", func(context.Context, *WorkflowData) ([]any, error) { return nil, nil }, readyNoop())
		},
		"inline sub-workflow": func(t *testing.T, b *WorkflowBuilder) { b.AddSubWorkflow("s", child(t)) },
		"parked sub-workflow": func(t *testing.T, b *WorkflowBuilder) { b.AddSubWorkflowParked("s", child(t)) },
		"queued sub-workflow": func(_ *testing.T, b *WorkflowBuilder) { b.AddSubWorkflowQueued("s", "child") },
		"merge action without write set": func(_ *testing.T, b *WorkflowBuilder) {
			b.AddChoice("c").When(func(*WorkflowData) bool { return true }, "p").Otherwise("q")
			b.AddNode("p").WithAction(readyNoop())
			b.AddNode("q").WithAction(readyNoop())
			b.AddMerge("m").From("p", "q").WithAction(readyNoop())
		},
		"two consumers of one signal": func(_ *testing.T, b *WorkflowBuilder) {
			b.AddWaitForSignal("w1", "go")
			b.AddWaitForSignalTimeout("w2", "go", time.Minute)
		},
		"success edge from a choice target": func(_ *testing.T, b *WorkflowBuilder) {
			b.AddChoice("c").When(func(*WorkflowData) bool { return true }, "p").Otherwise("q")
			b.AddNode("p").WithAction(readyNoop())
			b.AddNode("q").WithAction(readyNoop())
			b.AddNode("z").WithAction(readyNoop()).DependsOnSuccess("p")
		},
		"success edge from a merge": func(_ *testing.T, b *WorkflowBuilder) {
			b.AddChoice("c").When(func(*WorkflowData) bool { return true }, "p").Otherwise("q")
			b.AddNode("p").WithAction(readyNoop())
			b.AddNode("q").WithAction(readyNoop())
			b.AddMerge("m").From("p", "q")
			b.AddNode("z").WithAction(readyNoop()).DependsOnSuccess("m")
		},
		"reserved write key": func(_ *testing.T, b *WorkflowBuilder) {
			b.AddNode("a").WithAction(readyNoop()).WritesKeys("__mine__")
		},
		"empty write key": func(_ *testing.T, b *WorkflowBuilder) {
			b.AddNode("a").WithAction(readyNoop()).WritesKeys("")
		},
		"concurrent nodes writing one key": func(_ *testing.T, b *WorkflowBuilder) {
			b.AddNode("a").WithAction(readyNoop()).WritesKeys("k", "x")
			b.AddNode("b").WithAction(readyNoop()).WritesKeys("y", "k")
		},
		"a dependency of both kinds": func(_ *testing.T, b *WorkflowBuilder) {
			b.AddNode("a").WithAction(readyNoop())
			b.AddNode("b").WithAction(readyNoop()).DependsOn("a").DependsOnSuccess("a")
		},
	}
	for name, add := range cases {
		t.Run(name, func(t *testing.T) {
			b := readyBuilder()
			add(t, b)
			_, err := b.Build()
			require.ErrorIs(t, err, ErrValidation, "%v", err)
		})
	}
}

// The same merge with a declared write set builds.
func TestReadyMode_MergeWithAWriteSetBuilds(t *testing.T) {
	b := readyBuilder()
	b.AddChoice("c").When(func(*WorkflowData) bool { return true }, "p").Otherwise("q")
	b.AddNode("p").WithAction(readyNoop())
	b.AddNode("q").WithAction(readyNoop())
	b.AddMerge("m").From("p", "q").WithAction(readyNoop()).WritesKeys("joined")
	_, err := b.Build()
	require.NoError(t, err)
}

func TestReadyMode_OrderedNodesMayShareAWriteKey(t *testing.T) {
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WritesKeys("k")
	b.AddNode("m").WithAction(readyNoop()).DependsOn("a")
	b.AddNode("b").WithAction(readyNoop()).DependsOnSuccess("m").WritesKeys("k")
	_, err := b.Build()
	require.NoError(t, err)
}

// A level graph keeps its pre-M26 identity byte for byte (the structural digest); the same graph in ready mode has
// another identity, and the ready identity separates every scheduling choice it encodes.
func TestReadyMode_IdentitySeparatesSchedulingChoices(t *testing.T) {
	digest := func(mode ExecutionMode, f func(*WorkflowBuilder)) string {
		b := NewWorkflowBuilder().WithWorkflowID("rw").WithExecutionMode(mode)
		f(b)
		d, err := b.Build()
		require.NoError(t, err)
		return d.DefinitionDigest()
	}
	plain := func(b *WorkflowBuilder) {
		b.AddNode("a").WithAction(readyNoop())
		b.AddNode("b").WithAction(readyNoop()).DependsOn("a")
	}
	lb := NewWorkflowBuilder().WithWorkflowID("rw")
	plain(lb)
	ld, err := lb.Build()
	require.NoError(t, err)
	assert.Equal(t, ld.structuralDigest(), ld.DefinitionDigest(), "a level graph's identity is unchanged")
	assert.Equal(t, ld.DefinitionDigest(), digest(LevelExecution, plain))

	ready := digest(DurableReadyNodes, plain)
	assert.NotEqual(t, ld.DefinitionDigest(), ready)
	assert.NotEqual(t, ready, digest(DurableReadyNodes, func(b *WorkflowBuilder) {
		b.AddNode("a").WithAction(readyNoop())
		b.AddNode("b").WithAction(readyNoop()).DependsOnSuccess("a")
	}), "edge kind")
	assert.NotEqual(t, ready, digest(DurableReadyNodes, func(b *WorkflowBuilder) {
		b.AddNode("a").WithAction(readyNoop()).WritesKeys("k")
		b.AddNode("b").WithAction(readyNoop()).DependsOn("a")
	}), "write set")
	assert.NotEqual(t, ready, digest(DurableReadyNodes, func(b *WorkflowBuilder) {
		b.AddNode("a").WithAction(readyNoop()).WritesKeys()
		b.AddNode("b").WithAction(readyNoop()).DependsOn("a")
	}), "an empty declared write set")

	mergeRole := func(tail, ordering string) func(*WorkflowBuilder) {
		return func(b *WorkflowBuilder) {
			b.AddChoice("c").When(func(*WorkflowData) bool { return true }, "p").Otherwise("q")
			b.AddNode("p").WithAction(readyNoop())
			b.AddNode("q").WithAction(readyNoop())
			b.AddMerge("m").From(tail).DependsOn(ordering)
		}
	}
	assert.Equal(t, digest(LevelExecution, mergeRole("p", "q")), digest(LevelExecution, mergeRole("q", "p")),
		"level identity is unchanged (documented: it does not encode merge roles)")
	assert.NotEqual(t, digest(DurableReadyNodes, mergeRole("p", "q")), digest(DurableReadyNodes, mergeRole("q", "p")),
		"merge tail vs ordering dependency")

	choiceOrder := func(first, second string) func(*WorkflowBuilder) {
		return func(b *WorkflowBuilder) {
			b.AddChoice("c").When(func(*WorkflowData) bool { return true }, first).When(func(*WorkflowData) bool { return true }, second)
			b.AddNode("p").WithAction(readyNoop())
			b.AddNode("q").WithAction(readyNoop())
		}
	}
	assert.NotEqual(t, digest(DurableReadyNodes, choiceOrder("p", "q")), digest(DurableReadyNodes, choiceOrder("q", "p")),
		"choice routing order")
}

// A ready graph opts into the versioned identity even without a semantic version.
func TestReadyMode_GraphUsesDefinitionIdentity(t *testing.T) {
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	d, err := b.Build()
	require.NoError(t, err)
	assert.True(t, d.usesDefinitionIdentity())
}

// A retained ChoiceBuilder or MergeBuilder cannot change a built ready graph.
func TestReadyMode_RetainedBuildersCannotChangeTheBuiltGraph(t *testing.T) {
	b := readyBuilder()
	c := b.AddChoice("c").When(func(*WorkflowData) bool { return true }, "p").Otherwise("q")
	b.AddNode("p").WithAction(readyNoop())
	b.AddNode("q").WithAction(readyNoop())
	b.AddNode("r").WithAction(readyNoop())
	m := b.AddMerge("m").From("p", "q")
	d, err := b.Build()
	require.NoError(t, err)
	id := d.DefinitionDigest()
	before, ok := d.nodes["m"].action.(*mergeAction)
	require.True(t, ok)
	cbefore, ok := d.nodes["c"].action.(*choiceAction)
	require.True(t, ok)

	m.WithActionFunc(func(context.Context, *WorkflowData) error { return nil }).From("r")
	c.When(func(*WorkflowData) bool { return false }, "r")

	assert.Nil(t, before.userAction)
	assert.Equal(t, []string{"p", "q"}, before.tails)
	assert.Len(t, cbefore.branches, 1)
	assert.Equal(t, id, d.DefinitionDigest())
}

// Every drive entry point refuses a ready graph before touching the store or running anything.
func TestReadyMode_ExecutionFailsClosed(t *testing.T) {
	ran := 0
	build := func(t *testing.T, s WorkflowStore) *Workflow {
		b := readyBuilder()
		b.AddNode("a").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { ran++; return nil }))
		d, err := b.Build()
		require.NoError(t, err)
		return &Workflow{WorkflowID: "rw", Store: s, dag: d}
	}
	ctx := context.Background()
	s := mkFaultStore(t, WithMultiProcess())

	d := build(t, nil).dag
	require.ErrorIs(t, d.Execute(ctx, NewWorkflowData("rw")), errReadyExecutionUnavailable)

	w := build(t, s).WithMultiProcessLocker("A")
	require.ErrorIs(t, w.Execute(ctx), errReadyExecutionUnavailable)
	_, err := w.Tick(ctx, time.Now())
	require.ErrorIs(t, err, errReadyExecutionUnavailable)
	require.ErrorIs(t, w.DeliverAndResume(ctx, Signal{ID: "sig-1", Name: "go"}), errReadyExecutionUnavailable)
	_, err = s.Load("rw")
	require.ErrorIs(t, err, ErrNotFound, "nothing written")
	tok, err := s.Claim(ctx, "rw", "B")
	require.NoError(t, err)
	assert.Equal(t, int64(1), int64(tok), "no claim was taken before the refusal")
	assert.Zero(t, ran)

	sigs, err := s.TakeSignals("rw")
	require.NoError(t, err)
	assert.Empty(t, sigs, "no signal delivered")

	b := NewWorkflowBuilder()
	b.AddSubWorkflow("child", d)
	_, err = b.Build()
	require.ErrorIs(t, err, ErrValidation, "a ready graph cannot be a sub-workflow")
}

// dispatch refuses a ready graph from its factory before seeding or driving it.
func TestReadyMode_DispatchRefusesAReadyGraph(t *testing.T) {
	s := openSharedLeaseStores(t, 1, NewFakeClock(time.Unix(1000, 0)))[0]
	reg := NewRegistry()
	ran := 0
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		b := readyBuilder()
		b.AddNode("a").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { ran++; return nil }))
		return b.Build()
	}))
	_, err := s.Enqueue("rw", "job", []byte(`{"k":1}`))
	require.NoError(t, err)
	res, err := dispatch(context.Background(), s, reg, "A", "", "", 3)
	require.ErrorIs(t, err, errReadyExecutionUnavailable)
	assert.Equal(t, DispositionLeftClaimed, res.Disposition)
	assert.False(t, res.Executed)
	stored, err := s.DispatchOutcome(context.Background(), res.WorkflowID, res.ClaimSequence)
	require.NoError(t, err)
	assert.Equal(t, DispositionLeftClaimed, stored.Disposition)
	assert.False(t, stored.Executed, "the stored receipt records that nothing executed")
	assert.Zero(t, ran)
	_, err = s.Load("rw")
	require.ErrorIs(t, err, ErrNotFound, "no seed written")
}

// A reclaimed child with an unfinished rollback, met by a worker whose registry now builds a ready graph, stays
// claimed (no terminal write, no parent wake); a worker that can run it later reclaims it and finishes the rollback.
func TestReadyMode_DispatchLeavesAnUnsupportedRunForACapableWorker(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	stores := openSharedLeaseStores(t, 2, clk)
	old, s := stores[0], stores[1]
	compensated := 0
	level := NewRegistry()
	require.NoError(t, level.Register("job", func() (*DAG, error) {
		b := NewWorkflowBuilder()
		b.AddNode("step").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { compensated++; return nil })
		return b.Build()
	}))
	ready := NewRegistry()
	require.NoError(t, ready.Register("job", func() (*DAG, error) {
		b := readyBuilder()
		b.AddNode("step").WithAction(readyNoop()).WithCompensation(readyNoop())
		return b.Build()
	}))
	_, err := old.EnqueueSubWorkflow("rw", "job", nil, "parent", "done", 1)
	require.NoError(t, err)
	_, err = old.ClaimNext("legacy", "job")
	require.NoError(t, err)
	d := NewWorkflowData("rw")
	d.SetNodeStatus("step", Completed)
	d.SetRollingBack(true)
	d.SetTriggerCause(TriggerFailure)
	require.NoError(t, old.Save(d))
	clk.Advance(6 * time.Second)

	res, err := dispatch(context.Background(), s, ready, "A", "", "", 3)
	require.ErrorIs(t, err, errReadyExecutionUnavailable)
	assert.Equal(t, DispositionLeftClaimed, res.Disposition)
	sigs, err := s.TakeSignals("parent")
	require.NoError(t, err)
	assert.Empty(t, sigs, "the parent is not woken")

	clk.Advance(6 * time.Second)
	res, err = dispatch(context.Background(), s, level, "B", "", "", 3)
	require.ErrorIs(t, err, ErrRolledBack)
	assert.Equal(t, DispositionFailed, res.Disposition)
	assert.Equal(t, 1, compensated, "the capable worker finished the rollback")
}

// A level parent does not enqueue a new queued child whose type builds a ready graph.
func TestReadyMode_QueuedReadyChildIsNotEnqueued(t *testing.T) {
	s := openSharedLeaseStores(t, 1, NewFakeClock(time.Unix(1000, 0)))[0]
	reg := NewRegistry()
	require.NoError(t, reg.Register("ready", func() (*DAG, error) {
		b := readyBuilder()
		b.AddNode("step").WithAction(readyNoop())
		return b.Build()
	}))
	b := NewWorkflowBuilder().WithWorkflowID("parent")
	b.AddSubWorkflowQueued("sub", "ready")
	dag, err := b.Build()
	require.NoError(t, err)
	w := &Workflow{WorkflowID: "parent", Store: s, dag: dag, registry: reg}
	require.ErrorIs(t, w.Execute(context.Background()), errReadyExecutionUnavailable)
	_, _, _, exists, err := s.queueChildTypeInput(SubWorkflowChildID("parent", "sub"))
	require.NoError(t, err)
	assert.False(t, exists, "no queue row")
}

// Keys are encoded one by one: a key containing NUL is not two keys, and a duplicate key is the same set.
func TestReadyMode_WriteSetIdentityIsUnambiguous(t *testing.T) {
	digest := func(keys ...string) string {
		b := readyBuilder()
		b.AddNode("n").WithAction(readyNoop()).WritesKeys(keys...)
		d, err := b.Build()
		require.NoError(t, err)
		return d.DefinitionDigest()
	}
	assert.NotEqual(t, digest("a", "b"), digest("a\x00b"))
	assert.Equal(t, digest("a", "b"), digest("b", "a", "a"))
}

// The edge budget counts a ready graph's final edges, reconvergence's synthetic choice->merge edge included.
func TestReadyMode_BudgetCountsSyntheticEdges(t *testing.T) {
	b := readyBuilder().WithDefinitionBudget(DefinitionBudget{MaxEdges: 4})
	b.AddChoice("c").When(func(*WorkflowData) bool { return true }, "p").Otherwise("q")
	b.AddNode("p").WithAction(readyNoop())
	b.AddNode("q").WithAction(readyNoop())
	b.AddMerge("m").From("p", "q")
	_, err := b.Build()
	require.ErrorIs(t, err, ErrValidation)
}

// Writers of one key: ordered through a chain (not directly) is fine; a third unordered writer is refused even when
// the first two are ordered.
func TestReadyMode_WriteKeyOrderingIsTransitive(t *testing.T) {
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WritesKeys("k")
	b.AddNode("m1").WithAction(readyNoop()).DependsOn("a")
	b.AddNode("m2").WithAction(readyNoop()).DependsOn("m1")
	b.AddNode("z").WithAction(readyNoop()).DependsOn("m2").WritesKeys("k")
	_, err := b.Build()
	require.NoError(t, err)

	b = readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WritesKeys("k")
	b.AddNode("z").WithAction(readyNoop()).DependsOn("a").WritesKeys("k")
	b.AddNode("y").WithAction(readyNoop()).DependsOn("a").WritesKeys("k")
	_, err = b.Build()
	require.ErrorIs(t, err, ErrValidation)
}
