package workflow

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4d-2b: a claim poll's maintenance of contradicted timed parks (P6) and handle maturity (P5).

type deferralRow struct {
	decided, next, delay int64
	rebased, used        int64
	fire                 int64
}

func (f *aqFix) deferral(id string) deferralRow {
	f.t.Helper()
	var d deferralRow
	require.NoError(f.t, f.b.db.QueryRow(`SELECT a.decided_at, a.next_eligible, a.delay, a.rebased_for, a.used, w.fire_at
		FROM node_attempts a JOIN waits w ON w.workflow_id = a.workflow_id AND w.node_name = a.node_name
		WHERE a.workflow_id = ? AND a.node_name = 'b'`, id).Scan(&d.decided, &d.next, &d.delay, &d.rebased, &d.used, &d.fire))
	return d
}

func (f *aqFix) rebasedEvents(id string) int {
	return f.count(`SELECT COUNT(*) FROM attempt_events WHERE workflow_id = ? AND kind = ?`, id, int64(AttemptRebased))
}

// mono gives the fixture's handles a controllable monotonic clock.
func (f *aqFix) mono() *time.Time {
	m := time.Unix(0, 0)
	f.a.monoForTest = func() time.Time { return m }
	f.b.monoForTest = func() time.Time { return m }
	return &m
}

func TestAttemptRepair_ABackwardJumpIsRebasedOnceWithoutAClaim(t *testing.T) {
	f := newAQ(t)
	f.mono()
	f.retryPark(f.now() + int64(time.Hour))
	before := f.park()
	f.clk.Set(f.clk.Now().Add(-10 * time.Minute)) // the wall clock goes back ten minutes
	openRetryDispatch(t)

	_, err := f.claim()
	require.ErrorIs(t, err, ErrNoWork, "the repair commits without a claim")
	now := f.now()
	d := f.deferral("rq")
	assert.Equal(t, deferralRow{decided: now, next: now + int64(time.Hour), delay: int64(time.Hour), rebased: 1, used: 1,
		fire: now + int64(time.Hour)}, d, "rebased once from now, with its journal wait")
	assert.Equal(t, 1, f.rebasedEvents("rq"))
	r := f.park()
	assert.Equal(t, sql.NullInt64{Int64: now + int64(time.Hour), Valid: true}, r.wakeAt)
	assert.Equal(t, sql.NullInt64{Int64: now, Valid: true}, r.decidedMax)
	assert.Equal(t, before.token, r.token, "no claim, token kept")
	assert.Empty(t, r.owner, "no lease")
	assert.Equal(t, DispositionParked, f.state().receipt)

	_, err = f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	assert.Equal(t, 1, f.rebasedEvents("rq"), "a consistent park is left alone")
	f.clk.Advance(time.Hour)
	_, err = f.claim()
	require.NoError(t, err)
}

func TestAttemptRepair_ASecondJumpIsDueOnTheHandleBound(t *testing.T) {
	f := newAQ(t)
	mono := f.mono()
	f.retryPark(f.now() + int64(time.Hour))
	openRetryDispatch(t)
	f.clk.Set(f.clk.Now().Add(-10 * time.Minute))
	_, err := f.claim() // first jump: rebased, and a one-hour bound on handle b
	require.ErrorIs(t, err, ErrNoWork)
	rebased := f.deferral("rq")
	f.clk.Set(f.clk.Now().Add(-5 * time.Minute)) // second jump for the same attempt
	_, err = f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	assert.Equal(t, rebased, f.deferral("rq"), "no second rebase for the same attempt")
	assert.Equal(t, 1, f.rebasedEvents("rq"))

	*mono = mono.Add(time.Hour) // an hour of real elapsed time; the wall clock is still behind the rebased wake
	_, err = f.a.claimNext("A2", "", "", nil, readyCapQueue)
	require.ErrorIs(t, err, ErrNoWork, "a handle without the observation cannot know (documented per-handle limit)")
	it, err := f.claim()
	require.NoError(t, err, "matured on the observing handle's monotonic clock")
	assert.Equal(t, "rq", it.WorkflowID)
}

func TestAttemptRepair_AStaleMaturedKeyIsDropped(t *testing.T) {
	f := newAQ(t)
	mono := f.mono()
	f.retryPark(f.now() + int64(time.Hour))
	openRetryDispatch(t)
	k := deferKey{id: "rq", gen: 99, node: "b", used: 1} // another generation
	f.b.bounds.note(k, *mono)
	_, err := f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	_, known := f.b.bounds.bound(k)
	assert.False(t, known, "a key naming no current deferral is dropped")
}

func TestAttemptRepair_ACancelledParkIsNotRepaired(t *testing.T) {
	f := newAQ(t)
	f.mono()
	f.retryPark(f.now() + int64(time.Hour))
	_, err := f.b.CancelRunning("rq")
	require.NoError(t, err)
	f.clk.Set(f.clk.Now().Add(-10 * time.Minute))
	openRetryDispatch(t)
	_, err = f.claim()
	require.NoError(t, err, "a cancellation wakes it at once")
	assert.Equal(t, 0, f.rebasedEvents("rq"))
}

