package workflow

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4d-2a: a queued durable run's timed park (P1, P3, P4) and its due reclaim (P2). Parks are settled through the
// store with ledgers forged in place; the dispatch gate is opened only around the claims under test.

type parkRow struct {
	attempts                             int
	parked                               bool
	wakeAt, decidedMax, pollAt, pollBase sql.NullInt64
	reason                               sql.NullInt64
	owner                                string
	expiry, token                        int64
}

func (f *aqFix) park() parkRow {
	f.t.Helper()
	var r parkRow
	var parked sql.NullInt64
	require.NoError(f.t, f.b.db.QueryRowContext(context.Background(), `SELECT q.attempts, q.parked, q.wake_at, q.decided_max,
		q.poll_at, q.poll_base, q.park_reason, l.owner_id, l.expiry, l.fencing_token
		FROM work_queue q JOIN leases l ON l.workflow_id = q.workflow_id WHERE q.workflow_id = 'rq'`).
		Scan(&r.attempts, &parked, &r.wakeAt, &r.decidedMax, &r.pollAt, &r.pollBase, &r.reason, &r.owner, &r.expiry, &r.token))
	r.parked = parked.Valid
	return r
}

func (f *aqFix) now() int64 { return f.clk.Now().UnixNano() }

// deferAt forges a Deferred retry of node b decided now and eligible at next (no clock contradiction).
func (f *aqFix) deferAt(next int64) {
	f.t.Helper()
	f.unguard("trg_node_attempts_update_v1")
	delay := next - f.now()
	require.NoError(f.t, rawExec(f.b, `UPDATE node_attempts SET state = 3, used = 1, decided_at = ?, delay = ?, next_eligible = ?
		WHERE workflow_id = 'rq' AND node_name = 'b'`, f.now(), delay, next))
	require.NoError(f.t, rawExec(f.b, `INSERT INTO nodes(workflow_id,node_name,status,output,has_output) VALUES ('rq','b','waiting','',0)`))
	require.NoError(f.t, rawExec(f.b, `INSERT INTO waits(workflow_id,node_name,fire_at) VALUES ('rq','b',?)`, next))
}

func (f *aqFix) journalRev() int64 {
	f.t.Helper()
	var rev int64
	require.NoError(f.t, f.b.db.QueryRow(`SELECT COALESCE((SELECT rev FROM journal_revs WHERE workflow_id = 'rq'), 0)`).Scan(&rev))
	return rev
}

func (f *aqFix) parkWith(w *parkWake) {
	f.t.Helper()
	d, err := f.a.settleReadyClaim("rq", f.c, readySettle{outcome: readyParked, maxAttempts: 3, wake: w}, true)
	require.NoError(f.t, err)
	require.Equal(f.t, DispositionParked, d)
}

func (f *aqFix) retryPark(next int64) parkRow {
	f.t.Helper()
	f.bind(nil)
	f.deferAt(next)
	f.parkWith(&parkWake{journalRev: f.journalRev()})
	return f.park()
}

// openRetryDispatch opens the queued durable dispatch gate for the test.
func openRetryDispatch(t *testing.T) {
	t.Helper()
	prev := queuedRetryDispatch
	queuedRetryDispatch = true
	t.Cleanup(func() { queuedRetryDispatch = prev })
}

func (f *aqFix) claim() (WorkItem, error) {
	return f.b.claimNext("B", "", "", nil, readyCapQueue)
}

func TestAttemptPark_ARetryParkReleasesItsLeaseAndRecordsItsWake(t *testing.T) {
	f := newAQ(t)
	before := f.park()
	decided := f.now()
	next := decided + int64(time.Hour)
	r := f.retryPark(next)
	assert.Equal(t, parkRow{parked: true, wakeAt: sql.NullInt64{Int64: next, Valid: true},
		decidedMax: sql.NullInt64{Int64: decided, Valid: true}, reason: sql.NullInt64{Int64: parkRetry, Valid: true},
		token: before.token}, parkRow{parked: r.parked, wakeAt: r.wakeAt, decidedMax: r.decidedMax, pollAt: r.pollAt,
		pollBase: r.pollBase, reason: r.reason, owner: r.owner, expiry: r.expiry, token: r.token, attempts: r.attempts},
		"released (owner and expiry cleared, token kept), attempts reset, the retry's wake recorded")
	assert.Equal(t, DispositionParked, f.state().receipt)
	assert.Equal(t, 1, f.state().active, "a park does not retire")
}

