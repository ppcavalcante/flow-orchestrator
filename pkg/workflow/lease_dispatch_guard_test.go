package workflow

// M26 R5a-2: the lease guard of a level dispatch (RunNext on a store with WithLeaseHeartbeat). The grant is anchored before
// the claim's transaction and covers lookup, factory, seed, Execute and every settlement; a loss cancels the drive,
// settles nothing and is reported.

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ldgRegistry registers type "job": one node running act; build, when set, runs first inside the factory.
func ldgRegistry(t *testing.T, build func(), act func(context.Context, *WorkflowData) error) *Registry {
	t.Helper()
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		if build != nil {
			build()
		}
		b := NewWorkflowBuilder()
		b.AddNode("a").WithAction(ActionFunc(act))
		return b.Build()
	}))
	return reg
}

// ldgReceipt is the disposition of wf's latest dispatch receipt.
func ldgReceipt(t *testing.T, s *SQLiteStore) Disposition {
	t.Helper()
	var d int
	require.NoError(t, s.db.QueryRow(`SELECT disposition FROM dispatch_receipts WHERE workflow_id = 'wf'
		ORDER BY claim_seq DESC LIMIT 1`).Scan(&d))
	return Disposition(d)
}

// ldgContend tries B's claim every 50ms until stop closes, counting the claims it won.
func ldgContend(t *testing.T, b *SQLiteStore, stop <-chan struct{}) *atomic.Int32 {
	t.Helper()
	var won atomic.Int32
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			if _, err := b.ClaimNext("B", "job"); err == nil {
				won.Add(1)
			}
		}
	}()
	return &won
}

func ldgLeaseRev(t *testing.T, s *SQLiteStore) int64 {
	t.Helper()
	var rev int64
	require.NoError(t, s.db.QueryRow(`SELECT lease_rev FROM leases WHERE workflow_id = 'wf'`).Scan(&rev))
	return rev
}

func TestDispatchGuard_ALongActionKeepsItsClaimAcrossSeveralTTLs(t *testing.T) {
	a, b := lgStores(t, 600*time.Millisecond, 200*time.Millisecond)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	stop := make(chan struct{})
	won := ldgContend(t, b, stop)
	reg := ldgRegistry(t, nil, func(context.Context, *WorkflowData) error {
		time.Sleep(2 * time.Second)
		return nil
	})
	res, err := RunNextResult(context.Background(), a, reg, "A")
	close(stop)
	require.NoError(t, err)
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.Zero(t, won.Load(), "no claimant took the run during the long action")

	rev := ldgLeaseRev(t, a)
	time.Sleep(500 * time.Millisecond)
	assert.Equal(t, rev, ldgLeaseRev(t, a), "nothing renews after the dispatch returns")
}

// The grant covers a slow factory: the guard starts at the claim, not at the drive.
func TestDispatchGuard_ASlowFactoryIsCovered(t *testing.T) {
	a, b := lgStores(t, 600*time.Millisecond, 200*time.Millisecond)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	stop := make(chan struct{})
	won := ldgContend(t, b, stop)
	var calls atomic.Int32
	reg := ldgRegistry(t, func() { time.Sleep(1500 * time.Millisecond) }, func(context.Context, *WorkflowData) error {
		calls.Add(1)
		return nil
	})
	res, err := RunNextResult(context.Background(), a, reg, "A")
	close(stop)
	require.NoError(t, err)
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.Zero(t, won.Load())
	assert.EqualValues(t, 1, calls.Load())
}

