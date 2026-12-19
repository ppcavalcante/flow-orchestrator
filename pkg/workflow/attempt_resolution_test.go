package workflow

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4b-3d: host resolution of an unknown attempt outcome.

// rsStores opens a file store and a second handle on the same file (another writer of the same database).
func rsStores(t *testing.T) (*SQLiteStore, *SQLiteStore) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rs.db")
	s, err := NewSQLiteStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // test cleanup
	s2, err := NewSQLiteStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s2.Close() }) //nolint:errcheck // test cleanup
	return s, s2
}

// rsSpec is one node of an rsWorkflow: durable when max > 0.
type rsSpec struct {
	name     string
	max      uint32
	tolerate bool
	deps     []string
	success  []string
	fn       func(context.Context, *WorkflowData) error
}

// rsWorkflow builds "rw" from specs, opted into durable drives; calls counts every action invocation.
func rsWorkflow(t *testing.T, s *SQLiteStore, calls *atomic.Int32, specs ...rsSpec) *Workflow {
	t.Helper()
	b := readyBuilder()
	for _, sp := range specs {
		fn := sp.fn
		if fn == nil {
			fn = func(context.Context, *WorkflowData) error { return nil }
		}
		nb := b.AddNode(sp.name).WithAction(ActionFunc(func(ctx context.Context, d *WorkflowData) error {
			calls.Add(1)
			return fn(ctx, d)
		}))
		if sp.max > 0 {
			nb.WithDurableRetry(ddPolicy(sp.max))
		}
		if sp.tolerate {
			nb.WithContinueOnError()
		}
		if len(sp.deps) > 0 {
			nb.DependsOn(sp.deps...)
		}
		if len(sp.success) > 0 {
			nb.DependsOnSuccess(sp.success...)
		}
	}
	w := readyWF(t, b, s)
	w.durableOptIn = true
	return w
}

// rsBind binds "rw" as a first durable drive would.
func rsBind(t *testing.T, s *SQLiteStore, w *Workflow) {
	t.Helper()
	policies, _ := durablePolicies(w.dag)
	_, err := s.bindLedgerRun(driveFence{}, "rw", 0, w.dag.DefinitionDigest(), policies)
	require.NoError(t, err)
}

// rsLedger leaves node in target (Open, IndeterminateBlocking, or Deferred with a decision an hour in the future, which
// the clock contradicts), as a crashed drive would have; pre edits the journal in every step.
func rsLedger(t *testing.T, s *SQLiteStore, w *Workflow, node string, target AttemptState, pre func(*WorkflowData)) {
	t.Helper()
	policies, _ := durablePolicies(w.dag)
	digest := w.dag.DefinitionDigest()
	step := func(prep func(d *WorkflowData, row attemptRow) ledgerOp) {
		snap, err := s.readLedgerSnapshot("rw", digest, policies)
		require.NoError(t, err)
		for name := range w.dag.nodes { // as a drive's start does: every node it has not settled is Pending
			if st, _ := snap.data.GetNodeStatus(name); st == "" {
				snap.data.SetNodeStatus(name, Pending)
			}
		}
		if pre != nil {
			pre(snap.data)
		}
		op := prep(snap.data, snap.attempts[node])
		require.NoError(t, s.saveLedger(snap.data, driveFence{}, &attemptWrite{auth: snap.auth, expectRev: snap.rev,
			ops: []ledgerOp{op}}))
	}
	now := time.Now().UnixNano()
	step(func(d *WorkflowData, row attemptRow) ledgerOp {
		d.SetNodeStatus(node, Pending)
		return ledgerOp{kind: opReserve, node: node, expect: row, at: now}
	})
	switch target {
	case AttemptStateOpen:
	case AttemptStateIndeterminateBlocking:
		step(func(_ *WorkflowData, row attemptRow) ledgerOp {
			return ledgerOp{kind: opClose, node: node, expect: row, at: now, event: AttemptInterrupted,
				reason: InterruptCrash, next: AttemptStateIndeterminateBlocking}
		})
	case AttemptStateDeferred:
		future := now + int64(time.Hour)
		step(func(d *WorkflowData, row attemptRow) ledgerOp {
			d.SetNodeStatus(node, Waiting)
			d.SetWait(node, future+int64(time.Millisecond))
			return ledgerOp{kind: opClose, node: node, expect: row, at: future, event: AttemptRetrying,
				next: AttemptStateDeferred, delay: int64(time.Millisecond)}
		})
	default:
		t.Fatalf("rsLedger: unsupported target %v", target)
	}
}

