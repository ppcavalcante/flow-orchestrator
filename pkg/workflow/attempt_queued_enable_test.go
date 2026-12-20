package workflow

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4d-3c: queued durable runs enabled — the public drive APIs, the pool, and the C4 Go evidence.

// qeRegistry registers "qd": a durable node "a" (1-minute retries) failing its first `failures` invocations, and
// "lv": a level graph (an unrelated eligible row). mode (when non-nil): 1 makes the "qd" factory fail, 2 makes it build
// a changed definition (an extra durable node "z", which has no ledger row), 3 makes it drop the durable retries.
func qeRegistry(t *testing.T, runs *atomic.Int32, failures int32, p DurableRetryPolicy, mode *atomic.Int32) *Registry {
	t.Helper()
	reg := NewRegistry()
	require.NoError(t, reg.Register("qd", func() (*DAG, error) {
		m := int32(0)
		if mode != nil {
			m = mode.Load()
		}
		if m == 1 {
			return nil, errors.New("factory down")
		}
		b := NewWorkflowBuilder().WithExecutionMode(DurableReadyNodes)
		if m == 3 {
			b.AddNode("a").WithAction(ActionFunc(flaky(runs, failures)))
			return b.Build()
		}
		b.AddNode("a").WithAction(ActionFunc(flaky(runs, failures))).WithDurableRetry(p)
		if m == 2 {
			b.AddNode("z").WithAction(readyNoop()).WithDurableRetry(p)
		}
		return b.Build()
	}))
	require.NoError(t, reg.Register("lv", func() (*DAG, error) {
		b := NewWorkflowBuilder()
		b.AddNode("x").WithAction(readyNoop())
		return b.Build()
	}))
	return reg
}

func qeState(t *testing.T, s *SQLiteStore, id string) string {
	t.Helper()
	var st string
	require.NoError(t, s.db.QueryRow(`SELECT state FROM work_queue WHERE workflow_id = ?`, id).Scan(&st))
	return st
}

func TestQueuedDurableEnable_RunSpecificRefusesANotDueRetryWithNoFallback(t *testing.T) {
	for _, host := range []string{"", "h1"} {
		name := "generic"
		if host != "" {
			name = "host"
		}
		t.Run(name, func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1000, 0))
			h := openSharedLeaseStores(t, 2, clk)
			var runs atomic.Int32
			reg := qeRegistry(t, &runs, 1, qdPolicy(3), nil)
			enqueue := func(id, typ string) {
				var err error
				if host == "" {
					_, err = h[0].Enqueue(id, typ, nil)
				} else {
					_, err = h[0].EnqueueForHost(id, typ, nil, host)
				}
				require.NoError(t, err)
			}
			run := func(s *SQLiteStore, owner, id string) (bool, error) {
				if host == "" {
					return RunSpecific(context.Background(), s, reg, owner, id)
				}
				return RunSpecificForHost(context.Background(), s, reg, owner, host, id)
			}
			enqueue("rq", "qd")
			ran, err := run(h[0], "A", "rq")
			require.NoError(t, err)
			require.True(t, ran)
			require.Equal(t, wqClaimed, qeState(t, h[0], "rq"), "parked, released")
			enqueue("other", "lv")

			ran, err = run(h[1], "B", "rq")
			assert.False(t, ran)
			var refusal *RunRefusedError
			require.ErrorAs(t, err, &refusal)
			require.ErrorIs(t, refusal.Reason, ErrRunNotDue)
			require.ErrorIs(t, err, ErrRunNotDue)
			assert.Equal(t, wqPending, qeState(t, h[1], "other"), "no fallback to another eligible row")
			assert.EqualValues(t, 1, runs.Load())

			clk.Advance(time.Minute)
			ran, err = run(h[1], "B", "rq")
			require.NoError(t, err)
			assert.True(t, ran)
			assert.Equal(t, wqDone, qeState(t, h[1], "rq"))
			assert.EqualValues(t, 2, runs.Load())
			assert.Equal(t, wqPending, qeState(t, h[1], "other"))
		})
	}
}

