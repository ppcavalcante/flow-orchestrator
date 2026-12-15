package workflow

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- M26 R6 review round 1 (the reviewer's reproducers, kept as regressions) ---

// A dispatch whose claim is reclaimed on the SAME handle settles only its own claim: it reports superseded, and the
// successor's row and receipt are untouched.
func TestR6_StaleDispatchOnTheSameHandleSettlesOnlyItsOwnClaim(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	reg := NewRegistry()
	var next WorkItem
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		clk.Advance(6 * time.Second)
		var e error
		next, e = s.ClaimNext("A", "job")
		require.NoError(t, e)
		return nil, errors.New("old factory failed")
	}))
	first, err := RunNextResult(ctx, s, reg, "A")
	require.Error(t, err)
	assert.Equal(t, DispositionSuperseded, first.Disposition)
	receipt, err := s.DispatchOutcome(ctx, "wf", first.ClaimSequence)
	require.NoError(t, err)
	assert.Equal(t, receipt, first)
	successor, err := s.DispatchOutcome(ctx, "wf", next.claimSeq)
	require.NoError(t, err)
	assert.Equal(t, DispositionUnknown, successor.Disposition, "the successor's claim is still open")
	assert.Equal(t, wqClaimed, wqState(t, s, "wf"))
}

// A stale Mark* after the claim parked and was reclaimed leaves the closed receipt exactly as it was.
func TestR6_StaleMarkLeavesAClosedReceiptUnchanged(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	a, b := h[0], h[1]
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", builtJob(t, func(w *WorkflowBuilder) { w.AddWaitForSignal("wait", "go") })))
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	first, err := RunNextResult(ctx, a, reg, "A")
	require.NoError(t, err)
	require.Equal(t, DispositionParked, first.Disposition)
	clk.Advance(6 * time.Second)
	_, err = b.ClaimNext("B")
	require.NoError(t, err)
	flipped, err := a.MarkDone("wf")
	require.NoError(t, err)
	require.False(t, flipped)
	got, err := b.DispatchOutcome(ctx, "wf", first.ClaimSequence)
	require.NoError(t, err)
	assert.Equal(t, first, got)
}

func TestR6_HistoryCursorPastInt64IsEmpty(t *testing.T) {
	s := mkDispatchStore(t)
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	_, err = s.ClaimNext("A")
	require.NoError(t, err)
	page, err := s.DispatchHistory(context.Background(), "A", math.MaxUint64, 10)
	require.NoError(t, err)
	assert.Empty(t, page)
	page, err = s.DispatchHistory(context.Background(), "A", math.MaxInt64, 10)
	require.NoError(t, err)
	assert.Empty(t, page)
}

// A child whose failure committed but whose acknowledgement was lost still wakes its parent.
func TestR6_LostAckOfACommittedChildFailureStillWakesTheParent(t *testing.T) {
	ctx := context.Background()
	s := mkDispatchStore(t)
	_, err := s.EnqueueSubWorkflow("child", "job", nil, "parent", "wake", 1)
	require.NoError(t, err)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", func() (*DAG, error) { return nil, errors.New("factory failed") }))
	s.settleFaultForTest = func(st string) error {
		if st == "ack" {
			return errors.New("lost ack")
		}
		return nil
	}
	r, err := RunNextResult(ctx, s, reg, "A")
	require.ErrorIs(t, err, ErrDispositionUnknown)
	s.settleFaultForTest = nil
	got, err := s.DispatchOutcome(ctx, "child", r.ClaimSequence)
	require.NoError(t, err)
	require.Equal(t, DispositionFailed, got.Disposition)
	box, err := s.TakeSignals("parent")
	require.NoError(t, err)
	require.Len(t, box, 1, "the child committed its failure; the parent is woken")
}

