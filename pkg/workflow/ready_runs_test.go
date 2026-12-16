package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R3d-2a: the storage guards of queued ready runs.

// readyRunFixture is two handles on one mp store and a queued run "rw" claimed by the first (owner A) and bound as a
// managed ready run under that claim.
func readyRunFixture(t *testing.T, clk *FakeClock, capability int) (a, b *SQLiteStore, c claimRef) {
	t.Helper()
	h := openSharedLeaseStores(t, 2, clk)
	a, b = h[0], h[1]
	_, err := a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	_, err = a.ClaimSpecific("A", "rw")
	require.NoError(t, err)
	c = a.handleClaim("rw")
	require.NotZero(t, c.seq)
	require.NoError(t, bindReady(a, "rw", c, capability))
	return a, b, c
}

func bindReady(s *SQLiteStore, id string, c claimRef, capability int) error {
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	if err := bindReadyRunClaimed(context.Background(), tx, id, c, capability); err != nil {
		_ = tx.Rollback() //nolint:errcheck // the bind error is the result
		return err
	}
	return tx.Commit()
}

func rawExec(s *SQLiteStore, q string, args ...any) error {
	_, err := s.db.ExecContext(context.Background(), q, args...)
	return err
}

// queueSnapshot is every queue-side value a writer could change for id.
type queueSnapshot struct {
	State, LeaseOwner                                string
	Attempts, ClaimRev, ReadyRev, LeaseRev, Token    int64
	LeaseReadyRev, Receipts, OpenReceipts, Parked    int64
	CancelSet, ReadyRuns, Journal, Signals, Features int64
	Executed, LeaseExpiry, Compensable, Halted       int64
	ParentSignals, JournalRev                        int64
}

func snapshotQueue(t *testing.T, s *SQLiteStore, id string) queueSnapshot {
	t.Helper()
	var q queueSnapshot
	require.NoError(t, s.db.QueryRowContext(context.Background(), `SELECT
		(SELECT state FROM work_queue WHERE workflow_id = ?1), COALESCE((SELECT owner_id FROM leases WHERE workflow_id = ?1), ''),
		(SELECT attempts FROM work_queue WHERE workflow_id = ?1), (SELECT claim_rev FROM work_queue WHERE workflow_id = ?1),
		(SELECT ready_rev FROM work_queue WHERE workflow_id = ?1), COALESCE((SELECT lease_rev FROM leases WHERE workflow_id = ?1), 0),
		COALESCE((SELECT fencing_token FROM leases WHERE workflow_id = ?1), 0), COALESCE((SELECT ready_rev FROM leases WHERE workflow_id = ?1), 0),
		(SELECT COUNT(*) FROM dispatch_receipts WHERE workflow_id = ?1),
		(SELECT COUNT(*) FROM dispatch_receipts WHERE workflow_id = ?1 AND disposition = 0),
		(SELECT COUNT(*) FROM work_queue WHERE workflow_id = ?1 AND parked IS NOT NULL),
		(SELECT COUNT(*) FROM work_queue WHERE workflow_id = ?1 AND cancel_requested IS NOT NULL),
		(SELECT COUNT(*) FROM ready_runs WHERE workflow_id = ?1), (SELECT COUNT(*) FROM workflows WHERE id = ?1),
		(SELECT COUNT(*) FROM signals WHERE workflow_id = ?1), (SELECT COUNT(*) FROM engine_features WHERE name = ?2),
		(SELECT COUNT(*) FROM dispatch_receipts WHERE workflow_id = ?1 AND executed = 1),
		COALESCE((SELECT expiry FROM leases WHERE workflow_id = ?1), 0),
		COALESCE((SELECT compensable FROM ready_runs WHERE workflow_id = ?1), 0), COALESCE((SELECT halted FROM ready_runs WHERE workflow_id = ?1), 0),
		(SELECT COUNT(*) FROM signals WHERE workflow_id = (SELECT parent_id FROM work_queue WHERE workflow_id = ?1)),
		COALESCE((SELECT rev FROM journal_revs WHERE workflow_id = ?1), 0)`,
		id, featureReadyQueue).Scan(&q.State, &q.LeaseOwner, &q.Attempts, &q.ClaimRev, &q.ReadyRev, &q.LeaseRev, &q.Token,
		&q.LeaseReadyRev, &q.Receipts, &q.OpenReceipts, &q.Parked, &q.CancelSet, &q.ReadyRuns, &q.Journal, &q.Signals, &q.Features,
		&q.Executed, &q.LeaseExpiry, &q.Compensable, &q.Halted, &q.ParentSignals, &q.JournalRev))
	return q
}

func receiptOf(t *testing.T, s *SQLiteStore, c claimRef) Disposition {
	t.Helper()
	var d int
	require.NoError(t, s.db.QueryRowContext(context.Background(), `SELECT disposition FROM dispatch_receipts WHERE claim_seq = ?`, int64(c.seq)).Scan(&d)) //nolint:gosec // test
	return Disposition(d)                                                                                                                                  //nolint:gosec // a stored enum
}

func journalRevOf(t *testing.T, s *SQLiteStore, id string) int64 {
	t.Helper()
	rev, err := readJournalRev(context.Background(), s.db, id)
	require.NoError(t, err)
	return rev
}

func requireManaged(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, ErrReadyRunManaged)
	require.ErrorIs(t, err, ErrValidation)
}

