package workflow

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Review finding (M26 R1, second reviewer): Release DELETED the lease row, so the next claim restarted at token 1
// and a stale owner still holding an old token 1 passed every `fencing_token <= held` guard against the new owner.
// These tests pin the fix: tokens are monotonic across release, and a handle without a claim never terminalizes a
// run another owner is driving.

// openSharedLeaseStores opens n multi-process handles on ONE database file sharing one fake clock — n "processes".
func openSharedLeaseStores(t *testing.T, n int, clk *FakeClock, extra ...SQLiteOption) []*SQLiteStore {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lease.db")
	out := make([]*SQLiteStore, n)
	opts := append([]SQLiteOption{WithMultiProcess(), withSQLiteClock(clk), withSQLiteLeaseTTL(5 * time.Second)}, extra...)
	for i := range n {
		s, err := NewSQLiteStore(path, opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // cleanup
		out[i] = s
	}
	return out
}

func TestLeaseToken_MonotonicAcrossRelease_StaleOwnerCannotTerminalize(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 3, clk)
	a, b, c := h[0], h[1], h[2]

	_, err := a.Enqueue("w", "job", nil)
	require.NoError(t, err)
	itA, err := a.ClaimNext("A", "job")
	require.NoError(t, err)
	require.Equal(t, FencingToken(1), itA.Token)

	clk.Advance(6 * time.Second) // A stalls past its TTL
	itB, err := b.ClaimNext("B", "job")
	require.NoError(t, err, "B reclaims the lapsed run")
	require.Equal(t, FencingToken(2), itB.Token)
	requeued, err := b.MarkForRetry("w", 5) // B requeues it and RELEASES the lease
	require.NoError(t, err)
	require.True(t, requeued)

	itC, err := c.ClaimNext("C", "job")
	require.NoError(t, err)
	require.Greater(t, itC.Token, itB.Token, "a claim after a release must bump PAST every earlier token (never restart at 1)")

	ok, err := a.MarkDone("w") // A wakes up still believing it holds token 1
	require.NoError(t, err)
	require.False(t, ok, "a stale owner must not terminalize the run C is driving")
	require.Equal(t, wqClaimed, wqState(t, c, "w"))
	requeued, err = a.MarkForRetry("w", 5)
	require.NoError(t, err)
	require.False(t, requeued, "nor requeue it")

	ok, err = c.MarkDone("w")
	require.NoError(t, err)
	require.True(t, ok, "the current owner still finishes normally")
}

func TestLeaseToken_UnclaimedHandleCannotTerminalizeALiveRun(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	owner, other := h[0], h[1]

	_, err := owner.Enqueue("w", "job", nil)
	require.NoError(t, err)
	_, err = owner.ClaimNext("O", "job")
	require.NoError(t, err)

	for name, flip := range map[string]func(string) (bool, error){"MarkDone": other.MarkDone, "MarkFailed": other.MarkFailed} {
		ok, err := flip("w")
		require.NoError(t, err)
		require.False(t, ok, "%s from a handle with no claim must not clobber a LIVE owner", name)
	}
	require.Equal(t, wqClaimed, wqState(t, owner, "w"))

	clk.Advance(6 * time.Second) // the owner's lease lapsed — but a slow owner may still be running and renew
	ok, err := other.MarkFailed("w")
	require.NoError(t, err)
	require.False(t, ok, "a LAPSED lease is not proof the owner is gone: no unclaimed settle (re-review)")
	require.NoError(t, owner.Renew("w", 1), "the slow owner can still renew — which is why the settle must be refused")

	clk.Advance(6 * time.Second)
	it, err := other.ClaimNext("O2", "job") // the safe takeover: reclaim bumps the token and fences the old owner
	require.NoError(t, err)
	require.Equal(t, FencingToken(2), it.Token)
	require.ErrorIs(t, owner.Renew("w", 1), ErrFencedOut)
	ok, err = other.MarkFailed("w")
	require.NoError(t, err)
	require.True(t, ok)
}

