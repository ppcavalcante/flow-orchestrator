package workflow

// Reproducers from the R3d-1 review (round 3), kept as regression tests.

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResumableReview3_NestedSameWorkflow(t *testing.T) {
	s := NewInMemoryStore()
	d := NewWorkflowData("rw")
	d.setReserved(defDigestKey, "old")
	require.NoError(t, s.Save(d))
	child, stop := context.WithCancel(context.Background())
	stop()
	b := readyBuilder()
	b.AddNode("caller").WithAction(readyNoop())
	w := readyWF(t, b, s)
	var nested error
	w.WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { nested = w.ExecuteResumable(child); return nested })
	err := w.ExecuteResumable(context.Background())
	require.ErrorIs(t, nested, ErrInterrupted)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrInterrupted)
}

type reviewD1cReason []string

func (r reviewD1cReason) Error() string { return r[0] }
func TestResumableReview3_UncomparableCause(t *testing.T) {
	host, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	s := NewInMemoryStore()
	b := readyBuilder()
	comp := 0
	b.AddNode("step").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp++; return nil })
	// Adapted to the documented contract: errors.Is cannot match a non-comparable cause, so an action returns
	// ctx.Err() under such a cause. The interruption still keeps the reason (text and errors.As).
	b.AddNode("a").DependsOn("step").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		cancel(reviewD1cReason{"shutdown"})
		return ctx.Err()
	})
	err := readyWF(t, b, s).ExecuteResumable(host)
	assert.ErrorIs(t, err, ErrInterrupted)
	var reason reviewD1cReason
	assert.ErrorAs(t, err, &reason)
	assert.NotErrorIs(t, err, ErrRolledBack)
	assert.Zero(t, comp)
}
func TestResumableReview3_LostBeforeEffects(t *testing.T) {
	for _, saga := range []bool{false, true} {
		name := "success"
		if saga {
			name = "failure"
		}
		t.Run(name, func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1000, 0))
			ss := openSharedLeaseStores(t, 3, clk, SQLiteBatched(100))
			pinWAL(t, ss[0], ss[2])
			host, cancel := context.WithCancel(context.Background())
			defer cancel()
			b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
			stealAfter, stolen, effects := 0, false, 0
			durabilityBarrierHook = func(_ *sql.Conn) error {
				if stealAfter == 0 {
					return nil
				}
				stealAfter--
				if stealAfter != 0 {
					return nil
				}
				clk.Advance(6 * time.Second)
				_, e := ss[1].Claim(context.Background(), "rw", "other")
				if e != nil {
					return e
				}
				stolen = true
				return nil
			}
			t.Cleanup(func() { durabilityBarrierHook = nil })
			if saga {
				b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { effects++; return nil })
				b.AddNode("z").WithActionFunc(func(context.Context, *WorkflowData) error {
					stealAfter = 2
					cancel()
					return errors.New("provider declined")
				})
			} else {
				b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { stealAfter = 1; return nil })
				b.AddNode("z").DependsOn("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { effects++; cancel(); return ctx.Err() })
			}
			err := readyWF(t, b, ss[0]).WithMultiProcessLocker("worker").ExecuteResumable(host)
			require.True(t, stolen)
			assert.ErrorIs(t, err, ErrFencedOut)
			assert.Zero(t, effects)
		})
	}
}

type reviewD1cLocker struct{ child *Workflow }

func (l reviewD1cLocker) Acquire(context.Context, string) (func(), error) {
	host, cancel := context.WithCancel(context.Background())
	cancel()
	return nil, l.child.ExecuteResumable(host)
}
func TestResumableReview3_NestedLocker(t *testing.T) {
	s := NewInMemoryStore()
	ib := readyBuilder().WithWorkflowID("inner")
	ib.AddNode("child").WithAction(readyNoop())
	b := readyBuilder()
	b.AddNode("outer").WithAction(readyNoop())
	w := readyWF(t, b, s)
	w.Locker = reviewD1cLocker{readyWF(t, ib, s)}
	err := w.ExecuteResumable(context.Background())
	require.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, ErrInterrupted)
}