// A failed parent notification is reported separately; the child's confirmed disposition stands.
func TestR6_ParentNotificationFailureIsReportedSeparately(t *testing.T) {
	s := mkDispatchStore(t)
	_, err := s.EnqueueSubWorkflow("child", "job", nil, "parent", "wake", 1)
	require.NoError(t, err)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", okJob()))
	_, err = s.db.Exec("CREATE TRIGGER stop_wake BEFORE INSERT ON signals BEGIN SELECT RAISE(ABORT,'wake failed'); END")
	require.NoError(t, err)
	r, err := RunNextResult(context.Background(), s, reg, "A")
	require.Equal(t, DispositionDone, r.Disposition)
	require.ErrorIs(t, err, ErrParentNotification)
	assert.NotErrorIs(t, err, ErrDispositionUnknown)
}

// A receipt write that is silently skipped makes the settlement unconfirmed (rolled back), never a definite report
// over an open receipt.
func TestR6_SkippedReceiptCloseIsUnconfirmed(t *testing.T) {
	s := mkDispatchStore(t)
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", okJob()))
	_, err = s.db.Exec("CREATE TRIGGER skip_receipt BEFORE UPDATE ON dispatch_receipts BEGIN SELECT RAISE(IGNORE); END")
	require.NoError(t, err)
	r, err := RunNextResult(context.Background(), s, reg, "A")
	require.ErrorIs(t, err, ErrDispositionUnknown)
	got, e := s.DispatchOutcome(context.Background(), "wf", r.ClaimSequence)
	require.NoError(t, e)
	assert.Equal(t, DispositionUnknown, got.Disposition)
	assert.Equal(t, wqClaimed, wqState(t, s, "wf"), "the flip rolled back with it")
}

// A transition written by an older binary (no receipt code) is recorded by trigger: a requeue stays a requeue.
func TestR6_OlderBinarysRequeueIsRecorded(t *testing.T) {
	ctx := context.Background()
	s := mkDispatchStore(t)
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	it, err := s.ClaimNext("A")
	require.NoError(t, err)
	// d9cc1f5's MarkForRetry SQL, without receipt handling.
	result, err := s.db.Exec(`UPDATE work_queue SET state='pending', updated_at=?, wq_rev=wq_rev+1
 WHERE workflow_id=? AND state='claimed' AND attempts < ?
 AND EXISTS (SELECT 1 FROM leases l WHERE l.workflow_id=work_queue.workflow_id AND l.fencing_token <= ?)`,
		unixNanoNow(), "wf", 3, int64(it.Token))
	require.NoError(t, err)
	n, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.NoError(t, s.Release("wf", it.Token))
	_, err = s.ClaimNext("B")
	require.NoError(t, err)
	a, err := s.DispatchOutcome(ctx, "wf", it.claimSeq)
	require.NoError(t, err)
	assert.Equal(t, DispositionRequeued, a.Disposition)
}

// An older binary's terminal write and park are recorded too.
func TestR6_OlderBinarysTerminalAndParkAreRecorded(t *testing.T) {
	for _, tc := range []struct {
		name, sql string
		want      Disposition
	}{
		{"done", `UPDATE work_queue SET state='done' WHERE workflow_id='wf' AND state='claimed'`, DispositionDone},
		{"failed", `UPDATE work_queue SET state='failed' WHERE workflow_id='wf' AND state='claimed'`, DispositionFailed},
		{"cancelled", `UPDATE work_queue SET state='cancelled' WHERE workflow_id='wf' AND state='claimed'`, DispositionCancelled},
		{"park", `UPDATE work_queue SET attempts=0, parked=1 WHERE workflow_id='wf' AND state='claimed'`, DispositionParked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mkDispatchStore(t)
			_, err := s.Enqueue("wf", "job", nil)
			require.NoError(t, err)
			it, err := s.ClaimNext("A")
			require.NoError(t, err)
			_, err = s.db.Exec(tc.sql)
			require.NoError(t, err)
			got, err := s.DispatchOutcome(context.Background(), "wf", it.claimSeq)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Disposition)
		})
	}
}