func rsWaits(d *WorkflowData) map[string]int64 {
	out := map[string]int64{}
	d.ForEachWait(func(name string, at int64) { out[name] = at })
	return out
}

func rsRequest(t *testing.T, s *SQLiteStore, node, key string) ResolutionRecord {
	t.Helper()
	rec, err := s.RequestAttemptResolution(context.Background(), "rw", node, 1, ResolveFailed, key)
	require.NoError(t, err)
	return rec
}

func rsEvents(t *testing.T, s *SQLiteStore, node string) []AttemptEvent {
	t.Helper()
	page, err := s.AttemptEvents(context.Background(), "rw", node, 0, 100)
	require.NoError(t, err)
	return page.Events
}

// rsBlocked returns a run whose only durable node "a" (one attempt) is blocking on an unknown outcome.
func rsBlocked(t *testing.T, s *SQLiteStore, calls *atomic.Int32, specs ...rsSpec) *Workflow {
	t.Helper()
	w := rsWorkflow(t, s, calls, append([]rsSpec{{name: "a", max: 1}}, specs...)...)
	rsBind(t, s, w)
	rsLedger(t, s, w, "a", AttemptStateIndeterminateBlocking, nil)
	return w
}

func TestResolution_HardRequestHaltsAndRetires(t *testing.T) {
	s, _ := rsStores(t)
	var calls atomic.Int32
	w := rsBlocked(t, s, &calls, rsSpec{name: "b", deps: []string{"a"}})
	rec := rsRequest(t, s, "a", "op-1")
	assert.Equal(t, ResolutionPending, rec.State)
	assert.Zero(t, rec.AppliedSequence)
	assert.False(t, rec.RequestedAt.IsZero())
	assert.Equal(t, time.UTC, rec.RequestedAt.Location())

	err := w.Execute(context.Background())
	var ee *ExecutionError
	require.ErrorAs(t, err, &ee)
	assert.Zero(t, calls.Load(), "a resolution invokes nothing")
	assert.Equal(t, AttemptStateResolvedFailed, ddSummary(t, s, "a").State)
	assert.Equal(t, Failed, statusNow(s, "a"))
	assert.Equal(t, Skipped, statusNow(s, "b"))
	evs := rsEvents(t, s, "a")
	require.Len(t, evs, 3)
	assert.Equal(t, AttemptResolved, evs[2].Kind)
	assert.EqualValues(t, 1, evs[2].Attempt)
	assert.True(t, drRetired(t, s))

	again := rsRequest(t, s, "a", "op-1")
	assert.Equal(t, ResolutionApplied, again.State)
	assert.Equal(t, evs[2].Sequence, again.AppliedSequence)
	assert.True(t, again.RequestedAt.Equal(rec.RequestedAt))

	// Replay survives the journal's deletion.
	require.NoError(t, s.Delete("rw"))
	after := rsRequest(t, s, "a", "op-1")
	assert.Equal(t, again, after)
	_, err = s.RequestAttemptResolution(context.Background(), "rw", "a", 1, ResolveFailed, "op-2")
	require.ErrorIs(t, err, ErrConflict)
}

func TestResolution_ToleratedReleasesDependents(t *testing.T) {
	s, _ := rsStores(t)
	var calls atomic.Int32
	w := rsWorkflow(t, s, &calls, rsSpec{name: "a", max: 1, tolerate: true},
		rsSpec{name: "b", deps: []string{"a"}}, rsSpec{name: "c", success: []string{"a"}})
	rsBind(t, s, w)
	rsLedger(t, s, w, "a", AttemptStateIndeterminateBlocking, nil)
	require.ErrorIs(t, w.Execute(context.Background()), ErrAttemptIndeterminate)
	rsRequest(t, s, "a", "k")
	require.NoError(t, w.Execute(context.Background()))
	assert.Equal(t, Failed, statusNow(s, "a"))
	assert.Equal(t, Completed, statusNow(s, "b"), "an ordinary dependent runs after a tolerated failure")
	assert.Equal(t, Skipped, statusNow(s, "c"), "a success-only dependent does not")
	assert.EqualValues(t, 1, calls.Load())
	assert.True(t, drRetired(t, s))
}

