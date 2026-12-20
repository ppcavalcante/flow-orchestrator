package workflow

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A reclaim can precede both the next heartbeat and the old local cutoff.
func TestReviewR5a1_ReclaimBeforeRetry(t *testing.T) {
	a, b := lgStores(t, 30*time.Second, 10*time.Second)
	clk := NewFakeClock(time.Unix(1000, 0))
	a.clock, b.clock = clk, clk
	var calls atomic.Int32
	w := lgWorkflow(t, a, func(ctx context.Context, d *WorkflowData) error {
		r := NewRetryableAction(ActionFunc(func(context.Context, *WorkflowData) error {
			if calls.Add(1) == 1 {
				clk.Advance(time.Minute)
				if _, err := b.Claim(ctx, "wf", "B"); err != nil {
					return err
				}
				return errors.New("retry")
			}
			return nil
		}), 1, time.Millisecond)
		return r.Execute(ctx, d)
	}, nil, nil)
	err := w.Execute(context.Background())
	require.EqualValues(t, 1, calls.Load())
	require.ErrorIs(t, err, errLeaseSuperseded)
	owner, _, _ := lgLease(t, b)
	require.Equal(t, "B", owner)
}

func TestReviewR5a1_ChildChecksParentAtCommit(t *testing.T) {
	a, _ := lgStores(t, time.Minute, time.Second)
	jump := lgJump(a)
	parent := lgWorkflow(t, a, func(context.Context, *WorkflowData) error { return nil }, nil, nil)
	ctx, release, err := parent.acquireDrive(context.Background())
	require.NoError(t, err)
	defer release()
	ctx, _, _, _, err = resolveDriveFence(ctx, parent)
	require.NoError(t, err)
	child := &Workflow{WorkflowID: "child", Store: a, dag: parent.dag}
	childCtx, _, f, _, err := resolveDriveFence(asEngineChild(ctx), child)
	require.NoError(t, err)
	// This precondition runs inside the transaction after the SQL fence.
	err = a.saveOnce(NewWorkflowData("child"), func(context.Context, *sql.Tx) error { jump(); return nil }, f)
	require.ErrorIs(t, err, errLeaseUncertain)
	require.ErrorIs(t, ownershipGate(childCtx), errLeaseUncertain)
	_, err = a.Load("child")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestReviewR5a1_FinalAuthorization(t *testing.T) {
	a, _ := lgStores(t, time.Minute, time.Second)
	jump := lgJump(a)
	w := lgWorkflow(t, a, func(context.Context, *WorkflowData) error { return nil }, nil, nil)
	ctx, release, err := w.acquireDrive(context.Background())
	require.NoError(t, err)
	defer release()
	_, _, f, _, err := resolveDriveFence(ctx, w)
	require.NoError(t, err)
	err = a.saveOnce(NewWorkflowData("wf"), func(context.Context, *sql.Tx) error { jump(); return nil }, f)
	require.ErrorIs(t, err, errLeaseUncertain)
	_, err = a.Load("wf")
	require.ErrorIs(t, err, ErrNotFound)
}

type reviewGuardStore struct{ *SQLiteStore }

func TestReviewR5a1_WrapperRefused(t *testing.T) {
	a, _ := lgStores(t, time.Minute, time.Second)
	var called atomic.Bool
	w := lgWorkflow(t, a, func(context.Context, *WorkflowData) error { called.Store(true); return nil }, nil, nil)
	w.Store = &reviewGuardStore{a}
	require.ErrorIs(t, w.Execute(context.Background()), ErrValidation)
	require.False(t, called.Load())
}

func TestReviewR5a1_ExpiryRange(t *testing.T) {
	a, _ := lgStores(t, time.Minute, time.Second)
	a.clock = NewFakeClock(time.Unix(0, math.MaxInt64-1))
	_, err := a.Claim(context.Background(), "wf", "A")
	require.ErrorIs(t, err, ErrValidation)
}

func TestReviewR5a1_StopDoesNotHideRenewalFailure(t *testing.T) {
	a, _ := lgStores(t, time.Second, 10*time.Millisecond)
	started := make(chan struct{})
	g := newLeaseGuard(a, "wf", "A", 1, a.monoNow(), func(error) {}, func(_ context.Context, g *leaseGuard, _ time.Duration) error {
		close(started)
		<-g.stop
		return errLeaseUncertain
	})
	g.start(g.now())
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("renewal not started")
	}
	g.stopAndJoin()
	require.ErrorIs(t, g.check(), errLeaseUncertain)
}