// A claim whose receipt insert was skipped is refused, never handed the previous owner's receipt.
func TestR6_ClaimWithoutItsOwnReceiptIsRefused(t *testing.T) {
	ctx := context.Background()
	s := mkDispatchStore(t)
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	_, err = s.ClaimNext("A")
	require.NoError(t, err)
	ok, err := s.MarkForRetry("wf", 3)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = s.db.Exec("CREATE TRIGGER skip_open BEFORE INSERT ON dispatch_receipts BEGIN SELECT RAISE(IGNORE); END")
	require.NoError(t, err)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", okJob()))
	second, err := RunNextResult(ctx, s, reg, "B")
	require.ErrorIs(t, err, ErrCorruptData)
	assert.False(t, second.Claimed)
	assert.Equal(t, wqPending, wqState(t, s, "wf"), "the claim rolled back")
}

// A requeue whose write failed once, followed by a confirmed dead-letter, keeps the requeue failure in the error.
func TestR6_FailedRequeueStaysInTheErrorChain(t *testing.T) {
	s := mkDispatchStore(t)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", okJob()))
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	failCheckpoints(t, s)
	injected := errors.New("only requeue failed")
	faulted := false
	s.settleFaultForTest = func(st string) error {
		if !faulted && st == "commit" {
			faulted = true
			return injected
		}
		return nil
	}
	res, err := RunNextResult(context.Background(), s, reg, "A")
	assert.Equal(t, DispositionFailed, res.Disposition, "the dead-letter is confirmed")
	assert.ErrorIs(t, err, injected)
	assert.ErrorIs(t, err, ErrIO, "the drive's own error is kept")
	assert.NotErrorIs(t, err, ErrDispositionUnknown)
}