func TestLeaseToken_ReleasedLeaseIsNotRevivedOrListed(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]

	_, err := s.Enqueue("w", "job", nil)
	require.NoError(t, err)
	it, err := s.ClaimNext("O", "job")
	require.NoError(t, err)
	ok, err := s.MarkDone("w") // releases the lease
	require.NoError(t, err)
	require.True(t, ok)

	require.ErrorIs(t, s.Renew("w", it.Token), ErrFencedOut, "a late heartbeat must not revive a released lease")
	workers, err := s.WorkerHealth()
	require.NoError(t, err)
	for _, w := range workers {
		require.NotEmpty(t, w.OwnerID, "a released lease is not a worker")
	}
}

// Review finding (M26 R1, second reviewer): CancelRunning cancels the run context, which also stopped the lease
// heartbeat — but saga compensation then runs on its OWN context, so the lease lapsed mid-rollback and another
// worker reclaimed (and terminalized) a run that was still compensating. The heartbeat must live until the drive
// actually returns.
func TestLeaseHeartbeat_SurvivesCancelDuringSagaRollback(t *testing.T) {
	oldHB, oldPoll := leaseHeartbeatIntervalForTest, cancelPollIntervalForTest
	leaseHeartbeatIntervalForTest, cancelPollIntervalForTest = 5*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { leaseHeartbeatIntervalForTest, cancelPollIntervalForTest = oldHB, oldPoll })

	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkDispatchStore(t, withSQLiteClock(clk), withSQLiteLeaseTTL(5*time.Second))
	bStarted, compStarted, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	reg := NewRegistry()
	require.NoError(t, reg.Register("saga", func() (*DAG, error) {
		b := NewWorkflowBuilder()
		b.AddNode("a").WithAction(benchNoopAction()).
			WithCompensationFunc(func(context.Context, *WorkflowData) error { close(compStarted); <-release; return nil })
		b.AddNode("b").WithAction(ActionFunc(func(c context.Context, _ *WorkflowData) error {
			close(bStarted)
			<-c.Done()
			return c.Err()
		})).DependsOn("a")
		return b.Build()
	}))
	_, err := s.Enqueue("wf", "saga", nil)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { _, e := RunNext(context.Background(), s, reg, "A"); done <- e }()
	<-bStarted
	requested, err := s.CancelRunning("wf")
	require.NoError(t, err)
	require.True(t, requested)
	select {
	case <-compStarted: // the cancel reached the run; rollback is now compensating "a" (blocked)
	case <-time.After(10 * time.Second):
		t.Fatal("rollback never started")
	}

	// Well past the original expiry, in steps a live heartbeat keeps up with.
	for range 4 {
		clk.Advance(3 * time.Second)
		require.Eventually(t, func() bool {
			var exp int64
			_ = s.db.QueryRow(`SELECT expiry FROM leases WHERE workflow_id='wf'`).Scan(&exp) //nolint:errcheck // polled
			return exp > clk.Now().UnixNano()
		}, 2*time.Second, 5*time.Millisecond, "the heartbeat keeps renewing while compensation runs")
	}
	_, err = s.ClaimNext("B", "saga")
	require.ErrorIs(t, err, ErrNoWork, "a run that is still compensating must not be reclaimed")
	require.Equal(t, wqClaimed, wqState(t, s, "wf"))

	close(release)
	<-done
	require.Equal(t, wqCancelled, wqState(t, s, "wf"), "the owner itself settles the cancelled run")
}

