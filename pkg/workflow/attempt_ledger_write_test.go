package workflow

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4b-1: ledger-bearing journal writes (attempt_ledger_write.go).

var lwModes = []struct {
	name string
	opts []SQLiteOption
}{
	{"strict", nil},
	{"batched", []SQLiteOption{WithSQLiteDurability(SQLiteBatched(4))}},
	{"batched-k1", []SQLiteOption{WithSQLiteDurability(SQLiteBatched(1))}},
}

const lwDigest = "digest-1"

var lwNodes = []attemptNodePolicy{{node: "a", policyVersion: "v1", maxAttempts: 2}}

var lwAt = time.Unix(1000, 0).UnixNano()

// lwBound binds a fresh "wf" and returns its snapshot.
func lwBound(t *testing.T, s *SQLiteStore) *ledgerSnapshot {
	t.Helper()
	_, err := s.bindLedgerRun(driveFence{}, "wf", 0, lwDigest, lwNodes)
	require.NoError(t, err)
	return lwSnap(t, s)
}

func lwSnap(t *testing.T, s *SQLiteStore) *ledgerSnapshot {
	t.Helper()
	snap, err := s.readLedgerSnapshot("wf", lwDigest, lwNodes)
	require.NoError(t, err)
	return snap
}

func lwWrite(snap *ledgerSnapshot, ops ...ledgerOp) *attemptWrite {
	return &attemptWrite{auth: snap.auth, expectRev: snap.rev, ops: ops}
}

func lwReserve(snap *ledgerSnapshot) ledgerOp {
	return ledgerOp{kind: opReserve, node: "a", expect: snap.attempts["a"], at: lwAt}
}

func lwClose(snap *ledgerSnapshot, event AttemptKind, next AttemptState) ledgerOp {
	return ledgerOp{kind: opClose, node: "a", expect: snap.attempts["a"], at: lwAt, event: event, next: next,
		elapsed: int64(time.Second), elapsedKnown: true}
}