func TestResolution_RequestRefusals(t *testing.T) {
	s, _ := rsStores(t)
	var calls atomic.Int32
	w := rsWorkflow(t, s, &calls, rsSpec{name: "a", max: 1}, rsSpec{name: "n", max: 1})
	ctx := context.Background()
	_, err := s.RequestAttemptResolution(ctx, "rw", "a", 1, ResolveFailed, "k")
	require.ErrorIs(t, err, ErrNotFound, "unbound id")
	rsBind(t, s, w)
	rsLedger(t, s, w, "a", AttemptStateIndeterminateBlocking, nil)

	_, err = s.RequestAttemptResolution(ctx, "rw", "zz", 1, ResolveFailed, "k")
	require.ErrorIs(t, err, ErrNotFound, "unknown node")
	_, err = s.RequestAttemptResolution(ctx, "rw", "n", 1, ResolveFailed, "k")
	require.ErrorIs(t, err, ErrValidation, "a node that never ran")
	require.NotErrorIs(t, err, ErrNotFound)
	_, err = s.RequestAttemptResolution(ctx, "rw", "a", 2, ResolveFailed, "k")
	require.ErrorIs(t, err, ErrValidation, "another attempt")
	_, err = s.RequestAttemptResolution(ctx, "rw", "a", 0, ResolveFailed, "k")
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.RequestAttemptResolution(ctx, "rw", "a", 1, AttemptResolution(2), "k")
	require.ErrorIs(t, err, ErrValidation, "an unsupported decision")
	require.NotErrorIs(t, err, ErrConflict)
	_, err = s.RequestAttemptResolution(ctx, "rw", "a", 1, ResolveFailed, "")
	require.ErrorIs(t, err, ErrValidation)
	long := strings.Repeat("x", MaxResolutionKeyBytes+1)
	_, err = s.RequestAttemptResolution(ctx, "rw", "a", 1, ResolveFailed, long)
	require.ErrorIs(t, err, ErrValidation)
	assert.NotContains(t, err.Error(), long, "the key is never in an error")

	// A key of exactly the limit, with a zero byte and multi-byte characters, replays byte for byte.
	key := "é\x00" + strings.Repeat("k", MaxResolutionKeyBytes-3)
	require.Len(t, key, MaxResolutionKeyBytes)
	rsRequest(t, s, "a", key)
	assert.Equal(t, ResolutionPending, rsRequest(t, s, "a", key).State)
	_, err = s.RequestAttemptResolution(ctx, "rw", "a", 1, ResolveFailed, "é\x00")
	require.ErrorIs(t, err, ErrConflict, "a key equal only up to its zero byte")
	assert.NotContains(t, err.Error(), "é")
	_, err = s.RequestAttemptResolution(ctx, "rw", "a", 1, AttemptResolution(2), key)
	require.ErrorIs(t, err, ErrConflict, "a different decision on a recorded attempt")
}

func TestResolution_RetiredRefusesNewRequests(t *testing.T) {
	s, _ := rsStores(t)
	var calls atomic.Int32
	w := rsBlocked(t, s, &calls, rsSpec{name: "x", fn: func(context.Context, *WorkflowData) error {
		return errors.New("hard")
	}})
	var ee *ExecutionError
	require.ErrorAs(t, w.Execute(context.Background()), &ee) // x halts the run: "a" is retained, the run retires
	require.True(t, drRetired(t, s))
	assert.Equal(t, AttemptStateIndeterminateRetained, ddSummary(t, s, "a").State)
	_, err := s.RequestAttemptResolution(context.Background(), "rw", "a", 1, ResolveFailed, "k")
	require.ErrorIs(t, err, ErrAttemptRunBound)
}

