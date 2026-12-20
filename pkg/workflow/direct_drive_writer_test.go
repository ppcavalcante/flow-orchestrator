package workflow

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Storage fixtures stage a pin with SQL. Production pinning and admission
// are deliberately outside R5b-1.
func directTestPin(t *testing.T, s *SQLiteStore, id string) directAuthority {
	t.Helper()
	ctx := context.Background()
	ref, err := s.prepareDirectDrive(ctx, id)
	require.NoError(t, err)
	a := directAuthority{ref: ref, epoch: 1, digest: "graph"}
	if s.dur.mp {
		a.owner = "A"
		a.token = 1
	}
	err = s.directImmediate(ctx, id, nil, func(q directDB) error {
		if e := execOneRow(ctx, q, "pin", `UPDATE direct_drives SET epoch=1,active_epoch=1,mode=?,state=2,
    active_owner=NULLIF(?,''),active_token=NULLIF(?,0),def_digest=? WHERE workflow_id=?`,
			1+boolToInt(s.dur.mp), a.owner, a.token, []byte(a.digest), id); e != nil {
			return e
		}
		if s.dur.mp {
			return s.directLeaseTx(ctx, q, a, directAcquire)
		}
		return nil
	})
	require.NoError(t, err)
	return a
}

func TestDirectStorage_WriteAndAcknowledge(t *testing.T) {
	ctx := context.Background()
	for _, mp := range []bool{false, true} {
		opts := []SQLiteOption{WithSQLiteDurability(SQLiteBatched(3))}
		if mp {
			opts = append(opts, WithMultiProcess())
		}
		s := directTestStore(t, filepath.Join(t.TempDir(), "write.db"), opts...)
		a := directTestPin(t, s, preparedID)
		d := NewWorkflowData(preparedID)
		d.SetNodeStatus("step", Waiting)
		d.SetWait("step", 100)
		d.Set("value", "one")
		w := directWrite{op: directFull, data: d}
		require.NoError(t, s.writeDirect(ctx, a, w))
		require.ErrorIs(t, s.writeDirect(ctx, a, w), ErrJournalChanged)
		w.before = directRevision{1, 1}
		d.Set("value", "two")
		require.NoError(t, s.writeDirect(ctx, a, w))
		w.before = directRevision{2, 2}
		w.op = directDelta
		w.delta = ChangeSet{Nodes: []string{"step"}, WaitKeys: []string{"step"}}
		d.SetNodeStatus("step", Completed)
		d.ClearWait("step")
		require.NoError(t, s.writeDirect(ctx, a, w))
		got, err := s.Load(preparedID)
		require.NoError(t, err)
		value, _ := got.Get("value")
		require.Equal(t, "two", value)
		_, ok := got.GetWait("step")
		require.False(t, ok)
		status, _ := got.GetNodeStatus("step")
		require.Equal(t, Completed, status)
		require.NoError(t, s.DeliverSignal(preparedID, Signal{ID: "x", Name: "go"}))
		require.NoError(t, s.writeDirect(ctx, a, directWrite{op: directAck, before: directRevision{3, 3}, ack: []string{"x"}}))
		mail, err := s.TakeSignals(preparedID)
		require.NoError(t, err)
		require.Empty(t, mail)
		rev, err := readDirectRevision(ctx, s.db, preparedID)
		require.NoError(t, err)
		require.Equal(t, directRevision{4, 3}, rev)
		require.NoError(t, s.writeDirect(ctx, a, directWrite{op: directIncremental, before: rev, data: d}))
		rev, err = readDirectRevision(ctx, s.db, preparedID)
		require.NoError(t, err)
		require.Equal(t, directRevision{5, 4}, rev)
		_, err = s.requestCancel(ctx, a.ref, 11)
		require.NoError(t, err)
		w = directWrite{op: directFull, before: rev, data: d}
		stale := a
		stale.epoch++
		require.ErrorIs(t, s.writeDirect(ctx, stale, w), ErrFencedOut)
		stale = a
		stale.digest = "other"
		require.ErrorIs(t, s.writeDirect(ctx, stale, w), ErrFencedOut)
		require.ErrorIs(t, s.writeDirect(ctx, a, w), errDirectStopped)
		w.drain = true
		require.NoError(t, s.writeDirect(ctx, a, w), "intent still permits a drain checkpoint")
	}
}

func TestDirectStorage_SkippedWritesRollback(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "rollback.db"))
	a := directTestPin(t, s, preparedID)
	d := NewWorkflowData(preparedID)
	d.Set("keep", true)
	require.NoError(t, s.writeDirect(ctx, a, directWrite{op: directFull, data: d}))
	for _, stage := range []string{"UPDATE ON direct_drives WHEN NEW.w_open=1", "UPDATE ON workflows", "UPDATE ON journal_revs",
		"DELETE ON data_kv", "INSERT ON data_kv", "UPDATE ON direct_drives WHEN OLD.w_open=1"} {
		_, err := s.db.Exec("CREATE TRIGGER skip_write BEFORE " + stage + " BEGIN SELECT RAISE(IGNORE); END") //nolint:gosec // test constants
		require.NoError(t, err)
		err = s.writeDirect(ctx, a, directWrite{op: directFull, before: directRevision{1, 1}, data: d})
		require.Error(t, err, stage)
		r, err := readDirectRevision(ctx, s.db, preparedID)
		require.NoError(t, err)
		require.Equal(t, directRevision{1, 1}, r)
		_, err = s.db.Exec("DROP TRIGGER skip_write")
		require.NoError(t, err)
	}
}