func lwEvents(t *testing.T, s *SQLiteStore) []AttemptKind {
	t.Helper()
	page, err := s.AttemptEvents(context.Background(), "wf", "a", 0, 100)
	require.NoError(t, err)
	var kinds []AttemptKind
	for _, e := range page.Events {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

// lwAtRest asserts the anchor and the binding agree and returns the journal revision.
func lwAtRest(t *testing.T, s *SQLiteStore) int64 {
	t.Helper()
	var anchor, committed int64
	require.NoError(t, s.db.QueryRow(`SELECT w.attempt_rev, r.committed_rev FROM workflows w
		JOIN attempt_runs r ON r.workflow_id = w.id WHERE w.id = 'wf'`).Scan(&anchor, &committed))
	require.Equal(t, anchor, committed, "the anchor is at rest")
	rev, err := s.journalRevision("wf")
	require.NoError(t, err)
	return rev
}

func TestLedgerWrite_BindAndReopen(t *testing.T) {
	for _, m := range lwModes {
		t.Run(m.name, func(t *testing.T) {
			s, _ := ledgerStore(t, m.opts...)
			auth, err := s.bindLedgerRun(driveFence{}, "wf", 0, lwDigest, lwNodes)
			require.NoError(t, err)
			assert.Equal(t, ledgerAuthority{id: "wf", generation: 1, digest: lwDigest}, *auth)
			require.Equal(t, int64(1), lwAtRest(t, s))

			again, err := s.bindLedgerRun(driveFence{}, "wf", 1, lwDigest, lwNodes)
			require.NoError(t, err, "an all-Never binding reopens")
			assert.Equal(t, *auth, *again)
			assert.Equal(t, int64(1), lwAtRest(t, s), "a reopen writes nothing")

			_, err = s.bindLedgerRun(driveFence{}, "wf", 0, lwDigest, lwNodes)
			require.ErrorIs(t, err, ErrJournalChanged, "a stale loaded revision")
			_, err = s.bindLedgerRun(driveFence{}, "wf", 1, "other", lwNodes)
			require.ErrorIs(t, err, ErrDefinitionChanged)
			_, err = s.bindLedgerRun(driveFence{}, "wf", 1, lwDigest,
				[]attemptNodePolicy{{node: "a", policyVersion: "v2", maxAttempts: 2}})
			require.ErrorIs(t, err, ErrCorruptData, "same digest, other durable nodes")
			_, err = s.bindLedgerRun(driveFence{}, "wf", 1, lwDigest, append([]attemptNodePolicy{
				{node: "b", policyVersion: "v1", maxAttempts: 1}}, lwNodes...))
			require.ErrorIs(t, err, ErrCorruptData, "a missing durable node")
		})
	}
}

func TestLedgerWrite_BindSeeded(t *testing.T) {
	s, _ := ledgerStore(t)
	seed := NewWorkflowData("wf")
	seed.Set("input", "x")
	require.NoError(t, s.Save(seed))
	rev, err := s.journalRevision("wf")
	require.NoError(t, err)
	_, err = s.bindLedgerRun(driveFence{}, "wf", rev-1, lwDigest, lwNodes)
	require.ErrorIs(t, err, ErrJournalChanged)
	_, err = s.bindLedgerRun(driveFence{}, "wf", rev, lwDigest, lwNodes)
	require.NoError(t, err)
	assert.Equal(t, rev+1, lwAtRest(t, s), "the binding is one revision")
	snap := lwSnap(t, s)
	v, ok := snap.data.Get("input")
	require.True(t, ok)
	assert.Equal(t, "x", v, "the seed survives the binding")
}

// A reservation, then a successful close, each one FULL commit of one revision with its node shape.
func TestLedgerWrite_ReserveAndSucceed(t *testing.T) {
	for _, m := range lwModes {
		t.Run(m.name, func(t *testing.T) {
			s, _ := ledgerStore(t, m.opts...)
			snap := lwBound(t, s)
			d := snap.data
			d.SetNodeStatus("a", Pending)
			lw := lwWrite(snap, lwReserve(snap))
			require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, d, driveFence{}, lw))
			assert.Equal(t, snap.rev+1, lw.committedRev)
			assert.Equal(t, snap.rev+1, lwAtRest(t, s))
			sum, err := s.AttemptSummary(context.Background(), "wf", "a")
			require.NoError(t, err)
			assert.Equal(t, AttemptStateOpen, sum.State)
			assert.Equal(t, uint32(1), sum.Reserved)
			assert.Equal(t, []AttemptKind{AttemptStarted}, lwEvents(t, s))
			require.Error(t, s.saveDeltaLedger(ChangeSet{}, d, driveFence{}, lw), "a write is single-use")

			snap = lwSnap(t, s)
			d = snap.data
			d.SetNodeStatus("a", Completed)
			d.SetOutput("a", "out")
			require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, d, driveFence{},
				lwWrite(snap, lwClose(snap, AttemptSucceeded, AttemptStateSucceeded))))
			sum, err = s.AttemptSummary(context.Background(), "wf", "a")
			require.NoError(t, err)
			assert.Equal(t, AttemptStateSucceeded, sum.State)
			assert.Equal(t, uint32(1), sum.Remaining)
			assert.Equal(t, []AttemptKind{AttemptStarted, AttemptSucceeded}, lwEvents(t, s))
			after := lwSnap(t, s)
			out, ok := after.data.GetOutput("a")
			require.True(t, ok)
			assert.Equal(t, "out", out)
			if m.name != "strict" {
				var mode int
				require.NoError(t, s.db.QueryRow(`PRAGMA synchronous`).Scan(&mode))
				assert.Equal(t, 1, mode, "Batched returns to NORMAL after a ledger write")
			}
		})
	}
}

