//go:build unix

package workflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRetention_OptionalBarrier(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0300))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0700)) })
	s := directTestStore(t, filepath.Join(dir, "db"))
	require.NoError(t, s.Close())
	require.NoError(t, os.Chmod(dir, 0700))
	enabled, _ := retainedTestStore(t)
	require.NoError(t, enabled.Close())
	old := retentionFlock
	t.Cleanup(func() { retentionFlock = old })
	retentionFlock = func(int, int) error { return syscall.ENOTSUP }
	ordinary := directTestStore(t, s.path)
	require.Nil(t, ordinary.unlockRetention)
	require.NoError(t, ordinary.Close())
	_, err := enableRetention(t.Context(), s.path, retentionPolicy{})
	require.ErrorIs(t, err, ErrIO)
	require.ErrorIs(t, err, syscall.ENOTSUP)
	_, err = NewSQLiteStore(enabled.path)
	require.ErrorIs(t, err, ErrValidation)
}

func TestRetention_Origin(t *testing.T) {
	ctx := t.Context()
	s := directTestStore(t, filepath.Join(t.TempDir(), "origin.db"), WithMultiProcess())
	var token FencingToken
	for range 3 {
		var err error
		token, err = s.Claim(ctx, "prior", "old")
		require.NoError(t, err)
		require.NoError(t, s.Release("prior", token))
	}
	require.NoError(t, s.Close())
	high, err := enableRetention(ctx, s.path, retentionPolicy{})
	require.NoError(t, err)
	require.EqualValues(t, 3, high)
	b := directTestStore(t, s.path, WithMultiProcess())
	for _, id := range []string{"prior", "ordinary"} {
		w := retentionWorkflow(t, b, id).WithMultiProcessLocker("host")
		require.NoError(t, w.Execute(ctx))
		require.Equal(t, id == "ordinary", retainedSequence(t, b, id) > 0)
	}
	_, err = b.db.Exec("UPDATE retention_policy SET cutover_token=0,rev=rev+1")
	require.Error(t, err)
	require.NoError(t, b.Close())
	again, err := enableRetention(ctx, s.path, retentionPolicy{})
	require.NoError(t, err)
	require.Equal(t, high, again)
}

func TestRetention_ClaimThenDrive(t *testing.T) {
	s, _ := retainedTestStore(t, WithMultiProcess())
	_, err := s.Enqueue("job", "type", nil)
	require.NoError(t, err)
	_, err = s.EnqueueSubWorkflow("chosen-child", "child", nil, "job", "signal", 1)
	require.NoError(t, err)
	for _, typ := range []string{"type", "child"} {
		item, e := s.ClaimNext("host", typ)
		require.NoError(t, e)
		w := retentionWorkflow(t, s, item.WorkflowID).WithMultiProcessLocker("host")
		require.NoError(t, w.Execute(t.Context()))
		var epoch int
		require.NoError(t, s.db.QueryRow("SELECT epoch FROM family_members WHERE id=?", item.WorkflowID).Scan(&epoch))
		require.Zero(t, epoch)
		ok, e := s.MarkDone(item.WorkflowID)
		require.NoError(t, e)
		require.True(t, ok)
	}
}

func TestRetention_PinRecovery(t *testing.T) {
	ctx := t.Context()
	for _, mp := range []bool{false, true} {
		clk := NewFakeClock(time.Unix(10000, 0))
		opts := []SQLiteOption{withSQLiteClock(clk)}
		if mp {
			opts = append(opts, WithMultiProcess())
		}
		s, _ := retainedTestStore(t, opts...)
		const id = "crash"
		var token FencingToken
		if mp {
			var err error
			token, err = s.Claim(ctx, id, "old")
			require.NoError(t, err)
		}
		old, err := s.pinFamily(ctx, id, token)
		require.NoError(t, err)
		other := directTestStore(t, s.path, opts...)
		require.ErrorIs(t, other.Save(NewWorkflowData(id)), errFamilyPinned)
		require.NoError(t, s.Close())
		require.NoError(t, other.Close())
		b := directTestStore(t, s.path, opts...)
		w := retentionWorkflow(t, b, id)
		if mp {
			w = w.WithMultiProcessLocker("new")
			require.ErrorIs(t, w.Execute(ctx), ErrClaimLost)
			clk.Advance(time.Hour)
		}
		require.NoError(t, w.Execute(ctx))
		require.Positive(t, retainedSequence(t, b, id))
		require.ErrorIs(t, b.unpinFamily(ctx, id, old.generation, old.epoch), ErrFencedOut)
		require.Positive(t, retainedSequence(t, b, id))
	}
}

func TestRetention_RetryFinish(t *testing.T) {
	s, _ := retainedTestStore(t, withSQLiteDriverName(registerFaultDriver()))
	plan := &faultPlan{kind: "exec", sqlSubstr: "UPDATE family_members SET active=0", err: syscall.ENOSPC}
	defer armFault(plan)()
	require.NoError(t, retentionWorkflow(t, s, "retry").Execute(t.Context()))
	require.True(t, plan.fired)
	require.Positive(t, retainedSequence(t, s, "retry"))
	p, err := s.pinFamily(t.Context(), "retry", 0)
	require.NoError(t, err)
	require.NoError(t, s.unpinFamily(t.Context(), p.id, p.generation, p.epoch))
	require.Zero(t, retainedSequence(t, s, p.id))
	require.ErrorIs(t, p.finish(t.Context(), func() {}), ErrFencedOut)
}