func TestDirectStorage_RejectOldWriters(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	old := directTestStore(t, path, WithMultiProcess())
	s := directTestStore(t, path, WithMultiProcess())
	a := directTestPin(t, s, preparedID)
	d := NewWorkflowData(preparedID)
	d.SetNodeStatus("one", Pending)
	d.Set("k", "v")
	d.SetWait("w", 1)
	require.NoError(t, s.writeDirect(ctx, a, directWrite{op: directFull, data: d}))
	require.NoError(t, s.DeliverSignal(preparedID, Signal{Name: "in", ID: "one"}))
	_, err := old.db.Exec(`INSERT INTO nodes(workflow_id,node_name,status) VALUES('outside','n','pending')`)
	require.NoError(t, err)
	for _, stmt := range []string{
		`UPDATE leases SET expiry=8,lease_rev=lease_rev+1 WHERE workflow_id=?`,
		`UPDATE leases SET owner_id='',expiry=0,lease_rev=lease_rev+1 WHERE workflow_id=?`,
		`DELETE FROM leases WHERE workflow_id=?`,
		`INSERT OR REPLACE INTO leases(workflow_id,owner_id,expiry,fencing_token,lease_rev) VALUES(?,'B',1,2,2)`,
		`UPDATE workflows SET updated_at=9 WHERE id=?`,
		`INSERT OR REPLACE INTO workflows(id) VALUES(?)`,
		`DELETE FROM workflows WHERE id=?`,
		`UPDATE journal_revs SET rev=rev+1 WHERE workflow_id=?`,
		`UPDATE nodes SET workflow_id=? WHERE workflow_id='outside'`,
		`UPDATE nodes SET workflow_id='other' WHERE workflow_id=?`,
		`DELETE FROM nodes WHERE workflow_id=?`,
		`DELETE FROM data_kv WHERE workflow_id=?`,
		`DELETE FROM waits WHERE workflow_id=?`,
		`DELETE FROM signals WHERE workflow_id=?`,
		`INSERT INTO work_queue(workflow_id,type,enqueued_at,state,updated_at) VALUES(?,'job',1,'pending',1)`,
		`INSERT INTO work_queue(workflow_id,type,enqueued_at,state,updated_at,parent_id) VALUES('child','job',1,'pending',1,?)`,
		`INSERT INTO attempt_runs(workflow_id,generation,queued,digest,active,committed_rev,bound_at) VALUES(?,1,0,'d',1,0,1)`,
		`INSERT INTO admission_receipts VALUES('ad',X'00',?,1,1)`,
	} {
		_, err = old.db.Exec(stmt, preparedID)
		require.ErrorContains(t, err, sqlDirectBound, stmt)
	}
	require.NoError(t, s.directImmediate(ctx, preparedID, nil, func(q directDB) error { return s.directLeaseTx(ctx, q, a, directRenew) }))
	st, err := s.driveStatus(ctx, a.ref)
	require.NoError(t, err)
	require.False(t, st.LastRenewal.IsZero())
	require.NoError(t, s.directImmediate(ctx, preparedID, nil, func(q directDB) error {
		if e := s.directLeaseTx(ctx, q, a, directRelease); e != nil {
			return e
		}
		return execOneRow(ctx, q, "park", `UPDATE direct_drives SET state=3,active_epoch=NULL,active_owner=NULL,active_token=NULL,
   last_renewal=NULL,renewal_token=NULL,renewal_epoch=NULL WHERE workflow_id=?`, preparedID)
	}))
	st, err = s.driveStatus(ctx, a.ref)
	require.NoError(t, err)
	require.True(t, st.LastRenewal.IsZero())
	require.ErrorIs(t, s.writeDirect(ctx, a, directWrite{op: directFull, data: d}), ErrFencedOut)
	var owner string
	var token int64
	require.NoError(t, s.db.QueryRow(`SELECT owner_id,fencing_token FROM leases WHERE workflow_id=?`, preparedID).Scan(&owner, &token))
	require.Empty(t, owner)
	require.EqualValues(t, 1, token)
}

func TestDirectStorage_GapAndOperation(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "gap.db"))
	a := directTestPin(t, s, preparedID)
	for _, stmt := range []string{
		`UPDATE direct_drives SET w_rev=w_rev+1`,
		`UPDATE direct_drives SET w_open=0`,
		`UPDATE direct_drives SET w_open=1,w_op=1,w_journal_rev=0`,
		`UPDATE direct_drives SET w_rev=w_rev+1,w_open=1,w_op=1,w_journal_rev=2`,
		`UPDATE direct_drives SET w_rev=w_rev+1,w_open=1,w_op=1,w_journal_rev=0,cancel_at=1,cancel_reason=3,stop_trigger=3,state=5`,
	} {
		_, err := s.db.Exec(stmt)
		require.Error(t, err, stmt)
	}
	// Deliberately commit an orphan authorization, outside the engine runner.
	_, err := s.db.Exec(`UPDATE direct_drives SET w_rev=w_rev+1,w_open=1,w_op=3,w_journal_rev=0`)
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO workflows(id) VALUES(?)`, preparedID)
	require.ErrorContains(t, err, sqlDirectBound)
	_, err = s.db.Exec(`UPDATE direct_drives SET w_rev=w_rev+1,w_open=1,w_op=3,w_journal_rev=0`)
	require.Error(t, err)
	_, err = s.driveStatus(ctx, a.ref)
	require.ErrorIs(t, err, ErrCorruptData)
	_, err = s.requestCancel(ctx, a.ref, 42)
	require.ErrorIs(t, err, ErrCorruptData)
	_, err = s.prepareDirectDrive(ctx, preparedID)
	require.ErrorIs(t, err, ErrCorruptData)
	require.ErrorIs(t, s.writeDirect(ctx, a, directWrite{op: directFull, data: NewWorkflowData(preparedID)}), ErrCorruptData)
}