func TestQueuedDurableEnable_APoolParksAndReclaimsToCompletion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.db")
	seed, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err)
	t.Cleanup(func() { _ = seed.Close() }) //nolint:errcheck // cleanup
	var runs atomic.Int32
	p := DurableRetryPolicy{MaxAttempts: 3, InitialDelay: 50 * time.Millisecond, MaxDelay: 50 * time.Millisecond,
		Factor: 1, PolicyVersion: "v1"}
	reg := qeRegistry(t, &runs, 1, p, nil)
	_, err = seed.Enqueue("rq", "qd", nil)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var claims []DispatchResult
	pool, err := NewPool(func() (*SQLiteStore, error) { return NewSQLiteStore(path, WithMultiProcess()) }, reg, "owner",
		WithPoolSize(1), WithPollInterval(10*time.Millisecond), WithResultObserver(func(_ int, res DispatchResult, err error) {
			if res.Claimed {
				claims = append(claims, res)
			}
			if err != nil || len(claims) == 2 {
				cancel()
			}
		}))
	require.NoError(t, err)
	require.NoError(t, pool.Run(ctx)) // joins the single worker before reading its observations
	require.Len(t, claims, 2)
	require.Equal(t, DispositionParked, claims[0].Disposition)
	require.Equal(t, DispositionDone, claims[1].Disposition)
	require.Greater(t, claims[1].ClaimSequence, claims[0].ClaimSequence)
	assert.Equal(t, wqDone, qeState(t, seed, "rq"), "parked on its retry, reclaimed when due, completed")
	assert.EqualValues(t, 2, runs.Load())
}

func TestQueuedDurableEnable_ATimerWakesAnIndependentSiblingWhileANodeStaysBlocking(t *testing.T) {
	f := newAQ(t)
	var sibling atomic.Int32
	build := func(s *SQLiteStore) *Workflow {
		b := NewWorkflowBuilder().WithWorkflowID("rq").WithExecutionMode(DurableReadyNodes)
		b.AddNode("a").WithAction(readyNoop()).WithDurableRetry(qdPolicy(1))
		b.AddTimer("t", time.Minute)
		b.AddNode("s").WithActionFunc(counting(&sibling, nil)).DependsOn("t")
		return readyWF(t, b, s)
	}
	w := build(f.a)
	require.NoError(t, prepareQueuedDurable(f.a, w.dag, "rq", f.c, nil))
	// Forge a's last attempt into an unknown outcome (Blocking) under the claim.
	fence := claimedFence("rq", f.c.token, nil)
	fence.queue = &queueAuthority{claim: f.c, durable: true, factsOf: func(d *WorkflowData) (bool, bool) { return readyFactsOf(w.dag, d) }}
	qr := &queueRun{s: f.a, id: "rq", fence: fence, a: fence.queue}
	fence.queue.run = qr
	o, err := w.openQueuedDurable(qr, fence)
	require.NoError(t, err)
	o.data.SetNodeStatus("a", Pending)
	o.l.add(ledgerOp{kind: opReserve, node: "a", expect: o.l.rows["a"], at: f.now()})
	require.NoError(t, o.l.commit(o.data))
	o.l.add(ledgerOp{kind: opClose, node: "a", expect: o.l.rows["a"], at: f.now(), event: AttemptInterrupted,
		reason: InterruptHost, next: AttemptStateIndeterminateBlocking})
	require.NoError(t, o.l.commit(o.data))
	o.data.endDeltaCapture()

	res, err := w.driveQueued(context.Background(), f.a, f.c, 3)
	require.NoError(t, err)
	require.Equal(t, DispositionParked, res.Disposition)
	assert.Equal(t, int64(parkRetry), f.park().reason.Int64, "the timer is the wake; the unknown waits for a request")
	assert.Zero(t, sibling.Load())

	f.clk.Advance(time.Minute)
	res = f.reclaimB(build(f.b))
	require.Equal(t, DispositionParked, res.Disposition, "a still blocks")
	assert.EqualValues(t, 1, sibling.Load(), "the timer woke its independent dependent")
	assert.Equal(t, int64(parkResolution), f.park().reason.Int64, "only the unknown is left: it waits for a request")
	assert.Equal(t, int(AttemptStateIndeterminateBlocking),
		f.count(`SELECT state FROM node_attempts WHERE workflow_id = 'rq' AND node_name = 'a'`))
}