// The precedence table of a managed run's settlement (the R3d-2 design review's table, row by row).
func TestReadyRuns_DecideTable(t *testing.T) {
	j := readyFacts{hasJournal: true}
	with := func(f readyFacts, mut func(*readyFacts)) readyFacts { mut(&f); return f }
	failRB := with(j, func(f *readyFacts) { f.halted, f.rollingBack, f.trigger = true, true, TriggerFailure })
	cancelRB := with(j, func(f *readyFacts) {
		f.cancelRequested, f.rollingBack, f.trigger, f.compensable = true, true, TriggerCanceled, true
	})
	halted := with(j, func(f *readyFacts) { f.halted = true })
	cancel := with(readyFacts{}, func(f *readyFacts) { f.cancelRequested = true })
	comp := with(j, func(f *readyFacts) { f.compensable = true })
	spent := func(f readyFacts) readyFacts { f.attempts = 3; return f }

	type row struct {
		name   string
		f      readyFacts
		o      readyOutcome
		proven bool
		want   Disposition
		err    error
	}
	rows := []row{
		// No halt, rollback or cancel: the outcome decides; compensable work is never abandoned.
		{"success", j, readySucceeded, false, DispositionDone, nil},
		{"compensable success", comp, readySucceeded, false, DispositionDone, nil},
		{"park", j, readyParked, false, DispositionParked, nil},
		{"retry", j, readyRetry, false, DispositionRequeued, nil},
		{"retry spent, nothing owed", spent(j), readyRetry, false, DispositionFailed, nil},
		{"retry spent, compensable", spent(comp), readyRetry, false, DispositionUnknown, errSettleBlocked},
		{"shutdown", j, readyShutdown, false, DispositionLeftClaimed, nil},
		{"pre-action failure", readyFacts{}, readyPoison, false, DispositionFailed, nil},
		{"poison, compensable", comp, readyPoison, false, DispositionUnknown, errSettleBlocked},
		{"cancelled without intent", j, readyCancelled, false, DispositionUnknown, ErrCorruptData},
		{"halt not recorded", j, readyHalted, false, DispositionUnknown, ErrCorruptData},
		{"success without a journal", readyFacts{}, readySucceeded, false, DispositionUnknown, ErrCorruptData},
		{"fallback", comp, readyFallback, false, DispositionLeftClaimed, nil},
		// A requested cancellation takes over every outcome but its own.
		{"cancel beats success", with(cancel, func(f *readyFacts) { f.hasJournal = true }), readySucceeded, false, DispositionUnknown, errSettleRedirectCancel},
		{"cancel beats park", with(cancel, func(f *readyFacts) { f.hasJournal = true }), readyParked, false, DispositionUnknown, errSettleRedirectCancel},
		{"cancel beats retry", cancel, readyRetry, false, DispositionUnknown, errSettleRedirectCancel},
		{"cancel beats shutdown", cancel, readyShutdown, false, DispositionUnknown, errSettleRedirectCancel},
		{"cancel beats poison", cancel, readyPoison, false, DispositionUnknown, errSettleRedirectCancel},
		{"validated cancellation", cancel, readyCancelled, false, DispositionCancelled, nil},
		{"cancellation with compensable work needs the marker", with(comp, func(f *readyFacts) { f.cancelRequested = true }), readyCancelled, false, DispositionUnknown, errSettleRedirectCancel},
		{"cancel fallback", cancel, readyFallback, false, DispositionLeftClaimed, nil},
		// A committed hard halt (no rollback: a non-saga) is final, even after a late cancel.
		{"halt", halted, readyHalted, false, DispositionFailed, nil},
		{"halt beats late cancel", with(halted, func(f *readyFacts) { f.cancelRequested = true }), readyHalted, false, DispositionFailed, nil},
		{"halt on reclaim (poison)", halted, readyPoison, false, DispositionFailed, nil},
		{"halt on reclaim (cancelled)", with(halted, func(f *readyFacts) { f.cancelRequested = true }), readyCancelled, false, DispositionFailed, nil},
		{"halt, shutdown", halted, readyShutdown, false, DispositionLeftClaimed, nil},
		{"halt, success", halted, readySucceeded, false, DispositionUnknown, ErrCorruptData},
		// A rollback in progress keeps its trigger and settles only with proof.
		{"failure rollback proven", failRB, readyRolledBack, true, DispositionFailed, nil},
		{"failure rollback proven, late cancel", with(failRB, func(f *readyFacts) { f.cancelRequested = true }), readyRolledBack, true, DispositionFailed, nil},
		{"failure rollback, zero completions, proven", failRB, readyRolledBack, true, DispositionFailed, nil},
		{"failure rollback unproven", failRB, readyRolledBack, false, DispositionUnknown, errSettleBlocked},
		{"failure rollback, factory failure on reclaim", failRB, readyPoison, false, DispositionUnknown, errSettleBlocked},
		{"failure rollback, shutdown", failRB, readyShutdown, false, DispositionLeftClaimed, nil},
		{"failure rollback, retry", failRB, readyRetry, false, DispositionRequeued, nil},
		{"failure rollback, retry spent", spent(failRB), readyRetry, false, DispositionUnknown, errSettleBlocked},
		{"failure rollback, success", failRB, readySucceeded, false, DispositionUnknown, ErrCorruptData},
		{"cancel rollback proven", cancelRB, readyRolledBack, true, DispositionCancelled, nil},
		{"cancel rollback unproven", cancelRB, readyRolledBack, false, DispositionUnknown, errSettleBlocked},
		{"cancel rollback, park", cancelRB, readyParked, false, DispositionUnknown, ErrCorruptData},
		// Inconsistent durable state is refused, never settled.
		{"cancel rollback after a halt", with(cancelRB, func(f *readyFacts) { f.halted = true }), readyRolledBack, true, DispositionUnknown, ErrCorruptData},
		{"failure rollback without a halt", with(failRB, func(f *readyFacts) { f.halted = false }), readyRolledBack, true, DispositionUnknown, ErrCorruptData},
		{"halted compensable without a marker", with(comp, func(f *readyFacts) { f.halted = true }), readyHalted, false, DispositionUnknown, ErrCorruptData},
		{"trigger without rollback", with(j, func(f *readyFacts) { f.trigger = TriggerFailure }), readySucceeded, false, DispositionUnknown, ErrCorruptData},
		{"deadline rollback", with(failRB, func(f *readyFacts) { f.trigger = TriggerDeadlineExceeded }), readyRolledBack, true, DispositionUnknown, ErrCorruptData},
		{"facts without a journal", readyFacts{compensable: true}, readyPoison, false, DispositionUnknown, ErrCorruptData},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			got, err := decideReady(r.f, r.o, r.proven, 3)
			if r.err != nil {
				require.ErrorIs(t, err, r.err)
				assert.Equal(t, DispositionUnknown, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, r.want, got)
		})
	}
}

