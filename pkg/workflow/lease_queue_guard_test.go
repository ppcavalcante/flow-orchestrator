package workflow

// M26 R5a-2: the lease guard of a queue drive (a queued ready run, or a queued durable run, dispatched on a store with
// WithLeaseHeartbeat). The dispatch's grant covers lookup, factory and the first bind (handed over to a managed renewal),
// then the queue drive's authority renews it; a loss settles nothing and writes nothing, not even the executed mark.

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lqgRegistry registers type "job": a ready graph with one node running act; durable gives it a durable retry policy
// (a queued durable run).
func lqgRegistry(t *testing.T, durable bool, act func(context.Context, *WorkflowData) error) *Registry {
	t.Helper()
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		b := NewWorkflowBuilder().WithExecutionMode(DurableReadyNodes)
		nb := b.AddNode("a").WithAction(ActionFunc(act))
		if durable {
			nb.WithDurableRetry(qdPolicy(2))
		}
		return b.Build()
	}))
	return reg
}

// lqgClaim is B's claim of "wf" as a ready-capable worker (a managed run is claimable only by one).
func lqgClaim(b *SQLiteStore) error {
	_, err := b.claimNext("B", "", "wf", nil, readyCapQueue)
	return err
}

// lqgContend tries B's ready-capable claim every 50ms until stop closes, counting the claims it won.
func lqgContend(b *SQLiteStore, stop <-chan struct{}) *atomic.Int32 {
	var won atomic.Int32
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			if lqgClaim(b) == nil {
				won.Add(1)
			}
		}
	}()
	return &won
}

func lqgExecuted(t *testing.T, s *SQLiteStore, seq uint64) int {
	t.Helper()
	var e int
	require.NoError(t, s.db.QueryRow(`SELECT executed FROM dispatch_receipts WHERE claim_seq = ?`, int64(seq)).Scan(&e)) //nolint:gosec // test
	return e
}

// A first ready (and a first durable) dispatch keeps its claim across several TTLs: the grant renews as a plain claim
// until the bind, as a managed run's after it (a plain renewal of a managed run is refused by its triggers), and under
// the queue drive's authority once the drive starts.
func TestQueueGuard_AFirstDispatchKeepsItsClaimAcrossSeveralTTLs(t *testing.T) {
	for _, durable := range []bool{false, true} {
		name := "ready"
		if durable {
			name = "durable"
		}
		t.Run(name, func(t *testing.T) {
			// A 1.5s lease with a 250ms heartbeat: a 600ms lease lost its local cutoff to one
			// scheduling stall on a loaded -race CI runner (CI 2026-12-20, fenced out — the safe
			// direction). The node still spans more than two leases.
			const ttl = 1500 * time.Millisecond
			a, b := lgStores(t, ttl, 250*time.Millisecond)
			_, err := a.Enqueue("wf", "job", nil)
			require.NoError(t, err)
			stop := make(chan struct{})
			won := lqgContend(b, stop)
			reg := lqgRegistry(t, durable, func(context.Context, *WorkflowData) error {
				time.Sleep(ttl*2 + ttl/2)
				return nil
			})
			res, err := RunNextResult(context.Background(), a, reg, "A")
			close(stop)
			require.NoError(t, err)
			assert.Equal(t, DispositionDone, res.Disposition)
			assert.Zero(t, won.Load(), "no claimant took the run during the long node")

			rev := ldgLeaseRev(t, a)
			time.Sleep(500 * time.Millisecond)
			assert.Equal(t, rev, ldgLeaseRev(t, a), "nothing renews after the dispatch returns")
		})
	}
}

// A slow factory before the first bind is covered by the plain grant; the bind then hands it over.
func TestQueueGuard_ASlowFactoryBeforeTheBindIsCovered(t *testing.T) {
	a, b := lgStores(t, 600*time.Millisecond, 200*time.Millisecond)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	stop := make(chan struct{})
	won := lqgContend(b, stop)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		time.Sleep(1500 * time.Millisecond)
		bl := NewWorkflowBuilder().WithExecutionMode(DurableReadyNodes)
		bl.AddNode("a").WithAction(ActionFunc(func(context.Context, *WorkflowData) error {
			time.Sleep(time.Second)
			return nil
		}))
		return bl.Build()
	}))
	res, err := RunNextResult(context.Background(), a, reg, "A")
	close(stop)
	require.NoError(t, err)
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.Zero(t, won.Load())
}