func TestAttemptPark_ClaimableOnlyWhenDue(t *testing.T) {
	f := newAQ(t)
	next := f.now() + int64(time.Hour)
	before := f.retryPark(next)
	_, err := f.claim()
	require.ErrorIs(t, err, ErrNoWork, "the gate is still closed")
	openRetryDispatch(t)
	f.clk.Advance(10 * time.Minute) // far past the old lease's TTL: a retry park never lapses
	_, err = f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	_, err = f.b.claimNext("B", "", "rq", nil, readyCapQueue)
	require.ErrorIs(t, err, ErrRunNotDue)
	assert.Empty(t, f.b.mustStuck(t), "a released timed park is not stuck work")
	f.clk.Advance(time.Hour)
	it, err := f.claim()
	require.NoError(t, err)
	assert.Equal(t, "rq", it.WorkflowID)
	r := f.park()
	assert.Equal(t, parkRow{attempts: 1, owner: "B", expiry: r.expiry, token: before.token + 1}, r,
		"a fresh token, attempts 0→1, every wake column cleared")
}

func (s *SQLiteStore) mustStuck(t *testing.T) []StuckItem {
	t.Helper()
	st, err := s.StuckWork(0, nil)
	require.NoError(t, err)
	snap, err := s.Snapshot(0, nil)
	require.NoError(t, err)
	assert.Equal(t, len(st), len(snap.Stuck))
	return st
}

func TestAttemptPark_ACancellationWakesAtOnce(t *testing.T) {
	f := newAQ(t)
	f.retryPark(f.now() + int64(time.Hour))
	openRetryDispatch(t)
	requested, err := f.b.CancelRunning("rq")
	require.NoError(t, err)
	require.True(t, requested)
	it, err := f.claim()
	require.NoError(t, err)
	assert.Equal(t, "rq", it.WorkflowID)
}

func TestAttemptPark_AnExternalWaitPolls(t *testing.T) {
	ttl := func(f *aqFix) int64 { return f.a.leaseTTL.Nanoseconds() }
	for name, setup := range map[string]func(f *aqFix){
		"no proposal": func(f *aqFix) { f.deferAt(f.now() + int64(time.Hour)); f.parkWith(nil) },
		"a stale proposal": func(f *aqFix) {
			f.deferAt(f.now() + int64(time.Hour))
			f.parkWith(&parkWake{journalRev: f.journalRev() + 1})
		},
		"a proposed dual wait": func(f *aqFix) {
			f.deferAt(f.now() + int64(time.Hour))
			f.parkWith(&parkWake{journalRev: f.journalRev(), external: true})
		},
		"an untimed waiting node": func(f *aqFix) {
			f.deferAt(f.now() + int64(time.Hour))
			require.NoError(t, rawExec(f.b, `INSERT INTO nodes(workflow_id,node_name,status,output,has_output) VALUES ('rq','sig','waiting','',0)`))
			f.parkWith(&parkWake{journalRev: f.journalRev()})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAQ(t)
			f.bind(nil)
			now := f.now()
			setup(f)
			r := f.park()
			assert.Equal(t, sql.NullInt64{Int64: parkMixed, Valid: true}, r.reason)
			assert.Equal(t, sql.NullInt64{Int64: now + ttl(f), Valid: true}, r.pollAt)
			assert.Equal(t, sql.NullInt64{Int64: now, Valid: true}, r.pollBase)
			openRetryDispatch(t)
			_, err := f.claim()
			require.ErrorIs(t, err, ErrNoWork)
			f.clk.Advance(time.Duration(ttl(f)))
			_, err = f.claim()
			require.NoError(t, err, "polled at the lease TTL, before the retry is due")
		})
	}
}

func TestAttemptPark_AResolutionParkWakesOnItsRequest(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	f.blocking()
	f.parkWith(&parkWake{journalRev: f.journalRev()})
	r := f.park()
	assert.Equal(t, sql.NullInt64{Int64: parkResolution, Valid: true}, r.reason)
	assert.False(t, r.wakeAt.Valid || r.pollAt.Valid)
	openRetryDispatch(t)
	f.clk.Advance(24 * time.Hour)
	_, err := f.claim()
	require.ErrorIs(t, err, ErrNoWork, "a blocking-only park waits for its request")
	_, err = f.b.RequestAttemptResolution(context.Background(), "rq", "a", 3, ResolveFailed, "k1")
	require.NoError(t, err)
	_, err = f.claim()
	require.NoError(t, err)
}

