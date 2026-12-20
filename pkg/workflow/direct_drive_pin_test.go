package workflow

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func directPinWorkflow(t *testing.T, s *SQLiteStore, id string, saga bool) *Workflow {
	t.Helper()
	b := readyBuilder().WithWorkflowID(id)
	action := ActionFunc(func(context.Context, *WorkflowData) error { panic("pin ran user code") })
	n := b.AddNode("n").WithAction(action)
	if saga {
		n.WithCompensation(action)
	}
	w := readyWF(t, b, s)
	if s.dur.mp {
		w.WithMultiProcessLocker("worker")
	}
	return w
}

func TestDirectPin_MP(t *testing.T) {
	ctx := context.Background()
	clock := NewFakeClock(time.Unix(100, 0))
	path := filepath.Join(t.TempDir(), "mp.db")
	open := func() *SQLiteStore {
		return directTestStore(t, path, WithMultiProcess(), WithLeaseTTL(time.Second), withSQLiteClock(clock))
	}
	a, b := open(), open()
	ref, err := a.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	w := directPinWorkflow(t, a, preparedID, false)
	w.Store = b
	_, err = w.openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrValidation)
	var count int
	require.NoError(t, b.db.QueryRow("SELECT count(*) FROM leases").Scan(&count))
	require.Zero(t, count)
	w.Store = a
	first, err := w.openDirectDrive(ctx, ref)
	require.NoError(t, err)
	defer first.unlock()
	require.EqualValues(t, 1, first.auth.epoch)
	require.EqualValues(t, 1, first.auth.token)
	require.False(t, first.status.PredecessorUnknown)
	require.NoError(t, first.confirm(ctx, errDirectCommit))
	require.NoError(t, first.confirm(ctx, errFullTxCleanup))
	impostor := *first
	impostor.nonce[0] ^= 1
	require.ErrorIs(t, impostor.confirm(ctx, errDirectCommit), ErrFencedOut)
	other := directPinWorkflow(t, b, preparedID, false)
	_, err = other.openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrClaimLost, "same owner cannot replace live grant")
	other.WithMultiProcessLocker("replacement")
	_, err = other.openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrClaimLost)
	clock.Advance(time.Second)
	successor, err := other.openDirectDrive(ctx, ref)
	require.NoError(t, err)
	defer successor.unlock()
	require.EqualValues(t, 2, successor.auth.token)
	require.EqualValues(t, 2, successor.auth.epoch)
	require.True(t, successor.status.PredecessorUnknown)
	require.ErrorIs(t, first.confirm(ctx, errDirectCommit), ErrFencedOut)
	require.ErrorIs(t, a.writeDirect(ctx, first.auth, directWrite{op: directFull, data: first.data}), ErrFencedOut)
	require.NoError(t, b.writeDirect(ctx, successor.auth, directWrite{op: directFull, data: successor.data}))
}

func TestDirectPin_SerializedRecovery(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sp.db")
	a, b := directTestStore(t, path), directTestStore(t, path)
	ref, err := a.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	w := directPinWorkflow(t, a, preparedID, false).WithLocker(NewInProcessLocker())
	peer := directPinWorkflow(t, b, preparedID, false).WithLocker(NewInProcessLocker())
	first, err := w.openDirectDrive(ctx, ref)
	require.NoError(t, err)
	bounded, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	_, err = peer.openDirectDrive(bounded, ref)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	first.data.SetNodeStatus("n", Completed)
	require.NoError(t, a.writeDirect(ctx, first.auth, directWrite{op: directFull, data: first.data}))
	first.unlock() // simulate a lost incarnation after checkpoint, before exit
	changed := directPinWorkflow(t, b, preparedID, true)
	_, err = changed.openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrDefinitionChanged)
	mp := directTestStore(t, path, WithMultiProcess())
	_, err = directPinWorkflow(t, mp, preparedID, false).openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrValidation)
	second, err := peer.openDirectDrive(ctx, ref)
	require.NoError(t, err)
	first.unlock() // a repeated release must not free the peer's live local pin
	again, cancelAgain := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancelAgain()
	_, err = w.openDirectDrive(again, ref)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 2, second.status.Epoch)
	require.True(t, second.status.PredecessorUnknown)
	require.Equal(t, directRevision{1, 1}, second.rev)
	status, ok := second.data.GetNodeStatus("n")
	require.True(t, ok)
	require.Equal(t, Completed, status)
	_, err = b.db.Exec(`UPDATE direct_drives SET state=4,active_epoch=NULL`)
	require.NoError(t, err)
	second.unlock()
	final, err := w.openDirectDrive(ctx, ref)
	require.NoError(t, err)
	require.True(t, final.status.PredecessorUnknown)
	require.EqualValues(t, 3, final.status.Epoch)
	_, err = a.db.Exec(`UPDATE direct_drives SET state=7,outcome=1,terminal_at=1,active_epoch=NULL`)
	require.NoError(t, err)
	final.unlock()
	replay, err := peer.openDirectDrive(ctx, ref)
	require.NoError(t, err)
	require.True(t, replay.status.Terminal)
	require.EqualValues(t, 3, replay.status.Epoch)
	require.Zero(t, replay.auth)
	require.Nil(t, replay.data)
}

