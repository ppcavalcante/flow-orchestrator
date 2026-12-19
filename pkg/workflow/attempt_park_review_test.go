package workflow

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReviewR4d2a_ReclaimRequiresClosedPark(t *testing.T) {
	for name, forge := range map[string]func(*aqFix){
		"different token": func(f *aqFix) {
			require.NoError(f.t, rawExec(f.b, "UPDATE dispatch_receipts SET token=token+17 WHERE workflow_id='rq'"))
		},
		"missing binding": func(f *aqFix) {
			f.unguard("trg_attempt_runs_delete_v1")
			require.NoError(f.t, rawExec(f.b, "DELETE FROM attempt_runs WHERE workflow_id='rq'"))
		},
		"invalid ledger": func(f *aqFix) {
			require.NoError(f.t, rawExec(f.b, "DELETE FROM waits WHERE workflow_id='rq'"))
		},
		"missing reason": func(f *aqFix) {
			require.NoError(f.t, rawExec(f.b, "UPDATE work_queue SET park_reason=NULL, retry_rev=retry_rev+1 WHERE workflow_id='rq'"))
		},
		"wrong attempts": func(f *aqFix) {
			f.unguard("trg_dispatch_receipt_open")
			require.NoError(f.t, rawExec(f.b, "UPDATE work_queue SET attempts=1, retry_rev=retry_rev+1,ready_rev=ready_rev+1,claim_rev=claim_rev+1 WHERE workflow_id='rq'"))
			require.NoError(f.t, rawExec(f.b, dispatchReceiptSchema))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAQ(t)
			openRetryDispatch(t)
			f.retryPark(f.now() + int64(time.Second))
			f.clk.Advance(time.Hour)
			forge(f)
			before := f.park()
			_, err := f.claim()
			require.ErrorIs(t, err, ErrNoWork)
			require.Equal(t, before, f.park())
			_, err = f.b.Enqueue("other", "job", nil)
			require.NoError(t, err)
			it, err := f.claim()
			require.NoError(t, err)
			require.Equal(t, "other", it.WorkflowID)
		})
	}
}

func TestReviewR4d2a_WakeIsNotWorkerDeath(t *testing.T) {
	f := newAQ(t)
	openRetryDispatch(t)
	f.b.metrics = NewDispatchMetrics()
	f.retryPark(f.now() + int64(time.Second))
	f.clk.Advance(time.Second)
	_, err := f.claim()
	require.NoError(t, err)
	require.Zero(t, f.b.metrics.ReclaimAfterDeath())
	f.clk.Advance(time.Hour)
	_, err = f.claim()
	require.NoError(t, err)
	require.Equal(t, int64(1), f.b.metrics.ReclaimAfterDeath())
}

func TestReviewR4d2a_SpecificReasons(t *testing.T) {
	f := newAQ(t)
	openRetryDispatch(t)
	f.retryPark(f.now() + int64(time.Second))
	_, err := f.b.claimNext("B", "other", "rq", nil, readyCapQueue)
	require.ErrorIs(t, err, ErrRunBoundElsewhere)
	_, err = f.b.claimNext("B", "", "rq", []string{"other"}, readyCapQueue)
	require.ErrorIs(t, err, ErrRunTypeNotRegistered)
	_, err = f.b.claimNext("B", "", "rq", []string{"job"}, readyCapQueue)
	require.ErrorIs(t, err, ErrRunNotDue)
}

func TestReviewR4d2a_ReleaseOrdering(t *testing.T) {
	for name, when := range map[string]string{
		"before receipt": "BEFORE UPDATE OF parked ON work_queue",
		"after receipt":  "AFTER UPDATE OF disposition ON dispatch_receipts",
	} {
		t.Run(name, func(t *testing.T) {
			f := newAQ(t)
			f.bind(nil)
			f.deferAt(f.now() + int64(time.Second))
			before := f.park()
			require.NoError(t, rawExec(f.b, "CREATE TRIGGER early "+when+" BEGIN UPDATE leases SET owner_id='',expiry=0,lease_rev=lease_rev+1,ready_rev=ready_rev+1 WHERE workflow_id='rq'; END"))
			_, err := f.settle(readyParked)
			require.Error(t, err)
			require.Equal(t, before, f.park())
			require.Equal(t, f.c, f.a.handleClaim("rq"))
			require.Equal(t, DispositionUnknown, f.state().receipt)
		})
	}
}

