package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Losing the definition for just one reclaim must not free a run that
// still owes compensation. Repairing the registry must let it finish.
func TestLegacyReview_FactoryUnavailableDuringRollback(t *testing.T) {
	a, b, drv, clk := legacySagaQueue(t)
	reg, undos, _ := legacySagaReg(t, false, nil, func() { drv.failBegins.Store(2) })
	ctx := context.Background()
	first, err := RunNextResult(ctx, a, reg, "A")
	require.ErrorContains(t, err, "failed to save rollback state")
	require.Equal(t, DispositionLeftClaimed, first.Disposition)
	require.Equal(t, Completed, journalStatus(t, a, "a"))
	d, err := a.Load("wf")
	require.NoError(t, err)
	require.True(t, d.IsRollingBack())
	bad := NewRegistry()
	fault := errors.New("unavailable")
	require.NoError(t, bad.Register("saga", func() (*DAG, error) { return nil, fault }))
	clk.Advance(6 * time.Second)
	next, err := RunNextResult(ctx, b, bad, "B")
	require.ErrorIs(t, err, fault)
	require.False(t, next.Executed)
	require.Equal(t, DispositionLeftClaimed, next.Disposition)
	require.Equal(t, wqClaimed, wqState(t, b, "wf"))
	require.EqualValues(t, 1, undos.Load())
	clk.Advance(6 * time.Second)
	last, err := RunNextResult(ctx, a, reg, "C")
	require.ErrorIs(t, err, ErrRolledBack)
	require.Equal(t, DispositionFailed, last.Disposition)
	require.EqualValues(t, 2, undos.Load())
	require.Equal(t, Compensated, journalStatus(t, a, "a"))
}

// A level rollback that cannot publish the final partition retains the key
// and its attempt count, but must let another type use the only slot.
func TestLegacyReview_HoldFreesSlot(t *testing.T) {
	a, b, drv, clk := legacySagaQueue(t)
	a.caps = Caps{Global: 1}
	b.caps = Caps{Global: 1}
	reg, undos, _ := legacySagaReg(t, false, nil, func() { drv.failBegins.Store(2) })
	ctx := context.Background()
	first, err := RunNextResult(ctx, a, reg, "A")
	require.ErrorContains(t, err, "failed to save rollback state")
	require.Equal(t, DispositionLeftClaimed, first.Disposition)
	receipt, err := b.DispatchOutcome(ctx, "wf", first.ClaimSequence)
	require.NoError(t, err)
	require.Equal(t, first, receipt)
	_, err = b.Enqueue("other", "job", nil)
	require.NoError(t, err)
	item, err := b.ClaimNext("B", "job")
	require.NoError(t, err)
	require.Equal(t, "other", item.WorkflowID)
	var attempts int
	require.NoError(t, b.db.QueryRow("SELECT attempts FROM work_queue WHERE workflow_id='wf'").Scan(&attempts))
	require.Equal(t, 1, attempts)
	clk.Advance(6 * time.Second)
	// Keep the competing slot live past the original claim's lapse.
	require.NoError(t, b.Renew(item.WorkflowID, item.Token))
	next, err := RunNextResult(ctx, a, reg, "C")
	require.NoError(t, err)
	require.Equal(t, DispositionNoWork, next.Disposition)
	require.EqualValues(t, 1, undos.Load())
	ok, err := b.MarkDone(item.WorkflowID)
	require.NoError(t, err)
	require.True(t, ok)
	last, err := RunNextResult(ctx, a, reg, "D")
	require.ErrorIs(t, err, ErrRolledBack)
	require.Equal(t, DispositionFailed, last.Disposition)
	require.EqualValues(t, 2, undos.Load())
}