func TestRetention_CancelReleaseOwner(t *testing.T) {
	ctx := t.Context()
	s, _ := retainedTestStore(t, WithMultiProcess())
	_, err := s.Enqueue("item", "t", nil)
	require.NoError(t, err)
	item, err := s.ClaimNext("owner")
	require.NoError(t, err)
	check := func(want bool) {
		ok, e := mayReleaseCancel(ctx, s.db, "item", int64(item.claimSeq)) //nolint:gosec // SQLite sequence
		require.NoError(t, e)
		require.Equal(t, want, ok)
	}
	check(true)
	// Isolate the publication join by forging a same-token transfer.
	_, err = s.db.Exec("DROP TRIGGER trg_retired_lease_transfer")
	require.NoError(t, err)
	_, err = s.db.Exec("UPDATE leases SET owner_id='other',lease_rev=lease_rev+1 WHERE workflow_id='item'")
	require.NoError(t, err)
	check(false)
	_, err = s.db.Exec("UPDATE leases SET owner_id='owner',fencing_token=fencing_token+1,lease_rev=lease_rev+1 WHERE workflow_id='item'")
	require.NoError(t, err)
	check(false)
}

func TestRetention_PublicationFailure(t *testing.T) {
	s, _ := retainedTestStore(t, WithMultiProcess())
	_, err := s.db.Exec(`CREATE TRIGGER reject_publication BEFORE INSERT ON family_terminals
 BEGIN SELECT RAISE(ABORT,'publication fault'); END`)
	require.NoError(t, err)
	for _, id := range []string{"done", "cancel", "raw", "wf-drive-prepared"} {
		switch id {
		case "done", "cancel":
			_, err = s.Enqueue(id, "job", nil)
			require.NoError(t, err)
			var ok bool
			if id == "done" {
				_, err = s.ClaimNext("worker")
				require.NoError(t, err)
				ok, err = s.MarkDone(id)
			} else {
				ok, err = s.CancelPending(id)
			}
			require.NoError(t, err)
			require.True(t, ok)
		case "raw":
			require.NoError(t, retentionWorkflow(t, s, id).Execute(t.Context()))
		default:
			w := readyWF(t, readyBuilder().WithWorkflowID(id), s).WithMultiProcessLocker("worker")
			ref, e := s.prepareDirectDrive(t.Context(), id)
			require.NoError(t, e)
			st, e := w.executeDrive(t.Context(), ref)
			require.NoError(t, e)
			require.True(t, st.Terminal)
		}
		var n int
		require.NoError(t, s.db.QueryRow("SELECT count(*) FROM member_terminals WHERE id=?", id).Scan(&n))
		require.Zero(t, n)
		require.Zero(t, retainedSequence(t, s, id))
	}
}

func TestRetention_PendingUndo(t *testing.T) {
	ctx := t.Context()
	s, _ := retainedTestStore(t)
	b := NewWorkflowBuilder().WithStore(s).WithWorkflowID("owed")
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return errors.New("undo failed") })
	b.AddNode("b").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("stop") }).DependsOn("a")
	w, err := FromBuilder(b)
	require.NoError(t, err)
	var partial *SagaError
	require.ErrorAs(t, w.Execute(ctx), &partial)
	require.Positive(t, retainedSequence(t, s, "owed"), "compensation failure is a finished partition")
	d, err := s.Load("owed")
	require.NoError(t, err)
	p, err := s.pinFamily(ctx, "owed", 0)
	require.NoError(t, err)
	p.dag = w.dag
	// Restore an in-memory obligation at the final-save boundary. The
	// database still says compensation failed, so SQL cannot catch this.
	err = w.finishRollbackWith(d, nil, func(data *WorkflowData) error { data.SetNodeStatus("a", Completed); return nil }, rollbackOpts{family: p})
	require.Error(t, err)
	require.Empty(t, p.outcome)
	// Conversely, manufacture an otherwise valid proof with a stale
	// in-memory partition. The SQL must reject the durable Completed row.
	_, err = s.db.Exec("UPDATE nodes SET status='completed' WHERE workflow_id='owed' AND node_name='a'")
	require.NoError(t, err)
	p.outcome = "rollback"
	require.NoError(t, p.finish(t.Context(), func() {}))
	require.Zero(t, retainedSequence(t, s, "owed"))
}

func TestRetention_InheritedLease(t *testing.T) {
	ctx := t.Context()
	clk := NewFakeClock(time.Unix(10000, 0))
	s, _ := retainedTestStore(t, WithMultiProcess(), withSQLiteClock(clk))
	id := "parent"
	child := SubWorkflowChildID(id, "ship")
	token, err := s.Claim(ctx, id, "first")
	require.NoError(t, err)
	require.NoError(t, retainChild(ctx, s, id, child, "inline", "ship", -1))
	scope := &driveScope{store: s, conds: []fenceCond{{id: id, token: token}}}
	old, err := s.pinFamily(context.WithValue(ctx, inheritScopeKey{}, scope), child, 0)
	require.NoError(t, err)
	require.NoError(t, old.check(ctx, s.db, child))
	clk.Advance(time.Hour)
	next, err := s.Claim(ctx, id, "next")
	require.NoError(t, err)
	require.Greater(t, next, token)
	require.ErrorIs(t, old.check(ctx, s.db, child), ErrFencedOut)
	scope.conds[0].token = next
	fresh, err := s.pinFamily(context.WithValue(ctx, inheritScopeKey{}, scope), child, 0)
	require.NoError(t, err)
	require.ErrorIs(t, old.finish(t.Context(), func() {}), ErrFencedOut)
	require.NoError(t, fresh.finish(t.Context(), func() {}))
}