// The table refuses any write outside a drive's ledger transaction, and replacement of a recorded request.
func TestResolution_TableGuards(t *testing.T) {
	s, _ := rsStores(t)
	var calls atomic.Int32
	rsBlocked(t, s, &calls)
	rsRequest(t, s, "a", "orig")
	for _, q := range []string{
		`INSERT OR REPLACE INTO attempt_resolutions (workflow_id, node_name, attempt, generation, decision, key,
			requested_at, state) SELECT workflow_id, node_name, attempt, generation, decision, X'6E6577', requested_at, 1
			FROM attempt_resolutions`,
		`REPLACE INTO attempt_resolutions SELECT workflow_id, node_name, attempt, generation, decision, X'6E6577',
			requested_at, state, applied_seq FROM attempt_resolutions`,
		`UPDATE attempt_resolutions SET key = X'6E6577'`,
		`UPDATE attempt_resolutions SET state = 3`,
		`UPDATE attempt_resolutions SET state = 2, applied_seq = 1`,
		`DELETE FROM attempt_resolutions`,
	} {
		_, err := s.db.Exec(q)
		require.Error(t, err, q)
	}
	assert.Equal(t, ResolutionPending, rsRequest(t, s, "a", "orig").State, "the original request is intact")
}

// An earlier Open, a suspect Deferred, a tolerated and two hard requests and an unrequested blocking sibling settle
// in one write: tolerated through the first hard request, then the stop.
func TestResolution_StopPrecedence(t *testing.T) {
	s, _ := rsStores(t)
	var calls atomic.Int32
	w := rsCombo(t, s, &calls)
	err := w.Execute(context.Background())
	var ee *ExecutionError
	require.ErrorAs(t, err, &ee)
	require.Len(t, ee.FailedNodes, 1)
	assert.Equal(t, "a2", ee.FailedNodes[0].NodeName)
	assert.Zero(t, calls.Load())

	kinds := func(node string) []AttemptKind {
		var out []AttemptKind
		for _, e := range rsEvents(t, s, node) {
			out = append(out, e.Kind)
		}
		return out
	}
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptInterrupted}, kinds("a0"))
	assert.Equal(t, AttemptStateIndeterminateRetained, ddSummary(t, s, "a0").State, "an earlier Open is retained")
	for _, n := range []string{"a1", "a2"} {
		assert.Equal(t, []AttemptKind{AttemptStarted, AttemptInterrupted, AttemptResolved}, kinds(n), n)
		assert.Equal(t, AttemptStateResolvedFailed, ddSummary(t, s, n).State, n)
		assert.Equal(t, Failed, statusNow(s, n), n)
		assert.Equal(t, ResolutionApplied, rsRequest(t, s, n, "k-"+n).State, n)
	}
	assert.Equal(t, AttemptStateIndeterminateRetained, ddSummary(t, s, "a3").State)
	assert.Equal(t, ResolutionSuperseded, rsRequest(t, s, "a3", "k-a3").State, "a request after the first hard one")
	assert.Equal(t, AttemptStateIndeterminateRetained, ddSummary(t, s, "a4").State)
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying}, kinds("d"), "closed, never rebased")
	assert.Equal(t, AttemptStateClosed, ddSummary(t, s, "d").State)
	for _, n := range []string{"a0", "a3", "a4"} {
		assert.Equal(t, Pending, statusNow(s, n), n)
	}
	assert.Equal(t, Skipped, statusNow(s, "d"))
	assert.Equal(t, Skipped, statusNow(s, "o"))
	d, err := s.Load("rw")
	require.NoError(t, err)
	assert.Empty(t, rsWaits(d))
	assert.True(t, drRetired(t, s))
}

// rsCombo binds the run of TestResolution_StopPrecedence: a0 Open; a1 (tolerated), a2, a3 blocking with requests; a4
// blocking with none; d deferred and contradicted by the clock; o an ordinary node that never ran.
func rsCombo(t *testing.T, s *SQLiteStore, calls *atomic.Int32) *Workflow {
	t.Helper()
	w := rsWorkflow(t, s, calls, rsSpec{name: "a0", max: 1}, rsSpec{name: "a1", max: 1, tolerate: true},
		rsSpec{name: "a2", max: 1}, rsSpec{name: "a3", max: 1}, rsSpec{name: "a4", max: 1}, rsSpec{name: "d", max: 2},
		rsSpec{name: "o", deps: []string{"a1"}})
	rsBind(t, s, w)
	rsLedger(t, s, w, "a0", AttemptStateOpen, nil)
	for _, n := range []string{"a1", "a2", "a3", "a4"} {
		rsLedger(t, s, w, n, AttemptStateIndeterminateBlocking, nil)
	}
	rsLedger(t, s, w, "d", AttemptStateDeferred, nil)
	for _, n := range []string{"a1", "a2", "a3"} {
		rsRequest(t, s, n, "k-"+n)
	}
	return w
}

