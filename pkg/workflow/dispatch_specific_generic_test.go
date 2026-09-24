package workflow

// M25 — RunSpecific / ClaimSpecific: driving a SPECIFICALLY REQUESTED GENERIC (unbound) work_queue row, the
// 4th quadrant of the claim matrix (generic/host × oldest/specific). This is the generic counterpart of
// RunSpecificForHost: it lets an authorization-aware worker drive exactly the pending generic rows it admitted
// and leave the rest pending+untouched — without the RunNext-oldest-then-MarkForRetry churn that inflates
// `attempts`. Every fired schedule is a generic row, so this is also how a scheduled run is selectively driven.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// attemptsOfSpecific reads the durable attempts count for a workflow id (to prove a held row is not churned).
func attemptsOfSpecific(t *testing.T, s *SQLiteStore, wf string) int {
	t.Helper()
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT attempts FROM work_queue WHERE workflow_id=?`, wf).Scan(&n))
	return n
}

// RunSpecific drives ONLY the requested generic row; the un-requested generic row stays pending, untouched, and
// its attempts count is NOT bumped (the whole point — no oldest-substitution, no MarkForRetry churn).
func TestRunSpecific_DrivesOnlyRequestedGeneric_LeavesOthersUntouched(t *testing.T) {
	s := mkDispatchStore(t)
	var executed []string
	reg := recordingReg(t, &executed)

	// Two generic rows of the same type; "keep" is OLDER than "want".
	_, err := s.Enqueue("keep", "job", nil)
	require.NoError(t, err)
	_, err = s.Enqueue("want", "job", nil)
	require.NoError(t, err)

	ran, rerr := RunSpecific(context.Background(), s, reg, "worker", "want")
	require.NoError(t, rerr)
	require.True(t, ran)
	require.Equal(t, []string{"want"}, executed, "only the specifically requested generic run executed")
	require.Equal(t, wqDone, wqState(t, s, "want"))

	// The un-requested (older) generic row is untouched: still pending, attempts still 0 (never claimed/retried).
	require.Equal(t, wqPending, wqState(t, s, "keep"), "the un-admitted generic row stays pending for another worker")
	require.Equal(t, 0, attemptsOfSpecific(t, s, "keep"), "the held row's attempts count was NOT bumped (no RunNext-then-MarkForRetry churn)")
}

// RunSpecific fails CLOSED (ran=false, no fallback to other work) when the requested generic run is absent,
// terminal, HOST-BOUND, or claimed-live; it never substitutes a different row.
func TestRunSpecific_FailsClosed(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		s := mkDispatchStore(t)
		var executed []string
		reg := recordingReg(t, &executed)
		_, err := s.Enqueue("other", "job", nil)
		require.NoError(t, err)
		ran, rerr := RunSpecific(context.Background(), s, reg, "w", "ghost")
		require.ErrorIs(t, rerr, ErrRunNotFound, "a specific-run refusal names its reason")
		require.False(t, ran, "an absent requested id drives nothing")
		require.Empty(t, executed, "no fallback to other generic work")
		require.Equal(t, wqPending, wqState(t, s, "other"))
	})

	t.Run("host_bound_not_drivable_generically", func(t *testing.T) {
		s := mkDispatchStore(t)
		var executed []string
		reg := recordingReg(t, &executed)
		_, err := s.EnqueueForHost("bound", "job", nil, "host-A")
		require.NoError(t, err)
		ran, rerr := RunSpecific(context.Background(), s, reg, "w", "bound")
		require.ErrorIs(t, rerr, ErrRunBoundElsewhere, "a specific-run refusal names its reason")
		require.False(t, ran, "a host-bound row is not drivable via the generic RunSpecific (use RunSpecificForHost)")
		require.Empty(t, executed)
		require.Equal(t, wqPending, wqState(t, s, "bound"), "the host-bound row stays bound + pending")
	})

	t.Run("terminal", func(t *testing.T) {
		s := mkDispatchStore(t)
		var executed []string
		reg := recordingReg(t, &executed)
		_, err := s.Enqueue("term", "job", nil)
		require.NoError(t, err)
		_, err = s.ClaimSpecific("w", "term")
		require.NoError(t, err)
		_, err = s.MarkDone("term")
		require.NoError(t, err)
		ran, rerr := RunSpecific(context.Background(), s, reg, "w", "term")
		require.ErrorIs(t, rerr, ErrRunTerminal, "a specific-run refusal names its reason")
		require.False(t, ran, "a terminal requested run is not re-executed")
		require.Empty(t, executed)
	})

	t.Run("over_shared_cap", func(t *testing.T) {
		s := mkDispatchStore(t, WithCaps(Caps{PerType: map[string]int{"job": 1}}))
		var executed []string
		reg := recordingReg(t, &executed)
		_, err := s.Enqueue("occupant", "job", nil)
		require.NoError(t, err)
		_, err = s.ClaimNext("occupant-w", "job")
		require.NoError(t, err)
		_, err = s.Enqueue("req", "job", nil)
		require.NoError(t, err)
		ran, rerr := RunSpecific(context.Background(), s, reg, "w", "req")
		require.ErrorIs(t, rerr, ErrAtCapacity, "a cap refusal names its reason (typed), never a silent ran=false")
		require.False(t, ran, "a requested run over the shared cap is backpressured, not bypassed")
		require.Empty(t, executed)
		require.Equal(t, wqPending, wqState(t, s, "req"))
	})
}

// A lapsed generic row is reclaimable by id via the same host-less specific path (fenced, resumes to done).
func TestRunSpecific_ReclaimByID(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkDispatchStore(t, withSQLiteClock(clk), withSQLiteLeaseTTL(5*time.Second))
	var executed []string
	reg := recordingReg(t, &executed)
	_, err := s.Enqueue("req", "job", nil)
	require.NoError(t, err)
	// A worker claims the specific generic run then stalls.
	_, err = s.ClaimSpecific("w1", "req")
	require.NoError(t, err)
	// Lease lapses → the specific run is reclaimed by id and driven to done.
	clk.Advance(6 * time.Second)
	ran, rerr := RunSpecific(context.Background(), s, reg, "w2", "req")
	require.NoError(t, rerr)
	require.True(t, ran, "a lapsed generic run is reclaimable by id")
	require.Equal(t, wqDone, wqState(t, s, "req"))
	require.Equal(t, []string{"req"}, executed)
}

// The authorization scenario end to end: a worker admits one of two pending generic rows (a frozen policy in
// the input it can honor), drives that one via RunSpecific, and leaves the other pending+untouched.
func TestRunSpecific_AuthorizationSelection(t *testing.T) {
	s := mkDispatchStore(t)
	var executed []string
	reg := recordingReg(t, &executed)
	// Two schedule-shaped generic rows carrying a policy in their input.
	_, err := s.Enqueue("run-allowed", "job", jsonInput(t, map[string]interface{}{"policy": "v1"}))
	require.NoError(t, err)
	_, err = s.Enqueue("run-foreign", "job", jsonInput(t, map[string]interface{}{"policy": "v2"}))
	require.NoError(t, err)

	// The worker inspects the queue, admits only the "v1" row, and drives exactly it.
	admitted := ""
	for _, sub := range allSubmissionsSpecific(t, s) {
		if string(sub.Input) == `{"policy":"v1"}` {
			admitted = sub.WorkflowID
		}
	}
	require.Equal(t, "run-allowed", admitted)
	ran, rerr := RunSpecific(context.Background(), s, reg, "worker", admitted)
	require.NoError(t, rerr)
	require.True(t, ran)

	require.Equal(t, []string{"run-allowed"}, executed, "only the admitted run executed")
	require.Equal(t, wqDone, wqState(t, s, "run-allowed"))
	require.Equal(t, wqPending, wqState(t, s, "run-foreign"), "the un-admitted run stays pending + visible for another worker")
	require.Equal(t, 0, attemptsOfSpecific(t, s, "run-foreign"), "the un-admitted run was never touched")
}

// ClaimSpecific guards a non-empty workflowID.
func TestClaimSpecific_Guards(t *testing.T) {
	s := mkDispatchStore(t)
	_, err := s.ClaimSpecific("w", "")
	require.ErrorIs(t, err, ErrValidation)
	reg := NewRegistry()
	_, err = RunSpecific(context.Background(), s, reg, "w", "")
	require.ErrorIs(t, err, ErrValidation)
	_, err = RunSpecific(context.Background(), nil, reg, "w", "x")
	require.ErrorIs(t, err, ErrValidation)
}

// allSubmissionsSpecific returns all submissions via the E-read discovery API (bounded; one page suffices for these tests).
func allSubmissionsSpecific(t *testing.T, s *SQLiteStore) []QueuedSubmission {
	t.Helper()
	page, err := s.ListSubmissions(nil, 100, nil)
	require.NoError(t, err)
	return page.Items
}