// An older writer — an already-open connection that knows nothing of ready runs — cannot claim, reclaim, settle,
// park, cancel, release, refresh, delete or drop a managed run: every one of its statements aborts, and nothing it
// touched (state, attempts, receipts, lease, parent signals) changes. The same statements still work on an unmanaged
// row.
func TestReadyRuns_OlderWriterIsRefused(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	a, old, _ := readyRunFixture(t, clk, readyCapQueue) // old: a connection already open on the same store
	_, err := a.Enqueue("plain", "job", nil)
	require.NoError(t, err)
	_, err = a.ClaimSpecific("A", "plain")
	require.NoError(t, err)
	require.NoError(t, rawExec(a, `INSERT INTO workflows(id) VALUES ('rw')`)) // a journal anchor (an older full save may insert one)
	before := snapshotQueue(t, old, "rw")
	now := time.Now().UnixNano()
	older := []struct {
		name string
		q    string
		args []any
	}{
		{"reclaim (attempts only)", `UPDATE work_queue SET attempts=attempts+1, parked=NULL, updated_at=? WHERE workflow_id=? AND state='claimed'`, []any{now, "rw"}},
		{"reclaim (pre-park binary)", `UPDATE work_queue SET attempts=attempts+1, updated_at=? WHERE workflow_id=? AND state='claimed'`, []any{now, "rw"}},
		{"reclaim (claim_rev)", `UPDATE work_queue SET attempts=attempts+1, parked=NULL, updated_at=?, claim_rev=claim_rev+1 WHERE workflow_id=? AND state='claimed'`, []any{now, "rw"}},
		{"cancel shortcut", `UPDATE work_queue SET state='cancelled', updated_at=?, wq_rev=wq_rev+1 WHERE workflow_id=? AND state='claimed'`, []any{now, "rw"}},
		{"unfenced MarkFailed", `UPDATE work_queue SET state='failed', updated_at=?, wq_rev=wq_rev+1 WHERE workflow_id=? AND state='claimed'`, []any{now, "rw"}},
		{"park", `UPDATE work_queue SET attempts=0, parked=?, updated_at=? WHERE workflow_id=? AND state='claimed'`, []any{now, now, "rw"}},
		{"lease takeover", `UPDATE leases SET owner_id='old', expiry=?, fencing_token=fencing_token+1, lease_rev=lease_rev+1 WHERE workflow_id=?`, []any{now, "rw"}},
		{"same-owner refresh", `UPDATE leases SET expiry=?, lease_rev=lease_rev+1 WHERE workflow_id=?`, []any{now, "rw"}},
		{"release", `UPDATE leases SET owner_id='', expiry=0, lease_rev=lease_rev+1 WHERE workflow_id=?`, []any{"rw"}},
		{"lease delete", `DELETE FROM leases WHERE workflow_id=?`, []any{"rw"}},
		{"queue delete", `DELETE FROM work_queue WHERE workflow_id=?`, []any{"rw"}},
		{"journal delete", `DELETE FROM workflows WHERE id=?`, []any{"rw"}},
		{"ready_rev rewind", `UPDATE work_queue SET ready_rev=ready_rev+2 WHERE workflow_id=?`, []any{"rw"}},
		{"drop the binding", `DELETE FROM ready_runs WHERE workflow_id=?`, []any{"rw"}},
		{"clear a fact", `UPDATE ready_runs SET capability=2 WHERE workflow_id=?`, []any{"rw"}},
	}
	for _, o := range older {
		t.Run(o.name, func(t *testing.T) {
			require.ErrorContains(t, rawExec(old, o.q, o.args...), sqlReadyRunManagedMsg)
			assert.Equal(t, before, snapshotQueue(t, old, "rw"))
		})
	}

	// A whole older claim transaction (lease first, then the queue flip, then the parent signal) is rolled back.
	tx, err := old.db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(context.Background(), `UPDATE leases SET owner_id='old', expiry=?, fencing_token=fencing_token+1, lease_rev=lease_rev+1 WHERE workflow_id=?`, now, "rw")
	require.ErrorContains(t, err, sqlReadyRunManagedMsg)
	require.NoError(t, tx.Rollback())
	assert.Equal(t, before, snapshotQueue(t, old, "rw"))

	// A claim transaction whose lease write got through (here a writer that does bump the discriminator) but whose
	// queue write is refused rolls back whole: the lease, the superseded receipt and the parent's mailbox are unchanged.
	tx, err = old.db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(context.Background(), `UPDATE leases SET owner_id='old', expiry=?, fencing_token=fencing_token+1, lease_rev=lease_rev+1,
		ready_rev=ready_rev+1 WHERE workflow_id=?`, now, "rw")
	require.NoError(t, err)
	_, err = tx.ExecContext(context.Background(), `UPDATE work_queue SET attempts=attempts+1, parked=NULL, updated_at=? WHERE workflow_id=? AND state='claimed'`, now, "rw")
	require.ErrorContains(t, err, sqlReadyRunManagedMsg)
	require.NoError(t, tx.Rollback())
	assert.Equal(t, before, snapshotQueue(t, old, "rw"))

	// The same older statements still work on an unmanaged row.
	require.NoError(t, rawExec(old, `UPDATE work_queue SET attempts=attempts+1, parked=NULL, updated_at=? WHERE workflow_id=? AND state='claimed'`, now, "plain"))
	require.NoError(t, rawExec(old, `UPDATE leases SET expiry=?, lease_rev=lease_rev+1 WHERE workflow_id=?`, now, "plain"))
	require.NoError(t, rawExec(old, `UPDATE work_queue SET state='failed', updated_at=?, wq_rev=wq_rev+1 WHERE workflow_id=? AND state='claimed'`, now, "plain"))
}

