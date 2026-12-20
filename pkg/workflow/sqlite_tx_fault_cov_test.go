package workflow

// Coverage round (pkg/workflow 90% floor): the BEGIN / statement / COMMIT failure branches of the
// public SQLiteStore write and read surface. Each case injects ONE driver fault through the fault
// driver (faultdriver_test.go) and asserts the observable contract:
//   - the call returns ErrIO wrapping the injected driver error (never a silent success), and
//   - NOTHING it would have written is durable.
//
// A BEGIN or statement fault rolls back in place, so the state is re-read on the same handle. The fault
// driver's COMMIT fault is a SIMULATED PRE-COMMIT failure: it returns an error without calling the real
// Commit, which leaves that handle's connection inside the transaction — so a commit case closes the
// handle (SQLite rolls the unfinished transaction back) and re-reads through a fresh handle on the same
// file. That the write is absent afterwards is guaranteed by the driver, not proven of the store: the
// assertion that bites in a commit case is the typed ErrIO. A real failed COMMIT is ambiguous (the write
// may have landed — see DispositionUnknown); these tests do not model that case.

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// requireInjected asserts err is the injected driver fault surfaced as ErrIO.
func requireInjected(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, ErrIO, "a driver failure surfaces as ErrIO")
	require.ErrorIs(t, err, errFaultInjected, "the driver error is wrapped, not replaced")
}

// armFaultFor arms p and disarms it at test cleanup too, so a test that aborts mid-fault cannot leave
// the plan armed for whichever test runs next. The returned disarm is idempotent.
func armFaultFor(t *testing.T, p *faultPlan) func() {
	t.Helper()
	disarm := armFault(p)
	t.Cleanup(disarm)
	return disarm
}

// withFault runs call with exactly one fault armed and returns its error.
func withFault(p *faultPlan, call func() error) error {
	disarm := armFault(p)
	defer disarm()
	return call()
}

// txFaultFix is a multi-process store opened through the fault driver, reopenable on the same file.
type txFaultFix struct {
	t    *testing.T
	path string
	s    *SQLiteStore
}

func newTxFaultFix(t *testing.T, opts ...SQLiteOption) *txFaultFix {
	t.Helper()
	f := &txFaultFix{t: t, path: filepath.Join(t.TempDir(), "txfault.db")}
	f.open(opts...)
	return f
}

func (f *txFaultFix) open(opts ...SQLiteOption) {
	f.t.Helper()
	all := append([]SQLiteOption{withSQLiteDriverName(registerFaultDriver())}, opts...)
	s, err := NewSQLiteStore(f.path, all...)
	require.NoError(f.t, err)
	f.s = s
	f.t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // cleanup; a reopened handle closes twice harmlessly
}

// reopen closes the handle (ending any transaction a commit fault left open, without committing it)
// and opens a fresh one on the same file.
func (f *txFaultFix) reopen(opts ...SQLiteOption) {
	f.t.Helper()
	require.NoError(f.t, f.s.Close())
	f.open(opts...)
}

func (f *txFaultFix) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	require.NoError(f.t, f.s.db.QueryRowContext(context.Background(), query, args...).Scan(&n))
	return n
}

