package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Review finding (M26 R1, second reviewer, should-fix 5): a fire whose deterministic run id is already used by
// another workflow either vanished silently (an existing queue row: ON CONFLICT DO NOTHING consumed the slot) or
// inserted a fresh queue row over an unrelated journal-only workflow, which a worker would then RESUME. Both now
// quarantine the schedule: paused, error returned, nothing else touched.
func TestScheduleFire_RunIDCollisionQuarantinesTheSchedule(t *testing.T) {
	for name, occupy := range map[string]func(t *testing.T, s *SQLiteStore, runID string){
		"queued work": func(t *testing.T, s *SQLiteStore, runID string) {
			_, err := s.Enqueue(runID, "other", []byte(`{"mine":true}`))
			require.NoError(t, err)
		},
		"journal only": func(t *testing.T, s *SQLiteStore, runID string) {
			_, err := s.db.Exec(`INSERT INTO workflows(id, updated_at) VALUES (?, 1)`, runID)
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1000, 0))
			s := mkSchedStore(t, clk)
			at := clk.Now().Add(time.Minute)
			_, err := s.CreateSchedule(mustSpec(t)(NewOneshotSchedule("once", "job", at)))
			require.NoError(t, err)
			runID := scheduledRunID("once", at.UnixNano())
			occupy(t, s, runID)
			clk.Advance(2 * time.Minute)

			fired, err := s.fireDueLocked(context.Background(), "once", "poller")
			require.ErrorIs(t, err, ErrSchedule)
			require.ErrorContains(t, err, runID)
			require.False(t, fired)

			var paused, n int
			require.NoError(t, s.db.QueryRow(`SELECT paused FROM schedules WHERE id='once'`).Scan(&paused))
			require.Equal(t, schedPaused, paused, "the one-shot is quarantined, not silently consumed")
			require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM work_queue WHERE workflow_id=? AND type='job'`, runID).Scan(&n))
			require.Zero(t, n, "no scheduled run was written over the other workflow")
		})
	}
}
