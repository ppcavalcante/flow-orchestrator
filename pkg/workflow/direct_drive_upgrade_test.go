package workflow

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Reconstruct the immediately preceding schema, keeping a writer open across
// the upgrade. Existing raw jobs remain legal even inside the new prefix.
func TestDirectStorage_Upgrade(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "upgrade.db")
	old := directTestStore(t, path, WithMultiProcess())
	var drop string
	require.NoError(t, old.db.QueryRow(`SELECT group_concat('DROP TRIGGER ' || name || ';','') FROM sqlite_schema WHERE type='trigger' AND name GLOB 'trg_direct_*'`).Scan(&drop))
	_, err := old.db.Exec(drop + `DROP TABLE direct_pin_receipts; DROP TABLE direct_lease_steps; DROP TABLE direct_drives; DROP TABLE store_identity; DROP TABLE drive_namespace;`) //nolint:gosec // test-only schema
	require.NoError(t, err)
	const legacyID = "wf-drive-old"
	// Use the previous writer's SQL, without the new membership preflight.
	_, err = old.db.Exec(`INSERT INTO workflows(id,rolling_back,updated_at) VALUES(?,1,1)`, legacyID)
	require.NoError(t, err)
	_, err = old.db.Exec(`INSERT INTO work_queue(workflow_id,type,enqueued_at,state,updated_at,parent_id,parent_signal) VALUES
 ('wf-drive-job','run',1,'pending',1,NULL,NULL),('other','run',2,'pending',2,NULL,NULL),('child','child',3,'pending',3,'wf-drive-target','notify')`)
	require.NoError(t, err)
	spec, err := NewOneshotSchedule(preparedID, "run", time.Now().Add(time.Hour))
	require.NoError(t, err)
	_, err = old.CreateSchedule(spec)
	require.NoError(t, err)
	before, err := old.ScheduleState(ctx, preparedID)
	require.NoError(t, err)
	s := directTestStore(t, path, WithMultiProcess())
	_, err = s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	for _, id := range []string{"wf-drive-old", "wf-drive-job", "wf-drive-target"} {
		_, err = s.prepareDirectDrive(ctx, id)
		require.ErrorIs(t, err, ErrValidation, id)
	}
	loaded, err := s.Load(legacyID)
	require.NoError(t, err)
	require.True(t, loaded.IsRollingBack())
	require.NoError(t, s.Save(loaded))
	reg := NewRegistry()
	var got string
	require.NoError(t, reg.Register("run", oneNodeReadingKey("k", &got)))
	require.NoError(t, reg.Register("child", oneNodeReadingKey("k", &got)))
	for _, id := range []string{"wf-drive-job", "other", "child"} {
		ran, e := RunNext(ctx, s, reg, "worker")
		require.NoError(t, e)
		require.True(t, ran)
		var state string
		require.NoError(t, s.db.QueryRow(`SELECT state FROM work_queue WHERE workflow_id=?`, id).Scan(&state))
		require.Equal(t, "done", state, id)
	}
	mail, err := s.TakeSignals("wf-drive-target")
	require.NoError(t, err)
	require.Len(t, mail, 1)
	require.Equal(t, "notify", mail[0].Name)
	after, err := s.ScheduleState(ctx, preparedID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, err = old.db.Exec(`INSERT INTO workflows(id) VALUES(?)`, preparedID)
	require.ErrorContains(t, err, sqlDirectBound)
	delete(knownEngineFeatures, featureDirectDrive)
	t.Cleanup(func() { knownEngineFeatures[featureDirectDrive] = true })
	_, err = NewSQLiteStore(path, WithMultiProcess())
	require.ErrorIs(t, err, ErrStoreFeatureUnsupported)
}

func TestDirectStorage_AdmissionReplay(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "join.db"), WithMultiProcess())
	a := Admission{RequestID: "first", WorkflowID: "winner", Type: "job", BusinessKey: "key"}
	_, err := s.EnqueueOrJoin(ctx, a)
	require.NoError(t, err)
	a.RequestID, a.WorkflowID = "join", preparedID
	got, err := s.EnqueueOrJoin(ctx, a)
	require.NoError(t, err)
	require.Equal(t, "winner", got.WorkflowID)
	_, err = s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	got, err = s.EnqueueOrJoin(ctx, a)
	require.NoError(t, err)
	require.True(t, got.Replayed)
	require.Equal(t, "winner", got.WorkflowID)
	a.RequestID = "brand-new"
	_, err = s.EnqueueOrJoin(ctx, a)
	require.ErrorIs(t, err, errDirectDriveBound)
}

