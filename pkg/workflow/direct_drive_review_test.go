package workflow

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDirectStorage_NoLeakedAuthorization(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "swallowed.db")
	old := directTestStore(t, path, WithMultiProcess())
	s := directTestStore(t, path, WithMultiProcess())
	a := directTestPin(t, s, preparedID)
	_, err := s.db.Exec(`CREATE TRIGGER reject_node BEFORE INSERT ON nodes BEGIN SELECT RAISE(ABORT,'boom'); END;
 CREATE TRIGGER reject_lease BEFORE UPDATE ON leases BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	d := NewWorkflowData(preparedID)
	d.SetNodeStatus("step", Pending)
	for _, op := range []string{"journal", "lease"} {
		var inner error
		err = s.directImmediate(ctx, preparedID, nil, func(q directDB) error {
			if op == "journal" {
				inner = s.writeDirectTx(ctx, q, a, directWrite{op: directFull, data: d})
			} else {
				inner = s.directLeaseTx(ctx, q, a, directRenew)
			}
			return nil // deliberate fault in the caller
		})
		require.Error(t, inner, op)
		require.ErrorIs(t, err, ErrCorruptData, op)
		_, err = s.driveStatus(ctx, a.ref)
		require.NoError(t, err)
	}
	_, err = s.db.Exec(`DROP TRIGGER reject_node; DROP TRIGGER reject_lease`)
	require.NoError(t, err)
	_, err = old.db.Exec(`INSERT INTO nodes(workflow_id,node_name,status) VALUES (?,'forged','completed')`, preparedID)
	require.ErrorContains(t, err, sqlDirectBound)
	rev, err := readDirectRevision(ctx, s.db, preparedID)
	require.NoError(t, err)
	require.Zero(t, rev)
}

func TestDirectStorage_LazyGuards(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "lazy.db")
	s := directTestStore(t, path)
	count := func(want int) {
		t.Helper()
		var n int
		require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE type='trigger' AND name GLOB 'trg_direct_*' AND tbl_name NOT IN ('drive_namespace','direct_drives','store_identity','direct_lease_steps')`).Scan(&n))
		require.Equal(t, want, n)
	}
	count(0)
	// CREATE IF NOT EXISTS alone would accept a bogus trigger.
	_, err := s.db.Exec(`CREATE TRIGGER trg_direct_nodes_workflow_id_INSERT BEFORE INSERT ON nodes BEGIN SELECT 1; END`)
	require.NoError(t, err)
	_, err = s.prepareDirectDrive(ctx, preparedID)
	require.ErrorIs(t, err, ErrCorruptData)
	count(1)
	_, err = s.db.Exec(`DROP TRIGGER trg_direct_nodes_workflow_id_INSERT;
 CREATE TRIGGER skip_direct BEFORE INSERT ON direct_drives BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	_, err = s.prepareDirectDrive(ctx, preparedID)
	require.ErrorIs(t, err, ErrCorruptData)
	count(0)
	_, err = s.db.Exec(`DROP TRIGGER skip_direct`)
	require.NoError(t, err)
	_, err = s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	count(len(directGuards()))
	_, err = s.db.Exec(`DROP TRIGGER trg_direct_nodes_workflow_id_INSERT`)
	require.NoError(t, err)
	directTestStore(t, path)
	count(len(directGuards()))
}

type hiddenDirectStore struct{ WorkflowStore }

func TestDirectStorage_RefusedBeforeReservation(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "preflight.db"))
	b := NewWorkflowBuilder().WithStore(s).WithWorkflowID(preparedID)
	called := false
	b.AddNode("n").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { called = true; return nil }))
	w, err := FromBuilder(b)
	require.NoError(t, err)
	require.ErrorIs(t, w.ExecuteResumable(ctx), ErrValidation)
	_, err = w.RepairDeferred(ctx)
	require.ErrorIs(t, err, ErrValidation)
	w.Store = hiddenDirectStore{s}
	require.ErrorIs(t, w.Execute(ctx), ErrValidation)
	require.False(t, called)
	w.Store = s
	w.dag = nil
	require.ErrorIs(t, w.Execute(ctx), ErrWorkflowNoDAG)
	ref, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	require.Equal(t, preparedID, ref.WorkflowID)
}

func TestDirectStorage_DiscoveryPastCorruption(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "page.db"))
	first := directTestPin(t, s, "wf-drive-a")
	next, err := s.prepareDirectDrive(ctx, "wf-drive-b")
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE direct_drives SET w_open=1,w_rev=1,w_op=1,w_journal_rev=0 WHERE workflow_id=?`, first.ref.WorkflowID)
	require.NoError(t, err)
	page, err := s.listDrives(ctx, "", 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.True(t, page[0].Corrupt)
	require.Equal(t, driveRef{WorkflowID: first.ref.WorkflowID}, page[0].Ref)
	page, err = s.listDrives(ctx, page[0].Ref.WorkflowID, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, next, page[0].Ref)
	require.False(t, page[0].Corrupt)
}