// A transition the database skips (RAISE(IGNORE)) aborts the whole write: nothing of the plan commits.
func TestResolution_SkippedTransitionAborts(t *testing.T) {
	for _, state := range []int{2, 3} {
		t.Run(ResolutionState(state).String(), func(t *testing.T) { //nolint:gosec // G115: 2 or 3
			s, _ := rsStores(t)
			var calls atomic.Int32
			w := rsCombo(t, s, &calls)
			_, err := s.db.Exec(`CREATE TRIGGER skip_resolution BEFORE UPDATE ON attempt_resolutions
				WHEN NEW.state = ` + string(rune('0'+state)) + ` BEGIN SELECT RAISE(IGNORE); END`)
			require.NoError(t, err)
			before, err := s.Load("rw")
			require.NoError(t, err)
			require.Error(t, w.Execute(context.Background()))
			assert.Equal(t, AttemptStateOpen, ddSummary(t, s, "a0").State)
			for _, n := range []string{"a1", "a2", "a3", "a4"} {
				assert.Equal(t, AttemptStateIndeterminateBlocking, ddSummary(t, s, n).State, n)
			}
			for _, n := range []string{"a1", "a2", "a3"} {
				assert.Equal(t, ResolutionPending, rsRequest(t, s, n, "k-"+n).State, n)
			}
			assert.Equal(t, AttemptStateDeferred, ddSummary(t, s, "d").State)
			after, err := s.Load("rw")
			require.NoError(t, err)
			assert.Equal(t, rsWaits(before), rsWaits(after))
			assert.False(t, after.IsRollingBack())
			assert.False(t, drRetired(t, s))
		})
	}
}

// A request that arrives after reconcile read its snapshot invalidates the plan: nothing commits, and the next drive
// plans again with it.
func TestResolution_StalePlanRollsBack(t *testing.T) {
	s, s2 := rsStores(t)
	var calls atomic.Int32
	w := rsWorkflow(t, s, &calls, rsSpec{name: "a0", max: 1}, rsSpec{name: "a2", max: 1})
	rsBind(t, s, w)
	rsLedger(t, s, w, "a0", AttemptStateOpen, nil)
	rsLedger(t, s, w, "a2", AttemptStateIndeterminateBlocking, nil)
	o, err := w.openDurable(nil)
	require.NoError(t, err)
	rsRequest(t, s2, "a2", "late")
	err = w.reconcileDurable(o.data, o.l, o.rebase)
	o.data.endDeltaCapture()
	require.ErrorIs(t, err, errResolutionsChanged)
	require.ErrorIs(t, err, ErrJournalChanged)
	assert.Equal(t, AttemptStateOpen, ddSummary(t, s, "a0").State, "nothing of the stale plan committed")
	assert.Equal(t, ResolutionPending, rsRequest(t, s, "a2", "late").State)

	var ee *ExecutionError
	require.ErrorAs(t, w.Execute(context.Background()), &ee)
	assert.Equal(t, ResolutionApplied, rsRequest(t, s, "a2", "late").State)
	assert.Equal(t, AttemptStateIndeterminateRetained, ddSummary(t, s, "a0").State)
}