// parkSuspects parks n more bound queued runs on f's database, each deferred in the future of the wall clock.
func (f *aqFix) parkSuspects(n int) []string {
	f.t.Helper()
	f.unguard("trg_node_attempts_update_v1")
	var ids []string
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("s%02d", i)
		_, err := f.a.Enqueue(id, "job", nil)
		require.NoError(f.t, err)
		_, err = f.a.ClaimSpecific("A", id)
		require.NoError(f.t, err)
		c := f.a.handleClaim(id)
		_, err = f.a.bindQueuedDurable(id, c, readyCapQueue, "digest-1", aqNodes, nil)
		require.NoError(f.t, err)
		decided := f.now() + int64(time.Hour) // decided an hour ahead: contradicted by the wall clock
		require.NoError(f.t, rawExec(f.b, `UPDATE node_attempts SET state = 3, used = 1, decided_at = ?, delay = ?, next_eligible = ?
			WHERE workflow_id = ? AND node_name = 'b'`, decided, int64(time.Minute), decided+int64(time.Minute), id))
		require.NoError(f.t, rawExec(f.b, `INSERT INTO nodes(workflow_id,node_name,status,output,has_output) VALUES (?,'b','waiting','',0)`, id))
		require.NoError(f.t, rawExec(f.b, `INSERT INTO waits(workflow_id,node_name,fire_at) VALUES (?,'b',?)`, id, decided+int64(time.Minute)))
		var rev int64
		require.NoError(f.t, f.b.db.QueryRow(`SELECT rev FROM journal_revs WHERE workflow_id = ?`, id).Scan(&rev))
		d, err := f.a.settleReadyClaim(id, c, readySettle{outcome: readyParked, maxAttempts: 3, wake: &parkWake{journalRev: rev}}, true)
		require.NoError(f.t, err)
		require.Equal(f.t, DispositionParked, d)
		ids = append(ids, id)
	}
	return ids
}

func TestAttemptRepair_TheBatchIsBoundedAndRotates(t *testing.T) {
	f := newAQ(t)
	f.mono()
	ids := f.parkSuspects(timedParkRepairBatch + 3)
	openRetryDispatch(t)
	rebased := func() int {
		n := 0
		for _, id := range ids {
			n += f.rebasedEvents(id)
		}
		return n
	}
	_, _ = f.claim() //nolint:errcheck // a rebased deferral is a minute away
	assert.Equal(t, timedParkRepairBatch, rebased(), "one poll repairs at most a batch")
	_, _ = f.claim() //nolint:errcheck // as above
	assert.Equal(t, len(ids), rebased(), "the next poll continues from the cursor")
}

func TestAttemptRepair_ACorruptSuspectIsSkipped(t *testing.T) {
	f := newAQ(t)
	f.mono()
	ids := f.parkSuspects(2)
	require.NoError(t, rawExec(f.b, `UPDATE node_attempts SET max_attempts = 3 WHERE workflow_id = ? AND node_name = 'b'`, ids[0]))
	openRetryDispatch(t)
	_, _ = f.claim() //nolint:errcheck // nothing is due
	assert.Equal(t, 0, f.rebasedEvents(ids[0]), "left alone")
	assert.Equal(t, 1, f.rebasedEvents(ids[1]), "the pass moves on")
	_ = context.Background()
}

func TestAttemptRepair_CorruptSuspectsDoNotStarveAHealthyOne(t *testing.T) {
	f := newAQ(t)
	f.mono()
	ids := f.parkSuspects(timedParkRepairBatch + 1)
	for _, id := range ids[:timedParkRepairBatch] {
		require.NoError(t, rawExec(f.b, `UPDATE node_attempts SET max_attempts = 3 WHERE workflow_id = ? AND node_name = 'b'`, id))
	}
	healthy := ids[timedParkRepairBatch]
	openRetryDispatch(t)
	_, _ = f.claim() //nolint:errcheck // nothing is due
	assert.Equal(t, 0, f.rebasedEvents(healthy), "the first poll spent its batch on the corrupt ones")
	_, _ = f.claim() //nolint:errcheck // as above
	assert.Equal(t, 1, f.rebasedEvents(healthy), "the cursor moves past them")
}

func TestAttemptRepair_AWallDueClaimOffThePageIsRecorded(t *testing.T) {
	f := newAQ(t)
	m := f.mono()
	f.retryPark(f.now() + int64(time.Minute))
	f.parkSuspects(1) // "s00": the page after the cursor, so "rq" is seen only by the claim
	f.clk.Advance(time.Minute)
	openRetryDispatch(t)
	f.b.repairCursor = "rq"
	it, err := f.claim()
	require.NoError(t, err)
	require.Equal(t, "rq", it.WorkflowID)
	bound, ok := f.b.bounds.bound(deferKey{id: "rq", gen: 1, node: "b", used: 1})
	require.True(t, ok && !bound.After(*m), "the claim records the wall-due eligibility it consumed")
}

func TestAttemptRepair_AClaimWithoutQueueCapabilityRunsNoMaintenance(t *testing.T) {
	f := newAQ(t)
	f.mono()
	ids := f.parkSuspects(1)
	openRetryDispatch(t)
	_, err := f.b.ClaimNext("B")
	require.ErrorIs(t, err, ErrNoWork)
	assert.Equal(t, 0, f.rebasedEvents(ids[0]), "a generic claim never maintains queued durable runs")
	_, _ = f.claim() //nolint:errcheck // nothing is due
	assert.Equal(t, 1, f.rebasedEvents(ids[0]))
}

func TestAttemptRepair_AnAttemptMatureOnTheHandleIsNotRebased(t *testing.T) {
	f := newAQ(t)
	m := f.mono()
	f.retryPark(f.now() + int64(time.Minute))
	openRetryDispatch(t)
	f.b.repairCursor = ""
	_, err := f.claim() // observed: a one-minute bound on handle b
	require.ErrorIs(t, err, ErrNoWork)
	*m = m.Add(time.Minute)                      // matured on the handle
	f.clk.Set(f.clk.Now().Add(-5 * time.Minute)) // and the wall clock goes back before the decision
	_, err = f.claim()
	require.NoError(t, err, "due on the handle")
	assert.Equal(t, 0, f.rebasedEvents("rq"), "an attempt already mature on this handle is not restarted")
}