// A durable write with no operation (a sibling's status) still takes the protected path; the ordinary writers stay
// refused for a bound run.
func TestLedgerWrite_EmptyOpsAndOrdinaryRefusal(t *testing.T) {
	s, _ := ledgerStore(t)
	snap := lwBound(t, s)
	d := snap.data
	d.SetNodeStatus("b", Completed)
	require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"b"}}, d, driveFence{}, lwWrite(snap)))
	assert.Equal(t, snap.rev+1, lwAtRest(t, s))
	d.SetNodeStatus("c", Completed)
	require.ErrorIs(t, s.SaveDeltaCheckpoint(ChangeSet{Nodes: []string{"c"}}, d), ErrAttemptRunBound)
	require.ErrorIs(t, s.Save(d), ErrAttemptRunBound)
}

// A reservation needs no node change: the node is Pending before and after.
func TestLedgerWrite_ReserveWithUnchangedStatus(t *testing.T) {
	s, _ := ledgerStore(t)
	snap := lwBound(t, s)
	snap.data.SetNodeStatus("a", Pending)
	first := lwWrite(snap)
	require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, snap.data, driveFence{}, first))
	snap = lwSnap(t, s)
	require.NoError(t, s.saveDeltaLedger(ChangeSet{}, snap.data, driveFence{}, lwWrite(snap, lwReserve(snap))))
	assert.Equal(t, []AttemptKind{AttemptStarted}, lwEvents(t, s))
}

// Stale authority, revision, summary and reuse are all refused, and a refused write leaves nothing behind.
func TestLedgerWrite_StaleRefusals(t *testing.T) {
	s, _ := ledgerStore(t)
	snap := lwBound(t, s)
	rev := lwAtRest(t, s)
	write := func(lw *attemptWrite) error {
		d := lwSnap(t, s).data
		d.SetNodeStatus("a", Pending)
		d.SetNodeStatus("side", Completed)
		return s.saveDeltaLedger(ChangeSet{Nodes: []string{"a", "side"}}, d, driveFence{}, lw)
	}
	wrongGen := *snap.auth
	wrongGen.generation = 2
	err := write(&attemptWrite{auth: &wrongGen, expectRev: snap.rev, ops: []ledgerOp{lwReserve(snap)}})
	require.ErrorIs(t, err, ErrAttemptRunBound)
	wrongID := *snap.auth
	wrongID.id = "other"
	require.ErrorIs(t, write(&attemptWrite{auth: &wrongID, expectRev: snap.rev}), ErrValidation)
	require.ErrorIs(t, write(&attemptWrite{auth: snap.auth, expectRev: snap.rev - 1}), ErrJournalChanged)
	stale := lwReserve(snap)
	stale.expect.gen++
	require.Error(t, write(lwWrite(snap, stale)), "a summary the drive did not read")
	stale = lwReserve(snap)
	stale.expect.state = AttemptStateDeferred
	stale.expect.nextEligible = 1
	require.Error(t, write(lwWrite(snap, stale)))
	twice := lwWrite(snap, lwReserve(snap), lwReserve(snap))
	require.ErrorIs(t, write(twice), ErrCorruptData, "two operations on one node")

	assert.Equal(t, rev, lwAtRest(t, s), "nothing committed")
	assert.Empty(t, lwEvents(t, s))
	after := lwSnap(t, s)
	_, ok := after.data.GetNodeStatus("side")
	assert.False(t, ok, "the refused writes' sibling rows rolled back")
	require.NoError(t, write(lwWrite(after, lwReserve(after))), "the store is still usable")
}

func requireShape(t *testing.T, err error, msg string) {
	t.Helper()
	require.ErrorIs(t, err, ErrCorruptData, msg)
	require.ErrorContains(t, err, "its journal does not match its attempt state", msg)
}