func TestDirectPin_StopRecovery(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "stop.db"))
	for _, tc := range []struct {
		id       string
		reason   int64
		rollback TriggerCause
	}{
		{"wf-drive-halt", directStopHalt, TriggerNone},
		{"wf-drive-rollback", directStopFailure, TriggerFailure},
		{"wf-drive-cancel", directStopCancel, TriggerCanceled},
	} {
		ref, err := s.prepareDirectDrive(ctx, tc.id)
		require.NoError(t, err)
		w := directPinWorkflow(t, s, tc.id, tc.rollback != TriggerNone)
		if tc.reason == directStopCancel {
			_, err = s.requestCancel(ctx, ref, 0)
			require.NoError(t, err)
		}
		o, err := w.openDirectDrive(ctx, ref)
		require.NoError(t, err)
		if tc.reason == directStopCancel {
			require.Equal(t, directCancelling, o.status.State)
		}
		o.data.SetNodeStatus("n", Failed)
		o.data.SetRollingBack(tc.rollback != TriggerNone)
		o.data.SetTriggerCause(tc.rollback)
		require.NoError(t, s.directImmediate(ctx, tc.id, nil, func(q directDB) error {
			if e := s.writeDirectTx(ctx, q, o.auth, directWrite{op: directFull, data: o.data, drain: true}); e != nil {
				return e
			}
			return execOneRow(ctx, q, "persist stop", `UPDATE direct_drives SET state=6,stop_trigger=? WHERE workflow_id=?`, tc.reason, tc.id)
		}))
		o.unlock()
		_, err = s.requestCancel(ctx, ref, 7)
		require.NoError(t, err)
		recovered, err := w.openDirectDrive(ctx, ref)
		require.NoError(t, err)
		require.Equal(t, directStopping, recovered.status.State)
		require.Equal(t, tc.reason, recovered.status.StopTrigger)
		require.Equal(t, tc.rollback, recovered.data.TriggerCause())
		require.True(t, recovered.status.CancelRequested)
		require.False(t, recovered.status.Drained)
		recovered.unlock()
	}
}

func TestDirectPin_ScopedWriter(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "gap.db"), WithMultiProcess())
	one := directTestPin(t, s, "wf-drive-corrupt")
	two := directTestPin(t, s, "wf-drive-other")
	_, err := s.db.Exec(`UPDATE direct_drives SET w_open=1,w_rev=1,w_op=3,w_journal_rev=0 WHERE workflow_id='wf-drive-corrupt';
 INSERT INTO direct_lease_steps VALUES('wf-drive-other',1,'A',1,5,2)`)
	require.NoError(t, err)
	for _, broken := range []directAuthority{one, two} {
		require.ErrorIs(t, s.directImmediate(ctx, broken.ref.WorkflowID, nil, func(directDB) error { return nil }), ErrCorruptData)
	}
	ref, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	w := directPinWorkflow(t, s, preparedID, false)
	o, err := w.openDirectDrive(ctx, ref)
	require.NoError(t, err)
	defer o.unlock()
	require.NoError(t, s.writeDirect(ctx, o.auth, directWrite{op: directFull, data: o.data}))
	_, err = s.requestCancel(ctx, ref, 12)
	require.NoError(t, err)
	// A callback cannot open a different ID's authorization under this scope.
	require.ErrorIs(t, s.directImmediate(ctx, "wf-drive-unrelated", nil, func(q directDB) error {
		return s.openDirectWriter(ctx, q, o.auth, directFull, directRevision{1, 1})
	}), ErrCorruptData)
	require.ErrorIs(t, s.directImmediate(ctx, "wf-drive-unrelated", nil, func(q directDB) error {
		return s.directLeaseTx(ctx, q, o.auth, directRenew)
	}), ErrCorruptData)
}

