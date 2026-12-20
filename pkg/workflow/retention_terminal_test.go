//go:build unix

package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func retainedSequence(t *testing.T, s *SQLiteStore, id string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, s.db.QueryRow("SELECT coalesce((SELECT seq FROM family_terminals WHERE root=?),0)", id).Scan(&n))
	return n
}

func retentionWorkflow(t *testing.T, s *SQLiteStore, id string) *Workflow {
	t.Helper()
	b := NewWorkflowBuilder().WithStore(s).WithWorkflowID(id)
	b.AddNode("step").WithAction(readyNoop())
	w, err := FromBuilder(b)
	require.NoError(t, err)
	return w
}

func TestRetention_Publication(t *testing.T) {
	s, prefix := retainedTestStore(t)
	ctx := t.Context()
	attestSweep(t, s)
	id := prefix + "root"
	w := retentionWorkflow(t, s, id)
	require.NoError(t, w.Execute(ctx))
	seq := retainedSequence(t, s, id)
	require.Positive(t, seq)
	var until int64
	require.NoError(t, s.db.QueryRow("SELECT retain_until FROM family_terminals WHERE root=?", id).Scan(&until))
	require.NoError(t, s.DeliverSignal(id, Signal{Name: "sig", ID: "one"}))
	require.Zero(t, retainedSequence(t, s, id))
	require.NoError(t, w.Execute(ctx))
	require.Greater(t, retainedSequence(t, s, id), seq)
	var next int64
	require.NoError(t, s.db.QueryRow("SELECT retain_until FROM family_terminals WHERE root=?", id).Scan(&next))
	require.GreaterOrEqual(t, next, until)
	require.NoError(t, s.Save(NewWorkflowData(id)))
	require.Zero(t, retainedSequence(t, s, id))
	require.NoError(t, w.Execute(ctx))
	require.Positive(t, retainedSequence(t, s, id))
	require.NoError(t, s.Delete(id))
	require.Zero(t, retainedSequence(t, s, id))
	for _, mode := range []string{"prepared", "ready", "durable"} {
		id := directPrefix + prefix + mode
		g := readyBuilder().WithWorkflowID(id)
		n := g.AddNode("n").WithAction(readyNoop())
		if mode == "durable" {
			n.WithDurableRetry(ddPolicy(2))
		}
		wf := readyWF(t, g, s)
		if mode == "prepared" {
			ref, e := s.prepareDirectDrive(ctx, id)
			require.NoError(t, e)
			_, e = wf.executeDrive(ctx, ref)
			require.NoError(t, e)
		} else {
			require.NoError(t, wf.Execute(ctx))
		}
		require.Positive(t, retainedSequence(t, s, id), mode)
	}
}

func TestRetention_ResultDischarge(t *testing.T) {
	s, prefix := retainedTestStore(t)
	parent := prefix + "p"
	child := SubWorkflowChildID(parent, "step")
	ctx := t.Context()
	p, e := s.pinFamily(ctx, parent, 0)
	require.NoError(t, e)
	require.NoError(t, retainChild(ctx, s, parent, child, "manual", "step", -1))
	require.NoError(t, p.finish(t.Context(), func() {}))
	cw := retentionWorkflow(t, s, child)
	require.NoError(t, cw.Execute(ctx))
	require.Zero(t, retainedSequence(t, s, parent))
	pw := retentionWorkflow(t, s, parent)
	require.NoError(t, pw.Execute(ctx))
	seq := retainedSequence(t, s, parent)
	require.Positive(t, seq)
	var ok bool
	require.NoError(t, s.db.QueryRow(`SELECT parent_proof=p.proof AND child_proof=c.proof FROM family_delivery
 JOIN member_terminals p ON p.id=parent JOIN member_terminals c ON c.id=child WHERE child=?`, child).Scan(&ok))
	require.True(t, ok)
	again, e := s.pinFamily(ctx, child, 0)
	require.NoError(t, e)
	require.Zero(t, retainedSequence(t, s, parent))
	require.NoError(t, again.finish(t.Context(), func() {}))
	require.NoError(t, cw.Execute(ctx))
	require.Greater(t, retainedSequence(t, s, parent), seq)
	require.NoError(t, s.DeliverSignal(child, Signal{ID: "late", Name: "sig"}))
	require.Zero(t, retainedSequence(t, s, parent))
}

func TestRetention_Queue(t *testing.T) {
	s, prefix := retainedTestStore(t, WithMultiProcess())
	id := prefix + "job"
	_, err := s.Enqueue(id, "job", nil)
	require.NoError(t, err)
	ok, err := s.CancelPending(id)
	require.NoError(t, err)
	require.True(t, ok)
	require.Positive(t, retainedSequence(t, s, id))
	id = prefix + "failed"
	_, err = s.EnqueueForHost(id, "job", nil, "worker")
	require.NoError(t, err)
	_, err = s.ClaimNextForHost("owner", "worker")
	require.NoError(t, err)
	ok, err = s.MarkFailed(id)
	require.NoError(t, err)
	require.True(t, ok)
	require.Positive(t, retainedSequence(t, s, id))
	_, err = s.Claim(t.Context(), id, "another")
	require.NoError(t, err)
	require.Zero(t, retainedSequence(t, s, id))
}