func TestAttemptPark_ALatePendingRequestIsAWake(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	f.blocking()
	_, err := f.b.RequestAttemptResolution(context.Background(), "rq", "a", 3, ResolveFailed, "k1")
	require.NoError(t, err)
	f.parkWith(&parkWake{journalRev: f.journalRev()})
	openRetryDispatch(t)
	_, err = f.claim()
	require.NoError(t, err, "a park with a pending request is wakeable at once")
}

func TestAttemptPark_AnInconsistentTimedParkIsNeverReclaimed(t *testing.T) {
	for name, forge := range map[string]func(f *aqFix){
		"a lease still owned": func(f *aqFix) {
			require.NoError(f.t, rawExec(f.b, `UPDATE leases SET owner_id = 'X', expiry = ?, ready_rev = ready_rev + 1 WHERE workflow_id = 'rq'`, f.now()-1))
		},
		"an unknown park reason": func(f *aqFix) {
			require.NoError(f.t, rawExec(f.b, `UPDATE work_queue SET park_reason = 9, retry_rev = retry_rev + 1 WHERE workflow_id = 'rq'`))
		},
		"a pending row with a park reason": func(f *aqFix) {
			require.NoError(f.t, rawExec(f.b, `UPDATE work_queue SET state = 'pending', retry_rev = retry_rev + 1, ready_rev = ready_rev + 1 WHERE workflow_id = 'rq'`))
		},
		"a latest receipt not Parked": func(f *aqFix) {
			for _, trg := range f.receiptTriggers() {
				f.unguard(trg)
			}
			require.NoError(f.t, rawExec(f.b, `UPDATE dispatch_receipts SET disposition = ? WHERE workflow_id = 'rq'`, int(DispositionLeftClaimed)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAQ(t)
			f.retryPark(f.now() + int64(time.Minute))
			forge(f)
			openRetryDispatch(t)
			f.clk.Advance(time.Hour)
			_, err := f.claim()
			require.ErrorIs(t, err, ErrNoWork)
		})
	}
}

func (f *aqFix) receiptTriggers() []string {
	f.t.Helper()
	rows, err := f.b.db.Query(`SELECT name FROM sqlite_master WHERE type = 'trigger' AND tbl_name = 'dispatch_receipts'`)
	require.NoError(f.t, err)
	defer rows.Close() //nolint:errcheck // test
	var out []string
	for rows.Next() {
		var n string
		require.NoError(f.t, rows.Scan(&n))
		out = append(out, n)
	}
	return out
}

func TestAttemptPark_ADueReclaimTakesASlotUnderTheCaps(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	caps := map[string]int{"job": 1}
	db := mkCapStoreOn(t, clk, defaultLeaseTTL, caps, 0)
	a, b := openCapStore(t, db, clk, defaultLeaseTTL, caps, 0), openCapStore(t, db, clk, defaultLeaseTTL, caps, 0)
	_, err := a.Enqueue("rq", "job", nil)
	require.NoError(t, err)
	_, err = a.ClaimSpecific("A", "rq")
	require.NoError(t, err)
	f := &aqFix{t: t, clk: clk, a: a, b: b, c: a.handleClaim("rq")}
	f.retryPark(f.now() + int64(time.Minute))

	_, err = b.Enqueue("other", "job", nil)
	require.NoError(t, err)
	_, err = b.ClaimSpecific("B", "other")
	require.NoError(t, err, "the timed park released its running slot")
	openRetryDispatch(t)
	f.clk.Advance(time.Hour)
	it, err := f.claim()
	require.NoError(t, err)
	assert.Equal(t, "other", it.WorkflowID, "the due park is refused at the cap; the lapsed competitor is reclaimed in its slot")
	_, err = b.claimNext("B", "", "rq", nil, readyCapQueue)
	require.ErrorIs(t, err, ErrAtCapacity, "a due reclaim waits for a free slot")
}

func TestAttemptPark_ASpecificClaimOfACorruptParkIsCorrupt(t *testing.T) {
	f := newAQ(t)
	f.retryPark(f.now() + int64(time.Minute))
	require.NoError(t, rawExec(f.b, `UPDATE work_queue SET attempts = 2, retry_rev = retry_rev + 1, ready_rev = ready_rev + 1 WHERE workflow_id = 'rq'`))
	openRetryDispatch(t)
	f.clk.Advance(time.Hour)
	_, err := f.b.claimNext("B", "", "rq", nil, readyCapQueue)
	require.ErrorIs(t, err, ErrCorruptData, "a broken park is not reported as sleeping or absent")
}