func TestDirectStorage_IntentOrder(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "order.db"))
	a := directTestPin(t, s, preparedID)
	active, err := s.driveStatus(ctx, a.ref)
	require.NoError(t, err)
	require.Equal(t, directActive, active.State)
	_, err = s.db.Exec(`UPDATE direct_drives SET state=6,stop_trigger=1`)
	require.NoError(t, err)
	st, err := s.requestCancel(ctx, a.ref, 65535)
	require.NoError(t, err)
	require.Equal(t, directStopping, st.State)
	require.EqualValues(t, 1, st.StopTrigger)
	require.EqualValues(t, 65535, st.Reason)
	require.False(t, st.Drained)
	_, err = s.db.Exec(`UPDATE direct_drives SET state=7,outcome=2,drained_epoch=epoch,active_epoch=NULL,terminal_at=1`)
	require.NoError(t, err)
	st, err = s.requestCancel(ctx, a.ref, 9)
	require.NoError(t, err)
	require.True(t, st.Drained)
	require.EqualValues(t, 65535, st.Reason)
	replay, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	require.Equal(t, a.ref, replay)
	b := directTestPin(t, s, preparedID+"b")
	_, err = s.db.Exec(`UPDATE direct_drives SET state=7,outcome=1,active_epoch=NULL,terminal_at=2 WHERE workflow_id=?`, b.ref.WorkflowID)
	require.NoError(t, err)
	st, err = s.requestCancel(ctx, b.ref, 1)
	require.NoError(t, err)
	require.True(t, st.Terminal)
	require.False(t, st.CancelRequested)
	page, err := s.listDrives(ctx, "", 2)
	require.NoError(t, err)
	require.Empty(t, page)
}

func TestDirectStorage_NoReplacement(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "identity.db"))
	a, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	b, err := s.prepareDirectDrive(ctx, preparedID+"b")
	require.NoError(t, err)
	tx, err := s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck // emergency cleanup on failure
	// This ID has no row yet, so only the unique generation would conflict.
	_, err = tx.Exec(`INSERT INTO drive_namespace VALUES('wf-drive-new',2)`)
	require.NoError(t, err)
	for _, stmt := range []string{
		`REPLACE INTO drive_namespace VALUES ('wf-drive-invoice',1)`,
		`DELETE FROM drive_namespace`,
		`UPDATE drive_namespace SET kind=1`,
		`INSERT OR REPLACE INTO store_identity VALUES(1,randomblob(16))`,
		`UPDATE store_identity SET store_id=randomblob(16)`,
		`DELETE FROM store_identity`,
		`REPLACE INTO direct_drives(workflow_id,store_id,generation,prepared_at)
 SELECT 'wf-drive-new',store_id,generation,prepared_at FROM direct_drives LIMIT 1`,
		`INSERT OR REPLACE INTO direct_drives(workflow_id,store_id,generation,prepared_at)
 SELECT workflow_id,store_id,99,prepared_at FROM direct_drives LIMIT 1`,
		`UPDATE OR REPLACE direct_drives SET workflow_id='wf-drive-invoice' WHERE workflow_id='wf-drive-invoiceb'`,
		`UPDATE OR REPLACE direct_drives SET generation=(SELECT min(generation) FROM direct_drives)`,
		`DELETE FROM direct_drives`,
		`UPDATE direct_drives SET prepared_at=0`,
		`UPDATE direct_drives SET state=7,outcome=1,terminal_at=5`,
		`UPDATE direct_drives SET state=5,stop_trigger=3,cancel_at=1,cancel_reason=65536`,
	} {
		_, err = tx.Exec(stmt)
		require.Error(t, err, stmt)
	}
	require.NoError(t, tx.Rollback())
	for _, ref := range []driveRef{a, b} {
		st, e := s.driveStatus(ctx, ref)
		require.NoError(t, e)
		require.Equal(t, ref, st.Ref)
	}
}