// Each closing operation is checked against the node shape it leaves; a mismatch rolls the whole write back.
func TestLedgerWrite_ShapeRefusals(t *testing.T) {
	s, _ := ledgerStore(t)
	snap := lwBound(t, s)
	snap.data.SetNodeStatus("a", Pending)
	require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, snap.data, driveFence{},
		lwWrite(snap, lwReserve(snap))))
	open := lwSnap(t, s)
	rev := open.rev

	retry := lwClose(open, AttemptRetrying, AttemptStateDeferred)
	retry.delay = int64(time.Minute)
	d := lwSnap(t, s).data
	d.SetNodeStatus("a", Waiting)
	err := s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, d, driveFence{}, lwWrite(open, retry))
	requireShape(t, err, "a deferral without its retry wait")

	d = lwSnap(t, s).data
	d.SetNodeStatus("a", Waiting)
	d.SetWait("a", lwAt+int64(time.Second))
	err = s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}, WaitKeys: []string{"a"}}, d, driveFence{}, lwWrite(open, retry))
	requireShape(t, err, "a retry wait at another time")

	err = s.saveDeltaLedger(ChangeSet{}, lwSnap(t, s).data, driveFence{},
		lwWrite(open, lwClose(open, AttemptSucceeded, AttemptStateSucceeded)))
	requireShape(t, err, "a success that left the node Pending")

	bad := lwClose(open, AttemptSucceeded, AttemptStateFailed)
	require.ErrorIs(t, s.saveDeltaLedger(ChangeSet{}, lwSnap(t, s).data, driveFence{}, lwWrite(open, bad)), ErrCorruptData)
	bad = lwClose(open, AttemptExhausted, AttemptStateExhausted)
	require.ErrorIs(t, s.saveDeltaLedger(ChangeSet{}, lwSnap(t, s).data, driveFence{}, lwWrite(open, bad)), ErrCorruptData,
		"exhausted with budget left")

	assert.Equal(t, rev, lwAtRest(t, s))
	assert.Equal(t, []AttemptKind{AttemptStarted}, lwEvents(t, s))

	d = lwSnap(t, s).data
	d.SetNodeStatus("a", Waiting)
	d.SetWait("a", lwAt+int64(time.Minute))
	require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}, WaitKeys: []string{"a"}}, d, driveFence{},
		lwWrite(open, retry)))
	sum, err := s.AttemptSummary(context.Background(), "wf", "a")
	require.NoError(t, err)
	assert.Equal(t, AttemptStateDeferred, sum.State)
	assert.Equal(t, time.Unix(0, lwAt+int64(time.Minute)).UTC(), sum.NextEligible)

	deferred := lwSnap(t, s)
	early := lwReserve(deferred)
	require.ErrorContains(t, s.saveDeltaLedger(ChangeSet{}, deferred.data, driveFence{}, lwWrite(deferred, early)),
		"before it is due")
	skip := ledgerOp{kind: opCloseDeferred, node: "a", expect: deferred.attempts["a"], at: lwAt}
	d = deferred.data
	d.SetNodeStatus("a", Skipped)
	requireShape(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, d, driveFence{}, lwWrite(deferred, skip)),
		"closing a deferral leaves no retry wait")
	d.ClearWait("a")
	require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}, WaitKeys: []string{"a"}}, d, driveFence{},
		lwWrite(deferred, skip)))
	sum, err = s.AttemptSummary(context.Background(), "wf", "a")
	require.NoError(t, err)
	assert.Equal(t, AttemptStateClosed, sum.State)
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying}, lwEvents(t, s), "closing a deferral has no event")
}

