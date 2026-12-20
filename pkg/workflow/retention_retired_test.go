//go:build unix

package workflow

import (
	"database/sql"
	"math"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// R7b has no production deletion path. Construct the post-commit image in
// one writer. Suspend only guards which would prevent physical removal
// and restore them before the same transaction commits.
func fakeRetire(t *testing.T, s *SQLiteStore, id string) {
	t.Helper()
	ctx := t.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck // also on fatal assertion
	guards := []string{"trg_leases_delete_expires"}
	if id == preparedID {
		guards = append(guards, "trg_direct_nodes_workflow_id_DELETE", "trg_direct_data_kv_workflow_id_DELETE", "trg_direct_waits_workflow_id_DELETE", "trg_direct_workflows_id_DELETE", "trg_direct_journal_revs_workflow_id_INSERT", "trg_direct_journal_revs_workflow_id_UPDATE")
	}
	restore := suspendRetentionGuards(t, tx, guards...)
	for _, stmt := range []string{
		"DELETE FROM attempt_events WHERE workflow_id=?",
		"DELETE FROM signals WHERE workflow_id=?",
		"DELETE FROM data_kv WHERE workflow_id=?",
		"DELETE FROM waits WHERE workflow_id=?",
		"DELETE FROM nodes WHERE workflow_id=?",
		"DELETE FROM workflows WHERE id=?",
		"DELETE FROM work_queue WHERE workflow_id=?",
		"DELETE FROM leases WHERE workflow_id=?",
		"DELETE FROM member_terminals WHERE id=?",
	} {
		_, err = tx.Exec(stmt, id)
		require.NoError(t, err, stmt)
	}
	restore()
	require.NoError(t, execOneRow(ctx, tx, "fixture marker", `INSERT INTO retired_ids SELECT id,generation,coalesce((SELECT rev FROM journal_revs WHERE workflow_id=?1),0) FROM family_members WHERE id=?1`, id))
	require.NoError(t, tx.Commit())
	s.mu.Lock()
	s.forgetRetiredLocked(id)
	s.mu.Unlock()
}

func TestRetentionGuard_CacheAndEntries(t *testing.T) {
	ctx := t.Context()
	a, _ := retainedTestStore(t, WithMultiProcess(), SQLiteBatched(3))
	b := directTestStore(t, a.path, WithMultiProcess())
	id := "gone"
	w := retentionWorkflow(t, b, id)
	require.NoError(t, w.Execute(ctx))
	require.Positive(t, retainedSequence(t, b, id))
	d, err := a.Load(id)
	require.NoError(t, err)
	require.NotNil(t, a.shadow[id])
	k := deferKey{id: id, gen: 1, node: "old", used: 1}
	poll := pollKey(id, 2)
	a.bounds.note(k, time.Now())
	a.bounds.note(poll, time.Now())
	a.tokenState[id] = 2
	a.claimSeqs[id] = 80
	a.barrierGen[id] = "stale"
	a.ownRev[id] = 1
	a.ckptCount[id] = 1
	a.barrierOwed = true
	fakeRetire(t, b, id)
	require.ErrorIs(t, a.SaveDeltaCheckpoint(ChangeSet{}, d), errRetiredID)
	require.True(t, a.barrierOwed)
	require.NotContains(t, a.tokenState, id)
	require.NotContains(t, a.claimSeqs, id)
	require.NotContains(t, a.shadow, id)
	require.NotContains(t, a.shadowRev, id)
	require.NotContains(t, a.barrierGen, id)
	require.NotContains(t, a.ownRev, id)
	require.NotContains(t, a.ckptCount, id)
	for _, key := range []deferKey{k, poll} {
		_, ok := a.bounds.bound(key)
		require.False(t, ok)
	}
	_, err = a.Load(id)
	require.ErrorIs(t, err, errRetiredID)
	require.ErrorIs(t, a.Save(d), errRetiredID)
	require.ErrorIs(t, a.SaveCheckpoint(d), errRetiredID)
	require.ErrorIs(t, a.saveIfIdentity(d, 0), errRetiredID)
	require.ErrorIs(t, a.Delete(id), errRetiredID)
	sig := Signal{ID: "late", Name: "sig"}
	require.ErrorIs(t, a.DeliverSignal(id, sig), errRetiredID)
	require.ErrorIs(t, a.AckSignals(id, []string{"late"}), errRetiredID)
	_, err = a.TakeSignals(id)
	require.ErrorIs(t, err, errRetiredID)
	_, err = a.Claim(ctx, id, "owner")
	require.ErrorIs(t, err, errRetiredID)
	require.NotErrorIs(t, err, ErrFencedOut)
	require.ErrorIs(t, a.Renew(id, 2), ErrFencedOut)
	require.ErrorIs(t, a.Release(id, 2), ErrFencedOut)
	_, err = a.Enqueue(id, "job", nil)
	require.ErrorIs(t, err, errRetiredID)
	_, err = a.EnqueueForHost(id, "job", nil, "host")
	require.ErrorIs(t, err, errRetiredID)
	_, err = a.EnqueueSubWorkflow("another", "job", nil, id, "done", 1)
	require.ErrorIs(t, err, errRetiredID)
	_, err = a.EnqueueSubWorkflow(id, "job", nil, "root", "done", 1)
	require.ErrorIs(t, err, errRetiredID)
	_, err = a.ClaimSpecific("host", id)
	require.ErrorIs(t, err, errRetiredID)
	_, err = a.MarkDone(id)
	require.ErrorIs(t, err, errRetiredID)
	_, err = a.MarkForRetry(id, 3)
	require.ErrorIs(t, err, errRetiredID)
	_, err = a.CancelRunning(id)
	require.ErrorIs(t, err, errRetiredID)
	_, err = a.CancelPending(id)
	require.ErrorIs(t, err, errRetiredID)
	_, err = a.MarkFailed(id)
	require.ErrorIs(t, err, errRetiredID)
	_, err = RunSpecific(ctx, a, NewRegistry(), "host", id)
	require.ErrorIs(t, err, errRetiredID)
	require.ErrorIs(t, retainChild(ctx, a, id, "new", "manual", "n", -1), errRetiredID)
	require.ErrorIs(t, retainChild(ctx, a, "new", id, "manual", "n", -1), errRetiredID)
	var calls atomic.Int32
	g := readyBuilder().WithWorkflowID(id)
	g.AddNode("n").WithAction(ActionFunc(flaky(&calls, 0)))
	raw := readyWF(t, g, a)
	require.ErrorIs(t, raw.Execute(ctx), errRetiredID)
	require.ErrorIs(t, raw.ExecuteResumable(ctx), errRetiredID)
	require.ErrorIs(t, raw.DeliverAndResume(ctx, sig), errRetiredID)
	_, err = raw.Tick(ctx, time.Now())
	require.ErrorIs(t, err, errRetiredID)
	require.Zero(t, calls.Load())
	// Even an inherited, unowned condition used to match an absent lease.
	_, err = a.enqueueSubWorkflow("stale-child", "job", nil, "different", "done", 1, "", []fenceCond{{id: id, unowned: true}}, false, nil)
	require.ErrorIs(t, err, ErrFencedOut)
}

func TestRetentionGuard_Floor(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "floor.db")
	a := directTestStore(t, path, WithMultiProcess())
	small, err := a.Claim(ctx, "small", "a")
	require.NoError(t, err)
	for range 4 {
		token, e := a.Claim(ctx, "old", "a")
		require.NoError(t, e)
		require.NoError(t, a.Release("old", token))
	}
	require.NoError(t, a.Close())
	high, err := enableRetention(ctx, path, retentionPolicy{})
	require.NoError(t, err)
	require.EqualValues(t, 4, high)
	s := directTestStore(t, path, WithMultiProcess())
	require.NoError(t, s.Renew("small", small))
	require.NoError(t, s.Release("small", small))
	tok, err := s.Claim(ctx, "small", "b")
	require.NoError(t, err)
	require.Equal(t, small+1, tok)
	fresh, err := s.Claim(ctx, "fresh", "a")
	require.NoError(t, err)
	require.EqualValues(t, 5, fresh)
	require.NoError(t, s.Release("fresh", fresh))
	fakeRetire(t, s, "fresh")
	var floor, policyRev int64
	require.NoError(t, s.db.QueryRow("SELECT token_floor,rev FROM retention_policy").Scan(&floor, &policyRev))
	require.EqualValues(t, fresh, floor)
	require.EqualValues(t, 1, policyRev, "a sweep must not invalidate its own cursor")
	// The current token and the global floor can overflow independently.
	_, err = s.db.Exec("INSERT INTO leases(workflow_id,owner_id,expiry,fencing_token,lease_rev) VALUES('max','',0,?,1)", int64(math.MaxInt64))
	require.NoError(t, err)
	_, err = s.Claim(ctx, "max", "owner")
	require.ErrorIs(t, err, ErrCorruptData)
	ref, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	o, err := directPinWorkflow(t, s, preparedID, false).openDirectDrive(ctx, ref)
	require.NoError(t, err)
	defer o.unlock()
	require.EqualValues(t, 6, o.auth.token)
	_, err = s.db.Exec("UPDATE retention_policy SET token_floor=0,rev=rev+1")
	require.Error(t, err)
	_, err = s.db.Exec("UPDATE retention_policy SET token_floor=?,rev=rev+1", int64(math.MaxInt64))
	require.NoError(t, err)
	_, err = s.Claim(ctx, "overflow", "a")
	require.ErrorIs(t, err, ErrCorruptData)
	ref, err = s.prepareDirectDrive(ctx, directPrefix+"overflow")
	require.NoError(t, err)
	_, err = directPinWorkflow(t, s, ref.WorkflowID, false).openDirectDrive(ctx, ref)
	require.ErrorIs(t, err, ErrCorruptData)
	// A smaller live token remains valid even when fresh allocation is exhausted.
	require.NoError(t, s.Renew("small", tok))
}