func TestDirectStorage_SkippedAndMissing(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "skip.db"))
	_, err := s.db.Exec(`CREATE TRIGGER skip_feature BEFORE INSERT ON engine_features WHEN NEW.name='direct_drive.v1' BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	_, err = s.prepareDirectDrive(ctx, preparedID)
	require.ErrorIs(t, err, ErrCorruptData)
	var total int
	require.NoError(t, s.db.QueryRow(`SELECT (SELECT count(*) FROM drive_namespace)+(SELECT count(*) FROM store_identity)+(SELECT count(*) FROM direct_drives)`).Scan(&total))
	require.Zero(t, total)
	_, err = s.db.Exec(`DROP TRIGGER skip_feature;
 CREATE TRIGGER skip_intent BEFORE UPDATE OF cancel_at ON direct_drives BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	ref, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	_, err = s.requestCancel(ctx, ref, 7)
	require.ErrorIs(t, err, ErrCorruptData)
	st, err := s.driveStatus(ctx, ref)
	require.NoError(t, err)
	require.False(t, st.CancelRequested)
	_, err = s.db.Exec(`DROP TRIGGER trg_direct_store_delete; DELETE FROM store_identity`)
	require.NoError(t, err)
	_, err = s.requestCancel(ctx, ref, 7)
	require.ErrorIs(t, err, ErrCorruptData)
	_, err = s.driveStatus(ctx, ref)
	require.ErrorIs(t, err, ErrCorruptData)
	page, err := s.listDrives(ctx, "", 2)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.True(t, page[0].Corrupt)
	for _, id := range []string{preparedID, preparedID + "b"} {
		_, err = s.prepareDirectDrive(ctx, id)
		require.ErrorIs(t, err, ErrCorruptData)
	}
}

func TestDirectStorage_LeaseChecks(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "steps.db"), WithMultiProcess())
	a := directTestPin(t, s, preparedID)
	for _, op := range []directLeaseOp{directRenew, directRelease} {
		stale := a
		stale.owner = "other"
		require.ErrorIs(t, s.directImmediate(ctx, preparedID, nil, func(q directDB) error { return s.directLeaseTx(ctx, q, stale, op) }), ErrFencedOut)
	}
	_, err := s.db.Exec(`CREATE TRIGGER skip_lease BEFORE UPDATE ON leases BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	require.ErrorIs(t, s.directImmediate(ctx, preparedID, nil, func(q directDB) error { return s.directLeaseTx(ctx, q, a, directRenew) }), ErrCorruptData)
	st, err := s.driveStatus(ctx, a.ref)
	require.NoError(t, err)
	require.True(t, st.LastRenewal.IsZero())
	_, err = s.db.Exec(`DROP TRIGGER skip_lease; INSERT INTO direct_lease_steps VALUES(?,1,'A',1,5,2)`, preparedID)
	require.NoError(t, err)
	_, err = s.driveStatus(ctx, a.ref)
	require.ErrorIs(t, err, ErrCorruptData)
	_, err = s.requestCancel(ctx, a.ref, 1)
	require.ErrorIs(t, err, ErrCorruptData)
}

func TestDirectStorage_Takeover(t *testing.T) {
	ctx := context.Background()
	clock := NewFakeClock(time.Unix(100, 0))
	s := directTestStore(t, filepath.Join(t.TempDir(), "takeover.db"), WithMultiProcess(), withSQLiteClock(clock), WithLeaseTTL(time.Second))
	a := directTestPin(t, s, preparedID)
	require.NoError(t, s.directImmediate(ctx, preparedID, nil, func(q directDB) error { return s.directLeaseTx(ctx, q, a, directRenew) }))
	b := a
	b.epoch, b.owner, b.token = 2, "B", 2
	takeover := func() error {
		return s.directImmediate(ctx, preparedID, nil, func(q directDB) error {
			if e := execOneRow(ctx, q, "take over", `UPDATE direct_drives SET epoch=2,active_epoch=2,
 active_owner='B',active_token=2,predecessor_unknown=1,last_renewal=NULL,renewal_epoch=NULL,renewal_token=NULL
 WHERE workflow_id=? AND active_epoch=1`, preparedID); e != nil {
				return e
			}
			return s.directLeaseTx(ctx, q, b, directAcquire)
		})
	}
	require.ErrorIs(t, takeover(), ErrClaimLost)
	st, err := s.driveStatus(ctx, a.ref)
	require.NoError(t, err)
	require.EqualValues(t, 1, st.Epoch)
	require.False(t, st.LastRenewal.IsZero())
	clock.Advance(time.Second)
	require.NoError(t, takeover())
	st, err = s.driveStatus(ctx, a.ref)
	require.NoError(t, err)
	require.Equal(t, a.ref, st.Ref)
	require.EqualValues(t, 2, st.Epoch)
	require.True(t, st.PredecessorUnknown)
	require.True(t, st.LastRenewal.IsZero())
	require.ErrorIs(t, s.directImmediate(ctx, preparedID, nil, func(q directDB) error { return s.directLeaseTx(ctx, q, a, directRelease) }), ErrFencedOut)
	w := directWrite{op: directFull, data: NewWorkflowData(preparedID)}
	require.ErrorIs(t, s.writeDirect(ctx, a, w), ErrFencedOut)
	require.NoError(t, s.writeDirect(ctx, b, w))
}