// Every public writer of this binary refuses a managed run with ErrReadyRunManaged, before writing anything; only
// CancelRunning (intent) and reads stay available.
func TestReadyRuns_PublicWritersRefuse(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Unix(1000, 0))
	a, b, c := readyRunFixture(t, clk, readyCapQueue)
	require.NoError(t, rawExec(a, `INSERT INTO signals(workflow_id, sig_id, name, payload, enqueued_at) VALUES ('rw', 's', 'n', '', 1)`))
	before := snapshotQueue(t, a, "rw")

	for name, call := range map[string]func() error{
		"MarkDone (claim holder)": func() error { _, err := a.MarkDone("rw"); return err },
		"MarkDone (no claim)":     func() error { _, err := b.MarkDone("rw"); return err },
		"MarkFailed":              func() error { _, err := a.MarkFailed("rw"); return err },
		"MarkForRetry":            func() error { _, err := a.MarkForRetry("rw", 5); return err },
		"MarkForRetry (no claim)": func() error { _, err := b.MarkForRetry("rw", 5); return err },
		"Renew (stale token)":     func() error { return b.Renew("rw", c.token+7) },
		"Release (stale token)":   func() error { return b.Release("rw", c.token+7) },
		"CancelPending":           func() error { _, err := b.CancelPending("rw"); return err },
		"Claim (other owner)":     func() error { _, err := b.Claim(ctx, "rw", "B"); return err },
		"Claim (same owner)":      func() error { _, err := a.Claim(ctx, "rw", "A"); return err },
		"Renew":                   func() error { return a.Renew("rw", c.token) },
		"Release":                 func() error { return a.Release("rw", c.token) },
		"Delete":                  func() error { return b.Delete("rw") },
		"Save (claim holder)":     func() error { return a.Save(NewWorkflowData("rw")) },
		"Save (no claim)":         func() error { return b.Save(NewWorkflowData("rw")) },
		"SaveCheckpoint":          func() error { return b.SaveCheckpoint(NewWorkflowData("rw")) },
		"park (no claim)":         func() error { _, err := b.markWorkQueueParked("rw"); return err },
		"generic settlement":      func() error { _, err := a.settleClaim("rw", c, DispositionDone, 0, true); return err },
	} {
		t.Run(name, func(t *testing.T) {
			requireManaged(t, call())
			assert.Equal(t, before, snapshotQueue(t, a, "rw"))
		})
	}

	t.Run("drives", func(t *testing.T) {
		var calls int
		bld := readyBuilder()
		bld.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { calls++; return nil })
		requireManaged(t, readyWF(t, bld, b).Execute(ctx))
		bld2 := readyBuilder()
		bld2.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { calls++; return nil })
		requireManaged(t, readyWF(t, bld2, b).ExecuteResumable(ctx))
		assert.Zero(t, calls, "refused before anything ran")
		assert.Equal(t, before, snapshotQueue(t, a, "rw"))
	})

	t.Run("claims skip or refuse it", func(t *testing.T) {
		clk.Advance(10 * time.Second) // lapse A's lease: even a lapsed managed run is not reclaimed
		_, err := b.ClaimNext("B")
		require.ErrorIs(t, err, ErrNoWork)
		_, err = b.ClaimSpecific("B", "rw")
		var re *RunRefusedError
		require.ErrorAs(t, err, &re)
		require.ErrorIs(t, err, ErrReadyRunManaged)
		_, err = b.claimNext("B", "", "", nil, readyCapNone)
		require.ErrorIs(t, err, ErrNoWork, "a capability-0 scan skips it (dispatch, capability 1, is R3d-2c's)")
		assert.Equal(t, before, snapshotQueue(t, a, "rw"))
	})

	t.Run("cancel intent and reads stay available", func(t *testing.T) {
		ok, err := b.CancelRunning("rw")
		require.NoError(t, err)
		assert.True(t, ok)
		sub, err := b.InspectSubmission("rw")
		require.NoError(t, err)
		assert.True(t, sub.ReadyManaged)
		assert.True(t, sub.CancelRequested)
		assert.Equal(t, wqClaimed, sub.State, "intent only: the queue drive acts on it")
	})
}

// A pending managed run cannot be cancelled by CancelPending, whatever its journal says (both guard triggers apply:
// the legacy rollback guard ignores, the ready guard aborts — either way the row is unchanged).
func TestReadyRuns_PendingCancelIsRefused(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	a, _, c := readyRunFixture(t, clk, readyCapQueue)
	d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyRetry, maxAttempts: 5}, true)
	require.NoError(t, err)
	require.Equal(t, DispositionRequeued, d)
	before := snapshotQueue(t, a, "rw")
	require.Equal(t, wqPending, before.State)
	for _, rb := range []int{0, 1} {
		require.NoError(t, rawExec(a, `INSERT INTO workflows(id, rolling_back, trigger_cause) VALUES ('rw', ?, ?)
			ON CONFLICT(id) DO UPDATE SET rolling_back = excluded.rolling_back, trigger_cause = excluded.trigger_cause`, rb, rb))
		before = snapshotQueue(t, a, "rw")
		_, err := a.CancelPending("rw")
		requireManaged(t, err)
		_, err = a.markWorkQueueParked("rw") // matches no row (pending): refused all the same
		requireManaged(t, err)
		err = rawExec(a, `UPDATE work_queue SET state='cancelled', updated_at=1, wq_rev=wq_rev+1 WHERE workflow_id='rw' AND state='pending'`)
		if err != nil {
			require.ErrorContains(t, err, sqlReadyRunManagedMsg)
		}
		assert.Equal(t, before, snapshotQueue(t, a, "rw"), "rolling_back=%d", rb)
	}
}

