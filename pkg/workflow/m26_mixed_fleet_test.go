package workflow

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The pre-M26 engine's lease statements, copied VERBATIM from 74d5e28 (workflow_store_sqlite_lease.go): what an older
// binary sharing the store executes. New code can't change them; only the database can refuse them.
const (
	prem26ClaimInsertSQL = `INSERT INTO leases(workflow_id, owner_id, expiry, fencing_token) VALUES (?,?,?,?)`
	prem26ReclaimSQL     = `UPDATE leases SET owner_id=?, expiry=?, fencing_token=? WHERE workflow_id=?`
	prem26RenewSQL       = `UPDATE leases SET expiry=? WHERE workflow_id=? AND fencing_token=?`
	prem26ReleaseSQL     = `DELETE FROM leases WHERE workflow_id=? AND fencing_token=?`
	// From flipTerminalFenced: the no-claim settle (NO lease check at all) and the token-guarded settle.
	prem26SettleNoClaimSQL = `UPDATE work_queue SET state=?, updated_at=? WHERE workflow_id=? AND state=?`
	prem26SettleFencedSQL  = `UPDATE work_queue SET state=?, updated_at=?
		 WHERE workflow_id=? AND state=?
		   AND EXISTS (SELECT 1 FROM leases l WHERE l.workflow_id=work_queue.workflow_id AND l.fencing_token <= ?)`
)

// A pre-M26 binary cannot claim once keys are used, so every claimed row is another engine's run. Its no-claim
// MarkDone/MarkFailed has no lease check: it would settle that live run and free its key while it still runs
// (a second same-key run could then start). After keyed use the database refuses it; before, it is unchanged.
func TestMixedFleet_PreM26SettleOfAClaimedRunRefusedOnceKeysAreUsed(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]

	_, err := s.Enqueue("plain", "job", nil)
	require.NoError(t, err)
	_, err = s.ClaimNext("new", "job")
	require.NoError(t, err)
	res, err := s.db.Exec(prem26SettleNoClaimSQL, wqFailed, 1, "plain", wqClaimed)
	require.NoError(t, err, "before any keyed use the old settle still works")
	n, _ := res.RowsAffected() //nolint:errcheck // test
	require.EqualValues(t, 1, n)

	admit(t, s, "r1", "run-1", "nightly", nil)
	it, err := s.ClaimNext("new", "job")
	require.NoError(t, err)
	require.Equal(t, "run-1", it.WorkflowID)

	_, err = s.db.Exec(prem26SettleNoClaimSQL, wqFailed, 1, "run-1", wqClaimed)
	require.ErrorContains(t, err, sqlPreM26LeaseWriterMsg, "an older binary cannot settle a live keyed run")
	_, err = s.db.Exec(prem26SettleFencedSQL, wqDone, 1, "run-1", wqClaimed, int64(it.Token))
	require.ErrorContains(t, err, sqlPreM26LeaseWriterMsg, "not even with the current token")
	joined := admit(t, s, "r2", "run-2", "nightly", nil)
	require.False(t, joined.Created, "a same-key trigger joins: the key is still held by the live run")
	require.Equal(t, wqClaimed, wqState(t, s, "run-1"), "the key is still held by the live run")

	ok, err := s.MarkDone("run-1") // the owner itself settles normally
	require.NoError(t, err)
	require.True(t, ok)
}

// Re-review blocker: a pre-M26 binary's Release DELETEd the lease, so the next claim restarted at token 1. The
// database now turns ANY lease delete into an expire that keeps the token — before keys are used, too.
func TestMixedFleet_PreM26ReleaseCannotResetTokens(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	_, err := s.Enqueue("w", "job", nil)
	require.NoError(t, err)
	it, err := s.ClaimNext("A", "job")
	require.NoError(t, err)

	_, err = s.db.Exec(prem26ReleaseSQL, "w", int64(it.Token))
	require.NoError(t, err)
	var owner string
	var tok int64
	require.NoError(t, s.db.QueryRow(`SELECT owner_id, fencing_token FROM leases WHERE workflow_id='w'`).Scan(&owner, &tok))
	require.Empty(t, owner, "the delete became an expire")
	require.Equal(t, int64(it.Token), tok, "the token survived")

	_, err = s.MarkForRetry("w", 5) // requeue so it can be claimed again
	require.NoError(t, err)
	it2, err := s.ClaimNext("B", "job")
	require.NoError(t, err)
	require.Greater(t, it2.Token, it.Token, "the next claim bumps past the released token")
}

