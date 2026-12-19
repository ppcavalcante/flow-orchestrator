package workflow

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReviewR4b3d_RecordedConflictFirst(t *testing.T) {
	s, _ := rsStores(t)
	var calls atomic.Int32
	w := rsBlocked(t, s, &calls)
	rsRequest(t, s, "a", "recorded")
	check := func() {
		t.Helper()
		for _, bad := range []string{"", strings.Repeat("x", MaxResolutionKeyBytes+1)} {
			_, err := s.RequestAttemptResolution(context.Background(), "rw", "a", 1, ResolveFailed, bad)
			require.ErrorIs(t, err, ErrConflict, "different key of length %d", len(bad))
		}
	}
	check()
	var ee *ExecutionError
	require.ErrorAs(t, w.Execute(context.Background()), &ee)
	applied := rsRequest(t, s, "a", "recorded")
	require.Equal(t, ResolutionApplied, applied.State)
	require.Positive(t, applied.AppliedSequence)
	_, err := s.db.Exec("DELETE FROM attempt_events WHERE workflow_id = 'rw'")
	require.NoError(t, err)
	require.NoError(t, s.Delete("rw"))
	check()
	require.Equal(t, applied, rsRequest(t, s, "a", "recorded"))
}

// Simulate a damaged persisted decision. A future or unreadable decision is never an instruction to fail.
func TestReviewR4b3d_UnknownPendingDecision(t *testing.T) {
	for _, when := range []string{"snapshot", "after-snapshot"} {
		t.Run(when, func(t *testing.T) {
			s, _ := rsStores(t)
			var calls atomic.Int32
			w := rsBlocked(t, s, &calls)
			rsRequest(t, s, "a", "recorded")
			damage := func() {
				t.Helper()
				_, err := s.db.Exec("DROP TRIGGER trg_attempt_resolutions_update_v1; UPDATE attempt_resolutions SET decision=2")
				require.NoError(t, err)
				_, err = s.db.Exec(attemptLedgerDDL)
				require.NoError(t, err)
			}
			if when == "snapshot" {
				damage()
			}
			o, err := w.openDurable(nil)
			if err == nil {
				defer o.data.endDeltaCapture()
				if when == "after-snapshot" {
					damage()
				}
				err = w.reconcileDurable(o.data, o.l, o.rebase)
			}
			require.ErrorIs(t, err, ErrCorruptData, "summary = %v", ddSummary(t, s, "a").State)
			require.Equal(t, AttemptStateIndeterminateBlocking, ddSummary(t, s, "a").State)
			require.Len(t, rsEvents(t, s, "a"), 2)
			require.Zero(t, calls.Load())
		})
	}
}
