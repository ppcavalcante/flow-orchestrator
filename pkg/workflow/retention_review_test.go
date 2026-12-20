//go:build unix

package workflow

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPrune_Reattest(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	require.NoError(t, retentionWorkflow(t, s, "old").Execute(ctx))
	retired := 0
	for day := 0; day < 5; day++ {
		c.advance(23 * time.Hour)
		require.NoError(t, s.confirmClock(ctx, c.wall.Now())) // e.g. a daily restart/attestation
		c.advance(2 * time.Hour)
		p, err := s.pruneFamilies(ctx, c.opts(), nil)
		require.NoError(t, err)
		retired += p.Retired
	}
	require.Equal(t, 1, retired)
}

func TestPrune_ForeignCannotSuspend(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	require.NoError(t, retentionWorkflow(t, s, "x").Execute(ctx))
	c.advance(25 * time.Hour)
	var orig []byte
	require.NoError(t, s.db.QueryRow("SELECT process FROM retention_clock").Scan(&orig))
	_, err := s.db.Exec("UPDATE retention_clock SET process=randomblob(16)") // == another process's view
	require.NoError(t, err)
	_, err = s.pruneFamilies(ctx, c.opts(), nil)
	require.ErrorIs(t, err, errRetentionClock)
	require.Zero(t, pruneCount(t, s, "SELECT suspended FROM retention_clock"))
	_, err = s.db.Exec("UPDATE retention_clock SET process=?", orig) // back in the anchored process
	require.NoError(t, err)
	p, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Retired)
}

// Simulate a worker which cannot use the maintenance process's anchor.
func foreignPublication(t *testing.T, s *SQLiteStore, id string) {
	t.Helper()
	var orig []byte
	require.NoError(t, s.db.QueryRow("SELECT process FROM retention_clock").Scan(&orig))
	_, err := s.db.Exec("UPDATE retention_clock SET process=randomblob(16)")
	require.NoError(t, err)
	require.NoError(t, retentionWorkflow(t, s, id).Execute(t.Context()))
	require.Negative(t, pruneCount(t, s, "SELECT clock_epoch FROM family_terminals WHERE root=?", id))
	_, err = s.db.Exec("UPDATE retention_clock SET process=?", orig)
	require.NoError(t, err)
}

func TestPrune_ForeignUndated(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	foreignPublication(t, s, "f")
	c.advance(25 * time.Hour)
	o := c.opts()
	o.DryRun = true
	// A snapshot rollback hides attempted UPDATEs from data_version.
	// Abort on the statement itself so a dry run must avoid issuing it.
	_, err := s.db.Exec(`CREATE TRIGGER forbid_sighting BEFORE UPDATE OF sighted_at ON family_terminals
 BEGIN SELECT RAISE(ABORT,'unexpected dry-run sighting'); END`)
	require.NoError(t, err)
	estimate, err := s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Zero(t, estimate.Retired)
	require.Zero(t, pruneCount(t, s, "SELECT sighted_at FROM family_terminals"))
	_, err = s.db.Exec("DROP TRIGGER forbid_sighting")
	require.NoError(t, err)
	c.advance(25 * time.Hour)
	sighting := c.wall.Now()
	p, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, estimate, p)
	require.Equal(t, 3, p.Rows)
	require.Equal(t, sighting.UnixNano(), pruneCount(t, s, "SELECT sighted_at FROM family_terminals"))
	require.Equal(t, sighting.Add(retentionFloor).UnixNano(), pruneCount(t, s, "SELECT retain_until FROM retention_families"))
	c.advance(retentionFloor - time.Nanosecond)
	p, err = s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Zero(t, p.Retired)
	c.advance(time.Nanosecond)
	p, err = s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Retired)
}

func TestPrune_ForeignWorkerProgress(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	// First keep the anchor stable, then simulate daily restarts.
	for _, cron := range []bool{false, true} {
		id := "stable"
		if cron {
			id = "cron"
		}
		foreignPublication(t, s, id)
		total := 0
		for day := 0; day < 10; day++ {
			c.advance(24 * time.Hour)
			if cron {
				require.NoError(t, s.confirmClock(ctx, c.wall.Now()))
				c.advance(10 * time.Minute)
			}
			p, err := s.pruneFamilies(ctx, c.opts(), nil)
			require.NoError(t, err)
			require.Empty(t, p.Corrupt)
			total += p.Retired
			if day == 0 {
				require.Zero(t, total)
			} else {
				require.Equal(t, 1, total, id)
			}
		}
	}
	foreignPublication(t, s, "history")
	sighting := c.wall.Now()
	for _, day := range []int{0, 15, 30, 31} {
		c.advance(sighting.Add(time.Duration(day) * 24 * time.Hour).Sub(c.wall.Now()))
		require.NoError(t, s.confirmClock(ctx, c.wall.Now()))
		o := c.opts()
		o.FinishedBefore = c.wall.Now().Add(-30 * 24 * time.Hour)
		p, err := s.pruneFamilies(ctx, o, nil)
		require.NoError(t, err)
		if day <= 30 {
			require.Zero(t, p.Retired)
			require.Equal(t, sighting.UnixNano(), pruneCount(t, s, "SELECT sighted_at FROM family_terminals"))
		} else {
			require.Equal(t, 1, p.Retired)
		}
	}
}