// settleReadyClaim decides inside its transaction: a cancellation committed first redirects success (nothing
// written, the receipt open, the lease held); the cancellation then settles; a committed halt beats a late cancel;
// compensable work is never abandoned; a finished rollback settles only with a proof that matches the run.
func TestReadyRuns_Settlement(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	journal := func(s *SQLiteStore, rb int, trig TriggerCause) {
		require.NoError(t, rawExec(s, `INSERT INTO workflows(id, rolling_back, trigger_cause) VALUES ('rw', ?, ?)`, rb, int(trig)))
	}

	t.Run("success", func(t *testing.T) {
		a, _, c := readyRunFixture(t, clk, readyCapQueue)
		journal(a, 0, TriggerNone)
		pre := snapshotQueue(t, a, "rw")
		d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readySucceeded}, true)
		require.NoError(t, err)
		require.Equal(t, DispositionDone, d)
		post := snapshotQueue(t, a, "rw")
		assert.Equal(t, wqDone, post.State)
		assert.Equal(t, pre.ReadyRev+1, post.ReadyRev)
		assert.Equal(t, pre.LeaseReadyRev+1, post.LeaseReadyRev, "released under the discriminator")
		assert.Empty(t, post.LeaseOwner)
		assert.Equal(t, DispositionDone, receiptOf(t, a, c))
	})

	t.Run("cancel committed before success redirects, then cancels", func(t *testing.T) {
		a, b, c := readyRunFixture(t, clk, readyCapQueue)
		journal(a, 0, TriggerNone)
		_, err := b.CancelRunning("rw")
		require.NoError(t, err)
		pre := snapshotQueue(t, a, "rw")
		for _, o := range []readyOutcome{readySucceeded, readyParked, readyRetry, readyShutdown, readyPoison} {
			_, err = a.settleReadyClaim("rw", c, readySettle{outcome: o, maxAttempts: 5}, true)
			require.ErrorIs(t, err, errSettleRedirectCancel)
			assert.Equal(t, pre, snapshotQueue(t, a, "rw"), "nothing written for outcome %d", o)
		}
		assert.Equal(t, DispositionUnknown, receiptOf(t, a, c), "the receipt stays open")
		d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyCancelled}, true)
		require.NoError(t, err)
		require.Equal(t, DispositionCancelled, d)
		assert.Equal(t, wqCancelled, snapshotQueue(t, a, "rw").State)
	})

	t.Run("a committed halt beats a late cancel", func(t *testing.T) {
		a, b, c := readyRunFixture(t, clk, readyCapQueue)
		journal(a, 0, TriggerNone)
		require.NoError(t, rawExec(a, `UPDATE ready_runs SET halted = 1 WHERE workflow_id = 'rw'`))
		_, err := b.CancelRunning("rw")
		require.NoError(t, err)
		d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyHalted}, true)
		require.NoError(t, err)
		assert.Equal(t, DispositionFailed, d)
	})

	t.Run("compensable work is not abandoned", func(t *testing.T) {
		a, _, c := readyRunFixture(t, clk, readyCapQueue)
		journal(a, 0, TriggerNone)
		require.NoError(t, rawExec(a, `UPDATE ready_runs SET compensable = 1 WHERE workflow_id = 'rw'`))
		pre := snapshotQueue(t, a, "rw")
		clk.Advance(2 * time.Second)
		// R3d-2c: held — left claimed, parked off the running slot, attempts kept, the lease given a fresh expiry.
		d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyPoison}, true)
		require.NoError(t, err)
		require.Equal(t, DispositionLeftClaimed, d)
		post := snapshotQueue(t, a, "rw")
		assert.Equal(t, wqClaimed, post.State)
		assert.Equal(t, "A", post.LeaseOwner, "the lease is kept for recovery")
		assert.Equal(t, DispositionLeftClaimed, receiptOf(t, a, c), "the receipt closed LeftClaimed, not Parked")
		assert.NotZero(t, post.Parked, "off the running slot")
		assert.Equal(t, pre.Attempts, post.Attempts)
		assert.Equal(t, pre.ReadyRev+1, post.ReadyRev)
		assert.Equal(t, pre.LeaseRev+1, post.LeaseRev)
		assert.Equal(t, pre.LeaseReadyRev+1, post.LeaseReadyRev)
		assert.Equal(t, pre.LeaseExpiry+(2*time.Second).Nanoseconds(), post.LeaseExpiry, "a fresh retry interval from the hold")

		// Its receipt is closed: this drive's authority is over, whatever the lease still says.
		f := claimedFence("rw", c.token, nil)
		f.queue = &queueAuthority{claim: c}
		require.ErrorIs(t, a.saveBound(NewWorkflowData("rw"), f), ErrFencedOut)
		_, err = a.settleReadyClaim("rw", c, readySettle{outcome: readyFallback}, true)
		require.ErrorIs(t, err, errNotSettled)
	})

	t.Run("a finished rollback settles only with its proof", func(t *testing.T) {
		a, b, c := readyRunFixture(t, clk, readyCapQueue)
		journal(a, 1, TriggerCanceled)
		require.NoError(t, rawExec(a, `UPDATE ready_runs SET compensable = 1 WHERE workflow_id = 'rw'`))
		_, err := b.CancelRunning("rw")
		require.NoError(t, err)
		rev := journalRevOf(t, a, "rw")
		for name, p := range map[string]rollbackProof{
			"stale journal": {claim: c, trigger: TriggerCanceled, journalRev: rev - 1},
			"other trigger": {claim: c, trigger: TriggerFailure, journalRev: rev},
			"other claim":   {claim: claimRef{token: c.token, seq: c.seq + 1}, trigger: TriggerCanceled, journalRev: rev},
		} {
			_, err = a.settleReadyClaim("rw", c, readySettle{outcome: readyRolledBack, proof: &p}, true)
			require.ErrorIs(t, err, ErrCorruptData, name)
		}
		_, err = a.settleReadyClaim("rw", c, readySettle{outcome: readySucceeded, proof: &rollbackProof{claim: c, trigger: TriggerCanceled, journalRev: rev}}, true)
		require.ErrorIs(t, err, ErrValidation, "a proof only with a rollback outcome")
		d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyRolledBack, proof: &rollbackProof{claim: c, trigger: TriggerCanceled, journalRev: rev}}, true)
		require.NoError(t, err)
		assert.Equal(t, DispositionCancelled, d)

		// Without the proof, the same rollback is held (R3d-2c), never settled.
		a2, b2, c2 := readyRunFixture(t, clk, readyCapQueue)
		journal(a2, 1, TriggerCanceled)
		require.NoError(t, rawExec(a2, `UPDATE ready_runs SET compensable = 1 WHERE workflow_id = 'rw'`))
		_, err = b2.CancelRunning("rw")
		require.NoError(t, err)
		d, err = a2.settleReadyClaim("rw", c2, readySettle{outcome: readyRolledBack}, true)
		require.NoError(t, err)
		assert.Equal(t, DispositionLeftClaimed, d)
		assert.NotZero(t, snapshotQueue(t, a2, "rw").Parked)
	})

	t.Run("unavailable: a rollback in progress is held, halted or not", func(t *testing.T) {
		a, _, c := readyRunFixture(t, clk, readyCapQueue)
		journal(a, 1, TriggerFailure)
		require.NoError(t, rawExec(a, `UPDATE ready_runs SET compensable = 1, halted = 1 WHERE workflow_id = 'rw'`))
		d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyUnavailable}, false)
		require.NoError(t, err)
		assert.Equal(t, DispositionLeftClaimed, d, "a rollback needs a definition that can prove it")
		assert.NotZero(t, snapshotQueue(t, a, "rw").Parked)
	})

	t.Run("unavailable: a finished halt fails, even with a late cancel", func(t *testing.T) {
		a, b, c := readyRunFixture(t, clk, readyCapQueue)
		journal(a, 0, TriggerNone)
		require.NoError(t, rawExec(a, `UPDATE ready_runs SET halted = 1 WHERE workflow_id = 'rw'`))
		_, err := b.CancelRunning("rw")
		require.NoError(t, err)
		d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyUnavailable}, false)
		require.NoError(t, err)
		assert.Equal(t, DispositionFailed, d, "a committed halt beats a late cancel; nothing is owed")
	})

	t.Run("a takeover after a redirect: the old claim settles nothing", func(t *testing.T) {
		a, b, c := readyRunFixture(t, clk, readyCapQueue)
		journal(a, 0, TriggerNone)
		_, err := b.CancelRunning("rw")
		require.NoError(t, err)
		_, err = a.settleReadyClaim("rw", c, readySettle{outcome: readySucceeded}, true)
		require.ErrorIs(t, err, errSettleRedirectCancel)
		clk.Advance(10 * time.Second) // A stalls before running the cancellation
		_, err = b.claimNext("B", "", "rw", nil, readyCapQueue)
		require.NoError(t, err)
		pre := snapshotQueue(t, a, "rw")
		d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyCancelled}, true)
		require.NoError(t, err)
		assert.Equal(t, DispositionSuperseded, d)
		post := snapshotQueue(t, a, "rw")
		assert.Equal(t, wqClaimed, post.State, "B's claim is untouched")
		assert.Equal(t, pre.OpenReceipts, post.OpenReceipts)
		d, err = b.settleReadyClaim("rw", b.handleClaim("rw"), readySettle{outcome: readyCancelled}, true)
		require.NoError(t, err)
		assert.Equal(t, DispositionCancelled, d)
	})

	t.Run("a journal with no revision fails closed", func(t *testing.T) {
		a, _, c := readyRunFixture(t, clk, readyCapQueue)
		journal(a, 0, TriggerNone)
		require.NoError(t, rawExec(a, `DELETE FROM journal_revs WHERE workflow_id = 'rw'`))
		pre := snapshotQueue(t, a, "rw")
		d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readySucceeded}, true)
		require.ErrorIs(t, err, ErrCorruptData)
		assert.Equal(t, DispositionUnknown, d)
		assert.Equal(t, pre, snapshotQueue(t, a, "rw"))
	})

	t.Run("a superseded claim settles nothing", func(t *testing.T) {
		a, b, c := readyRunFixture(t, clk, readyCapQueue)
		clk.Advance(10 * time.Second)
		_, err := b.claimNext("B", "", "rw", nil, readyCapQueue)
		require.NoError(t, err)
		pre := snapshotQueue(t, a, "rw")
		d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyShutdown}, true)
		require.NoError(t, err)
		assert.Equal(t, DispositionSuperseded, d)
		pre.Executed++ // the one thing a superseded settlement records: that its own claim executed (M26 R6)
		assert.Equal(t, pre, snapshotQueue(t, a, "rw"))
		var mine int
		require.NoError(t, a.db.QueryRow(`SELECT executed FROM dispatch_receipts WHERE claim_seq = ?`, int64(c.seq)).Scan(&mine)) //nolint:gosec // test
		assert.Equal(t, 1, mine, "on its own receipt")
	})

	t.Run("a released claim authorizes nothing", func(t *testing.T) {
		a, _, c := readyRunFixture(t, clk, readyCapQueue)
		require.NoError(t, rawExec(a, `UPDATE leases SET owner_id='', ready_rev=ready_rev+1 WHERE workflow_id='rw'`))
		pre := snapshotQueue(t, a, "rw")
		_, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyShutdown}, true)
		require.ErrorIs(t, err, ErrFencedOut)
		assert.Equal(t, pre, snapshotQueue(t, a, "rw"))
	})

	t.Run("an unmanaged run has no ready settlement", func(t *testing.T) {
		h := openSharedLeaseStores(t, 1, clk)
		_, err := h[0].Enqueue("plain", "job", nil)
		require.NoError(t, err)
		_, err = h[0].ClaimSpecific("A", "plain")
		require.NoError(t, err)
		_, err = h[0].settleReadyClaim("plain", h[0].handleClaim("plain"), readySettle{outcome: readySucceeded}, true)
		require.ErrorIs(t, err, ErrValidation)
		assert.Equal(t, wqClaimed, snapshotQueue(t, h[0], "plain").State)
	})
}