func TestReviewR4d2a_SettlementClosesAuthority(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	f.deferAt(f.now() + int64(time.Second))
	r := &queueRun{s: f.a, id: "rq", a: &queueAuthority{claim: f.c}, fence: claimedFence("rq", f.c.token, nil)}
	r.fence.queue = r.a
	d, err := (&Workflow{}).settleUnder(r, readySettle{outcome: readyParked, maxAttempts: 3})
	require.NoError(t, err)
	require.Equal(t, DispositionParked, d)
	require.Zero(t, f.a.handleClaim("rq"))
	require.ErrorIs(t, f.a.renewQueued(r.a, r.fence), ErrFencedOut)
	require.False(t, r.a.lost.Load())
	require.Empty(t, f.park().owner)
}

func TestReviewR4d2a_TimerAlone(t *testing.T) {
	f := newAQ(t)
	openRetryDispatch(t)
	f.bind(nil)
	next := f.now() + int64(time.Minute)
	require.NoError(t, rawExec(f.b, "INSERT INTO nodes(workflow_id,node_name,status,output,has_output) VALUES ('rq','timer','waiting','',0)"))
	require.NoError(t, rawExec(f.b, "INSERT INTO waits(workflow_id,node_name,fire_at) VALUES ('rq','timer',?)", next))
	f.parkWith(&parkWake{journalRev: f.journalRev()})
	require.False(t, f.park().pollAt.Valid)
	require.Equal(t, next, f.park().wakeAt.Int64)
	f.clk.Advance(time.Minute)
	_, err := f.claim()
	require.NoError(t, err)
}

func TestReviewR4d2a_CancelTakesGlobalSlot(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	db := mkCapStoreOn(t, clk, defaultLeaseTTL, nil, 1)
	a, b := openCapStore(t, db, clk, defaultLeaseTTL, nil, 1), openCapStore(t, db, clk, defaultLeaseTTL, nil, 1)
	_, err := a.Enqueue("rq", "job", nil)
	require.NoError(t, err)
	_, err = a.ClaimSpecific("A", "rq")
	require.NoError(t, err)
	f := &aqFix{t: t, clk: clk, a: a, b: b, c: a.handleClaim("rq")}
	f.retryPark(f.now() + int64(time.Second))
	_, err = b.Enqueue("other", "different", nil)
	require.NoError(t, err)
	_, err = b.ClaimSpecific("B", "other")
	require.NoError(t, err)
	openRetryDispatch(t)
	requested, err := b.CancelRunning("rq")
	require.NoError(t, err)
	require.True(t, requested)
	_, err = b.claimNext("B", "", "rq", nil, readyCapQueue)
	require.ErrorIs(t, err, ErrAtCapacity)
}

// A hold must be reclaimable by lapse even if the previous writer left stale timing metadata.
func TestReviewR4d2a_HoldClearsWake(t *testing.T) {
	f := newAQ(t)
	openRetryDispatch(t)
	f.bind(nil)
	f.deferAt(f.now() + int64(time.Second))
	require.NoError(t, rawExec(f.b, "UPDATE work_queue SET wake_at=42, park_reason=1, retry_rev=retry_rev+1 WHERE workflow_id='rq'"))
	d, err := f.settle(readyUnavailable)
	f.requireHeld(d, err)
	p := f.park()
	require.False(t, p.wakeAt.Valid || p.reason.Valid)
	_, err = f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	f.clk.Advance(time.Hour)
	_, err = f.claim()
	require.NoError(t, err)
}