func TestCov_TxFault_CreatePauseDeleteSchedule(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess())
	spec, err := NewIntervalSchedule("sch", "typ", time.Hour, time.Now().Add(time.Hour))
	require.NoError(t, err)
	schedules := func() int { return f.count(`SELECT COUNT(*) FROM schedules WHERE id='sch'`) }
	create := func() error {
		created, e := f.s.CreateSchedule(spec)
		require.False(t, created && e != nil)
		return e
	}

	for _, p := range []*faultPlan{
		{kind: "begin", err: errFaultInjected},
		{kind: "query", sqlSubstr: "SELECT COUNT(*) FROM schedules WHERE id", err: errFaultInjected},
	} {
		requireInjected(t, withFault(p, create))
		require.Equal(t, 0, schedules(), "a failed create (%s) leaves no schedule row", p.kind)
	}
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected}, create))
	f.reopen(WithMultiProcess())
	require.Equal(t, 0, schedules(), "a create under a simulated pre-commit failure leaves nothing durable")
	require.NoError(t, create())
	require.Equal(t, 1, schedules())

	// Pause: the UPDATE fails → the schedule stays unpaused at its revision.
	before, err := f.s.ScheduleState(context.Background(), "sch")
	require.NoError(t, err)
	requireInjected(t, withFault(&faultPlan{kind: "exec", sqlSubstr: "UPDATE schedules SET paused", err: errFaultInjected},
		func() error { _, e := f.s.PauseSchedule("sch"); return e }))
	after, err := f.s.ScheduleState(context.Background(), "sch")
	require.NoError(t, err)
	require.Equal(t, before, after, "a failed pause changes nothing")
	require.False(t, after.Paused)

	// ScheduleState itself: a failed BEGIN or COMMIT of the read is an error, not a zero state.
	requireInjected(t, withFault(&faultPlan{kind: "begin", err: errFaultInjected},
		func() error { _, e := f.s.ScheduleState(context.Background(), "sch"); return e }))
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected},
		func() error { _, e := f.s.ScheduleState(context.Background(), "sch"); return e }))
	f.reopen(WithMultiProcess())

	// Delete: BEGIN, the DELETE, and the COMMIT each fail → the schedule is still registered.
	del := func() error { _, e := f.s.DeleteSchedule("sch"); return e }
	for _, p := range []*faultPlan{
		{kind: "begin", err: errFaultInjected},
		{kind: "exec", sqlSubstr: "DELETE FROM schedules", err: errFaultInjected},
	} {
		requireInjected(t, withFault(p, del))
		require.Equal(t, 1, schedules(), "a failed delete (%s) keeps the schedule", p.kind)
	}
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected}, del))
	f.reopen(WithMultiProcess())
	require.Equal(t, 1, schedules(), "a delete under a simulated pre-commit failure leaves nothing durable")
	deleted, err := f.s.DeleteSchedule("sch")
	require.NoError(t, err)
	require.True(t, deleted)
	require.Equal(t, 0, schedules())
}

func TestCov_TxFault_AdmissionAndBusinessKeyPolicy(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess())
	ctx := context.Background()
	a := Admission{RequestID: "req-1", WorkflowID: "wf-1", Type: "typ", BusinessKey: "k"}
	admit := func() error { _, e := f.s.EnqueueOrJoin(ctx, a); return e }

	requireInjected(t, withFault(&faultPlan{kind: "begin", err: errFaultInjected}, admit))
	_, err := f.s.InspectSubmission("wf-1")
	require.ErrorIs(t, err, ErrNotFound, "a failed admission BEGIN enqueued nothing")
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected}, admit))
	f.reopen(WithMultiProcess())
	_, err = f.s.InspectSubmission("wf-1")
	require.ErrorIs(t, err, ErrNotFound, "an admission under a simulated pre-commit failure leaves nothing durable")
	// The failed attempts recorded no decision: the retry of the same request id is a fresh create.
	res, err := f.s.EnqueueOrJoin(ctx, a)
	require.NoError(t, err)
	require.True(t, res.Created)
	require.False(t, res.Replayed, "no decision of the failed attempts was durable")

	requireKey := func() error { return f.s.RequireBusinessKey(ctx, "plain") }
	requireInjected(t, withFault(&faultPlan{kind: "begin", err: errFaultInjected}, requireKey))
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected}, requireKey))
	f.reopen(WithMultiProcess())
	// The policy was never recorded: an unkeyed submission of the type is still admitted.
	queued, err := f.s.Enqueue("unkeyed", "plain", nil)
	require.NoError(t, err)
	require.True(t, queued, "a failed RequireBusinessKey left the type unkeyed")
}