// Retirement folds into the closing compare-and-swap: one revision, no attempt unfinished.
func TestLedgerWrite_Retire(t *testing.T) {
	s, _ := ledgerStore(t)
	snap := lwBound(t, s)
	snap.data.SetNodeStatus("a", Pending)
	require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, snap.data, driveFence{},
		lwWrite(snap, lwReserve(snap))))
	open := lwSnap(t, s)
	early := lwWrite(open)
	early.retire = true
	require.ErrorIs(t, s.saveDeltaLedger(ChangeSet{}, open.data, driveFence{}, early), ErrValidation,
		"an open attempt blocks retirement")

	d := open.data
	d.SetNodeStatus("a", Completed)
	final := lwWrite(open, lwClose(open, AttemptSucceeded, AttemptStateSucceeded))
	final.retire = true
	require.NoError(t, s.saveLedger(d, driveFence{}, final))
	var active, committed, anchor int64
	require.NoError(t, s.db.QueryRow(`SELECT r.active, r.committed_rev, w.attempt_rev FROM attempt_runs r
		JOIN workflows w ON w.id = r.workflow_id WHERE r.workflow_id = 'wf'`).Scan(&active, &committed, &anchor))
	assert.Equal(t, [3]int64{0, anchor, anchor}, [3]int64{active, committed, anchor})
	rev, err := s.journalRevision("wf")
	require.NoError(t, err)
	assert.Equal(t, open.rev+1, rev, "one revision")
	runs, err := s.AttemptRuns(context.Background(), "", 10)
	require.NoError(t, err)
	assert.Empty(t, runs)
	_, err = s.readLedgerSnapshot("wf", lwDigest, lwNodes)
	require.ErrorIs(t, err, ErrAttemptRunBound, "a retired run does not reopen")
}

// Delta writes, a reopen on a new handle, then a full rollback save: the snapshot validates at every step.
func TestLedgerWrite_DeltaReopenFullRollback(t *testing.T) {
	for _, m := range lwModes {
		t.Run(m.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ledger.db")
			s, err := NewSQLiteStore(path, m.opts...)
			require.NoError(t, err)
			snap := lwBound(t, s)
			snap.data.SetNodeStatus("a", Pending)
			require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, snap.data, driveFence{},
				lwWrite(snap, lwReserve(snap))))
			snap = lwSnap(t, s)
			snap.data.SetNodeStatus("a", Completed)
			snap.data.SetOutput("a", 7)
			require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, snap.data, driveFence{},
				lwWrite(snap, lwClose(snap, AttemptSucceeded, AttemptStateSucceeded))))
			require.NoError(t, s.Close())

			s2, err := NewSQLiteStore(path, m.opts...)
			require.NoError(t, err)
			t.Cleanup(func() { s2.Close() }) //nolint:errcheck,gosec // test cleanup
			_, err = s2.bindLedgerRun(driveFence{}, "wf", snap.rev+1, lwDigest, lwNodes)
			require.NoError(t, err, "a bound run with history reopens")
			re := lwSnap(t, s2)
			assert.Equal(t, AttemptStateSucceeded, re.attempts["a"].state)
			re.data.SetNodeStatus("a", Compensated)
			re.data.SetRollingBack(true)
			require.NoError(t, s2.saveLedger(re.data, driveFence{}, lwWrite(re)))
			after := lwSnap(t, s2)
			st, _ := after.data.GetNodeStatus("a")
			assert.Equal(t, Compensated, st)
			assert.True(t, after.data.IsRollingBack())
			assert.Equal(t, re.rev+1, lwAtRest(t, s2))
			assert.Equal(t, []AttemptKind{AttemptStarted, AttemptSucceeded}, lwEvents(t, s2))
		})
	}
}

// An out-of-band edit that breaks a node's shape is corruption on the next snapshot.
func TestLedgerWrite_SnapshotRefusesAMismatch(t *testing.T) {
	s, _ := ledgerStore(t)
	snap := lwBound(t, s)
	snap.data.SetNodeStatus("a", Pending)
	require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, snap.data, driveFence{},
		lwWrite(snap, lwReserve(snap))))
	_, err := s.db.Exec(`UPDATE nodes SET status = ? WHERE workflow_id = 'wf' AND node_name = 'a'`, string(Completed))
	require.NoError(t, err)
	_, err = s.readLedgerSnapshot("wf", lwDigest, lwNodes)
	require.ErrorIs(t, err, ErrCorruptData, "Completed beside an open reservation")
}