// Re-review blockers (old poller after a stale scan; old heartbeat stopping on cancel; old Release): once the store
// uses business keys, every pre-M26 lease write is refused, so an older binary can neither claim, fire a schedule,
// renew nor checkpoint — it fails loudly instead of bypassing key exclusion. Before keys are used it keeps working.
func TestMixedFleet_PreM26LeaseWritesFencedOnceKeysAreUsed(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	exp := clk.Now().Add(time.Minute).UnixNano()

	_, err := s.db.Exec(prem26ClaimInsertSQL, "before", "old", exp, 1)
	require.NoError(t, err, "before any keyed use a pre-M26 binary still claims")
	_, err = s.db.Exec(prem26RenewSQL, exp+1, "before", 1)
	require.NoError(t, err)

	admit(t, s, "r1", "run-1", "nightly", nil) // first keyed use: declares business_key.v1

	_, err = s.db.Exec(prem26ClaimInsertSQL, "fresh", "old", exp, 1)
	require.ErrorContains(t, err, sqlPreM26LeaseWriterMsg, "an older binary cannot claim a new workflow")
	_, err = s.db.Exec(prem26ReclaimSQL, "old", exp, 2, "before")
	require.ErrorContains(t, err, sqlPreM26LeaseWriterMsg, "nor reclaim")
	_, err = s.db.Exec(prem26RenewSQL, exp+2, "before", 1)
	require.ErrorContains(t, err, sqlPreM26LeaseWriterMsg, "nor renew (or checkpoint, which renews)")
	_, err = s.db.Exec(prem26ClaimInsertSQL, scheduleLeaseKey("nightly-sched"), "old-poller", exp, 1)
	require.ErrorContains(t, err, sqlPreM26LeaseWriterMsg, "nor claim a schedule to fire it")
	_, err = s.db.Exec(prem26ReleaseSQL, "before", 1)
	require.NoError(t, err, "a release is harmless: it becomes an expire")

	// This engine's own lease writes keep working.
	it, err := s.ClaimNext("new", "job") // claims the keyed run admitted above
	require.NoError(t, err)
	require.Equal(t, "run-1", it.WorkflowID)
	require.NoError(t, s.Renew(it.WorkflowID, it.Token))
	ok, err := s.MarkDone(it.WorkflowID)
	require.NoError(t, err)
	require.True(t, ok)
}

// Re-review should-fix: SQLite identifiers are case-insensitive, so a store declaring features in ENGINE_FEATURES
// must be refused too — before its journal mode changes.
func TestEngineFeatures_TableNameIsCaseInsensitive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "case.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.Exec(`CREATE TABLE ENGINE_FEATURES (name TEXT PRIMARY KEY, enabled_at INTEGER NOT NULL)`)
	require.NoError(t, err)
	_, err = raw.Exec(`INSERT INTO ENGINE_FEATURES VALUES ('from.the.future', 1)`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	_, err = NewSQLiteStore(path, WithMultiProcess())
	require.ErrorIs(t, err, ErrStoreFeatureUnsupported)
	raw, err = sql.Open("sqlite", path)
	require.NoError(t, err)
	defer raw.Close() //nolint:errcheck // test
	var mode string
	require.NoError(t, raw.QueryRow(`PRAGMA journal_mode`).Scan(&mode))
	require.Equal(t, "delete", mode)
}

