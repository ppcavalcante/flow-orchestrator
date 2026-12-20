//go:build unix

package workflow

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type retentionHookLocker struct {
	inner Locker
	after func()
}

func (h *retentionHookLocker) Acquire(ctx context.Context, id string) (func(), error) {
	rel, err := h.inner.Acquire(ctx, id)
	if err != nil {
		return rel, err
	}
	return func() {
		rel()
		if f := h.after; f != nil {
			h.after = nil
			f()
		}
	}, nil
}

// The SP successor runs immediately after the per-ID unlock.
func TestRetention_SPSuccessorInReleaseWindow(t *testing.T) {
	s, _ := retainedTestStore(t)
	ctx := t.Context()
	w := retentionWorkflow(t, s, "win")
	var second error
	var ran bool
	hl := &retentionHookLocker{inner: defaultLocker}
	hl.after = func() { ran = true; second = retentionWorkflow(t, s, "win").Execute(ctx) }
	w.Locker = hl
	first := w.Execute(ctx)
	require.True(t, ran)
	require.NoError(t, first)
	require.NoError(t, second, "serialized successor refused")
}

// MP takeover after release and before optional publication cannot fence the winner.
func TestRetention_MPWinnerFencedAfterSuccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mp.db")
	_, err := enableRetention(t.Context(), path, retentionPolicy{})
	require.NoError(t, err)
	a := directTestStore(t, path, WithMultiProcess(), withSQLiteDriverName(registerFaultDriver()))
	b := directTestStore(t, path, WithMultiProcess())
	ctx := t.Context()
	var second error
	var ran bool
	var hook func() error
	hook = func() error {
		var owner string
		if e := b.db.QueryRow("SELECT coalesce((SELECT owner_id FROM leases WHERE workflow_id='mpw'),'x')").Scan(&owner); e != nil {
			return e
		}
		if owner != "" { // lease not yet released: wait for the finish's directImmediate
			armFault(&faultPlan{kind: "query", sqlSubstr: "PRAGMA synchronous", beforeQuery: hook})
			return nil
		}
		ran = true
		second = retentionWorkflow(t, b, "mpw").WithMultiProcessLocker("B").Execute(ctx)
		return nil
	}
	defer armFault(&faultPlan{kind: "query", sqlSubstr: "PRAGMA synchronous", beforeQuery: hook})()
	first := retentionWorkflow(t, a, "mpw").WithMultiProcessLocker("A").Execute(ctx)
	require.Positive(t, retainedSequence(t, b, "mpw"))
	require.True(t, ran)
	require.NoError(t, second)
	require.NoError(t, first, "winner's completed drive reports failure")
}

func TestRetention_QueueCompatibility(t *testing.T) {
	s, _ := retainedTestStore(t, WithMultiProcess())
	ctx := t.Context()
	for _, id := range []string{"pending", "done", "prior"} {
		if id == "prior" {
			token, e := s.Claim(ctx, id, "host")
			require.NoError(t, e)
			require.NoError(t, s.Release(id, token))
		}
		ok, err := s.Enqueue(id, "job", nil)
		require.NoError(t, err)
		require.True(t, ok)
		w := retentionWorkflow(t, s, id)
		if id == "pending" {
			require.NoError(t, w.Execute(ctx))
		} else {
			_, err = s.ClaimSpecific("host", id)
			require.NoError(t, err)
			ok, err = s.MarkDone(id)
			require.NoError(t, err)
			require.True(t, ok)
			if id == "done" {
				require.Positive(t, retainedSequence(t, s, id))
				require.NoError(t, w.WithMultiProcessLocker("host").Execute(ctx))
			}
		}
		var blocked bool
		require.NoError(t, s.db.QueryRow("SELECT blocked FROM retention_families WHERE root=?", id).Scan(&blocked))
		require.True(t, blocked, id)
		require.Zero(t, retainedSequence(t, s, id))
	}
}

func TestRetention_PinGrantJoin(t *testing.T) {
	s, _ := retainedTestStore(t, WithMultiProcess())
	ctx := t.Context()
	token, err := s.Claim(ctx, "owner", "host")
	require.NoError(t, err)
	p, err := s.pinFamily(ctx, "owner", token)
	require.NoError(t, err)
	require.NoError(t, p.check(ctx, s.db, p.id))
	// The takeover trigger cannot hide the grant check. The token of the
	// actual lease does not move, only the pin's saved source token does.
	_, err = s.db.Exec("UPDATE family_members SET pin_grant=pin_grant+1 WHERE id='owner'")
	require.NoError(t, err)
	require.ErrorIs(t, p.check(ctx, s.db, p.id), ErrFencedOut)
	_, err = s.db.Exec("UPDATE family_members SET pin_grant=pin_grant-1 WHERE id='owner'")
	require.NoError(t, err)
	require.NoError(t, s.Release(p.id, token))
	require.ErrorIs(t, p.check(ctx, s.db, p.id), ErrFencedOut)
}

func TestRetention_ActiveProof(t *testing.T) {
	s, _ := retainedTestStore(t)
	ctx := t.Context()
	require.NoError(t, retentionWorkflow(t, s, "raw").Execute(ctx))
	p, err := s.pinFamily(ctx, "raw", 0)
	require.NoError(t, err)
	prove := func(want int) {
		require.NoError(t, s.directImmediate(ctx, p.id, nil, func(q directDB) error {
			return recordMember(ctx, q, p.id, terminalProof{authority: "raw", outcome: "success", epoch: p.epoch}, s.clock.Now())
		}))
		// Check the member row itself, before the second family-level guard.
		var count int
		require.NoError(t, s.db.QueryRow("SELECT count(*) FROM member_terminals WHERE id=?", p.id).Scan(&count))
		require.Equal(t, want, count)
	}
	prove(0)
	require.NoError(t, p.clear(ctx))
	prove(1)
}