func TestDirectStorage_RaceClassification(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "race.db"))
	a := directTestPin(t, s, preparedID)
	d := NewWorkflowData(preparedID)
	for range 2 {
		for _, err := range []error{s.save(d, nil, driveFence{}), s.saveIncremental(d, driveFence{}), s.saveDeltaBound(ChangeSet{}, d, driveFence{})} {
			require.ErrorIs(t, err, errDirectDriveBound)
			require.NotErrorIs(t, err, ErrIO)
		}
		if rev, e := readDirectRevision(ctx, s.db, preparedID); e == nil && rev.writer == 0 {
			require.NoError(t, s.writeDirect(ctx, a, directWrite{op: directFull, data: d}))
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := s.Claim(cancelled, preparedID, "owner")
	require.ErrorIs(t, err, context.Canceled)
	_, err = s.RequestAttemptResolution(cancelled, preparedID, "a", 1, ResolveFailed, "key")
	require.ErrorIs(t, err, context.Canceled)
}

func TestDirectStorage_GuardsInsideOpen(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "inside.db"))
	a := directTestPin(t, s, preparedID)
	d := NewWorkflowData(preparedID)
	d.SetNodeStatus("one", Pending)
	require.NoError(t, s.writeDirect(ctx, a, directWrite{op: directFull, data: d}))
	_, err := s.db.ExecContext(ctx, `INSERT INTO nodes(workflow_id,node_name,status) VALUES ('other-src','two','pending')`)
	require.NoError(t, err)
	for _, query := range []string{
		`UPDATE journal_revs SET rev=rev+2 WHERE workflow_id=?`,
		`UPDATE nodes SET workflow_id='other' WHERE workflow_id=?`,
		`UPDATE nodes SET workflow_id=? WHERE workflow_id='other-src'`, // a rekey INTO the open journal
	} {
		var refusal error
		err := s.directImmediate(ctx, preparedID, nil, func(q directDB) error {
			if e := s.openDirectWriter(ctx, q, a, directFull, directRevision{1, 1}); e != nil {
				return e
			}
			_, refusal = q.ExecContext(ctx, query, preparedID)
			return sql.ErrTxDone // deliberately roll back the probe even if accepted
		})
		require.ErrorIs(t, err, sql.ErrTxDone)
		require.ErrorContains(t, refusal, sqlDirectBound, query)
	}
}

func TestDirectStorage_OpenNeedsBothGrants(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "split.db"), WithMultiProcess())
	a := directTestPin(t, s, preparedID)
	_, err := s.db.Exec("DROP TRIGGER trg_direct_update")
	require.NoError(t, err)
	// A split pin and lease must be rejected by the opening UPDATE itself.
	for _, set := range []string{"active_owner='B'", "active_token=2"} {
		var refusal error
		err = s.directImmediate(ctx, preparedID, nil, func(q directDB) error {
			if _, e := q.ExecContext(ctx, "UPDATE direct_drives SET "+set); e != nil {
				return e
			} //nolint:gosec // test constants
			refusal = s.openDirectWriter(ctx, q, a, directFull, directRevision{})
			return sql.ErrTxDone
		})
		require.ErrorIs(t, err, sql.ErrTxDone)
		require.ErrorIs(t, refusal, ErrFencedOut, set)
	}
}

func TestDirectStorage_CloseAndPostCheck(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "close.db"))
	a := directTestPin(t, s, preparedID)
	d := NewWorkflowData(preparedID)
	require.NoError(t, s.writeDirect(ctx, a, directWrite{op: directFull, data: d}))
	w := directWrite{op: directFull, data: d, before: directRevision{1, 1}}
	// Isolate the close predicate from the parallel SQL trigger check.
	_, err := s.db.Exec(`DROP TRIGGER trg_direct_writer;
 CREATE TRIGGER skip_bump BEFORE UPDATE ON journal_revs BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	err = s.writeDirect(ctx, a, w)
	require.ErrorIs(t, err, ErrCorruptData)
	require.ErrorContains(t, err, "close direct writer")
	// Now make the exact post-image wrong only *after* a successful close.
	_, err = s.db.Exec(`DROP TRIGGER skip_bump;
 DROP TRIGGER trg_direct_journal_revs_workflow_id_UPDATE;
 CREATE TRIGGER undo_bump AFTER UPDATE OF w_open ON direct_drives WHEN NEW.w_open=0
 BEGIN UPDATE journal_revs SET rev=rev-1 WHERE workflow_id=NEW.workflow_id; END`)
	require.NoError(t, err)
	err = s.writeDirect(ctx, a, w)
	require.True(t, errors.Is(err, errDirectCorrupt), "%v", err)
	rev, err := readDirectRevision(ctx, s.db, preparedID)
	require.NoError(t, err)
	require.Equal(t, w.before, rev)
}