// A request made while a sibling runs: a successful result still commits and the request waits for the next drive; a
// halt supersedes it, though the drive never read it.
func TestResolution_RequestDuringLiveWork(t *testing.T) {
	for _, halt := range []bool{false, true} {
		name := map[bool]string{false: "sibling succeeds", true: "sibling halts"}[halt]
		t.Run(name, func(t *testing.T) {
			s, s2 := rsStores(t)
			var calls atomic.Int32
			w := rsBlocked(t, s, &calls, rsSpec{name: "x", fn: func(context.Context, *WorkflowData) error {
				if _, err := s2.RequestAttemptResolution(context.Background(), "rw", "a", 1, ResolveFailed, "live"); err != nil {
					return err
				}
				if halt {
					return errors.New("hard")
				}
				return nil
			}})
			err := w.Execute(context.Background())
			if !halt {
				require.ErrorIs(t, err, ErrAttemptIndeterminate)
				assert.Equal(t, Completed, statusNow(s, "x"), "the sibling's result committed")
				assert.Equal(t, ResolutionPending, rsRequest(t, s, "a", "live").State)
				var ee *ExecutionError
				require.ErrorAs(t, w.Execute(context.Background()), &ee)
				assert.Equal(t, ResolutionApplied, rsRequest(t, s, "a", "live").State)
				assert.True(t, drRetired(t, s))
				return
			}
			var ee *ExecutionError
			require.ErrorAs(t, err, &ee)
			assert.Equal(t, AttemptStateIndeterminateRetained, ddSummary(t, s, "a").State)
			assert.Equal(t, ResolutionSuperseded, rsRequest(t, s, "a", "live").State)
			assert.True(t, drRetired(t, s))
		})
	}
}

// A pending request is a durable Tick's only wake: no timer is armed.
func TestResolution_TickWakesOnARequest(t *testing.T) {
	s, _ := rsStores(t)
	var calls atomic.Int32
	w := rsWorkflow(t, s, &calls, rsSpec{name: "a", max: 1, tolerate: true}, rsSpec{name: "b", deps: []string{"a"}})
	rsBind(t, s, w)
	rsLedger(t, s, w, "a", AttemptStateIndeterminateBlocking, nil)
	fired, err := w.Tick(context.Background(), time.Now())
	require.NoError(t, err)
	assert.False(t, fired, "nothing to do before a request")
	rsRequest(t, s, "a", "k")
	fired, err = w.Tick(context.Background(), time.Now())
	require.NoError(t, err)
	assert.True(t, fired)
	assert.Equal(t, Completed, statusNow(s, "b"))
	assert.True(t, drRetired(t, s))
}

// RepairDeferred applies a request and invokes nothing; the Execute after it releases dependents or rolls back.
func TestResolution_RepairThenExecute(t *testing.T) {
	t.Run("tolerated", func(t *testing.T) {
		s, _ := rsStores(t)
		var calls atomic.Int32
		w := rsWorkflow(t, s, &calls, rsSpec{name: "a", max: 1, tolerate: true}, rsSpec{name: "b", deps: []string{"a"}})
		rsBind(t, s, w)
		rsLedger(t, s, w, "a", AttemptStateIndeterminateBlocking, nil)
		rsRequest(t, s, "a", "k")
		repaired, err := w.RepairDeferred(context.Background())
		require.NoError(t, err)
		assert.True(t, repaired)
		assert.Zero(t, calls.Load())
		assert.Equal(t, ResolutionApplied, rsRequest(t, s, "a", "k").State)
		fired, err := w.Tick(context.Background(), time.Now())
		require.NoError(t, err)
		assert.False(t, fired, "the repair consumed the request: Tick sees no wake")
		require.NoError(t, w.Execute(context.Background()))
		assert.EqualValues(t, 1, calls.Load())
		assert.Equal(t, Completed, statusNow(s, "b"))
	})
	t.Run("rollback", func(t *testing.T) {
		s, _ := rsStores(t)
		var calls, undo atomic.Int32
		w := rsWorkflow(t, s, &calls, rsSpec{name: "c"}, rsSpec{name: "a", max: 1, deps: []string{"c"}})
		w.dag.nodes["c"].compensation = ActionFunc(func(context.Context, *WorkflowData) error { undo.Add(1); return nil })
		rsBind(t, s, w)
		rsLedger(t, s, w, "a", AttemptStateIndeterminateBlocking, func(d *WorkflowData) { d.SetNodeStatus("c", Completed) })
		rsRequest(t, s, "a", "k")
		repaired, err := w.RepairDeferred(context.Background())
		require.NoError(t, err)
		assert.True(t, repaired)
		assert.Zero(t, undo.Load(), "a repair never compensates")
		d, err := s.Load("rw")
		require.NoError(t, err)
		assert.True(t, d.IsRollingBack(), "the marker committed with the hard failure")
		assert.Equal(t, TriggerFailure, d.TriggerCause())
		require.ErrorIs(t, w.Execute(context.Background()), ErrRolledBack)
		assert.EqualValues(t, 1, undo.Load())
		assert.True(t, drRetired(t, s))
	})
}