// A capable claim takes a managed run — never through the cancel shortcut, which would end it without a drive — under
// the discriminator, with a new receipt; an incapable one leaves it untouched.
func TestReadyRuns_CapableClaim(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	a, b, c := readyRunFixture(t, clk, readyCapQueue)
	_, err := b.CancelRunning("rw")
	require.NoError(t, err)
	clk.Advance(10 * time.Second)
	pre := snapshotQueue(t, b, "rw")

	_, err = b.claimNext("B", "", "", nil, readyCapNone)
	require.ErrorIs(t, err, ErrNoWork)
	assert.Equal(t, pre, snapshotQueue(t, b, "rw"), "a lapsed cancel-requested managed run is not cancel-terminalized")

	it, err := b.claimNext("B", "", "", nil, readyCapQueue)
	require.NoError(t, err)
	assert.Equal(t, "rw", it.WorkflowID)
	post := snapshotQueue(t, b, "rw")
	assert.Equal(t, wqClaimed, post.State)
	assert.Equal(t, pre.Attempts+1, post.Attempts)
	assert.Equal(t, pre.ReadyRev+1, post.ReadyRev)
	assert.Equal(t, pre.LeaseReadyRev+1, post.LeaseReadyRev)
	assert.Equal(t, "B", post.LeaseOwner)
	assert.Equal(t, pre.Receipts+1, post.Receipts)
	assert.Equal(t, DispositionSuperseded, receiptOf(t, a, c))

	t.Run("a child run needs the child capability", func(t *testing.T) {
		h := openSharedLeaseStores(t, 2, clk)
		_, err := h[0].Enqueue("kid", "job", nil)
		require.NoError(t, err)
		_, err = h[0].ClaimSpecific("A", "kid")
		require.NoError(t, err)
		require.NoError(t, bindReady(h[0], "kid", h[0].handleClaim("kid"), readyCapChild))
		clk.Advance(10 * time.Second)
		_, err = h[1].claimNext("B", "", "", nil, readyCapQueue)
		require.ErrorIs(t, err, ErrNoWork)
		_, err = h[1].claimNext("B", "", "kid", nil, readyCapQueue)
		require.ErrorIs(t, err, ErrReadyRunManaged)
		_, err = h[1].claimNext("B", "", "kid", nil, readyCapChild)
		require.NoError(t, err)
	})
}