// Review finding (M26 R1, second reviewer): schedules lease under "schedule:<id>" in the SAME id-space as
// workflows, so a workflow named "schedule:x" shared schedule x's lease and DeleteSchedule("x") — even for a
// schedule that did not exist — deleted that workflow's lease, stranding the run unreclaimable.
func TestLeaseNamespace_ScheduleLeasePrefixIsReserved(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]

	_, err := s.Enqueue("schedule:x", "job", nil)
	require.ErrorIs(t, err, ErrValidation, "the API refuses a workflow id in the schedules' lease namespace")
	_, err = s.EnqueueOrJoin(context.Background(), Admission{RequestID: "r", WorkflowID: "schedule:x", Type: "job", BusinessKey: "k"})
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.db.Exec(`INSERT INTO work_queue(workflow_id, type, input, enqueued_at, state, attempts, updated_at)
		VALUES ('schedule:x', 'job', NULL, 1, 'pending', 0, 1)`) // exactly an older binary's Enqueue
	require.ErrorContains(t, err, sqlReservedIDMsg, "the database refuses it for every writer")
	_, err = s.Claim(context.Background(), "schedule:x", "o")
	require.ErrorIs(t, err, ErrValidation, "a direct Claim cannot take a schedule's lease")

	_, err = s.Enqueue("schedulex", "job", nil) // only the exact prefix is reserved
	require.NoError(t, err)
}

func TestLeaseNamespace_DeleteMissingScheduleTouchesNoLease(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	// A legacy row from before the prefix was reserved holds the colliding lease.
	_, err := s.db.Exec(`INSERT INTO leases(workflow_id, owner_id, expiry, fencing_token) VALUES ('schedule:ghost', 'o', ?, 7)`,
		clk.Now().Add(time.Hour).UnixNano())
	require.NoError(t, err)

	deleted, err := s.DeleteSchedule("ghost")
	require.NoError(t, err)
	require.False(t, deleted)
	var owner string
	var tok int64
	require.NoError(t, s.db.QueryRow(`SELECT owner_id, fencing_token FROM leases WHERE workflow_id='schedule:ghost'`).Scan(&owner, &tok))
	require.Equal(t, "o", owner, "deleting a schedule that does not exist must not release anyone's lease")
	require.Equal(t, int64(7), tok)
}

// Re-review should-fix: a delayed Release of an OLDER token on the same handle erased the handle's newer claim.
func TestLeaseToken_DelayedReleaseOfOldTokenKeepsNewerClaim(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	_, err := s.Enqueue("w", "job", nil)
	require.NoError(t, err)
	itA, err := s.ClaimNext("A", "job")
	require.NoError(t, err)
	clk.Advance(6 * time.Second)
	itB, err := s.ClaimNext("B", "job") // the same handle reclaims under a new owner
	require.NoError(t, err)
	require.Greater(t, itB.Token, itA.Token)

	require.NoError(t, s.Release("w", itA.Token)) // A's late release: matches no row
	ok, err := s.MarkDone("w")
	require.NoError(t, err)
	require.True(t, ok, "B still holds its claim and finishes")
}

// Re-review should-fix: a LEGACY workflow named "schedule:x" (from before the prefix was reserved) shares schedule
// x's lease row; deleting schedule x must not release the workflow's live lease.
func TestLeaseNamespace_DeleteScheduleSparesALegacyCollidingWorkflow(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	// The legacy workflow and its lease predate the schedule: once the schedule exists (and the store has cut over),
	// an unversioned write to that lease is refused as an older poller's (M26 R2).
	_, err := s.db.Exec(`INSERT INTO workflows(id, updated_at) VALUES ('schedule:x', 1)`) // the legacy journal
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO leases(workflow_id, owner_id, expiry, fencing_token) VALUES ('schedule:x', 'wf-owner', ?, 3)`,
		clk.Now().Add(time.Hour).UnixNano())
	require.NoError(t, err)
	_, err = s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("x", "job", time.Minute, clk.Now())))
	require.NoError(t, err)

	deleted, err := s.DeleteSchedule("x")
	require.NoError(t, err)
	require.True(t, deleted)
	var owner string
	require.NoError(t, s.db.QueryRow(`SELECT owner_id FROM leases WHERE workflow_id='schedule:x'`).Scan(&owner))
	require.Equal(t, "wf-owner", owner, "the legacy workflow keeps its live lease")
}

func mustSpec(t *testing.T) func(ScheduleSpec, error) ScheduleSpec {
	return func(spec ScheduleSpec, err error) ScheduleSpec {
		t.Helper()
		require.NoError(t, err)
		return spec
	}
}