func TestPrune_LiveReference(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	require.NoError(t, retentionWorkflow(t, s, "owned").Execute(ctx))
	pin, err := s.pinFamily(ctx, "reader", 0)
	require.NoError(t, err)
	_, err = s.db.Exec("UPDATE family_members SET pin_source='owned' WHERE id='reader'")
	require.NoError(t, err)
	c.advance(25 * time.Hour)
	p, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Examined)
	require.Zero(t, p.Retired)
	require.Empty(t, p.Corrupt)
	require.Empty(t, p.Oversized)
	_, err = s.db.Exec("UPDATE family_members SET pin_source='reader' WHERE id='reader'")
	require.NoError(t, err)
	require.NoError(t, pin.finish(ctx, func() {}))
	p, err = s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Retired)
}

// Read data_version twice on one pinned observer connection, independent
// of the store being measured. A pooled total_changes can switch connections.
func pruneVersion(t *testing.T, s *SQLiteStore) func() int64 {
	t.Helper()
	ctx := t.Context()
	peer := directTestStore(t, s.path)
	conn, err := peer.db.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	return func() int64 {
		t.Helper()
		var v int64
		require.NoError(t, conn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&v))
		return v
	}
}

func TestPrune_DryRunReadOnly(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t, WithMultiProcess())
	for _, id := range []string{"a", "b"} {
		require.NoError(t, retentionWorkflow(t, s, id).Execute(ctx))
	}
	c.advance(25 * time.Hour)
	version := pruneVersion(t, s)
	before := version()
	o := c.opts()
	o.DryRun = true
	p, err := s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Equal(t, 2, p.Retired)
	require.Equal(t, before, version(), "dry run committed a write")
	o.DryRun = false
	p, err = s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Equal(t, 2, p.Retired)
	require.NotEqual(t, before, version())
	require.EqualValues(t, 2, pruneCount(t, s, "SELECT count(*) FROM journal_revs"))
}

// A lease acquired on a terminal member after publication must block retirement.
func TestPrune_LeaseAfterTerminal(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t, WithMultiProcess())
	require.NoError(t, retentionWorkflow(t, s, "l").Execute(ctx))
	c.advance(25 * time.Hour)
	tok, err := s.Claim(ctx, "l", "someone")
	require.NoError(t, err)
	require.Positive(t, tok)
	p, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Zero(t, p.Retired)
	require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM leases WHERE workflow_id='l'"))
}

func TestPrune_FutureUndated(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	const jump = 100 * 365 * 24 * time.Hour
	c.wall.Advance(jump)
	require.NoError(t, retentionWorkflow(t, s, "future").Execute(ctx))
	require.Negative(t, pruneCount(t, s, "SELECT clock_epoch FROM family_terminals"))
	require.EqualValues(t, 1, pruneCount(t, s, "SELECT retain_until IS NULL FROM retention_families"))
	c.wall.Advance(-jump)
	require.NoError(t, s.confirmClock(ctx, c.wall.Now()))
	o := c.opts()
	o.ReplayWindow = 48 * time.Hour
	p, err := s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Zero(t, p.Retired)
	require.Equal(t, c.wall.Now().Add(o.ReplayWindow).UnixNano(), pruneCount(t, s, "SELECT retain_until FROM retention_families"))
	c.advance(47 * time.Hour)
	p, err = s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Zero(t, p.Retired)
	c.advance(time.Hour)
	p, err = s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Retired)
}

func TestPrune_EffectCount(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	for _, id := range []string{"bad", "ok"} {
		require.NoError(t, retentionWorkflow(t, s, id).Execute(ctx))
	}
	c.advance(retentionFloor)
	_, err := s.db.Exec(`CREATE TABLE unexpected(n INTEGER);
	CREATE TRIGGER inject AFTER DELETE ON nodes WHEN OLD.workflow_id='bad'
	BEGIN INSERT INTO unexpected VALUES(1); END`)
	require.NoError(t, err)
	p, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, []string{"bad"}, p.Corrupt)
	require.Equal(t, 2, p.Examined)
	require.Equal(t, 1, p.Retired)
	require.Zero(t, pruneCount(t, s, "SELECT count(*) FROM unexpected"))
	require.Positive(t, retainedSequence(t, s, "bad"))
	require.Zero(t, retainedSequence(t, s, "ok"))
	require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM nodes WHERE workflow_id='bad'"))
	_, err = s.db.Exec("DROP TRIGGER inject")
	require.NoError(t, err)
	retry, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, retry.Retired)
	require.Equal(t, retry.Rows, p.Rows)
}

