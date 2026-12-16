package workflow

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReview2b_LoadCorrupt(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	w := readyWF(t, b, q.a)
	q.seed(w, func(d *WorkflowData) { d.SetNodeStatus("a", Pending) })
	require.NoError(t, rawExec(q.b, "UPDATE nodes SET status='bad' WHERE workflow_id='rw'"))
	before := q.snap()
	r, err := w.driveQueued(context.Background(), q.a, q.c, 1)
	t.Logf("result %+v, settlement %v", r, err)
	require.Equal(t, DispositionUnknown, r.Disposition)
	require.ErrorIs(t, err, ErrCorruptData)
	after := q.snap()
	// R3d-2c: the drive verifies and renews its claim at start (one lease write); nothing else changes.
	after.LeaseRev, after.LeaseReadyRev, after.LeaseExpiry = before.LeaseRev, before.LeaseReadyRev, before.LeaseExpiry
	require.Equal(t, before, after)
}

func TestReview2b_CancelDuringLock(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	var calls atomic.Int32
	b.AddNode("a").WithActionFunc(counting(&calls, nil))
	w := readyWF(t, b, q.a).WithLocker(r3BindAtLock(func() error { _, e := q.b.CancelRunning("rw"); return e }))
	r := q.drive(w)
	require.Equal(t, DispositionCancelled, r.Disposition)
	require.Zero(t, calls.Load(), "cancel already observed in locked load")
	require.False(t, r.Executed)
}

func TestReview2b_BadMigration(t *testing.T) {
	q := newQueueFix(t)
	old := readyBuilder()
	old.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, old, q.a), func(*WorkflowData) {})
	rev := q.snap().JournalRev
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	b.AddNode("new").WithAction(readyNoop())
	w := readyWF(t, b, q.a).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error {
		d.SetNodeStatus("a", Compensated)
		return nil
	})
	r := q.drive(w)
	t.Logf("result %+v, a=%s", r, statusNow(q.a, "a"))
	require.ErrorIs(t, r.Err, ErrValidation)
	require.Equal(t, rev, q.snap().JournalRev)
}

func TestReview2b_UnverifiableLease(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	w := readyWF(t, b, q.a).WithLocker(r3BindAtLock(func() error {
		return rawExec(q.b, "ALTER TABLE leases RENAME TO gone")
	}))
	q.a.settleFaultForTest = func(stage string) error {
		if stage == "begin" {
			return rawExec(q.b, "ALTER TABLE gone RENAME TO leases")
		}
		return nil
	}
	r, err := w.driveQueued(context.Background(), q.a, q.c, 1)
	t.Logf("result %+v, settlement %v", r, err)
	require.Equal(t, DispositionUnknown, r.Disposition)
	require.Equal(t, DispositionUnknown, receiptOf(t, q.a, q.c))
}

func TestReview2b_NodeDeadline(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	var calls atomic.Int32
	b.AddNode("a").WithTimeout(time.Nanosecond).WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		if ctx.Err() != nil {
			calls.Add(1)
		}
		return nil
	})
	r := q.drive(readyWF(t, b, q.a))
	t.Logf("result %+v", r)
	require.Zero(t, calls.Load(), "action already timed out before admission read")
	require.Equal(t, DispositionFailed, r.Disposition)
}

func TestReview2b_PersistedHalt(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	w := readyWF(t, b, q.a)
	q.seed(w, func(d *WorkflowData) { d.SetNodeStatus("a", Failed) })
	_, e := q.b.CancelRunning("rw")
	require.NoError(t, e)
	r := q.drive(w)
	require.Equal(t, DispositionFailed, r.Disposition)
	require.False(t, r.Executed)
	var x *ExecutionError
	require.ErrorAs(t, r.Err, &x)
}

func TestReview2b_PreflightPoison(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	k := IdempotencyKey(NewWorkflowData("rw"), "sig")
	b.AddWaitForSignal("sig", "go")
	b.AddNode("a").WithAction(readyNoop()).WritesKeys(k)
	r := q.drive(readyWF(t, b, q.a))
	require.ErrorIs(t, r.Err, ErrValidation)
	require.Equal(t, DispositionFailed, r.Disposition)
}

type review2bLocker func(context.Context) (func(), error)

func (l review2bLocker) Acquire(ctx context.Context, _ string) (func(), error) { return l(ctx) }

func TestReview2b_LostBeforeSettlement(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	w := readyWF(t, b, q.a).WithLocker(review2bLocker(func(ctx context.Context) (func(), error) {
		a := ctx.Value(driveFenceOfferKey{}).(*driveFenceOffer).f.queue //nolint:errcheck,forcetypeassert // the offer is present in a queue drive
		return func() { a.lost.Store(true) }, nil
	}))
	r, err := w.driveQueued(context.Background(), q.a, q.c, 3)
	require.Equal(t, DispositionUnknown, r.Disposition)
	require.Equal(t, DispositionUnknown, receiptOf(t, q.a, q.c))
	require.True(t, err != nil || r.Err != nil, "claim unverified but no error surfaced")
}