// A committed write whose cleanup failed is accounted once: it is not replayed and cannot be repeated.
func TestLedgerWrite_CleanupFailureIsNotReplayed(t *testing.T) {
	s, _ := ledgerStore(t, WithSQLiteDurability(SQLiteBatched(3)))
	snap := lwBound(t, s)
	snap.data.SetNodeStatus("a", Pending)
	lw := lwWrite(snap, lwReserve(snap))
	fullTxRestoreHook = func(context.Context, *sql.Conn) error { return errors.New("restore refused") }
	err := s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, snap.data, driveFence{}, lw)
	fullTxRestoreHook = nil
	require.ErrorIs(t, err, errFullTxCleanup)
	assert.Equal(t, snap.rev+1, lw.committedRev, "the commit is accounted")
	require.Error(t, s.saveDeltaLedger(ChangeSet{}, snap.data, driveFence{}, lw), "and not repeated")
	require.ErrorIs(t, s.saveDeltaLedger(ChangeSet{}, snap.data, driveFence{}, lwWrite(snap, lwReserve(snap))),
		ErrJournalChanged, "a write from the old snapshot is stale")
	assert.Equal(t, []AttemptKind{AttemptStarted}, lwEvents(t, s))
	re := lwSnap(t, s)
	assert.Equal(t, AttemptStateOpen, re.attempts["a"].state)
}

func TestLedgerOp_Validate(t *testing.T) {
	never := attemptRow{state: AttemptStateNever, maxAttempts: 2}
	open := attemptRow{state: AttemptStateOpen, used: 2, reserved: 2, maxAttempts: 2}
	cases := []struct {
		name string
		op   ledgerOp
		ok   bool
	}{
		{"reserve", ledgerOp{kind: opReserve, node: "a", expect: never, at: 1}, true},
		{"no node", ledgerOp{kind: opReserve, expect: never, at: 1}, false},
		{"no time", ledgerOp{kind: opReserve, node: "a", expect: never}, false},
		{"reserve open", ledgerOp{kind: opReserve, node: "a", expect: open, at: 1}, false},
		{"exhausted on last", ledgerOp{kind: opClose, node: "a", expect: open, at: 1, event: AttemptExhausted,
			next: AttemptStateExhausted}, true},
		{"retry on last", ledgerOp{kind: opClose, node: "a", expect: open, at: 1, event: AttemptRetrying,
			next: AttemptStateDeferred, delay: int64(time.Second)}, false},
		{"blocking on last", ledgerOp{kind: opClose, node: "a", expect: open, at: 1, event: AttemptInterrupted,
			reason: InterruptCrash, next: AttemptStateIndeterminateBlocking}, true},
		{"interrupted without reason", ledgerOp{kind: opClose, node: "a", expect: open, at: 1,
			event: AttemptInterrupted, next: AttemptStateIndeterminateRetained}, false},
		{"reason on failure", ledgerOp{kind: opClose, node: "a", expect: open, at: 1, event: AttemptFailed,
			reason: InterruptHost, next: AttemptStateFailed}, false},
		{"abandoned closes", ledgerOp{kind: opClose, node: "a", expect: open, at: 1, event: AttemptAbandoned,
			next: AttemptStateClosed}, true},
		{"unknown elapsed with a value", ledgerOp{kind: opClose, node: "a", expect: open, at: 1, event: AttemptFailed,
			next: AttemptStateFailed, elapsed: 5}, false},
		{"retain", ledgerOp{kind: opRetain, node: "a", at: 1, expect: attemptRow{
			state: AttemptStateIndeterminateBlocking, used: 2, maxAttempts: 2}}, true},
		{"retain open", ledgerOp{kind: opRetain, node: "a", expect: open, at: 1}, false},
	}
	for _, c := range cases {
		err := c.op.validate()
		if c.ok {
			assert.NoError(t, err, c.name)
		} else {
			assert.ErrorIs(t, err, ErrCorruptData, c.name)
		}
	}
}