func TestRetentionGuard_MixedWriter(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "mixed.db")
	a := directTestStore(t, path, WithMultiProcess())
	_, err := a.Claim(ctx, "prior", "a")
	require.NoError(t, err)
	require.NoError(t, a.Close())
	// A connection opened before cutover, with no knowledge of the feature.
	old, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer old.Close() //nolint:errcheck // test cleanup
	old.SetMaxOpenConns(1)
	insert, err := old.Prepare("INSERT INTO signals(workflow_id,sig_id,name,enqueued_at) VALUES(?,'s','done',1)")
	require.NoError(t, err)
	defer insert.Close() //nolint:errcheck // test cleanup
	_, err = enableRetention(ctx, path, retentionPolicy{})
	require.NoError(t, err)
	s := directTestStore(t, path, WithMultiProcess())
	require.NoError(t, retentionWorkflow(t, s, "gone").Execute(ctx))
	fakeRetire(t, s, "gone")
	_, err = insert.Exec("live")
	require.NoError(t, err)
	_, err = insert.Exec("gone")
	require.ErrorContains(t, err, sqlRetiredID)
	for _, stmt := range []string{
		"INSERT OR REPLACE INTO workflows(id,updated_at) VALUES('gone',1)",
		"INSERT INTO work_queue(workflow_id,type,enqueued_at,state,updated_at) VALUES('gone','job',1,'pending',1)",
		"INSERT INTO work_queue(workflow_id,type,enqueued_at,state,updated_at,parent_id,parent_signal) VALUES('child','job',1,'pending',1,'gone','done')",
		"INSERT INTO journal_revs VALUES('gone',1) ON CONFLICT DO NOTHING",
		"INSERT INTO leases(workflow_id,owner_id,expiry,fencing_token,lease_rev) VALUES('gone','a',100,3,1)",
		"INSERT INTO admission_receipts(request_id,fingerprint,workflow_id,created,committed_at) VALUES('old',x'11','live',0,1)",
	} {
		_, err = old.Exec(stmt)
		require.ErrorContains(t, err, sqlRetiredID, stmt)
	}
	for _, stmt := range []string{
		"INSERT OR REPLACE INTO leases(workflow_id,owner_id,expiry,fencing_token,lease_rev) VALUES('prior','b',100,9,1)",
		"INSERT INTO leases(workflow_id,owner_id,expiry,fencing_token,lease_rev) VALUES('late','b',100,1,1)",
		"UPDATE leases SET owner_id='hijack',lease_rev=lease_rev+1 WHERE workflow_id='prior'",
		"UPDATE leases SET fencing_token=0 WHERE workflow_id='prior'",
	} {
		_, err = old.Exec(stmt)
		require.ErrorContains(t, err, sqlBadToken, stmt)
	}
	for _, stmt := range []string{"DELETE FROM retired_ids", "UPDATE retired_ids SET id='other'", "INSERT OR REPLACE INTO retired_ids SELECT * FROM retired_ids"} {
		_, err = old.Exec(stmt)
		require.Error(t, err, stmt)
	}
}