// A queue drive whose renewal is blocked past the cutoff interrupts its node, settles nothing and writes nothing (its
// receipt stays open and unmarked); a successor reclaims the run after the expiry.
func TestQueueGuard_ABlockedRenewalCutsOffAndSettlesNothing(t *testing.T) {
	a, b := lgStores(t, 600*time.Millisecond, 200*time.Millisecond)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	started := make(chan struct{})
	reg := lqgRegistry(t, false, func(ctx context.Context, _ *WorkflowData) error {
		close(started)
		<-ctx.Done()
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
	a.mu.Lock()
	time.Sleep(800 * time.Millisecond)
	a.mu.Unlock()
	o := <-done

	require.ErrorIs(t, o.err, errLeaseAssuranceLost)
	assert.Equal(t, DispositionUnknown, o.res.Disposition, "nothing was settled")
	assert.Equal(t, wqClaimed, wqState(t, b, "wf"))
	assert.Equal(t, DispositionUnknown, ldgReceipt(t, b), "the receipt stays open")
	assert.Zero(t, lqgExecuted(t, b, o.res.ClaimSequence), "a lost drive does not even mark its receipt executed")
	require.Eventually(t, func() bool {
		return lqgClaim(b) == nil
	}, 3*time.Second, 50*time.Millisecond, "a successor reclaims after the expiry")
}

// The queue settlement's last authorization: a loss between the settlement's body and its COMMIT writes nothing.
func TestQueueGuard_TheSettlementIsAuthorizedLast(t *testing.T) {
	a, b := lgStores(t, 10*time.Second, 3*time.Second)
	jump := lgJump(a)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	var settles atomic.Int32
	a.settleFaultForTest = func(stage string) error {
		if stage == "commit" && settles.Add(1) == 1 {
			jump()
		}
		return nil
	}
	reg := lqgRegistry(t, false, func(context.Context, *WorkflowData) error { return nil })
	res, err := RunNextResult(context.Background(), a, reg, "A")
	require.ErrorIs(t, err, errLeaseAssuranceLost)
	assert.Equal(t, DispositionUnknown, res.Disposition)
	assert.Equal(t, wqClaimed, wqState(t, b, "wf"), "the settlement was not committed")
	assert.Equal(t, DispositionUnknown, ldgReceipt(t, b))
}

// A lost queue drive renews nothing more while a node that ignores cancellation keeps running: the local cutoff passes
// while the database lease is live, and a successor takes the run over at the expiry, before the old node returns.
func TestQueueGuard_ALostDrivePreventsNoTakeover(t *testing.T) {
	a, b := lgStores(t, 600*time.Millisecond, 200*time.Millisecond)
	jump := lgJump(a)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	started, nodeDone := make(chan struct{}), make(chan struct{})
	reg := lqgRegistry(t, false, func(context.Context, *WorkflowData) error {
		jump()
		close(started)
		time.Sleep(2 * time.Second) // ignores its context
		close(nodeDone)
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
		if lqgClaim(b) == nil {
			select {
			case <-nodeDone:
			default:
				tookOverFirst = true
			}
			return true
		}
		return false
	}, 3*time.Second, 50*time.Millisecond, "the lost drive's lease lapses")
	assert.True(t, tookOverFirst, "the takeover happened while the old node still ran: nothing renewed it")
	require.ErrorIs(t, <-done, errLeaseAssuranceLost)
}

// The first bind hands the grant over: renewals after it are a managed run's (a plain renewal of a managed run is
// refused by its triggers), here across several intervals before the queue drive attaches its authority.
func TestQueueGuard_TheFirstBindHandsTheGrantOver(t *testing.T) {
	a, b := lgStores(t, 600*time.Millisecond, 200*time.Millisecond)
	readyBoundHookForTest = func() { time.Sleep(time.Second) }
	t.Cleanup(func() { readyBoundHookForTest = nil })
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	stop := make(chan struct{})
	won := lqgContend(b, stop)
	reg := lqgRegistry(t, false, func(context.Context, *WorkflowData) error { return nil })
	res, err := RunNextResult(context.Background(), a, reg, "A")
	close(stop)
	require.NoError(t, err)
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.Zero(t, won.Load())
}

// A loss found by a journal write (not by the guard) still makes the drive's probe read-only: a successor's takeover
// is reported as a supersession, and this claim's receipt is not even marked executed.
func TestQueueGuard_ALossFoundByAWriteProbesReadOnly(t *testing.T) {
	a, _ := lgStores(t, 10*time.Second, 3*time.Second)
	late, err := NewSQLiteStore(a.path, WithMultiProcess(), withSQLiteLeaseTTL(10*time.Second),
		withSQLiteClock(NewFakeClock(time.Now().Add(time.Hour)))) // sees A's lease long expired
	require.NoError(t, err)
	t.Cleanup(func() { _ = late.Close() }) //nolint:errcheck // cleanup
	_, err = a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	reg := lqgRegistry(t, false, func(context.Context, *WorkflowData) error {
		return lqgClaim(late) // the successor takes over; the node's own checkpoint then finds it
	})
	res, err := RunNextResult(context.Background(), a, reg, "A")
	require.ErrorIs(t, err, ErrFencedOut, "the loss is the drive's diagnostic")
	assert.Equal(t, DispositionSuperseded, res.Disposition)
	assert.Zero(t, lqgExecuted(t, late, res.ClaimSequence), "a lost guarded drive writes nothing, not even its executed mark")
}

// The first bind is authorized last: a loss before its COMMIT (here a monotonic jump in the factory, which no timer has
// seen yet) binds nothing.
func TestQueueGuard_TheFirstBindIsAuthorizedLast(t *testing.T) {
	for _, durable := range []bool{false, true} {
		name := "ready"
		if durable {
			name = "durable"
		}
		t.Run(name, func(t *testing.T) { lqgBindAuthorized(t, durable) })
	}
}

func lqgBindAuthorized(t *testing.T, durable bool) {
	a, b := lgStores(t, 10*time.Second, 3*time.Second)
	jump := lgJump(a)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	var ran atomic.Int32
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		jump()
		bl := NewWorkflowBuilder().WithExecutionMode(DurableReadyNodes)
		nb := bl.AddNode("a").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { ran.Add(1); return nil }))
		if durable {
			nb.WithDurableRetry(qdPolicy(2))
		}
		return bl.Build()
	}))
	res, err := RunNextResult(context.Background(), a, reg, "A")
	require.ErrorIs(t, err, errLeaseAssuranceLost)
	assert.Equal(t, DispositionUnknown, res.Disposition)
	assert.Zero(t, ran.Load())
	var bound, ledger int
	require.NoError(t, b.db.QueryRow(`SELECT (SELECT COUNT(*) FROM ready_runs WHERE workflow_id = 'wf'),
		(SELECT COUNT(*) FROM attempt_runs WHERE workflow_id = 'wf')`).Scan(&bound, &ledger))
	assert.Zero(t, bound, "the bind was not committed")
	assert.Zero(t, ledger)
	assert.Equal(t, wqClaimed, wqState(t, b, "wf"))
}