// A pending managed run with a cancellation requested is not cleanup: it is claimed to be driven, so it needs a running
// slot like any other run (the cancel-cleanup cap exemption is for runs ended without a drive).
func TestReadyRuns_CancelledPendingRunIsCapGated(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk, WithCaps(Caps{Global: 1}))
	a, b := h[0], h[1]
	for _, id := range []string{"rw", "busy"} {
		_, err := a.Enqueue(id, "job", nil)
		require.NoError(t, err)
	}
	_, err := a.ClaimSpecific("A", "rw")
	require.NoError(t, err)
	c := a.handleClaim("rw")
	require.NoError(t, bindReady(a, "rw", c, readyCapQueue))
	d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyRetry, maxAttempts: 5}, true)
	require.NoError(t, err)
	require.Equal(t, DispositionRequeued, d)
	_, err = b.ClaimSpecific("B", "busy") // takes the only running slot
	require.NoError(t, err)
	_, err = a.CancelRunning("rw")
	require.NoError(t, err)

	pre := snapshotQueue(t, a, "rw")
	_, err = a.claimNext("A", "", "", nil, readyCapQueue)
	require.ErrorIs(t, err, ErrNoWork, "at capacity")
	assert.Equal(t, pre, snapshotQueue(t, a, "rw"))
	ok, err := b.MarkDone("busy")
	require.NoError(t, err)
	require.True(t, ok)
	it, err := a.claimNext("A", "", "", nil, readyCapQueue)
	require.NoError(t, err)
	assert.Equal(t, "rw", it.WorkflowID)
	assert.Equal(t, wqClaimed, snapshotQueue(t, a, "rw").State, "claimed to be driven, not cancel-terminalized")
}

// A managed run's journal is written only under its queue authority: a full save keeps the anchor (one journal
// revision per write), records the drive's sticky facts in the same transaction, and is refused once the claim is
// superseded; an authority on an unmanaged run is refused too.
func TestReadyRuns_JournalUnderQueueAuthority(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	a, b, c := readyRunFixture(t, clk, readyCapQueue)
	f := claimedFence("rw", c.token, nil)
	f.queue = &queueAuthority{claim: c}

	d := NewWorkflowData("rw")
	d.Set("k1", "v")
	d.Set("k2", "v")
	require.NoError(t, a.saveBound(d, f), "the seed")
	rev1 := journalRevOf(t, a, "rw")
	pre := snapshotQueue(t, a, "rw")

	d2 := NewWorkflowData("rw")
	d2.Set("k1", "v2")
	f.queue.factsOf = func(*WorkflowData) (bool, bool) { return true, false }
	require.NoError(t, a.saveBound(d2, f), "a full replacement")
	assert.Equal(t, rev1+1, journalRevOf(t, a, "rw"), "the anchor is kept: one revision per write")
	post := snapshotQueue(t, a, "rw")
	assert.Equal(t, int64(1), post.Journal)
	assert.Equal(t, pre.LeaseReadyRev+1, post.LeaseReadyRev, "renewed under the discriminator")
	got, err := a.Load("rw")
	require.NoError(t, err)
	_, has := got.Get("k2")
	assert.False(t, has, "subordinate rows are replaced")
	sub, err := a.InspectSubmission("rw")
	require.NoError(t, err)
	assert.True(t, sub.HasCompensableCompletion, "facts recorded with the write")
	assert.False(t, sub.HardHalted)

	t.Run("checkpoint and delta under authority", func(t *testing.T) {
		require.NoError(t, a.saveCheckpointBound(d2, f))
		d2.Set("k3", "v")
		require.NoError(t, a.saveDeltaBound(ChangeSet{}, d2, f))
	})

	t.Run("a superseded authority is fenced out", func(t *testing.T) {
		clk.Advance(10 * time.Second)
		_, err := b.claimNext("B", "", "rw", nil, readyCapQueue)
		require.NoError(t, err)
		before := snapshotQueue(t, a, "rw")
		require.ErrorIs(t, a.saveBound(d2, f), ErrFencedOut)
		assert.Equal(t, before, snapshotQueue(t, a, "rw"))
	})

	t.Run("an authority over an unmanaged run is refused", func(t *testing.T) {
		h := openSharedLeaseStores(t, 1, clk)
		_, err := h[0].Enqueue("plain", "job", nil)
		require.NoError(t, err)
		_, err = h[0].ClaimSpecific("A", "plain")
		require.NoError(t, err)
		pc := h[0].handleClaim("plain")
		pf := claimedFence("plain", pc.token, nil)
		pf.queue = &queueAuthority{claim: pc}
		require.ErrorIs(t, h[0].saveBound(NewWorkflowData("plain"), pf), ErrValidation)
	})
}

