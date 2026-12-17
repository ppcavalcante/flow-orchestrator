package workflow

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func reviewLedgerDeferred(t *testing.T, s *SQLiteStore) *ledgerSnapshot {
	t.Helper()
	snap := lwBound(t, s)
	snap.data.SetNodeStatus("a", Pending)
	require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, snap.data, driveFence{}, lwWrite(snap, lwReserve(snap))))
	snap = lwSnap(t, s)
	op := lwClose(snap, AttemptRetrying, AttemptStateDeferred)
	op.delay = int64(time.Second)
	snap.data.SetNodeStatus("a", Waiting)
	snap.data.SetWait("a", op.at+op.delay)
	require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}, WaitKeys: []string{"a"}}, snap.data, driveFence{}, lwWrite(snap, op)))
	return lwSnap(t, s)
}

func TestReviewR4b1_SkippedEvent(t *testing.T) {
	for _, closeEvent := range []bool{false, true} {
		name := "started"
		if closeEvent {
			name = "succeeded"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := ledgerStore(t)
			snap := lwBound(t, s)
			snap.data.SetNodeStatus("a", Pending)
			op := lwReserve(snap)
			if closeEvent {
				require.NoError(t, s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, snap.data, driveFence{}, lwWrite(snap, op)))
				snap = lwSnap(t, s)
				op = lwClose(snap, AttemptSucceeded, AttemptStateSucceeded)
				snap.data.SetNodeStatus("a", Completed)
			}
			before := lwEvents(t, s)
			_, err := s.db.Exec("CREATE TRIGGER skip_event BEFORE INSERT ON attempt_events BEGIN SELECT RAISE(IGNORE); END")
			require.NoError(t, err)
			err = s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, snap.data, driveFence{}, lwWrite(snap, op))
			sum, e := s.AttemptSummary(context.Background(), "wf", "a")
			require.NoError(t, e)
			require.ErrorIs(t, err, ErrCorruptData, "summary=%+v events=%v", sum, lwEvents(t, s))
			require.Equal(t, snap.rev, lwAtRest(t, s))
			require.Equal(t, before, lwEvents(t, s))
		})
	}
}

func TestReviewR4b1_SiblingDropsWait(t *testing.T) {
	for _, path := range []string{"full", "delta"} {
		t.Run(path, func(t *testing.T) {
			s, _ := ledgerStore(t)
			snap := reviewLedgerDeferred(t, s)
			snap.data.ClearWait("a")
			snap.data.SetNodeStatus("b", Completed)
			var err error
			if path == "full" {
				err = s.saveLedger(snap.data, driveFence{}, lwWrite(snap))
			} else {
				err = s.saveDeltaLedger(ChangeSet{Nodes: []string{"b"}, WaitKeys: []string{"a"}}, snap.data, driveFence{}, lwWrite(snap))
			}
			_, e := s.readLedgerSnapshot("wf", lwDigest, lwNodes)
			require.ErrorIs(t, err, ErrCorruptData, "next snapshot: %v", e)
			require.NoError(t, e)
			require.Equal(t, snap.rev, lwAtRest(t, s))
		})
	}
}

func TestReviewR4b1_EmptyOpsChangeNode(t *testing.T) {
	s, _ := ledgerStore(t)
	snap := lwBound(t, s)
	snap.data.SetNodeStatus("a", Completed)
	w := lwWrite(snap)
	w.retire = true
	err := s.saveLedger(snap.data, driveFence{}, w)
	require.ErrorIs(t, err, ErrCorruptData)
	require.Equal(t, snap.rev, lwAtRest(t, s))
}