func TestCov_TxFault_LeaseClaimCommitAndRenew(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess())
	ctx := context.Background()

	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected},
		func() error { _, e := f.s.Claim(ctx, "wf", "owner-a"); return e }))
	f.reopen(WithMultiProcess())
	require.Equal(t, 0, f.count(`SELECT COUNT(*) FROM leases WHERE workflow_id='wf'`),
		"a claim whose COMMIT failed holds no lease")
	tok, err := f.s.Claim(ctx, "wf", "owner-b")
	require.NoError(t, err, "another owner can claim: owner-a never held it")

	var expiry int64
	require.NoError(t, f.s.db.QueryRowContext(ctx, `SELECT expiry FROM leases WHERE workflow_id='wf'`).Scan(&expiry))
	time.Sleep(2 * time.Millisecond) // a successful renew would move the deadline
	requireInjected(t, withFault(&faultPlan{kind: "exec", sqlSubstr: "UPDATE leases SET expiry", err: errFaultInjected},
		func() error { return f.s.Renew("wf", tok) }))
	var after int64
	require.NoError(t, f.s.db.QueryRowContext(ctx, `SELECT expiry FROM leases WHERE workflow_id='wf'`).Scan(&after))
	require.Equal(t, expiry, after, "a failed renew leaves the deadline unchanged")
	require.NoError(t, f.s.Renew("wf", tok), "the token still holds the lease")
}

func TestCov_TxFault_DeleteWorkflow(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess())
	d := NewWorkflowData("wf")
	d.SetNodeStatus("n", Completed)
	d.Set("k", "v")
	require.NoError(t, f.s.Save(d))
	intact := func(what string) {
		t.Helper()
		got, err := f.s.Load("wf")
		require.NoError(t, err, "a failed delete (%s) keeps the workflow", what)
		st, _ := got.GetNodeStatus("n")
		require.Equal(t, Completed, st)
		v, _ := got.Get("k")
		require.Equal(t, "v", v)
	}

	for _, p := range []*faultPlan{
		{kind: "begin", err: errFaultInjected},
		{kind: "query", sqlSubstr: "FROM ready_runs r JOIN work_queue q", err: errFaultInjected},
		{kind: "exec", sqlSubstr: "DELETE FROM workflows WHERE id", err: errFaultInjected},
		{kind: "exec", sqlSubstr: "DELETE FROM nodes WHERE workflow_id", err: errFaultInjected},
	} {
		requireInjected(t, withFault(p, func() error { return f.s.Delete("wf") }))
		intact(p.kind + " " + p.sqlSubstr)
	}
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected}, func() error { return f.s.Delete("wf") }))
	f.reopen(WithMultiProcess())
	intact("commit")

	// Deleting an absent workflow commits its (empty) reclaim; a failed commit there is ErrIO, not ErrNotFound.
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected},
		func() error { return f.s.Delete("absent") }))
	f.reopen(WithMultiProcess())
	require.ErrorIs(t, f.s.Delete("absent"), ErrNotFound)
	require.NoError(t, f.s.Delete("wf"))
	_, err := f.s.Load("wf")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestCov_TxFault_AckSignalsKeepsTheMailbox(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess())
	require.NoError(t, f.s.DeliverSignal("wf", Signal{ID: "s1", Name: "go", Payload: "p"}))
	pending := func() int { return f.count(`SELECT COUNT(*) FROM signals WHERE workflow_id='wf' AND sig_id='s1'`) }
	ack := func() error { return f.s.AckSignals("wf", []string{"s1"}) }

	for _, p := range []*faultPlan{
		{kind: "begin", err: errFaultInjected},
		{kind: "exec", sqlSubstr: "DELETE FROM signals", err: errFaultInjected},
	} {
		requireInjected(t, withFault(p, ack))
		require.Equal(t, 1, pending(), "a failed ack (%s) keeps the signal", p.kind)
	}
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected}, ack))
	f.reopen(WithMultiProcess())
	require.Equal(t, 1, pending(), "an ack under a simulated pre-commit failure leaves nothing durable")
	require.NoError(t, ack())
	require.Equal(t, 0, pending())
}