// qeParked enqueues "rq" and parks it on its first failed attempt through h[0].
func qeParked(t *testing.T, mode *atomic.Int32) ([]*SQLiteStore, *FakeClock, *Registry, *atomic.Int32) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	runs := new(atomic.Int32)
	reg := qeRegistry(t, runs, 1, qdPolicy(3), mode)
	_, err := h[0].Enqueue("rq", "qd", nil)
	require.NoError(t, err)
	res, err := dispatch(context.Background(), h[0], reg, "A", "", "", defaultMaxAttempts)
	require.NoError(t, err)
	require.Equal(t, DispositionParked, res.Disposition)
	return h, clk, reg, runs
}

func qeParkedAndBound(t *testing.T, s *SQLiteStore) {
	t.Helper()
	var state string
	var parked, active int
	require.NoError(t, s.db.QueryRow(`SELECT q.state, q.parked IS NOT NULL, a.active FROM work_queue q
		JOIN attempt_runs a ON a.workflow_id = q.workflow_id WHERE q.workflow_id = 'rq'`).Scan(&state, &parked, &active))
	assert.Equal(t, []any{wqClaimed, 1, 1}, []any{state, parked, active}, "off the slot, still bound")
}

func TestQueuedDurableEnable_AnUnavailableDefinitionAtAReclaimIsHeld(t *testing.T) {
	for name, m := range map[string]int32{"factory fails": 1, "definition changed": 2,
		"durable retries dropped": 3} {
		t.Run(name, func(t *testing.T) {
			mode := new(atomic.Int32)
			h, clk, reg, runs := qeParked(t, mode)
			mode.Store(m)
			clk.Advance(time.Minute)
			res, err := dispatch(context.Background(), h[1], reg, "B", "", "", defaultMaxAttempts)
			require.Error(t, err, "the unavailable definition is reported")
			assert.Equal(t, DispositionLeftClaimed, res.Disposition, "a protected hold")
			assert.False(t, res.Executed)
			qeParkedAndBound(t, h[1])
			assert.EqualValues(t, 1, runs.Load())
			var z int
			require.NoError(t, h[1].db.QueryRow(`SELECT count(*) FROM node_attempts WHERE workflow_id = 'rq' AND node_name = 'z'`).Scan(&z))
			assert.Zero(t, z, "the changed definition bound nothing")

			// Repaired, a reclaim after the hold's lease lapses finishes the run on its original definition.
			mode.Store(0)
			res, err = dispatch(context.Background(), h[1], reg, "B", "", "", defaultMaxAttempts)
			require.NoError(t, err)
			require.False(t, res.Claimed, "the hold keeps its lease")
			clk.Advance(time.Minute)
			res, err = dispatch(context.Background(), h[1], reg, "B", "", "", defaultMaxAttempts)
			require.NoError(t, err)
			assert.Equal(t, DispositionDone, res.Disposition)
			assert.EqualValues(t, 2, runs.Load())
		})
	}
}

func TestQueuedDurableEnable_AParkWithAMissingLedgerRowIsNeverOffered(t *testing.T) {
	h, clk, reg, runs := qeParked(t, nil)
	require.NoError(t, rawExec(h[1], "DROP TRIGGER trg_node_attempts_delete_v1"))
	require.NoError(t, rawExec(h[1], `DELETE FROM node_attempts WHERE workflow_id = 'rq'`))
	clk.Advance(time.Minute)

	res, err := dispatch(context.Background(), h[1], reg, "B", "", "", defaultMaxAttempts)
	require.NoError(t, err)
	assert.False(t, res.Claimed, "a corrupt park is left untouched for the next candidate")
	ran, err := RunSpecific(context.Background(), h[1], reg, "B", "rq")
	assert.False(t, ran)
	require.ErrorIs(t, err, ErrCorruptData, "a specific request reports it")
	var owner string
	require.NoError(t, h[1].db.QueryRow("SELECT owner_id FROM leases WHERE workflow_id='rq'").Scan(&owner))
	require.Empty(t, owner, "no claim or protected hold was created")
	qeParkedAndBound(t, h[1])
	assert.EqualValues(t, 1, runs.Load())
}