// A queued durable attempt's outcome is a ledger write: after a loss during the attempt it is not committed, and the
// reservation stays open for the successor to reconcile.
func TestQueueGuard_ALedgerWriteAfterALossIsNotCommitted(t *testing.T) {
	a, b := lgStores(t, 10*time.Second, 3*time.Second)
	jump := lgJump(a)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	reg := lqgRegistry(t, true, func(context.Context, *WorkflowData) error {
		jump()
		return nil
	})
	res, err := RunNextResult(context.Background(), a, reg, "A")
	require.ErrorIs(t, err, errLeaseAssuranceLost)
	assert.Equal(t, DispositionUnknown, res.Disposition)
	var state int
	require.NoError(t, b.db.QueryRow(`SELECT state FROM node_attempts WHERE workflow_id = 'wf' AND node_name = 'a'`).Scan(&state))
	assert.Equal(t, int(AttemptStateOpen), state, "the outcome was not committed")
	assert.NotEqual(t, string(Completed), lgStatus(t, b, "a"))
}

// A cancellation redirect keeps the grant: the redirected settlement leaves the authority open, and the cancellation
// pass (an undo longer than several TTLs) is renewed until the final settlement.
func TestQueueGuard_ACancellationRedirectKeepsTheGrant(t *testing.T) {
	a, b := lgStores(t, 600*time.Millisecond, 200*time.Millisecond)
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	bStarted := make(chan struct{})
	var undone atomic.Int32
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		bl := NewWorkflowBuilder().WithExecutionMode(DurableReadyNodes)
		bl.AddNode("a").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return nil })).
			WithCompensation(ActionFunc(func(context.Context, *WorkflowData) error {
				time.Sleep(2 * time.Second)
				undone.Add(1)
				return nil
			}))
		bl.AddNode("b").WithAction(ActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			close(bStarted)
			<-ctx.Done()
			return ctx.Err()
		})).DependsOn("a")
		return bl.Build()
	}))
	stop := make(chan struct{})
	var won *atomic.Int32
	go func() {
		<-bStarted
		_, cerr := a.CancelRunning("wf")
		assert.NoError(t, cerr)
	}()
	won = lqgContend(b, stop)
	res, err := RunNextResult(context.Background(), a, reg, "A")
	close(stop)
	require.ErrorIs(t, err, ErrRolledBack)
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.EqualValues(t, 1, undone.Load())
	assert.Zero(t, won.Load(), "no claimant took the run during the cancellation pass")
}