func TestRetention_QueueCancellation(t *testing.T) {
	s, prefix := retainedTestStore(t, WithMultiProcess())
	id := prefix + "retry"
	_, err := s.Enqueue(id, "job", nil)
	require.NoError(t, err)
	_, err = s.ClaimSpecific("owner", id)
	require.NoError(t, err)
	b := readyBuilder().WithWorkflowID(id)
	var runs atomic.Int32
	b.AddNode("retry").WithAction(ActionFunc(flaky(&runs, 1))).WithDurableRetry(qdPolicy(3))
	w := readyWF(t, b, s)
	c := s.handleClaim(id)
	require.NoError(t, prepareQueuedDurable(s, w.dag, id, c, nil))
	result, err := w.driveQueuedWith(t.Context(), s, c, 3, nil)
	require.NoError(t, err)
	require.Equal(t, DispositionParked, result.Disposition)
	require.Zero(t, retainedSequence(t, s, id))
	ok, err := s.CancelRunning(id)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = s.claimNext("next", "", id, nil, readyCapQueue)
	require.NoError(t, err)
	result, err = w.driveQueued(t.Context(), s, s.handleClaim(id), 3)
	require.NoError(t, err)
	require.Equal(t, DispositionCancelled, result.Disposition)
	require.Positive(t, retainedSequence(t, s, id))
	var released bool
	require.NoError(t, s.db.QueryRow("SELECT owner_id='' AND expiry=0 FROM leases WHERE workflow_id=?", id).Scan(&released))
	require.True(t, released)
}

func TestRetention_ScheduleAndAdmission(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s, prefix := retainedTestStore(t, WithMultiProcess(), withSQLiteClock(clk))
	id := prefix + "schedule"
	spec, err := NewOneshotSchedule(id, "T", clk.Now().Add(30*time.Second))
	require.NoError(t, err)
	_, err = s.CreateSchedule(spec)
	require.NoError(t, err)
	clk.Advance(time.Minute)
	fired, err := s.fireDueLocked(t.Context(), id, "owner")
	require.NoError(t, err)
	require.True(t, fired)
	ids := pendingWorkIDs(t, s)
	require.Len(t, ids, 1)
	a := Admission{RequestID: "r", WorkflowID: prefix + "admit", Type: "T", BusinessKey: "b"}
	_, err = s.EnqueueOrJoin(t.Context(), a)
	require.NoError(t, err)
	for _, key := range []string{ids[0], a.WorkflowID} {
		ok, e := s.CancelPending(key)
		require.NoError(t, e)
		require.True(t, ok)
		require.Positive(t, retainedSequence(t, s, key), key)
	}
}

func TestRetention_Compensation(t *testing.T) {
	s, prefix := retainedTestStore(t)
	for _, prepared := range []bool{false, true} {
		id := prefix + "saga"
		b := NewWorkflowBuilder()
		if prepared {
			id = directPrefix + id
			b = readyBuilder()
		}
		b.WithWorkflowID(id).WithStore(s)
		var undos atomic.Int32
		b.AddNode("a").WithAction(readyNoop()).WithCompensation(ActionFunc(counting(&undos, nil)))
		b.AddNode("b").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("stop") }).DependsOn("a")
		w, e := FromBuilder(b)
		require.NoError(t, e)
		if prepared {
			ref, err := s.prepareDirectDrive(t.Context(), id)
			require.NoError(t, err)
			_, e = w.executeDrive(t.Context(), ref)
		} else {
			e = w.Execute(t.Context())
		}
		require.Error(t, e)
		require.EqualValues(t, 1, undos.Load())
		require.Positive(t, retainedSequence(t, s, id))
		var proved bool
		require.NoError(t, s.db.QueryRow("SELECT rollback=1 AND trigger_cause<>0 FROM member_terminals WHERE id=?", id).Scan(&proved))
		require.True(t, proved)
	}
}

func TestRetention_Composition(t *testing.T) {
	s, prefix := retainedTestStore(t)
	ctx := t.Context()
	child := childProducing(t, "value", nil)
	var calls atomic.Int32
	parent := prefix + "manual"
	w := parkedParent(t, s, parent, child, &calls)
	require.ErrorIs(t, w.Execute(ctx), ErrSuspended)
	runChildOutOfBand(t, s, parent, "sub", child)
	require.Zero(t, retainedSequence(t, s, parent))
	var open bool
	require.NoError(t, s.db.QueryRow("SELECT child_proof IS NULL FROM family_delivery WHERE parent=?", parent).Scan(&open))
	require.True(t, open)
	require.NoError(t, w.DeliverAndResume(ctx, SubWorkflowCompletionSignal("sub", "signal")))
	require.Positive(t, retainedSequence(t, s, parent))
	require.EqualValues(t, 1, calls.Load())

	id := prefix + "composed"
	b := NewWorkflowBuilder().WithStore(s).WithWorkflowID(id)
	b.AddSubWorkflow("inline", child)
	b.AddFanOut("fan", intItemsExpander(2), doubleItemAction()).WithResults("results", "out").DependsOn("inline")
	composed, err := FromBuilder(b)
	require.NoError(t, err)
	require.NoError(t, composed.Execute(ctx))
	require.Positive(t, retainedSequence(t, s, id))
	for _, childID := range []string{SubWorkflowChildID(id, "inline"), FanOutChildID(id, "fan", 0), FanOutChildID(id, "fan", 1)} {
		var discharged bool
		require.NoError(t, s.db.QueryRow("SELECT child_proof IS NOT NULL FROM family_delivery WHERE parent=? AND child=?", id, childID).Scan(&discharged))
		require.True(t, discharged)
	}
}