func TestQueuedDurableEnable_CancelAfterPruningDoesNotCloseTwice(t *testing.T) {
	h, _, reg, runs := qeParked(t, nil)
	ctx := context.Background()
	page, err := h[0].AttemptEvents(ctx, "rq", "a", 0, 10)
	require.NoError(t, err)
	require.Len(t, page.Events, 2)
	require.Equal(t, AttemptStarted, page.Events[0].Kind)
	require.Equal(t, AttemptRetrying, page.Events[1].Kind)
	through := page.Events[1].Sequence
	require.LessOrEqual(t, through, uint64(1<<63-1))
	pruneAttemptEventsForTest(t, h[0], "rq", int64(through)) //nolint:gosec // G115: bounded above

	ok, err := h[0].CancelRunning("rq")
	require.NoError(t, err)
	require.True(t, ok)
	res, err := RunNextResult(ctx, h[1], reg, "B")
	require.NoError(t, err)
	require.Equal(t, DispositionCancelled, res.Disposition)
	require.EqualValues(t, 1, runs.Load())
	sum, err := h[1].AttemptSummary(ctx, "rq", "a")
	require.NoError(t, err)
	require.Equal(t, AttemptStateClosed, sum.State)
	require.EqualValues(t, 1, sum.Used)
	require.Equal(t, through, sum.RemovedThrough)
	require.Equal(t, through, sum.LastSequence)
	page, err = h[1].AttemptEvents(ctx, "rq", "a", 0, 10)
	require.NoError(t, err)
	require.True(t, page.Truncated)
	require.Empty(t, page.Events, "a closed retry gets no second event after pruning")
}

func TestQueuedDurableEnable_DroppedPolicyWithoutDebtUsesUnavailableSettlement(t *testing.T) {
	// Lose the first worker immediately after binding, before any reservation.
	f := newAQ(t)
	var calls atomic.Int32
	w := qdWorkflow(t, f.a, qdPolicy(2), flaky(&calls, 0), nil)
	require.NoError(t, prepareQueuedDurable(f.a, w.dag, "rq", f.c, nil))
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		b := NewWorkflowBuilder().WithExecutionMode(DurableReadyNodes)
		b.AddNode("a").WithAction(ActionFunc(flaky(&calls, 0)))
		b.AddNode("b").WithAction(readyNoop()).DependsOn("a")
		return b.Build()
	}))
	f.clk.Advance(time.Minute)
	res, err := RunNextResult(context.Background(), f.b, reg, "B")
	require.ErrorIs(t, err, errDurableRetryUnavailable)
	require.Equal(t, DispositionFailed, res.Disposition, "no obligations require a hold")
	require.False(t, res.Executed)
	require.Zero(t, calls.Load())
	require.Zero(t, f.active())
}

func TestQueuedDurableEnable_UnavailableFactoryWithMissingSummaryHolds(t *testing.T) {
	// A lapsed live claim takes a different path from a released timed park.
	f := newAQ(t)
	f.bind(nil)
	f.unguard("trg_node_attempts_delete_v1")
	require.NoError(t, rawExec(f.a, "DELETE FROM node_attempts WHERE workflow_id='rq' AND node_name='a'"))
	reg := NewRegistry()
	down := errors.New("factory unavailable")
	require.NoError(t, reg.Register("job", func() (*DAG, error) { return nil, down }))
	f.clk.Advance(time.Minute)
	res, err := RunNextResult(context.Background(), f.b, reg, "B")
	require.ErrorIs(t, err, down)
	require.Equal(t, DispositionLeftClaimed, res.Disposition)
	require.False(t, res.Executed)
	qeParkedAndBound(t, f.b)
	require.Equal(t, "B", f.park().owner)
}