func TestReviewR4b1_MPRequiresToken(t *testing.T) {
	ctx := context.Background()
	s, path := ledgerStore(t, WithMultiProcess())
	owner, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err)
	t.Cleanup(func() { owner.Close() }) //nolint:errcheck,gosec // test cleanup
	token, err := owner.Claim(ctx, "wf", "owner")
	require.NoError(t, err)
	t.Run("bind", func(t *testing.T) {
		_, err := s.bindLedgerRun(driveFence{}, "wf", 0, lwDigest, lwNodes)
		require.Error(t, err, "a different handle holds the lease")
	})
	rev, err := owner.journalRevision("wf")
	require.NoError(t, err)
	_, err = owner.bindLedgerRun(claimedFence("wf", token, nil), "wf", rev, lwDigest, lwNodes)
	require.NoError(t, err)
	for _, path := range []string{"delta", "full"} {
		t.Run(path, func(t *testing.T) {
			snap := lwSnap(t, s)
			snap.data.SetNodeStatus("sibling", Completed)
			var err error
			if path == "full" {
				err = s.saveLedger(snap.data, driveFence{}, lwWrite(snap))
			} else {
				err = s.saveDeltaLedger(ChangeSet{Nodes: []string{"sibling"}}, snap.data, driveFence{}, lwWrite(snap))
			}
			require.Error(t, err, "a read-only snapshot from a different handle cannot authorize a write")
			require.Equal(t, snap.rev, lwAtRest(t, s))
		})
	}
}

func TestReviewR4b1_UnownedMP(t *testing.T) {
	s, _ := ledgerStore(t, WithMultiProcess())
	f, err := s.bindDrive("wf", nil)
	require.NoError(t, err)
	_, err = s.bindLedgerRun(f, "wf", 0, lwDigest, lwNodes)
	require.Error(t, err)
}

func TestReviewR4b1_StaleToken(t *testing.T) {
	s, _ := ledgerStore(t, WithMultiProcess())
	token, err := s.Claim(context.Background(), "wf", "owner")
	require.NoError(t, err)
	f := claimedFence("wf", token, nil)
	require.NoError(t, s.Release("wf", token))
	_, err = s.bindLedgerRun(f, "wf", 0, lwDigest, lwNodes)
	require.ErrorIs(t, err, ErrFencedOut)
}

func TestReviewR4b1_ReservationEventFields(t *testing.T) {
	s, _ := ledgerStore(t)
	snap := lwBound(t, s)
	snap.data.SetNodeStatus("a", Pending)
	op := lwReserve(snap)
	op.code = MaxPublicAttemptCode + 1
	op.elapsed = -1
	err := s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, snap.data, driveFence{}, lwWrite(snap, op))
	_, readerErr := s.AttemptEvents(context.Background(), "wf", "a", 0, 10)
	require.ErrorIs(t, err, ErrCorruptData, "event reader: %v", readerErr)
	require.NoError(t, readerErr)
}

func TestReviewR4b1_DeferredEquation(t *testing.T) {
	s, _ := ledgerStore(t)
	reviewLedgerDeferred(t, s)
	require.NoError(t, ledgerWrite(s, "wf", func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE node_attempts SET delay=delay+1 WHERE workflow_id='wf'")
		return err
	}))
	_, err := s.readLedgerSnapshot("wf", lwDigest, lwNodes)
	require.ErrorIs(t, err, ErrCorruptData)
}

func TestReviewR4b1_LostRevision(t *testing.T) {
	s, _ := ledgerStore(t)
	lwBound(t, s)
	_, err := s.db.Exec("DELETE FROM journal_revs WHERE workflow_id='wf'")
	require.NoError(t, err)
	_, err = s.readLedgerSnapshot("wf", lwDigest, lwNodes)
	require.ErrorIs(t, err, ErrCorruptData)
}

func TestReviewR4b1_BindUncertain(t *testing.T) {
	s := mkFaultStore(t, SQLiteBatched(3))
	require.NoError(t, s.Save(NewWorkflowData("wf")))
	_, err := s.Load("wf")
	require.NoError(t, err)
	rev, err := s.journalRevision("wf")
	require.NoError(t, err)
	disarm := armFault(&faultPlan{kind: "commit", err: errFaultInjected})
	defer disarm()
	_, err = s.bindLedgerRun(driveFence{}, "wf", rev, lwDigest, lwNodes)
	disarm()
	require.ErrorIs(t, err, ErrIO)
	_, _, cached := s.cachedShadowLocked("wf")
	require.False(t, cached, "invalidate the baseline on commit errors")
}