func TestRetention_Predecessor(t *testing.T) {
	s, prefix := retainedTestStore(t)
	for _, unknown := range []bool{false, true} {
		id := directPrefix + prefix + map[bool]string{true: "unknown", false: "drained"}[unknown]
		ref, e := s.prepareDirectDrive(t.Context(), id)
		require.NoError(t, e)
		w := directPinWorkflow(t, s, id, false)
		if unknown {
			o, err := w.openDirectDrive(t.Context(), ref)
			require.NoError(t, err)
			o.unlock() // a committed pin whose owner disappeared
		}
		_, e = s.requestCancel(t.Context(), ref, 7)
		require.NoError(t, e)
		require.Zero(t, retainedSequence(t, s, id))
		st, e := w.executeDrive(t.Context(), ref)
		require.ErrorIs(t, e, context.Canceled)
		require.True(t, st.Drained && st.Terminal)
		require.Equal(t, unknown, st.PredecessorUnknown)
		require.Equal(t, !unknown, retainedSequence(t, s, id) > 0)
	}
}

func TestRetention_Promise(t *testing.T) {
	clk := NewFakeClock(time.Unix(500000, 0))
	s, prefix := retainedTestStore(t, withSQLiteClock(clk))
	s.monoForTest = NewFakeClock(SystemClock().Now()).Now
	require.NoError(t, s.confirmClock(t.Context(), clk.Now()))
	id := prefix + "job"
	w := retentionWorkflow(t, s, id)
	require.NoError(t, w.Execute(t.Context()))
	var until int64
	require.NoError(t, s.db.QueryRow("SELECT retain_until FROM family_terminals WHERE root=?", id).Scan(&until))
	require.Equal(t, clk.Now().Add(24*time.Hour).UnixNano(), until)
	require.NoError(t, s.Close())
	_, err := enableRetention(t.Context(), s.path, retentionPolicy{ReceiptRetention: 48 * time.Hour})
	require.NoError(t, err)
	clk.Advance(-48 * time.Hour)
	b := directTestStore(t, s.path, withSQLiteClock(clk))
	w.Store = b
	require.NoError(t, w.Execute(t.Context()))
	var latest, window, revision int64
	require.NoError(t, b.db.QueryRow("SELECT retain_until,promised_ns,policy_rev FROM family_terminals WHERE root=?", id).Scan(&latest, &window, &revision))
	require.Equal(t, until, latest)
	require.EqualValues(t, 48*time.Hour, window)
	require.EqualValues(t, 2, revision)
	_, err = b.db.Exec("UPDATE retention_policy SET receipt_ns=min_ns,rev=rev+1")
	require.Error(t, err)
	_, err = b.db.Exec("DELETE FROM engine_features WHERE name='retention.v1'")
	require.Error(t, err)
}

func TestRetention_ProofBoundaries(t *testing.T) {
	ctx := t.Context()
	s, prefix := retainedTestStore(t, WithMultiProcess())
	id := prefix + "owner"
	w := retentionWorkflow(t, s, id).WithMultiProcessLocker("worker")
	require.NoError(t, w.Execute(ctx))
	require.Positive(t, retainedSequence(t, s, id))
	old, err := s.pinFamily(ctx, id, 0)
	require.NoError(t, err)
	require.Zero(t, retainedSequence(t, s, id))
	_, err = s.db.Exec("UPDATE journal_revs SET rev=rev+1 WHERE workflow_id=?", id)
	require.NoError(t, err)
	old.outcome = "success"
	require.NoError(t, old.finish(t.Context(), func() {}))
	require.Zero(t, retainedSequence(t, s, id), "stale save revision")
	fresh, err := s.pinFamily(ctx, id, 0)
	require.NoError(t, err)
	require.Error(t, old.finish(t.Context(), func() {}), "an old pin cannot clear its successor")
	_, err = s.Claim(ctx, id, "late")
	require.NoError(t, err)
	_, err = s.db.Exec("UPDATE leases SET expiry=1,lease_rev=lease_rev+1 WHERE workflow_id=?", id)
	require.NoError(t, err)

	fresh.outcome = "success"
	require.ErrorIs(t, fresh.finish(t.Context(), func() {}), ErrFencedOut)
	require.Zero(t, retainedSequence(t, s, id), "even an expired owner blocks")
}