func TestReview2b_FinalRead(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
	w := readyWF(t, b, q.a)
	q.seed(w, func(d *WorkflowData) { d.SetNodeStatus("a", Completed) })
	_, err := q.b.CancelRunning("rw")
	require.NoError(t, err)
	queueFinalSaveFaultForTest = func() error {
		return rawExec(q.b, "ALTER TABLE dispatch_receipts RENAME TO gone")
	}
	t.Cleanup(func() { queueFinalSaveFaultForTest = nil })
	q.a.settleFaultForTest = func(stage string) error {
		if stage == "begin" {
			return rawExec(q.b, "ALTER TABLE gone RENAME TO dispatch_receipts")
		}
		return nil
	}
	r, _ := w.driveQueued(context.Background(), q.a, q.c, 3) //nolint:errcheck // the receipt is the assertion
	require.Equal(t, DispositionUnknown, r.Disposition)
	require.Equal(t, DispositionUnknown, receiptOf(t, q.a, q.c))
}

func TestReview2b_ClosureOnSettleError(t *testing.T) {
	q := newQueueFix(t)
	f := claimedFence("rw", q.c.token, nil)
	a := &queueAuthority{claim: q.c}
	f.queue = a
	qr := &queueRun{s: q.a, id: "rw", a: a, fence: f}
	a.run = qr
	w := &Workflow{WorkflowID: "rw", Store: q.a}
	q.a.settleFaultForTest = func(stage string) error {
		if stage == "commit" {
			return ErrIO
		}
		return nil
	}
	_, err := w.settleUnder(qr, readySettle{outcome: readyFallback})
	require.ErrorIs(t, err, ErrIO)
	// A waiting heartbeat can take the authority mutex now, before driveQueued's defer.
	require.ErrorIs(t, q.a.renewQueued(a, f), ErrFencedOut)
}

func TestReview2b_FinalSync(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
	w := readyWF(t, b, q.a)
	q.seed(w, func(d *WorkflowData) { d.SetNodeStatus("a", Completed) })
	_, err := q.b.CancelRunning("rw")
	require.NoError(t, err)
	// A transaction on the single connection prevents its own WAL checkpoint.
	queueFinalSaveFaultForTest = func() error {
		require.NoError(t, rawExec(q.a, "BEGIN IMMEDIATE"))
		return nil
	}
	t.Cleanup(func() { queueFinalSaveFaultForTest = nil })
	q.a.settleFaultForTest = func(stage string) error {
		if stage == "begin" {
			return rawExec(q.a, "ROLLBACK")
		}
		return nil
	}
	r := q.drive(w)
	t.Logf("result %+v", r)
	require.Equal(t, DispositionLeftClaimed, r.Disposition)
	require.ErrorIs(t, r.Err, ErrIO)
	require.Equal(t, DispositionLeftClaimed, receiptOf(t, q.a, q.c))
}

func TestReview2b_RealMailboxFault(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddWaitForSignal("s", "go")
	require.NoError(t, rawExec(q.b, "ALTER TABLE signals RENAME TO gone"))
	r := q.drive(readyWF(t, b, q.a))
	require.NoError(t, rawExec(q.b, "ALTER TABLE gone RENAME TO signals"))
	t.Logf("result %+v", r)
	require.Equal(t, DispositionRequeued, r.Disposition)
	require.Zero(t, q.snap().Halted)
}

func TestReview2b_FailedHaltThenRedirect(t *testing.T) {
	q := newQueueFix(t)
	var undo atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(counting(&undo, nil))
	b.AddNode("b").WithActionFunc(func(context.Context, *WorkflowData) error {
		_, err := q.b.CancelRunning("rw")
		if err != nil {
			return err
		}
		return ErrIO
	}).DependsOn("a")
	require.NoError(t, rawExec(q.b, fmt.Sprintf("CREATE TRIGGER reject_halt BEFORE UPDATE ON workflows WHEN NEW.trigger_cause = %d BEGIN SELECT RAISE(ABORT, 'no'); END", int(TriggerFailure))))
	r := q.drive(readyWF(t, b, q.a))
	require.Equal(t, DispositionCancelled, r.Disposition)
	require.EqualValues(t, 1, undo.Load())
	require.Zero(t, q.snap().Halted)
	_, tr := q.marker()
	require.Equal(t, int(TriggerCanceled), tr)
}