// A renewal blocked past the cutoff cancels the action, writes nothing and settles nothing: the claim is left to lapse
// and a successor reclaims it.
func TestDispatchGuard_ABlockedRenewalCutsOffAndSettlesNothing(t *testing.T) {
	a, b := lgStores(t, 600*time.Millisecond, 200*time.Millisecond)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	started := make(chan struct{})
	var cutAt atomic.Int64
	reg := ldgRegistry(t, nil, func(ctx context.Context, _ *WorkflowData) error {
		close(started)
		<-ctx.Done()
		cutAt.Store(time.Now().UnixNano())
		return ctx.Err()
	})
	type out struct {
		res DispatchResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := RunNextResult(context.Background(), a, reg, "A")
		done <- out{res, err}
	}()
	<-started
	blockedAt := time.Now()
	a.mu.Lock() // every renewal (and every write) of A waits
	time.Sleep(800 * time.Millisecond)
	a.mu.Unlock()
	o := <-done

	require.ErrorIs(t, o.err, errLeaseAssuranceLost)
	assert.Equal(t, DispositionUnknown, o.res.Disposition, "nothing was settled")
	assert.Less(t, time.Duration(cutAt.Load()-blockedAt.UnixNano()), 600*time.Millisecond, "the action was cut off at the local cutoff")
	assert.Equal(t, wqClaimed, wqState(t, b, "wf"), "the claim is left to lapse")
	assert.Equal(t, DispositionUnknown, ldgReceipt(t, b), "the receipt stays open")
	st := lgStatus(t, b, "a")
	assert.NotEqual(t, string(Failed), st, "no failed state was saved after the loss")
	assert.NotEqual(t, string(Completed), st)

	require.Eventually(t, func() bool {
		_, err := b.ClaimNext("B", "job")
		return err == nil
	}, 3*time.Second, 50*time.Millisecond, "a successor reclaims after the expiry")
	var d int
	require.NoError(t, b.db.QueryRow(`SELECT disposition FROM dispatch_receipts WHERE claim_seq = ?`, int64(o.res.ClaimSequence)).Scan(&d)) //nolint:gosec // test
	assert.Equal(t, DispositionSuperseded, Disposition(d), "A's receipt is closed by the successor's claim")
}

// The settlement's last authorization: a loss between the settlement's body and its COMMIT writes nothing.
func TestDispatchGuard_TheSettlementIsAuthorizedLast(t *testing.T) {
	a, b := lgStores(t, 10*time.Second, 3*time.Second)
	jump := lgJump(a)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	a.settleFaultForTest = func(stage string) error {
		if stage == "commit" {
			jump() // the cutoff passes after the body, before COMMIT
		}
		return nil
	}
	reg := ldgRegistry(t, nil, func(context.Context, *WorkflowData) error { return nil })
	res, err := RunNextResult(context.Background(), a, reg, "A")
	require.ErrorIs(t, err, errLeaseAssuranceLost)
	assert.Equal(t, DispositionUnknown, res.Disposition)
	assert.Equal(t, wqClaimed, wqState(t, b, "wf"), "the settlement was not committed")
	assert.Equal(t, DispositionUnknown, ldgReceipt(t, b))
}

// A lost dispatch renews nothing more, even while an action that ignores cancellation keeps running: the local
// cutoff passes (a monotonic jump) while the database lease is still live, and a successor takes the run over at the
// lease's expiry, before the old action returns.
func TestDispatchGuard_ALostDrivePreventsNoTakeover(t *testing.T) {
	a, b := lgStores(t, 600*time.Millisecond, 200*time.Millisecond)
	jump := lgJump(a)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	started, actionDone := make(chan struct{}), make(chan struct{})
	reg := ldgRegistry(t, nil, func(context.Context, *WorkflowData) error {
		jump()
		close(started)
		time.Sleep(2 * time.Second) // ignores its context
		close(actionDone)
		return nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := RunNextResult(context.Background(), a, reg, "A")
		done <- err
	}()
	<-started
	var tookOverFirst bool
	require.Eventually(t, func() bool {
		if _, err := b.ClaimNext("B", "job"); err == nil {
			select {
			case <-actionDone:
			default:
				tookOverFirst = true
			}
			return true
		}
		return false
	}, 3*time.Second, 50*time.Millisecond, "the lost drive's lease lapses")
	assert.True(t, tookOverFirst, "the takeover happened while the old action still ran: nothing renewed it")
	require.ErrorIs(t, <-done, errLeaseAssuranceLost)
}