func TestRetention_LatestReceipt(t *testing.T) {
	s, _ := retainedTestStore(t, WithMultiProcess())
	ctx := t.Context()
	_, err := s.Enqueue("job", "type", nil)
	require.NoError(t, err)
	item, err := s.ClaimNext("host")
	require.NoError(t, err)
	ok, err := s.MarkDone("job")
	require.NoError(t, err)
	require.True(t, ok)
	require.Positive(t, retainedSequence(t, s, "job"))
	// A second closed receipt even with the SAME owner, token and
	// disposition invalidates an older proposal.
	_, err = s.db.Exec("INSERT INTO dispatch_receipts(workflow_id,type,owner_id,token,claimed_at,disposition) SELECT workflow_id,type,owner_id,token,claimed_at,disposition FROM dispatch_receipts WHERE workflow_id='job'")
	require.NoError(t, err)
	var seq int64
	require.NoError(t, s.db.QueryRow("SELECT max(claim_seq) FROM dispatch_receipts WHERE workflow_id='job'").Scan(&seq))
	prove := func(n int64) {
		require.NoError(t, s.directImmediate(ctx, "job", nil, func(q directDB) error {
			return recordMember(ctx, q, "job", terminalProof{authority: "settlement", outcome: wqDone, receipt: n}, s.clock.Now())
		}))
	}
	prove(int64(item.claimSeq)) //nolint:gosec // SQLite sequence
	require.Zero(t, retainedSequence(t, s, "job"))
	prove(seq)
	require.Positive(t, retainedSequence(t, s, "job"))
}

func TestRetention_FinishBounded(t *testing.T) {
	s, _ := retainedTestStore(t, withSQLiteDriverName(registerFaultDriver()))
	ctx := t.Context()
	p, err := s.pinFamily(ctx, "budget", 0)
	require.NoError(t, err)
	// A permanent statement error must not be retried as transient IO.
	defer armFault(&faultPlan{kind: "exec", sqlSubstr: "UPDATE family_members SET active=0", err: syscall.EACCES})()
	released := false
	err = p.finish(ctx, func() { released = true })
	require.True(t, released)
	require.ErrorIs(t, err, errFamilyFinish)
	require.ErrorIs(t, err, syscall.EACCES)
	require.NoError(t, p.check(ctx, s.db, p.id))
	other := directTestStore(t, s.path)
	_, err = other.pinFamily(ctx, p.id, 0)
	require.ErrorIs(t, err, ErrClaimLost)

	// A persistent disk-full error stops at the cap, even with no caller deadline.
	calls := 0
	var busy func() error
	busy = func() error {
		calls++
		armFault(&faultPlan{kind: "query", sqlSubstr: "PRAGMA synchronous", beforeQuery: busy})
		return syscall.ENOSPC
	}
	defer armFault(&faultPlan{kind: "query", sqlSubstr: "PRAGMA synchronous", beforeQuery: busy})()
	require.ErrorIs(t, p.clear(ctx), errFamilyFinish)
	require.Equal(t, familyFinishAttempts, calls)
	armFault(nil)
	// Only the finishing handle can prove local drain despite the failed clear.
	next, err := s.pinFamily(ctx, p.id, 0)
	require.NoError(t, err)
	require.Equal(t, p.epoch+1, next.epoch)
	require.ErrorIs(t, p.check(ctx, s.db, p.id), ErrFencedOut)
	require.ErrorIs(t, p.finish(ctx, func() {}), ErrFencedOut)
	_, err = s.pinFamily(ctx, p.id, 0)
	require.ErrorIs(t, err, errFamilyPinned, "a stale finisher cannot erase a live successor")
	require.NoError(t, next.finish(ctx, func() {}))
}

func TestRetention_FinishDeadline(t *testing.T) {
	s, _ := retainedTestStore(t, WithMultiProcess())
	other := directTestStore(t, s.path, WithMultiProcess())
	p, err := s.pinFamily(t.Context(), "deadline", 0)
	require.NoError(t, err)
	tx, err := other.db.Begin()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = p.clear(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), time.Second)
	require.NoError(t, tx.Rollback())
	require.NoError(t, p.check(t.Context(), s.db, p.id))
	// An interrupted drive still gets a single ordinary cleanup.
	require.NoError(t, p.clear(ctx))
}

func TestRetention_DurableFinishError(t *testing.T) {
	s, _ := retainedTestStore(t, withSQLiteDriverName(registerFaultDriver()))
	for _, id := range []string{"repair", "delivery"} {
		b := readyBuilder().WithWorkflowID(id)
		b.AddNode("step").WithAction(readyNoop()).WithDurableRetry(ddPolicy(2))
		w := readyWF(t, b, s)
		disarm := armFault(&faultPlan{kind: "exec", sqlSubstr: "UPDATE family_members SET active=0", err: syscall.EACCES})
		var err error
		if id == "repair" {
			_, err = w.RepairDeferred(t.Context())
		} else {
			err = w.DeliverAndResume(t.Context(), Signal{Name: "sig", ID: "one"})
		}
		disarm()
		require.ErrorIs(t, err, errFamilyFinish, id)
		require.ErrorIs(t, err, syscall.EACCES, id)
		if id == "repair" {
			require.ErrorIs(t, err, ErrNotFound)
		}
		require.Zero(t, retainedSequence(t, s, id))
	}
}