func TestPrune_Remaining(t *testing.T) {
	ctx := t.Context()
	s, _ := sweepFixture(t)
	require.NoError(t, retentionWorkflow(t, s, "payload").Execute(ctx))
	// Simulate a plan that missed a table entirely. There is no DELETE
	// for any zero-count table, so neither changes check can see the omission.
	m := memberPlan{id: "payload"}
	require.ErrorIs(t, m.remove(ctx, s.db), ErrCorruptData)
}

func TestPrune_SkipCorrupt(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	for _, id := range []string{"stamp", "window", "overflow", "gen", "missing", "ok"} {
		require.NoError(t, retentionWorkflow(t, s, id).Execute(ctx))
	}
	_, err := s.db.Exec(`UPDATE family_terminals SET clock_epoch=100 WHERE root='stamp';
	UPDATE family_terminals SET promised_ns=1 WHERE root='window';
	UPDATE retention_families SET promised_ns=9223372036854775807 WHERE root='overflow';
	UPDATE family_terminals SET generation=x'00' WHERE root='gen';
	UPDATE family_terminals SET generation=randomblob(16) WHERE root='missing'`)
	require.NoError(t, err)
	c.advance(retentionFloor)
	o := c.opts()
	o.MaxFamilies = 5
	page, err := s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"stamp", "window", "overflow", "gen", "missing"}, page.Corrupt)
	require.Zero(t, page.Rows)
	require.NotNil(t, page.Next)
	page, err = s.pruneFamilies(ctx, o, page.Next)
	require.NoError(t, err)
	require.Equal(t, 1, page.Retired)
	require.Nil(t, page.Next)
}

func TestPrune_SkipUnsafeExpiry(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t, WithMultiProcess())
	for _, id := range []string{"broken", "ok"} {
		_, err := s.EnqueueOrJoin(ctx, Admission{RequestID: id, WorkflowID: id, Type: "job", BusinessKey: id})
		require.NoError(t, err)
		_, err = s.ClaimNext("host")
		require.NoError(t, err)
		done, err := s.MarkDone(id)
		require.NoError(t, err)
		require.True(t, done)
	}
	c.advance(retentionFloor)
	page, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 2, page.Retired)
	_, err = s.db.Exec("UPDATE retention_expiry SET generation=randomblob(16) WHERE id='broken'")
	require.NoError(t, err)
	page, err = s.expireReceipts(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, []string{"broken"}, page.Corrupt)
	require.Equal(t, 2, page.Examined)
	require.Equal(t, 2, page.Expired)
	require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM retention_expiry WHERE id='broken'"))
}

// An ordinary open of a retention database must stay read-only, including
// the case where the prepared-drive guards use retention-scoped deletes.
func TestDirectSchema_RetentionOpenBehindWriter(t *testing.T) {
	s, _ := sweepFixture(t, WithMultiProcess())
	for _, mode := range []string{"activated", "prepared"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			if mode == "prepared" {
				_, err := s.PrepareDrive(ctx, directPrefix+"installed")
				require.NoError(t, err)
			}
			// Keep the writer until the peer has opened. A
			// queued open would exhaust busy_timeout instead of passing.
			tx, err := s.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer tx.Rollback() //nolint:errcheck // release the test writer
			_, err = tx.ExecContext(ctx, "UPDATE retention_clock SET high=high WHERE singleton=1")
			require.NoError(t, err)
			peer, err := NewSQLiteStore(s.path, WithMultiProcess())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, peer.Close()) })
			require.True(t, peer.retention)
			require.Zero(t, pruneCount(t, peer, "SELECT total_changes()"))
			require.EqualValues(t, 1, pruneCount(t, peer, "SELECT count(*) FROM retention_clock WHERE epoch=1 AND length(cursor_key)=32"))
		})
	}
}

// M26 R5: saga debt on a proven member is a live obligation. The in-writer
// recheck skips the family quietly; it is neither retired nor corrupt.
func TestPrune_SagaDebtIsIneligible(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	require.NoError(t, retentionWorkflow(t, s, "owed").Execute(ctx))
	// Plant debt under a standing proof. The invalidation trigger would
	// otherwise drop the proof, and the journal rev must stay as proven.
	tx, err := s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	restore := suspendRetentionGuards(t, tx, "trg_retention_invalidate_workflows_UPDATE", "trg_workflows_rev_update")
	_, err = tx.Exec("UPDATE workflows SET saga_debt=1 WHERE id='owed'")
	require.NoError(t, err)
	restore()
	require.NoError(t, tx.Commit())
	require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM member_terminals WHERE id='owed'"))
	c.advance(retentionFloor)
	p, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Examined)
	require.Zero(t, p.Retired)
	require.Empty(t, p.Corrupt)
	require.Empty(t, p.Oversized)
	require.Nil(t, p.Next)
	_, err = s.db.Exec("UPDATE workflows SET saga_debt=0 WHERE id='owed'")
	require.NoError(t, err)
	require.Zero(t, pruneCount(t, s, "SELECT count(*) FROM member_terminals WHERE id='owed'"))
}