// suspendRetentionGuards is confined to transactions constructing a
// post-retirement or post-expiry image. Restore the exact installed DDL.
func suspendRetentionGuards(t *testing.T, tx *sql.Tx, guards ...string) func() {
	t.Helper()
	var restore []string
	for _, name := range guards {
		var ddl string
		require.NoError(t, tx.QueryRow("SELECT sql FROM sqlite_schema WHERE name=?", name).Scan(&ddl))
		_, err := tx.Exec("DROP TRIGGER " + name) //nolint:gosec // test constants
		require.NoError(t, err)
		restore = append(restore, ddl)
	}
	return func() {
		for _, ddl := range restore {
			_, err := tx.Exec(ddl)
			require.NoError(t, err)
		}

	}
}

func TestRetentionGuard_LateWriters(t *testing.T) {
	ctx := t.Context()
	s, _ := retainedTestStore(t, WithMultiProcess())
	peer := directTestStore(t, s.path, WithMultiProcess())
	id := "late"
	require.NoError(t, retentionWorkflow(t, s, id).Execute(ctx))
	data, err := s.Load(id)
	require.NoError(t, err)
	_, err = s.EnqueueOrJoin(ctx, Admission{RequestID: "create", Type: "job", WorkflowID: "active", BusinessKey: "key"})
	require.NoError(t, err)
	// Inject retirement between the last successful preflight and each
	// writer. The admission path must replay first, so it has no earlier
	// in-method preflight. The SQLite trigger alone cannot evict this cache.
	require.NoError(t, s.rawEntry(ctx, id))
	fakeRetire(t, peer, id)
	s.familyPins = map[string]*familyPin{id: {}}
	_, err = s.EnqueueOrJoin(ctx, Admission{RequestID: "late", Type: "job", WorkflowID: id, BusinessKey: "key"})
	require.ErrorIs(t, err, errRetiredID)
	require.NotContains(t, s.familyPins, id)
	// Model an old managed fence after removal of its ready discriminator.
	// A later generic "not managed" failure cannot prove or latch this loss.
	f := driveFence{bound: true, queue: &queueAuthority{}}
	err = s.saveOnce(data, nil, f)
	require.ErrorIs(t, err, ErrFencedOut)
	require.True(t, f.queue.lost.Load())
}

func TestRetentionGuard_ZeroAtCutover(t *testing.T) {
	path := filepath.Join(t.TempDir(), "zero.db")
	s := directTestStore(t, path, WithMultiProcess())
	_, err := s.db.Exec("INSERT INTO leases(workflow_id,owner_id,expiry,fencing_token) VALUES('zero','',0,0)")
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, err = enableRetention(t.Context(), path, retentionPolicy{})
	require.ErrorIs(t, err, ErrCorruptData)
}