func TestDirectPin_InvalidRecoveryRollsBack(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "invalid.db"), WithMultiProcess())
	ref, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	w := directPinWorkflow(t, s, preparedID, false)
	_, err = s.db.Exec(`CREATE TRIGGER skip_receipt BEFORE INSERT ON direct_pin_receipts BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	_, err = w.openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrCorruptData)
	st, err := s.driveStatus(ctx, ref)
	require.NoError(t, err)
	require.Zero(t, st.Epoch)
	var count int
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM leases").Scan(&count))
	require.Zero(t, count)
	_, err = s.db.Exec(`DROP TRIGGER skip_receipt`)
	require.NoError(t, err)
	o, err := w.openDirectDrive(ctx, ref)
	require.NoError(t, err)
	o.data.SetNodeStatus("n", Failed) // impossible without a durable stop
	require.NoError(t, s.writeDirect(ctx, o.auth, directWrite{op: directFull, data: o.data}))
	o.unlock()
	_, err = s.db.Exec(`UPDATE direct_drives SET state=4,active_epoch=NULL,active_owner=NULL,active_token=NULL`)
	require.NoError(t, err)
	// Refuse the split inactive pin and still-owned lease.
	_, err = w.openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrCorruptData)
	st, err = s.driveStatus(ctx, ref)
	require.NoError(t, err)
	require.EqualValues(t, 1, st.Epoch)
}

func TestDirectPin_LostReply(t *testing.T) {
	ctx := context.Background()
	s := mkFaultStore(t, WithMultiProcess())
	r, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	w := directPinWorkflow(t, s, preparedID, false)
	// A failed command does not justify a grant.
	before := &faultPlan{kind: "exec", sqlSubstr: "COMMIT", err: errFaultInjected}
	disarm := armFault(before)
	defer disarm()
	_, err = w.openDirectDrive(ctx, r)
	disarm()
	require.True(t, before.fired)
	require.ErrorIs(t, err, errDirectCommit)
	st, err := s.driveStatus(ctx, r)
	require.NoError(t, err)
	require.Zero(t, st.Epoch)
	// Now the same driver error follows an actual SQLite commit.
	after := &faultPlan{kind: "afterExec", sqlSubstr: "COMMIT", err: errFaultInjected}
	disarm = armFault(after)
	defer disarm()
	o, err := w.openDirectDrive(ctx, r)
	disarm()
	require.True(t, after.fired)
	require.NoError(t, err)
	defer o.unlock()
	require.EqualValues(t, 1, o.auth.epoch)
	require.EqualValues(t, 1, o.auth.token)
	require.NoError(t, s.writeDirect(ctx, o.auth, directWrite{op: directFull, data: o.data}))
}

func TestDirectPin_Preflight(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "preflight.db"))
	ref, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	b := NewWorkflowBuilder().WithWorkflowID(preparedID)
	b.AddNode("n").WithAction(readyNoop())
	_, err = readyWF(t, b, s).openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrValidation)
	r := readyBuilder().WithWorkflowID(preparedID)
	r.AddNode("n").WithAction(readyNoop()).WithDurableRetry(ddPolicy(2))
	_, err = readyWF(t, r, s).openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrValidation)
	w := directPinWorkflow(t, s, preparedID, false)
	stale := ref
	stale.Generation++
	_, err = w.openDirectDrive(ctx, stale)
	require.ErrorIs(t, err, errDriveRefStale)
	w.Store = directWrapped{s}
	_, err = w.openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrValidation)
	st, err := s.driveStatus(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, directPrepared, st.State)
	require.Zero(t, st.Epoch)
}

func TestDirectPin_CorruptSnapshot(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "snapshot.db"))
	ref, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	w := directPinWorkflow(t, s, preparedID, false)
	o, err := w.openDirectDrive(ctx, ref)
	require.NoError(t, err)
	o.data.SetNodeStatus("n", Failed)
	require.NoError(t, s.writeDirect(ctx, o.auth, directWrite{op: directFull, data: o.data}))
	o.unlock()
	_, err = w.openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrCorruptData, "hard failure without a durable stop")
	st, err := s.driveStatus(ctx, ref)
	require.NoError(t, err)
	require.EqualValues(t, 1, st.Epoch)
	require.False(t, st.PredecessorUnknown)
}

func TestDirectPin_SpentGrant(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "spent.db"), WithMultiProcess(), WithLeaseTTL(3*time.Second), WithLeaseHeartbeat(time.Second))
	w := directPinWorkflow(t, s, preparedID, false)
	ref, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	for _, cut := range []int{2, 3} {
		calls := 0
		s.monoForTest = func() time.Time {
			calls++
			if calls >= cut {
				return time.Unix(102, 0)
			}
			return time.Unix(100, 0)
		}
		o, e := w.openDirectDrive(ctx, ref)
		require.ErrorIs(t, e, errLeaseUncertain)
		require.Nil(t, o)
		st, e := s.driveStatus(ctx, ref)
		require.NoError(t, e)
		// A spent budget before COMMIT rolls back. After COMMIT the claim
		// is left intact for takeover, with no authority handed to the driver.
		require.Equal(t, cut == 3, st.Active)
	}
}
