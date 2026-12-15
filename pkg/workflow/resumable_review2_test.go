package workflow

// Reproducers from the R3d-1 review (round 2), kept as regression tests.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResumableReview2_ClaimLostInsideInterruptSync(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	ss := openSharedLeaseStores(t, 3, clk, SQLiteBatched(100))
	pinWAL(t, ss[0], ss[2])
	host, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := readyBuilder()
	armed, stolen := false, false
	durabilityBarrierHook = func(_ *sql.Conn) error {
		if !armed {
			return nil
		}
		armed = false
		clk.Advance(6 * time.Second)
		_, e := ss[1].Claim(context.Background(), "rw", "other")
		if e != nil {
			return e
		}
		stolen = true
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { armed = true; cancel(); return ctx.Err() })
	err := readyWF(t, b, ss[0]).WithMultiProcessLocker("worker").ExecuteResumable(host)
	require.True(t, stolen)
	assert.ErrorIs(t, err, ErrFencedOut)
	assert.NotErrorIs(t, err, ErrInterrupted)
}
func TestResumableReview2_WrappingCause(t *testing.T) {
	for _, lock := range []bool{false, true} {
		host, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		cause := fmt.Errorf("closing for update: %w", context.Canceled)
		b := readyBuilder()
		b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { cancel(cause); return ctx.Err() })
		w := readyWF(t, b, NewInMemoryStore())
		if lock {
			w.Locker = ctxLocker{}
			cancel(cause)
		}
		err := w.ExecuteResumable(host)
		require.ErrorIs(t, err, ErrInterrupted)
		require.ErrorIs(t, err, context.Canceled)
		assert.ErrorIs(t, err, cause)
	}
}
func TestResumableReview2_InheritedTimeout(t *testing.T) {
	s := NewInMemoryStore()
	innerB := readyBuilder().WithWorkflowID("inner")
	comp := 0
	innerB.AddNode("step").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp++; return nil })
	innerB.AddNode("slow").DependsOn("step").WithTimeout(5 * time.Second).WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { <-ctx.Done(); return ctx.Err() })
	inner := readyWF(t, innerB, s)
	var innerErr error
	b := readyBuilder()
	b.AddNode("caller").WithTimeout(100 * time.Millisecond).WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		innerErr = inner.ExecuteResumable(ctx)
		return ctx.Err()
	})
	err := readyWF(t, b, s).ExecuteResumable(context.Background())
	var ee *ExecutionError
	require.ErrorAs(t, err, &ee)
	assert.ErrorIs(t, innerErr, ErrInterrupted)
	assert.NotErrorIs(t, innerErr, ErrRolledBack)
	assert.Zero(t, comp)
	d, e := s.Load("inner")
	require.NoError(t, e)
	assert.False(t, d.IsRollingBack())
}
func TestResumableReview2_JoinedDomainLoss(t *testing.T) {
	s := NewInMemoryStore()
	innerB := readyBuilder().WithWorkflowID("inner")
	childCtx, stop := context.WithCancel(context.Background())
	defer stop()
	innerB.AddNode("child").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { stop(); return ctx.Err() })
	inner := readyWF(t, innerB, s)
	b := readyBuilder()
	domain := errors.New("provider declined")
	b.AddNode("caller").WithActionFunc(func(context.Context, *WorkflowData) error {
		return errors.Join(domain, inner.ExecuteResumable(childCtx))
	})
	err := readyWF(t, b, s).ExecuteResumable(context.Background())
	var ee *ExecutionError
	require.ErrorAs(t, err, &ee)
	assert.NotErrorIs(t, err, ErrInterrupted)
	assert.ErrorIs(t, err, domain)
}
func TestResumableReview2_MigrationInterruption(t *testing.T) {
	s := NewInMemoryStore()
	d := NewWorkflowData("rw")
	d.setReserved(defDigestKey, "old")
	require.NoError(t, s.Save(d))
	childCtx, stop := context.WithCancel(context.Background())
	defer stop()
	ib := readyBuilder().WithWorkflowID("inner")
	ib.AddNode("child").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { stop(); return ctx.Err() })
	inner := readyWF(t, ib, s)
	b := readyBuilder()
	b.AddNode("caller").WithAction(readyNoop())
	w := readyWF(t, b, s).WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { return inner.ExecuteResumable(childCtx) })
	err := w.ExecuteResumable(context.Background())
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrInterrupted)
}
func TestResumableReview2_LegacyExecuteKeepsIllegalSuspension(t *testing.T) {
	host, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewInMemoryStore()
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		cancel()
		return errors.Join(ctx.Err(), ErrSuspended)
	})
	err := readyWF(t, b, s).Execute(host)
	var ee *ExecutionError
	assert.ErrorAs(t, err, &ee)
	assert.Equal(t, Failed, statusNow(s, "a"))
}