// A queue claim always issues a fresh token, even a same-owner refresh of a live lease; an OLDER binary's refresh can
// still reuse one. The earlier claim is then identified by its sequence: settling it reports superseded and touches
// neither the row nor the newer claim's receipt.
func TestR6_ReusedTokenStillIdentifiesTheExactClaim(t *testing.T) {
	ctx := context.Background()
	s := mkDispatchStore(t)
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	first, err := s.ClaimNext("A")
	require.NoError(t, err)
	// An older binary's requeue without a release, then its same-owner refresh claim: same token, new receipt.
	_, err = s.db.Exec(`UPDATE work_queue SET state='pending' WHERE workflow_id='wf' AND state='claimed'`)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE work_queue SET state='claimed', attempts=attempts+1 WHERE workflow_id='wf' AND state='pending'`)
	require.NoError(t, err)
	var secondSeq uint64
	require.NoError(t, s.db.QueryRow(`SELECT MAX(claim_seq) FROM dispatch_receipts WHERE workflow_id='wf' AND token=?`,
		int64(first.Token)).Scan(&secondSeq))
	require.Greater(t, secondSeq, first.claimSeq)

	// The earlier claim already settled (requeued): a repeat settles nothing.
	_, err = s.settleClaim("wf", claimRef{token: first.Token, seq: first.claimSeq}, DispositionDone, 0, true)
	require.ErrorIs(t, err, errNotSettled)
	assert.Equal(t, wqClaimed, wqState(t, s, "wf"))
	r2, err := s.DispatchOutcome(ctx, "wf", secondSeq)
	require.NoError(t, err)
	assert.Equal(t, DispositionUnknown, r2.Disposition, "the newer claim is still open")
	r1, err := s.DispatchOutcome(ctx, "wf", first.claimSeq)
	require.NoError(t, err)
	assert.Equal(t, DispositionRequeued, r1.Disposition, "the earlier claim's receipt is unchanged")
}

// Every queue claim gets a fresh token — including a same-owner claim on another handle — so it fences the earlier one.
func TestR6_SameOwnerClaimIssuesAFreshToken(t *testing.T) {
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	a, b := h[0], h[1]
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	first, err := a.ClaimNext("A")
	require.NoError(t, err)
	_, err = a.db.Exec(`UPDATE work_queue SET state='pending' WHERE workflow_id='wf'`) // requeued without a release
	require.NoError(t, err)
	second, err := b.ClaimNext("A")
	require.NoError(t, err)
	assert.Greater(t, second.Token, first.Token)
}

// --- M26 R6 review round 2 (the reviewer's reproducers, kept as regressions) ---

// A requeue whose acknowledgement was lost, followed by a successor's claim before the fallback, stays unknown: the
// superseded fallback cannot tell whether the requeue committed.
func TestR6_LostRequeueAckThenReclaimStaysUnknown(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	a, b := h[0], h[1]
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", okJob()))
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	failCheckpoints(t, a)
	lost := errors.New("lost ack")
	a.settleFaultForTest = func(stage string) error {
		if stage == "ack" {
			clk.Advance(6 * time.Second)
			_, err := b.ClaimNext("B")
			require.NoError(t, err)
			return lost
		}
		return nil
	}
	res, err := RunNextResult(ctx, a, reg, "A")
	require.ErrorIs(t, err, lost)
	require.ErrorIs(t, err, ErrDispositionUnknown)
	assert.Equal(t, DispositionUnknown, res.Disposition)
	r, e := b.DispatchOutcome(ctx, "wf", res.ClaimSequence)
	require.NoError(t, e)
	assert.Equal(t, DispositionRequeued, r.Disposition, "reconciliation finds the committed requeue")
}

// A same-owner claim on another handle between a requeue's commit and its release keeps its lease.
func TestR6_SettlementNeverReleasesALaterClaimsLease(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	a, b := h[0], h[1]
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", okJob()))
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	failCheckpoints(t, a)
	var next WorkItem
	a.settleFaultForTest = func(stage string) error {
		if stage == "ack" {
			var err error
			next, err = b.ClaimNext("A")
			require.NoError(t, err)
		}
		return nil
	}
	res, err := RunNextResult(ctx, a, reg, "A")
	require.ErrorIs(t, err, ErrIO)
	require.Equal(t, DispositionRequeued, res.Disposition)
	require.Greater(t, next.claimSeq, res.ClaimSequence)
	var owner string
	require.NoError(t, b.db.QueryRow("SELECT owner_id FROM leases WHERE workflow_id='wf'").Scan(&owner))
	assert.Equal(t, "A", owner, "the later claim's lease is intact")
	_, err = a.ClaimNext("C")
	assert.ErrorIs(t, err, ErrNoWork)
}

// A receipt's executed write that is skipped makes the settlement unconfirmed — never a result the receipt contradicts.
func TestR6_SkippedExecutedWriteIsUnconfirmed(t *testing.T) {
	ctx := context.Background()
	s := mkDispatchStore(t)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", okJob()))
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	_, err = s.db.Exec("CREATE TRIGGER skip_exec BEFORE UPDATE OF executed ON dispatch_receipts BEGIN SELECT RAISE(IGNORE); END")
	require.NoError(t, err)
	res, err := RunNextResult(ctx, s, reg, "A")
	require.ErrorIs(t, err, ErrDispositionUnknown)
	got, e := s.DispatchOutcome(ctx, "wf", res.ClaimSequence)
	require.NoError(t, e)
	assert.Equal(t, DispositionUnknown, got.Disposition, "rolled back")
}

// A stale public Mark* on the original handle never settles a later claim made on another handle by the same owner.
func TestR6_StalePublicMarkNeverSettlesALaterClaim(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	a, b := h[0], h[1]
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	first, err := a.ClaimNext("A")
	require.NoError(t, err)
	lost := errors.New("lost ack")
	a.settleFaultForTest = func(stage string) error {
		if stage == "ack" {
			return lost
		}
		return nil
	}
	_, err = a.MarkForRetry("wf", 3)
	require.ErrorIs(t, err, lost)
	a.settleFaultForTest = nil
	next, err := b.ClaimNext("A")
	require.NoError(t, err)
	require.Greater(t, next.claimSeq, first.claimSeq)
	ok, err := a.MarkDone("wf")
	require.NoError(t, err)
	assert.False(t, ok)
	got, err := b.DispatchOutcome(ctx, "wf", next.claimSeq)
	require.NoError(t, err)
	assert.Equal(t, DispositionUnknown, got.Disposition, "the later claim is still open")
	assert.Equal(t, wqClaimed, wqState(t, b, "wf"))
}

// A supersession whose receipt write was skipped is not confirmed.
func TestR6_SkippedSupersedeIsNotConfirmed(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	a, b := h[0], h[1]
	reg := NewRegistry()
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	_, err = a.db.Exec("CREATE TRIGGER skip_supersede BEFORE UPDATE OF disposition ON dispatch_receipts WHEN NEW.disposition=8 BEGIN SELECT RAISE(IGNORE); END")
	require.NoError(t, err)
	var claimErr error
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		clk.Advance(6 * time.Second)
		_, claimErr = b.ClaimNext("B")
		return nil, errors.New("old factory failed")
	}))
	res, err := RunNextResult(ctx, a, reg, "A")
	require.ErrorIs(t, claimErr, ErrCorruptData, "a claim that would leave an older receipt open is refused")
	got, e := b.DispatchOutcome(ctx, "wf", res.ClaimSequence)
	require.NoError(t, e)
	if errors.Is(err, ErrDispositionUnknown) {
		return
	}
	assert.Equal(t, res, got, "a definite report matches its receipt")
}

// A requeue whose write FAILED, followed by a successor's claim before the fallback, is confirmed superseded: the
// claim's receipt was still open when the successor superseded it, so the requeue cannot have committed.
func TestR6_FailedRequeueThenReclaimIsConfirmedSuperseded(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	a, b := h[0], h[1]
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", okJob()))
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	failCheckpoints(t, a)
	injected := errors.New("requeue write failed")
	calls := 0
	a.settleFaultForTest = func(stage string) error {
		switch {
		case stage == "commit" && calls == 0:
			calls++
			return injected
		case stage == "begin" && calls == 1: // before the fallback: the lease lapses and B claims
			calls++
			clk.Advance(6 * time.Second)
			_, err := b.ClaimNext("B")
			require.NoError(t, err)
		}
		return nil
	}
	res, err := RunNextResult(ctx, a, reg, "A")
	assert.Equal(t, DispositionSuperseded, res.Disposition)
	assert.ErrorIs(t, err, injected, "the requeue failure stays in the chain")
	assert.NotErrorIs(t, err, ErrDispositionUnknown)
	got, e := b.DispatchOutcome(ctx, "wf", res.ClaimSequence)
	require.NoError(t, e)
	assert.Equal(t, DispositionSuperseded, got.Disposition)
}

// The original handle's public Mark* settles only its own claim, even when an older binary's same-owner refresh
// reused its token for a later claim.
func TestR6_PublicMarkUsesTheHandlesOwnClaim(t *testing.T) {
	ctx := context.Background()
	s := mkDispatchStore(t)
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	first, err := s.ClaimNext("A")
	require.NoError(t, err)
	// An older binary requeues without a release and re-claims with the same token.
	_, err = s.db.Exec(`UPDATE work_queue SET state='pending' WHERE workflow_id='wf' AND state='claimed'`)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE work_queue SET state='claimed', attempts=attempts+1 WHERE workflow_id='wf' AND state='pending'`)
	require.NoError(t, err)
	ok, err := s.MarkDone("wf")
	require.NoError(t, err)
	assert.False(t, ok, "the handle's own claim already settled; the later claim is not its to complete")
	assert.Equal(t, wqClaimed, wqState(t, s, "wf"))
	r1, err := s.DispatchOutcome(ctx, "wf", first.claimSeq)
	require.NoError(t, err)
	assert.Equal(t, DispositionRequeued, r1.Disposition)
}

