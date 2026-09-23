package workflow

// Two engine defects surfaced by the codex-dojo enhancements review (2026-09-23):
//
//	D1: a host-bound row whose host is DEAD held a shared cap slot forever — only its host may reclaim it,
//	    but the cap COUNT still counted it as a running slot, starving every other worker.
//	D2: nothing renewed a lease while a long node ran (leases renewed only on checkpoint), so a single node
//	    running longer than the TTL let a second worker reclaim and re-run it while the first still ran.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// D1 — a dead host's lapsed row stops holding the shared cap; the returning host must re-acquire a slot.
func TestLeaseDefect_D1_DeadHostDoesNotSquatCap(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkDispatchStore(t, withSQLiteClock(clk), withSQLiteLeaseTTL(5*time.Second), WithCaps(Caps{Global: 1}))

	_, err := s.EnqueueForHost("hb", "job", nil, "host-A")
	require.NoError(t, err)
	_, err = s.ClaimNextForHost("A-w1", "host-A", "job") // host-A takes the only slot
	require.NoError(t, err)
	_, err = s.Enqueue("g", "job", nil)
	require.NoError(t, err)

	_, err = s.ClaimNext("gen", "job")
	require.ErrorIs(t, err, ErrNoWork, "while host-A is alive its row holds the only slot")

	clk.Advance(6 * time.Second) // host-A dies: its lease lapses
	item, err := s.ClaimNext("gen", "job")
	require.NoError(t, err, "a dead host's lapsed row must NOT squat the shared cap")
	require.Equal(t, "g", item.WorkflowID)
	require.Equal(t, wqClaimed, wqState(t, s, "hb"), "the host-bound row keeps its identity (not stolen)")

	// host-A returns while g holds the slot → its reclaim is backpressured, never a cap bypass.
	_, err = s.ClaimNextForHost("A-w2", "host-A", "job")
	require.ErrorIs(t, err, ErrNoWork, "the returning host must re-acquire a slot (no over-cap reclaim)")

	ok, err := s.MarkDone("g")
	require.NoError(t, err)
	require.True(t, ok)
	re, err := s.ClaimNextForHost("A-w2", "host-A", "job")
	require.NoError(t, err, "once a slot frees, the returning host reclaims its run")
	require.Equal(t, "hb", re.WorkflowID)
}

// D2 — a node running longer than the lease TTL keeps its lease alive (heartbeat), so no second worker can
// reclaim and re-run it mid-flight.
func TestLeaseDefect_D2_LongNodeKeepsLease(t *testing.T) {
	old := leaseHeartbeatIntervalForTest
	leaseHeartbeatIntervalForTest = 5 * time.Millisecond
	t.Cleanup(func() { leaseHeartbeatIntervalForTest = old })

	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkDispatchStore(t, withSQLiteClock(clk), withSQLiteLeaseTTL(5*time.Second))
	started, release := make(chan struct{}), make(chan struct{})
	reg := NewRegistry()
	require.NoError(t, reg.Register("long", func() (*DAG, error) {
		return oneNode(t, "n", func(*WorkflowData) error { close(started); <-release; return nil }), nil
	}))
	_, err := s.Enqueue("wf", "long", nil)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { _, e := RunNext(context.Background(), s, reg, "A"); done <- e }()
	<-started

	// Well past the original expiry, in steps the heartbeat keeps up with.
	for i := 0; i < 4; i++ {
		clk.Advance(3 * time.Second)
		require.Eventually(t, func() bool {
			var exp int64
			_ = s.db.QueryRow(`SELECT expiry FROM leases WHERE workflow_id='wf'`).Scan(&exp) //nolint:errcheck // polled
			return exp > clk.Now().UnixNano()
		}, 2*time.Second, 5*time.Millisecond, "the heartbeat renewed the lease past the fake-clock now")
	}
	_, err = s.ClaimNext("B", "long")
	require.ErrorIs(t, err, ErrNoWork, "a live long-running node's row must not be reclaimable")

	close(release)
	require.NoError(t, <-done)
	require.Equal(t, wqDone, wqState(t, s, "wf"))
}