func TestReviewR5a1_UnexpectedRenewalError(t *testing.T) {
	a, _ := lgStores(t, time.Minute, time.Second)
	g := newLeaseGuard(a, "wf", "A", 1, a.monoNow(), func(error) {}, nil)
	require.NoError(t, a.db.Close())
	err := a.renewDirectGuarded(context.Background(), g, time.Millisecond)
	require.ErrorIs(t, err, errLeaseUncertain)
	require.NotErrorIs(t, err, errRenewBusy)
}

func TestReviewR5a1_ReclaimBeforeUndo(t *testing.T) {
	a, b := lgStores(t, 30*time.Second, 10*time.Second)
	clk := NewFakeClock(time.Unix(1000, 0))
	a.clock, b.clock = clk, clk
	w := lgWorkflow(t, a, func(context.Context, *WorkflowData) error { return nil }, nil, nil)
	ctx, release, err := w.acquireDrive(context.Background())
	require.NoError(t, err)
	defer release()
	ctx, _, _, _, err = resolveDriveFence(ctx, w)
	require.NoError(t, err)
	clk.Advance(time.Minute)
	_, err = b.Claim(ctx, "wf", "B")
	require.NoError(t, err)
	var called atomic.Bool
	undo := ActionFunc(func(context.Context, *WorkflowData) error { called.Store(true); return nil })
	out := &sagaOutcome{opts: rollbackOpts{owner: leaseOwnershipOf(ctx)}}
	err = runCompensationWithRetry(context.Background(), &Node{name: "a", compensation: undo}, NewWorkflowData("wf"), out)
	require.ErrorIs(t, err, errLeaseSuperseded)
	require.False(t, called.Load())
}

func TestReviewR5a1_ReleaseAfterTakeover(t *testing.T) {
	a, b := lgStores(t, 30*time.Second, 10*time.Second)
	clk := NewFakeClock(time.Unix(1000, 0))
	a.clock, b.clock = clk, clk
	w := lgWorkflow(t, a, func(context.Context, *WorkflowData) error { return nil }, nil, nil)
	ctx, release, err := w.acquireDrive(context.Background())
	require.NoError(t, err)
	clk.Advance(time.Minute)
	_, claimErr := b.Claim(ctx, "wf", "B")
	finishDriveGrant(ctx, w, release, &err)
	require.NoError(t, claimErr)
	require.ErrorIs(t, err, errLeaseSuperseded)
	owner, _, _ := lgLease(t, b)
	require.Equal(t, "B", owner)
}

func TestReviewR5a1_RenewalRejectsBusyText(t *testing.T) {
	a, _ := lgStores(t, time.Minute, time.Second)
	tok, err := a.Claim(context.Background(), "wf", "A")
	require.NoError(t, err)
	g := newLeaseGuard(a, "wf", "A", tok, a.monoNow(), func(error) {}, nil)
	_, err = a.db.Exec(`CREATE TRIGGER reject_refresh BEFORE UPDATE ON leases BEGIN SELECT RAISE(ABORT,'SQLITE_BUSY rejected'); END`)
	require.NoError(t, err)
	err = a.renewDirectGuarded(context.Background(), g, 100*time.Millisecond)
	require.ErrorIs(t, err, errLeaseUncertain)
	require.ErrorIs(t, g.check(), errLeaseUncertain)
	require.NotErrorIs(t, err, errRenewBusy)
	var ms int
	require.NoError(t, a.db.QueryRow("PRAGMA busy_timeout").Scan(&ms))
	require.Equal(t, 5000, ms)
}

func TestReviewR5a1_RefusedReleaseIsUncertain(t *testing.T) {
	a, _ := lgStores(t, time.Minute, time.Second)
	_, err := a.db.Exec(`CREATE TRIGGER suppress_release BEFORE UPDATE ON leases WHEN NEW.owner_id='' BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	w := lgWorkflow(t, a, func(context.Context, *WorkflowData) error { return nil }, nil, nil)
	err = w.Execute(context.Background())
	require.ErrorIs(t, err, errLeaseUncertain)
	require.NotErrorIs(t, err, errLeaseSuperseded)
	owner, _, _ := lgLease(t, a)
	require.Equal(t, "A", owner)
	require.Equal(t, string(Completed), lgStatus(t, a, "a"))
	require.Zero(t, a.heldToken("wf"))
}