func TestCov_TxFault_QueueSnapshotClaimAndChildEnqueue(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess())
	queued, err := f.s.Enqueue("wf", "typ", nil)
	require.NoError(t, err)
	require.True(t, queued)

	snapshot := func() error { _, e := f.s.Snapshot(0, nil); return e }
	requireInjected(t, withFault(&faultPlan{kind: "begin", err: errFaultInjected}, snapshot))
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected}, snapshot))
	f.reopen(WithMultiProcess())
	snap, err := f.s.Snapshot(0, nil)
	require.NoError(t, err)
	require.Equal(t, 1, snap.Counts["pending"])

	pendingUnclaimed := func(what string) {
		t.Helper()
		sub, err := f.s.InspectSubmission("wf")
		require.NoError(t, err)
		require.Equal(t, "pending", sub.State, "a failed claim (%s) leaves the item pending", what)
		require.Equal(t, 0, sub.Attempts)
	}
	claim := func() error { _, e := f.s.ClaimNext("owner", "typ"); return e }
	requireInjected(t, withFault(&faultPlan{kind: "begin", err: errFaultInjected}, claim))
	pendingUnclaimed("begin")
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected}, claim))
	f.reopen(WithMultiProcess())
	pendingUnclaimed("commit")
	item, err := f.s.ClaimNext("owner", "typ")
	require.NoError(t, err)
	require.Equal(t, "wf", item.WorkflowID)

	// A child enqueue that fails to BEGIN or COMMIT queues nothing; the retry queues it once.
	child := func() error { _, e := f.s.EnqueueSubWorkflow("child", "typ", nil, "wf", "done", 1); return e }
	requireInjected(t, withFault(&faultPlan{kind: "begin", err: errFaultInjected}, child))
	_, err = f.s.InspectSubmission("child")
	require.ErrorIs(t, err, ErrNotFound, "a failed child enqueue BEGIN queued nothing")
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected}, child))
	f.reopen(WithMultiProcess())
	_, err = f.s.InspectSubmission("child")
	require.ErrorIs(t, err, ErrNotFound, "a child enqueue under a simulated pre-commit failure leaves nothing durable")
	queued, err = f.s.EnqueueSubWorkflow("child", "typ", nil, "wf", "done", 1)
	require.NoError(t, err)
	require.True(t, queued)
}

func TestCov_TxFault_CheckpointFailuresAreNotDurable(t *testing.T) {
	f := newTxFaultFix(t)
	d := NewWorkflowData("wf")
	d.SetNodeStatus("a", Completed)
	require.NoError(t, f.s.SaveCheckpoint(d))
	next := d.Clone()
	next.SetNodeStatus("b", Running)
	noB := func(what string) {
		t.Helper()
		got, err := f.s.Load("wf")
		require.NoError(t, err)
		_, has := got.GetNodeStatus("b")
		require.False(t, has, "a failed checkpoint (%s) wrote no row", what)
		st, _ := got.GetNodeStatus("a")
		require.Equal(t, Completed, st)
	}

	requireInjected(t, withFault(&faultPlan{kind: "begin", err: errFaultInjected}, func() error { return f.s.SaveCheckpoint(next) }))
	noB("begin")
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected}, func() error { return f.s.SaveCheckpoint(next) }))
	f.reopen()
	noB("commit")
	requireInjected(t, withFault(&faultPlan{kind: "commit", err: errFaultInjected},
		func() error { return f.s.SaveDeltaCheckpoint(ChangeSet{Nodes: []string{"b"}}, next) }))
	f.reopen()
	noB("delta commit")

	require.NoError(t, f.s.SaveDeltaCheckpoint(ChangeSet{Nodes: []string{"b"}}, next))
	got, err := f.s.Load("wf")
	require.NoError(t, err)
	st, _ := got.GetNodeStatus("b")
	require.Equal(t, Running, st, "the change lands once the fault is gone")
}
