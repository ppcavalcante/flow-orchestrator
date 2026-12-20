package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// DirectDrive.tla LateSuccessUndone and DrainHonest. A peer commits
// intent between admission and return. Even the timed-out undo is joined.
func TestDirectExit_LateSuccessUndone(t *testing.T) {
	a, b, ref := directPeers(t, WithMultiProcess(), WithLeaseTTL(2*time.Second), WithLeaseHeartbeat(100*time.Millisecond))
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	g := readyBuilder().WithWorkflowID(preparedID)
	admitted, undoTimedOut, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	g.AddNode("a").WithActionFunc(func(c context.Context, _ *WorkflowData) error {
		close(admitted)
		<-c.Done()
		return nil
	}).WithCompensation(ActionFunc(func(c context.Context, _ *WorkflowData) error {
		<-c.Done()
		close(undoTimedOut)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	g.AddNode("b").DependsOn("a").WithActionFunc(func(context.Context, *WorkflowData) error { panic("launch after stop") })
	w := readyWF(t, g, a).WithMultiProcessLocker("worker").WithRollbackTimeout(300 * time.Millisecond)
	var final directStatus
	done := make(chan error, 1)
	go func() { st, err := w.executeDrive(ctx, ref); final = st; done <- err }()
	select {
	case <-admitted:
	case err := <-done:
		t.Fatalf("before admission: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	pending, err := b.requestCancel(ctx, ref, 15)
	require.NoError(t, err)
	require.True(t, pending.Active)
	require.False(t, pending.Drained)
	select {
	case <-undoTimedOut:
	case err = <-done:
		t.Fatalf("before undo: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	during, err := b.driveStatus(ctx, ref)
	require.NoError(t, err)
	require.True(t, during.Active)
	require.False(t, during.Drained)
	require.False(t, during.LastRenewal.IsZero())
	d, err := b.Load(preparedID)
	require.NoError(t, err)
	require.Equal(t, TriggerCanceled, d.TriggerCause())
	status, _ := d.GetNodeStatus("a")
	require.Equal(t, Completed, status)
	select {
	case err = <-done:
		t.Fatalf("acknowledged an outstanding call: %v", err)
	case <-time.After(60 * time.Millisecond):
	}
	close(release)
	select {
	case err = <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.ErrorIs(t, err, ErrRolledBack)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, final.Terminal && final.Drained && !final.Active)
	require.Equal(t, directCancelled, final.Outcome)
	require.False(t, final.PredecessorUnknown)
	require.Equal(t, pending.Epoch, final.DrainedEpoch)
	require.True(t, final.LastRenewal.IsZero())
	d, err = b.Load(preparedID)
	require.NoError(t, err)
	status, _ = d.GetNodeStatus("a")
	require.Equal(t, Compensated, status)
}

func TestDirectExit_TerminalFirst(t *testing.T) {
	a, b, ref := directPeers(t)
	ctx := context.Background()
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("a").WithAction(readyNoop())
	w := readyWF(t, g, a)
	st, err := w.executeDrive(ctx, ref)
	require.NoError(t, err)
	require.True(t, st.Terminal)
	require.Equal(t, directSuccess, st.Outcome)
	unchanged, err := b.requestCancel(ctx, ref, 24)
	require.NoError(t, err)
	require.Equal(t, st, unchanged)
	other := directPinWorkflow(t, b, preparedID, true).WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { panic("terminal migration") })
	replay, err := other.executeDrive(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, st, replay)
}

func TestDirectExit_IntentAfterAllResults(t *testing.T) {
	a, b, ref := directPeers(t, WithSQLiteDurability(SQLiteBatched(3)))
	ctx := context.Background()
	g := readyBuilder().WithWorkflowID(preparedID)
	var calls, undos atomic.Int32
	g.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { calls.Add(1); return nil }).WithCompensation(ActionFunc(func(context.Context, *WorkflowData) error { undos.Add(1); return nil }))
	r := directPass(t, readyWF(t, g, a), ref)
	require.NoError(t, r.runPass())
	require.Equal(t, readySucceeded, r.result)
	pending, err := b.requestCancel(ctx, ref, 3)
	require.NoError(t, err)
	require.True(t, pending.Active)
	st, err := r.finishPass(nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, directCancelled, st.Outcome)
	require.Equal(t, pending.Epoch, st.DrainedEpoch)
	require.EqualValues(t, 1, calls.Load())
	require.EqualValues(t, 1, undos.Load())
	confirmed, err := r.confirmExit(st, errDirectCommit)
	require.NoError(t, err)
	require.Equal(t, st, confirmed)
	confirmed, err = r.confirmExit(st, errFullTxCleanup)
	require.ErrorIs(t, err, errFullTxCleanup)
	require.Equal(t, st, confirmed)
}

func TestDirectExit_RecoveryDrain(t *testing.T) {
	a, b, ref := directPeers(t)
	ctx := context.Background()
	w := directPinWorkflow(t, a, preparedID, true)
	r := directPass(t, w, ref)
	pending, err := b.requestCancel(ctx, ref, 19)
	require.NoError(t, err)
	require.True(t, pending.Active)
	r.close() // lost before notification, without any checkpoint
	peer := directPinWorkflow(t, b, preparedID, true)
	peer.WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { panic("migration on recovery") })
	st, err := peer.executeDrive(ctx, ref)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, st.CancelRequested && st.Drained && st.PredecessorUnknown)
	require.EqualValues(t, 19, st.Reason)
	require.Equal(t, pending.Epoch+1, st.DrainedEpoch)
	require.Equal(t, st.Epoch, st.DrainedEpoch)
	again, err := a.requestCancel(ctx, ref, 0)
	require.NoError(t, err)
	require.Equal(t, st, again)
}

func TestDirectExit_SuccessorDrainUnknown(t *testing.T) {
	clock := NewFakeClock(time.Unix(100, 0))
	a, b, ref := directPeers(t, WithMultiProcess(), WithLeaseTTL(time.Second), withSQLiteClock(clock))
	ctx := context.Background()
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("n").WithAction(readyNoop())
	w := readyWF(t, g, a).WithMultiProcessLocker("old")
	old := directPass(t, w, ref)
	require.NoError(t, old.runPass())
	pending, err := b.requestCancel(ctx, ref, 0)
	require.NoError(t, err)
	clock.Advance(time.Second)
	replacement := *w
	replacement.Store = b
	replacement.WithMultiProcessLocker("new")
	st, err := replacement.executeDrive(ctx, ref)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, st.Drained && st.PredecessorUnknown)
	require.Equal(t, pending.Epoch+1, st.DrainedEpoch)
	_, err = old.finalize()
	require.ErrorIs(t, err, ErrFencedOut)
	require.ErrorIs(t, old.save(old.data), ErrFencedOut)
	require.ErrorIs(t, old.forward(ctx), ErrFencedOut)
	got, err := b.driveStatus(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, st, got)
	public, err := b.DriveStatus(ctx, DriveRef{ref})
	require.NoError(t, err)
	require.True(t, public.Terminal && public.Drained && public.PredecessorUnknown)
	require.Equal(t, st.DrainedEpoch, public.DrainedEpoch)
}

func TestDirectExit_RecoverFailedFinalSave(t *testing.T) {
	a, b, ref := directPeers(t)
	ctx := context.Background()
	var undos atomic.Int32
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("a").WithAction(readyNoop()).WithCompensation(ActionFunc(func(context.Context, *WorkflowData) error { undos.Add(1); return nil }))
	g.AddNode("b").DependsOn("a").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("stop") })
	w := readyWF(t, g, a)
	// The reverse level just saved Compensated. Suppress the final save.
	_, err := b.db.Exec(`CREATE TRIGGER final_save BEFORE UPDATE ON workflows WHEN NEW.rolling_back=1
 AND EXISTS(SELECT 1 FROM nodes WHERE status='compensated') BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	_, err = w.executeDrive(ctx, ref)
	require.Error(t, err)
	st, err := b.requestCancel(ctx, ref, 5)
	require.NoError(t, err)
	require.True(t, st.Active && !st.Drained && !st.Terminal)
	require.Equal(t, directStopFailure, st.StopTrigger)
	_, err = b.db.Exec("DROP TRIGGER final_save")
	require.NoError(t, err)
	st, err = w.executeDrive(ctx, ref)
	require.ErrorIs(t, err, ErrRolledBack)
	require.Equal(t, directFailure, st.Outcome)
	require.True(t, st.Drained && st.PredecessorUnknown)
	require.EqualValues(t, 1, undos.Load())
}

func TestDirectExit_ParkAndAck(t *testing.T) {
	a, b, ref := directPeers(t, WithMultiProcess(), WithLeaseHeartbeat(50*time.Millisecond))
	ctx := context.Background()
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddWaitForSignal("wait", "go")
	w := readyWF(t, g, a).WithMultiProcessLocker("p")
	parked, err := w.executeDrive(ctx, ref)
	require.ErrorIs(t, err, ErrSuspended)
	require.Equal(t, directParked, parked.State)
	require.False(t, parked.Active)
	var rev int64
	require.NoError(t, b.db.QueryRow("SELECT lease_rev FROM leases WHERE owner_id='' AND expiry=0").Scan(&rev))
	time.Sleep(140 * time.Millisecond)
	var still int64
	require.NoError(t, b.db.QueryRow("SELECT lease_rev FROM leases WHERE owner_id='' AND expiry=0").Scan(&still))
	require.Equal(t, rev, still)
	require.NoError(t, b.DeliverSignal(preparedID, Signal{ID: "first", Name: "go", Payload: "x"}))
	st, err := w.executeDrive(ctx, ref)
	require.NoError(t, err)
	require.True(t, st.Terminal && !st.PredecessorUnknown)
	remaining, err := b.TakeSignals(preparedID)
	require.NoError(t, err)
	require.Empty(t, remaining)
}

func TestDirectExit_HostInterrupt(t *testing.T) {
	a, _, ref := directPeers(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("a").WithActionFunc(func(c context.Context, _ *WorkflowData) error { cancel(); return c.Err() }).WithCompensation(ActionFunc(func(context.Context, *WorkflowData) error { panic("host cancellation is resumable") }))
	st, err := readyWF(t, g, a).executeDrive(ctx, ref)
	require.ErrorIs(t, err, ErrInterrupted)
	require.Equal(t, directInterrupted, st.State)
	require.False(t, st.Active || st.CancelRequested || st.Drained)
}

func TestDirectExit_LossDuringUndo(t *testing.T) {
	clock := NewFakeClock(time.Unix(100, 0))
	a, b, ref := directPeers(t, WithMultiProcess(), WithLeaseTTL(time.Second), withSQLiteClock(clock))
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	entered := make(chan struct{}, 1)
	var undos atomic.Int32
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("a").WithAction(readyNoop()).WithCompensation(ActionFunc(func(c context.Context, _ *WorkflowData) error {
		if undos.Add(1) == 1 {
			entered <- struct{}{}
			select {
			case <-c.Done():
				return c.Err()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}))
	g.AddNode("b").DependsOn("a").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("halt") })
	w := readyWF(t, g, a).WithMultiProcessLocker("old")
	done := make(chan error, 1)
	go func() { _, err := w.executeDrive(ctx, ref); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("before undo: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	clock.Advance(time.Second)
	peer := *w
	peer.Store = b
	peer.WithMultiProcessLocker("new")
	st, err := peer.executeDrive(ctx, ref)
	require.ErrorIs(t, err, ErrRolledBack)
	require.True(t, st.Terminal && st.PredecessorUnknown)
	select {
	case err = <-done:
		require.ErrorIs(t, err, ErrFencedOut)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.EqualValues(t, 2, undos.Load())
}

// A COMMIT failure before publication must roll back the lease release
// as well as settlement. Lose the reply to the retry after it lands.
func TestDirectExit_AmbiguousSettlement(t *testing.T) {
	ctx := context.Background()
	s := mkFaultStore(t, WithMultiProcess())
	ref, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	b := readyBuilder().WithWorkflowID(preparedID)
	b.AddNode("n").WithAction(readyNoop())
	r := directPass(t, readyWF(t, b, s).WithMultiProcessLocker("worker"), ref)
	require.NoError(t, r.runPass())
	fail := &faultPlan{kind: "exec", sqlSubstr: "COMMIT", err: errFaultInjected}
	disarm := armFault(fail)
	defer disarm()
	_, err = r.finalize()
	disarm()
	require.True(t, fail.fired)
	require.ErrorIs(t, err, errDirectCommit)
	require.NoError(t, r.verifyGrant(ctx, s.db))
	lost := &faultPlan{kind: "afterExec", sqlSubstr: "COMMIT", err: errFaultInjected}
	disarm = armFault(lost)
	defer disarm()
	final, err := r.finalize()
	disarm()
	require.True(t, lost.fired)
	require.NoError(t, err)
	require.True(t, final.Terminal && !final.Active)
	require.Equal(t, directSuccess, final.Outcome)
}

func TestDirectExit_RecoverCompletedJournal(t *testing.T) {
	a, b, ref := directPeers(t)
	var calls atomic.Int32
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { calls.Add(1); return nil })
	w := readyWF(t, g, a)
	r := directPass(t, w, ref)
	require.NoError(t, r.runPass())
	_, err := b.db.Exec(`CREATE TRIGGER skip_exit BEFORE UPDATE ON direct_drives WHEN NEW.state=7 BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	_, err = r.finalize()
	require.Error(t, err)
	r.close()
	_, err = b.db.Exec("DROP TRIGGER skip_exit")
	require.NoError(t, err)
	st, err := w.executeDrive(context.Background(), ref)
	require.NoError(t, err)
	require.True(t, st.Terminal && st.PredecessorUnknown)
	require.Equal(t, directSuccess, st.Outcome)
	require.EqualValues(t, 1, calls.Load())
}

func TestDirectExit_ScopedRollbackProof(t *testing.T) {
	a, b, ref := directPeers(t)
	ctx := context.Background()
	_, err := b.requestCancel(ctx, ref, 1)
	require.NoError(t, err)
	w := directPinWorkflow(t, a, preparedID, true)
	r := directPass(t, w, ref)
	require.ErrorIs(t, r.runPass(), context.Canceled)
	require.Equal(t, readyRolledBack, r.result)
	r.rollbackProof.writer--
	_, err = r.finalize()
	require.ErrorIs(t, err, errRollbackUnproven)
	pending, err := b.driveStatus(ctx, ref)
	require.NoError(t, err)
	require.True(t, pending.Active && !pending.Drained)
}

func TestDirectExit_StaleEpoch(t *testing.T) {
	a, b, ref := directPeers(t)
	ctx := context.Background()
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("n").WithAction(readyNoop())
	w := readyWF(t, g, a)
	old := directPass(t, w, ref)
	require.NoError(t, old.runPass())
	old.unlock() // simulate loss of the process that held the SP pin
	peer := *w
	peer.Store = b
	current := directPass(t, &peer, ref)
	// Isolate epoch from nonce and journal revision. Even knowing the
	// new receipt must not make an old pin usable.
	old.nonce = current.nonce
	require.Equal(t, old.rev, current.rev)
	_, err := old.finalize()
	require.ErrorIs(t, err, ErrFencedOut)
	require.ErrorIs(t, old.save(old.data), ErrFencedOut)
	require.ErrorIs(t, old.forward(ctx), ErrFencedOut)
	// Bypass verifyGrant and exercise the SQL predicate independently.
	err = a.directImmediate(ctx, preparedID, nil, func(q directDB) error {
		return old.publishExitTx(ctx, q, current.status, directSettled, directSuccess)
	})
	require.ErrorIs(t, err, ErrCorruptData)
	require.NoError(t, current.verifyGrant(ctx, b.db))
}

// A hard halt wins first. A subsequent cancel leaves stop_trigger=2,
// so the schema CHECK for trigger 3 cannot mask a missing SQL guard.
func TestDirectExit_IntentBlocksSuccessCAS(t *testing.T) {
	a, b, ref := directPeers(t)
	ctx := context.Background()
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("n").WithActionFunc(func(context.Context, *WorkflowData) error { return ErrExecutionFailed })
	r := directPass(t, readyWF(t, g, a), ref)
	require.Error(t, r.runPass())
	require.Equal(t, readyHalted, r.result)
	st, err := b.requestCancel(ctx, ref, 7)
	require.NoError(t, err)
	require.True(t, st.CancelRequested)
	require.Equal(t, directStopHalt, st.StopTrigger)
	// Force a contradictory proposal past the coordinator. All grant,
	// revision, stop and intent comparisons still match the stored row.
	err = a.directImmediate(ctx, preparedID, nil, func(q directDB) error {
		return r.publishExitTx(ctx, q, st, directSettled, directSuccess)
	})
	require.ErrorIs(t, err, ErrCorruptData)
	final, err := r.finalize()
	require.NoError(t, err)
	require.Equal(t, directFailure, final.Outcome)
	require.True(t, final.Drained)
}

func TestDirectExit_ForeignQueueRow(t *testing.T) {
	a, _, ref := directPeers(t)
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("n").WithAction(readyNoop())
	r := directPass(t, readyWF(t, g, a), ref)
	require.NoError(t, r.runPass())
	require.Equal(t, readySucceeded, r.result)
	const insert = "INSERT INTO work_queue(workflow_id,type,enqueued_at,state,updated_at) VALUES(?,'job',1,'pending',1)"
	_, err := a.db.Exec(insert, preparedID)
	require.ErrorContains(t, err, sqlDirectBound)
	// Simulate damaged storage underneath a valid, completed journal.
	_, err = a.db.Exec("DROP TRIGGER trg_direct_work_queue_workflow_id_INSERT")
	require.NoError(t, err)
	_, err = a.db.Exec(insert, preparedID)
	require.NoError(t, err)
	_, err = r.finalize()
	require.ErrorIs(t, err, errDirectCorrupt)
	require.NoError(t, r.verifyGrant(context.Background(), a.db))
}

func TestDirectExit_PendingCannotSucceed(t *testing.T) {
	a, _, ref := directPeers(t)
	r := directPass(t, directPinWorkflow(t, a, preparedID, false), ref)
	r.data.setReserved(defDigestKey, r.auth.digest)
	r.data.SetNodeStatus("n", Pending)
	require.NoError(t, r.save(r.data))
	r.result = readySucceeded // force a false attestation before the first launch
	_, err := r.finalize()
	require.ErrorIs(t, err, errDirectCorrupt)
	require.NoError(t, r.verifyGrant(context.Background(), a.db))
}

func TestDirectRun_UndoWithoutStop(t *testing.T) {
	a, _, ref := directPeers(t)
	r := directPass(t, directPinWorkflow(t, a, preparedID, true), ref)
	require.NoError(t, r.forward(r.ctx))
	require.ErrorIs(t, r.undo(r.ctx), errDirectCorrupt)
	require.NoError(t, r.forward(r.ctx))
}
