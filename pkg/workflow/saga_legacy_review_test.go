package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// CRASH-EQUIVALENT (M26 R5 ruling, re-specified from the review's NoReplayAfterMarkerFault): when the rollback
// marker never committed, nothing of the failure or the rollback is durable, so the reclaim resumes forward exactly as
// after a crash — at-least-once: the failing node runs again (and here succeeds), and level-0's compensable sibling,
// whose completion was in the uncheckpointed failing level, runs again too. No compensation runs.
func TestLegacyReview_UncommittedMarkerReplaysForward(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sameLevel bool // a and b in one level (T3), else b depends on a (T1)
		wantARuns int32
	}{{"T1-dependent", false, 1}, {"T3-same-level", true, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			a, b, drv, clk := legacySagaQueue(t)
			var aRuns, calls, undos atomic.Int32
			reg := NewRegistry()
			require.NoError(t, reg.Register("saga", func() (*DAG, error) {
				g := NewWorkflowBuilder()
				g.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { aRuns.Add(1); return nil }).
					WithCompensationFunc(func(context.Context, *WorkflowData) error { undos.Add(1); return nil })
				nb := g.AddNode("b").WithAction(ActionFunc(func(context.Context, *WorkflowData) error {
					if calls.Add(1) == 1 {
						drv.failBegins.Store(1)
						return errors.New("first failure")
					}
					return nil
				}))
				if !tc.sameLevel {
					nb.DependsOn("a")
				}
				return g.Build()
			}))
			ctx := context.Background()
			first, err := RunNextResult(ctx, a, reg, "A")
			require.ErrorContains(t, err, "failed to persist rollback marker")
			require.Equal(t, DispositionLeftClaimed, first.Disposition)
			rb, debt, err := sagaJournalState(ctx, a.db, "wf")
			require.NoError(t, err)
			require.False(t, rb)
			require.Zero(t, debt, "no debt: the marker never committed")
			require.Zero(t, undos.Load())
			clk.Advance(6 * time.Second)
			next, err := RunNextResult(ctx, b, reg, "B")
			require.NoError(t, err)
			require.Equal(t, DispositionDone, next.Disposition)
			require.EqualValues(t, 2, calls.Load(), "at-least-once: the failing node is replayed like after a crash")
			require.Equal(t, tc.wantARuns, aRuns.Load())
			require.Zero(t, undos.Load())
		})
	}
}

// Exercise the actual inline path and both journals, not a constructed error tree.
func TestLegacyReview_InlineFinalSave(t *testing.T) {
	a, b, drv, clk := legacySagaQueue(t)
	child, undos, _ := legacySagaReg(t, false, nil, func() { drv.failBegins.Store(2) })
	entry, ok := child.lookup("saga")
	require.True(t, ok)
	reg := NewRegistry()
	require.NoError(t, reg.Register("saga", func() (*DAG, error) {
		sub, err := entry.build(nil)
		if err != nil {
			return nil, err
		}
		g := NewWorkflowBuilder()
		g.AddSubWorkflow("sub", sub)
		return g.Build()
	}))
	ctx := context.Background()
	first, err := RunNextResult(ctx, a, reg, "A")
	require.ErrorContains(t, err, "failed to save rollback state")
	id := SubWorkflowChildID("wf", "sub")
	childData, err := a.Load(id)
	require.NoError(t, err)
	require.True(t, childData.IsRollingBack())
	st, ok := childData.GetNodeStatus("a")
	require.True(t, ok)
	require.Equal(t, Completed, st)
	require.EqualValues(t, 1, undos.Load())
	require.Equal(t, DispositionLeftClaimed, first.Disposition, "the parent must retain its obligation to the child")
	clk.Advance(6 * time.Second)
	next, err := RunNextResult(ctx, b, reg, "B")
	require.Error(t, err)
	require.Equal(t, DispositionFailed, next.Disposition)
	childData, err = b.Load(id)
	require.NoError(t, err)
	st, ok = childData.GetNodeStatus("a")
	require.True(t, ok)
	require.Equal(t, Compensated, st)
	require.EqualValues(t, 2, undos.Load())
}