// Binding: only under the exact open claim, with a supported capability, never over journal progress; a rebind with
// the same capability keeps the run's facts; the feature is recorded and a reopen still opens the store.
func TestReadyRuns_Binding(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	a := h[0]
	for _, id := range []string{"x", "y", "z"} {
		_, err := a.Enqueue(id, "job", nil)
		require.NoError(t, err)
	}
	_, err := a.ClaimSpecific("A", "x")
	require.NoError(t, err)
	c := a.handleClaim("x")
	for _, capability := range []int{0, 3, -1} {
		require.ErrorIs(t, bindReady(a, "x", c, capability), ErrValidation)
	}
	require.ErrorIs(t, bindReady(a, "x", claimRef{token: c.token, seq: c.seq + 1}, readyCapQueue), ErrFencedOut)
	require.ErrorIs(t, bindReady(a, "y", c, readyCapQueue), ErrFencedOut, "a pending row has no claim to bind under")
	require.ErrorContains(t, rawExec(a, `INSERT INTO ready_runs(workflow_id, capability, bound_at) VALUES ('gone', 1, 1)`), sqlReadyRunManagedMsg, "an orphan")
	require.Equal(t, int64(0), snapshotQueue(t, a, "x").Features)

	require.NoError(t, bindReady(a, "x", c, readyCapQueue))
	require.NoError(t, rawExec(a, `UPDATE ready_runs SET compensable = 1 WHERE workflow_id = 'x'`))
	require.NoError(t, bindReady(a, "x", c, readyCapQueue), "an idempotent rebind")
	require.ErrorIs(t, bindReady(a, "x", c, readyCapChild), ErrValidation)
	sub, err := a.InspectSubmission("x")
	require.NoError(t, err)
	assert.True(t, sub.HasCompensableCompletion, "a rebind keeps the facts")
	assert.Equal(t, int64(1), snapshotQueue(t, a, "x").Features)

	_, err = a.ClaimSpecific("A", "z")
	require.NoError(t, err)
	require.NoError(t, rawExec(a, `INSERT INTO workflows(id) VALUES ('z')`))
	require.ErrorIs(t, bindReady(a, "z", a.handleClaim("z"), readyCapQueue), ErrValidation, "no adoption of journal progress")

	reopened, err := NewSQLiteStore(a.path, WithMultiProcess(), withSQLiteClock(clk))
	require.NoError(t, err, "this binary knows %s", featureReadyQueue)
	require.NoError(t, reopened.Close())
}

// Inspection exposes the stored facts on both read paths, and plain rows read as before.
func TestReadyRuns_Inspection(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	a, _, _ := readyRunFixture(t, clk, readyCapQueue)
	_, err := a.Enqueue("plain", "job", nil)
	require.NoError(t, err)
	require.NoError(t, rawExec(a, `INSERT INTO workflows(id, rolling_back, trigger_cause) VALUES ('rw', 1, ?)`, int(TriggerFailure)))
	require.NoError(t, rawExec(a, `UPDATE ready_runs SET halted = 1 WHERE workflow_id = 'rw'`))

	one, err := a.InspectSubmission("rw")
	require.NoError(t, err)
	assert.True(t, one.ReadyManaged)
	assert.True(t, one.HardHalted)
	assert.False(t, one.HasCompensableCompletion)
	assert.True(t, one.RollingBack)
	assert.Equal(t, TriggerFailure, one.RollbackTrigger)

	page, err := a.ListSubmissions(nil, 10, nil)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	byID := map[string]QueuedSubmission{}
	for _, it := range page.Items {
		byID[it.WorkflowID] = it
	}
	assert.Equal(t, *one, byID["rw"])
	assert.Equal(t, QueuedSubmission{WorkflowID: "plain", Type: "job", State: wqPending, EnqueuedAt: byID["plain"].EnqueuedAt,
		UpdatedAt: byID["plain"].UpdatedAt}, byID["plain"])
	page, err = a.ListSubmissions([]string{wqClaimed}, 10, nil)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, "rw", page.Items[0].WorkflowID)
}

// A queue drive's first journal write starts from the stored revision only when that revision is sane: a negative one
// (damaged metadata, no journal yet) fails closed and writes nothing (M26 R3d-2a review round 2).
func TestReadyRuns_NegativeRevisionFailsClosed(t *testing.T) {
	a, _, c := readyRunFixture(t, NewFakeClock(time.Unix(1000, 0)), readyCapQueue)
	require.NoError(t, rawExec(a, `INSERT INTO journal_revs(workflow_id, rev) VALUES ('rw', -3)`))
	f := claimedFence("rw", c.token, nil)
	f.queue = &queueAuthority{claim: c}
	pre := snapshotQueue(t, a, "rw")
	require.ErrorIs(t, a.saveBound(NewWorkflowData("rw"), f), ErrCorruptData)
	assert.Equal(t, pre, snapshotQueue(t, a, "rw"))
}