func TestReviewR4b1_FullCleanupAccounted(t *testing.T) {
	s, _ := ledgerStore(t, SQLiteBatched(3))
	snap := lwBound(t, s)
	snap.data.SetNodeStatus("a", Pending)
	w := lwWrite(snap, lwReserve(snap))
	fullTxRestoreHook = func(context.Context, *sql.Conn) error { return errors.New("restore error") }
	defer func() { fullTxRestoreHook = nil }()
	err := s.saveLedger(snap.data, driveFence{}, w)
	require.ErrorIs(t, err, errFullTxCleanup)
	require.Equal(t, snap.rev+1, w.committedRev)
	_, rev, cached := s.cachedShadowLocked("wf")
	require.True(t, cached)
	require.Equal(t, w.committedRev, rev)
	require.Equal(t, rev, s.ownRev["wf"])
	require.Equal(t, []AttemptKind{AttemptStarted}, lwEvents(t, s))
}

func TestReviewR4b1_BindMissingRevision(t *testing.T) {
	s, _ := ledgerStore(t)
	lwBound(t, s)
	_, err := s.db.Exec("DELETE FROM journal_revs WHERE workflow_id='wf'")
	require.NoError(t, err)
	_, err = s.bindLedgerRun(driveFence{}, "wf", 0, lwDigest, lwNodes)
	require.ErrorIs(t, err, ErrCorruptData)
}

func TestReviewR4b1_MissingDigest(t *testing.T) {
	s, _ := ledgerStore(t)
	snap := lwBound(t, s)
	err := s.saveLedger(NewWorkflowData("wf"), driveFence{}, lwWrite(snap))
	require.ErrorIs(t, err, ErrCorruptData)
	require.Equal(t, snap.rev, lwAtRest(t, s))
}

func TestReviewR4b1_SkippedDelete(t *testing.T) {
	for _, path := range []string{"full", "delta"} {
		t.Run(path, func(t *testing.T) {
			s, _ := ledgerStore(t)
			snap := lwBound(t, s)
			snap.data.Set("obsolete", "value")
			changed := ChangeSet{DataKeys: []string{"obsolete"}}
			require.NoError(t, s.saveDeltaLedger(changed, snap.data, driveFence{}, lwWrite(snap)))
			snap = lwSnap(t, s)
			require.True(t, snap.data.Delete("obsolete"))
			_, err := s.db.Exec("CREATE TRIGGER skip_data BEFORE DELETE ON data_kv WHEN OLD.key='obsolete' BEGIN SELECT RAISE(IGNORE); END")
			require.NoError(t, err)
			if path == "full" {
				err = s.saveLedger(snap.data, driveFence{}, lwWrite(snap))
			} else {
				err = s.saveDeltaLedger(changed, snap.data, driveFence{}, lwWrite(snap))
			}
			require.ErrorIs(t, err, ErrCorruptData)
			require.Equal(t, snap.rev, lwAtRest(t, s))
		})
	}
}

func TestReviewR4b1_DeferredNoAttempt(t *testing.T) {
	// A valid in-gap write may not decrease used. Check the decoder directly.
	_, ok := decodeAttemptRow(2, 0, 0, int64(AttemptStateDeferred), lwAt, 2)
	require.False(t, ok)
}

func TestReviewR4b1_SingleUsePreflight(t *testing.T) {
	s, _ := ledgerStore(t)
	snap := lwBound(t, s)
	w := lwWrite(snap)
	w.expectRev++
	require.ErrorIs(t, s.saveDeltaLedger(ChangeSet{}, snap.data, driveFence{}, w), ErrJournalChanged)
	require.NoError(t, s.saveLedger(snap.data, driveFence{}, lwWrite(snap)))
	require.Error(t, s.saveDeltaLedger(ChangeSet{}, snap.data, driveFence{}, w), "failed attemptWrite became usable after the journal moved")
}

func TestReviewR4b1_OutputOnFailed(t *testing.T) {
	s, _ := ledgerStore(t)
	snap := lwBound(t, s)
	snap.data.SetNodeStatus("a", Pending)
	require.NoError(t, s.saveLedger(snap.data, driveFence{}, lwWrite(snap, lwReserve(snap))))
	snap = lwSnap(t, s)
	snap.data.SetNodeStatus("a", Failed)
	snap.data.SetOutput("a", "discard")
	require.ErrorIs(t, s.saveLedger(snap.data, driveFence{}, lwWrite(snap, lwClose(snap, AttemptFailed, AttemptStateFailed))), ErrCorruptData)
}
