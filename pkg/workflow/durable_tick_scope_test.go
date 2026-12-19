package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A Tick can advance one attempt using its supplied instant. The next
// deferral is measured from the live clock, even when a host carries the
// action context into a later call on the same workflow.
func TestReviewR4b3c_TickOfferConsumed(t *testing.T) {
	s := readySQLite(t)
	p := ddPolicy(3)
	p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
	var calls atomic.Int32
	resume := make(chan context.Context, 1)
	w := ddWorkflow(t, s, p, func(ctx context.Context, _ *WorkflowData) error {
		switch calls.Add(1) {
		case 1:
			return errors.New("first")
		case 2:
			resume <- context.WithoutCancel(ctx)
			return errors.New("second")
		default:
			return nil
		}
	}, nil)
	clk := NewFakeClock(dtEpoch)
	w.Clock = clk
	dtDeferred(t, w)
	fired, err := w.Tick(t.Context(), dtEpoch.Add(2*time.Hour))
	require.True(t, fired)
	require.ErrorIs(t, err, ErrSuspended)
	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, dtEpoch.Add(time.Hour).UnixNano(), dtWait(t, s, "a"))
	err = w.Execute(<-resume)
	require.EqualValues(t, 2, calls.Load(), "the previous Tick must not make a new deferral eligible")
	require.ErrorIs(t, err, ErrSuspended)
}

// A cold observation of a wall-due retry must never propose a rebase, even
// when the live clock disagrees with the initial admission time.
func TestReviewR4b3c_ColdWallDue(t *testing.T) {
	base := SystemClock().Now()
	row := attemptRow{state: AttemptStateDeferred, used: 1, maxAttempts: 3, decidedAt: dtEpoch.UnixNano(), delay: int64(time.Hour), nextEligible: dtEpoch.Add(time.Hour).UnixNano()}
	l := durableLedger{s: &SQLiteStore{}, auth: &ledgerAuthority{id: "rw", generation: 1}, rows: map[string]attemptRow{"a": row}, deadlines: make(map[string]time.Time)}
	rebase := l.observeDeferrals(row.nextEligible, row.decidedAt-1, base)
	require.Empty(t, rebase)
	require.True(t, l.deadlines["a"].Equal(base))
}
