package workflow

// Reproducers from the R3d-1 review (round 4), kept as regression tests.

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResumableReview4_LostDuringIdentityBarrier(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	ss := openSharedLeaseStores(t, 2, clk, SQLiteBatched(100))
	barriers, effects := 0, 0
	stolen := false
	durabilityBarrierHook = func(_ *sql.Conn) error {
		barriers++
		if barriers != 2 {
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
	b := readyBuilder()
	b.AddNode("first").WithActionFunc(func(context.Context, *WorkflowData) error { effects++; return nil })
	err := readyWF(t, b, ss[0]).WithMultiProcessLocker("worker").ExecuteResumable(context.Background())
	require.True(t, stolen)
	assert.ErrorIs(t, err, ErrFencedOut)
	assert.Zero(t, effects)
}

type reviewD1dReason struct{ Details any }

func (r reviewD1dReason) Error() string { return "shutdown" }
func TestResumableReview4_CauseWithInterfaceField(t *testing.T) {
	host, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		cancel(reviewD1dReason{Details: []string{"shutdown"}})
		return context.Cause(ctx)
	})
	err := readyWF(t, b, NewInMemoryStore()).ExecuteResumable(host)
	var ee *ExecutionError
	require.ErrorAs(t, err, &ee)
	assert.NotErrorIs(t, err, ErrInterrupted)
}