// The fence must not refuse THIS engine's own ways out of `claimed` on a keyed store (each bumps wq_rev): the
// no-claim settle of a released run, and the reclaim scan terminalizing a cancelled run whose owner died.
func TestMixedFleet_EngineSettlesStillWorkOnAKeyedStore(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	a, b := h[0], h[1]

	admit(t, a, "r1", "released", "k1", nil)
	it, err := a.ClaimNext("A", "job")
	require.NoError(t, err)
	require.NoError(t, a.Release(it.WorkflowID, it.Token)) // the owner let go: no live owner remains
	ok, err := b.MarkFailed("released")                    // b holds no claim: the no-claim settle
	require.NoError(t, err)
	require.True(t, ok)

	admit(t, a, "r2", "cancelled", "k2", nil)
	_, err = a.ClaimNext("A", "job")
	require.NoError(t, err)
	_, err = a.CancelRunning("cancelled")
	require.NoError(t, err)
	clk.Advance(time.Minute) // A died before settling it
	_, err = b.ClaimNext("B", "job")
	require.ErrorIs(t, err, ErrNoWork, "the reclaim scan terminalizes it instead of handing it out")
	require.Equal(t, wqCancelled, wqState(t, b, "cancelled"))
	require.True(t, admit(t, b, "r3", "after", "k2", nil).Created, "and the key is free again")
}

// Round-3 review: a pre-M26 DeleteSchedule("x") deletes lease "schedule:x" even when no schedule x exists. If a
// LEGACY workflow of that name (from before the prefix was reserved) owns the lease, the delete must keep it live
// rather than expire it (which let a second owner reclaim the still-running workflow at once).
func TestMixedFleet_PreM26ScheduleDeleteKeepsALegacyWorkflowsLease(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	_, err := s.db.Exec(`INSERT INTO workflows(id, updated_at) VALUES ('schedule:x', 1)`)
	require.NoError(t, err)
	exp := clk.Now().Add(time.Hour).UnixNano()
	_, err = s.db.Exec(`INSERT INTO leases(workflow_id, owner_id, expiry, fencing_token, lease_rev) VALUES ('schedule:x', 'wf-owner', ?, 3, 1)`, exp)
	require.NoError(t, err)

	_, err = s.db.Exec(`DELETE FROM leases WHERE workflow_id=?`, scheduleLeaseKey("x")) // 74d5e28 DeleteSchedule
	require.NoError(t, err)
	var owner string
	var expiry, tok int64
	require.NoError(t, s.db.QueryRow(`SELECT owner_id, expiry, fencing_token FROM leases WHERE workflow_id='schedule:x'`).Scan(&owner, &expiry, &tok))
	require.Equal(t, "wf-owner", owner)
	require.Equal(t, exp, expiry, "still live")
	require.EqualValues(t, 3, tok)

	_, err = s.db.Exec(`INSERT INTO leases(workflow_id, owner_id, expiry, fencing_token, lease_rev) VALUES ('schedule:y', 'poller', ?, 4, 1)`, exp)
	require.NoError(t, err)
	_, err = s.db.Exec(`DELETE FROM leases WHERE workflow_id=?`, scheduleLeaseKey("y")) // a real schedule lease
	require.NoError(t, err)
	require.NoError(t, s.db.QueryRow(`SELECT owner_id, fencing_token FROM leases WHERE workflow_id='schedule:y'`).Scan(&owner, &tok))
	require.Empty(t, owner, "a plain schedule lease is still expired, token kept")
	require.EqualValues(t, 4, tok)
}

// Round-3 review: re-registering a keyed schedule over an EXISTING id creates nothing (false, nil) — it must not
// record the store's first keyed use either, which would fence the older fleet out with no keyed work to protect.
func TestMixedFleet_NoOpKeyedCreateScheduleDoesNotActivateTheFence(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	_, err := s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("x", "job", time.Minute, clk.Now())))
	require.NoError(t, err)
	created, err := s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("x", "job", time.Minute, clk.Now())).WithBusinessKey("k"))
	require.NoError(t, err)
	require.False(t, created)
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM engine_features WHERE name=?`, featureBusinessKey).Scan(&n))
	require.Zero(t, n, "nothing keyed exists, so the store is not marked as using keys")
	_, err = s.db.Exec(prem26ClaimInsertSQL, "old-run", "old", clk.Now().Add(time.Minute).UnixNano(), 1)
	require.NoError(t, err, "older binaries keep working")

	created, err = s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("y", "job", time.Minute, clk.Now())).WithBusinessKey("k"))
	require.NoError(t, err)
	require.True(t, created)
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM engine_features WHERE name=?`, featureBusinessKey).Scan(&n))
	require.Equal(t, 1, n, "a created keyed schedule is the first keyed use")
}