// A newer claim whose supersession write did not happen leaves the earlier receipt open: settling the earlier claim
// is then unconfirmed, never a confirmed supersession.
func TestR6_OpenReceiptBehindANewerClaimIsUnconfirmed(t *testing.T) {
	s := mkDispatchStore(t)
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	it, err := s.ClaimNext("A")
	require.NoError(t, err)
	_, err = s.db.Exec("CREATE TRIGGER skip_supersede BEFORE UPDATE OF disposition ON dispatch_receipts WHEN NEW.disposition=8 BEGIN SELECT RAISE(IGNORE); END")
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE leases SET owner_id='X', fencing_token=fencing_token+1 WHERE workflow_id='wf'`)
	require.NoError(t, err)
	got, err := s.settleClaim("wf", claimRef{token: it.Token, seq: it.claimSeq}, DispositionDone, 0, true)
	require.ErrorIs(t, err, ErrCorruptData)
	assert.Equal(t, DispositionUnknown, got)
}

// An idempotent same-token lease refresh keeps the handle's queue claim: a stale Mark* afterwards still settles only
// that claim, never a later one an older binary made under the same token (review round 3).
func TestR6_SameTokenRefreshKeepsTheHandlesClaim(t *testing.T) {
	s := mkDispatchStore(t)
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	first, err := s.ClaimNext("A")
	require.NoError(t, err)
	tok, err := s.Claim(context.Background(), "wf", "A")
	require.NoError(t, err)
	require.Equal(t, first.Token, tok)
	_, err = s.db.Exec(`UPDATE work_queue SET state='pending' WHERE workflow_id='wf' AND state='claimed';
 UPDATE work_queue SET state='claimed', attempts=attempts+1 WHERE workflow_id='wf' AND state='pending'`)
	require.NoError(t, err)
	flipped, err := s.MarkDone("wf")
	require.NoError(t, err)
	assert.False(t, flipped, "settled a different claim after an idempotent lease refresh")
	assert.Equal(t, wqClaimed, wqState(t, s, "wf"))
}

// A handle holding only a direct lease (Claim, same owner and token as another handle's queue claim) settles nothing:
// a token alone does not name a claim of this handle (review round 4).
func TestR6_LeaseOnlyHandleSettlesNoClaim(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	a, b := h[0], h[1]
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	it, err := a.ClaimNext("A")
	require.NoError(t, err)
	token, err := b.Claim(ctx, "wf", "A")
	require.NoError(t, err)
	require.Equal(t, it.Token, token)
	flipped, err := b.MarkFailed("wf")
	require.NoError(t, err)
	assert.False(t, flipped, "lease-only handle settled another handle's claim")
	got, err := a.DispatchOutcome(ctx, "wf", it.claimSeq)
	require.NoError(t, err)
	assert.Equal(t, DispositionUnknown, got.Disposition)
	done, err := a.MarkDone("wf")
	require.NoError(t, err)
	assert.True(t, done, "the claiming handle still settles its own claim")
}

// A direct lease taken before an older binary's queue claim under the same token never settles that later claim.
func TestR6_LeasePredatingALegacyClaimSettlesNothing(t *testing.T) {
	ctx := context.Background()
	s := mkDispatchStore(t)
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	_, err = s.Claim(ctx, "wf", "A")
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE work_queue SET state='claimed', attempts=attempts+1,
 parked=NULL, wq_rev=wq_rev+1, claim_rev=claim_rev+1 WHERE workflow_id='wf' AND state='pending'`)
	require.NoError(t, err)
	flipped, err := s.MarkDone("wf")
	require.NoError(t, err)
	assert.False(t, flipped, "the direct lease predates this queue claim")
	assert.Equal(t, wqClaimed, wqState(t, s, "wf"))
}

// A handle with no claim that finishes a released row is not credited to the released claim: that claim's receipt
// stays open (unknown), in DispatchOutcome and DispatchHistory alike (review round 7).
func TestR6_NoClaimCompletionIsNotCreditedToAReleasedClaim(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	a, b := h[0], h[1]
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	it, err := a.ClaimNext("A")
	require.NoError(t, err)
	require.NoError(t, a.Release("wf", it.Token))
	done, err := b.MarkDone("wf")
	require.NoError(t, err)
	require.True(t, done)
	got, err := a.DispatchOutcome(ctx, "wf", it.claimSeq)
	require.NoError(t, err)
	assert.Equal(t, DispositionUnknown, got.Disposition, "A never marked this run done")
	history, err := b.DispatchHistory(ctx, "A", 0, 10)
	require.NoError(t, err)
	require.Len(t, history, 1)
	assert.Equal(t, DispositionUnknown, history[0].Disposition)
}
