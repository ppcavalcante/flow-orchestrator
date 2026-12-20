package workflow

// Coverage round (pkg/workflow 90% floor): a scheduled fire is ONE transaction — read the row, fence the
// schedule lease, admit against the caps, record the slot decision, enqueue the run, advance (or delete)
// the schedule. A failure at any step must roll ALL of it back: nothing is enqueued, the slot is not
// consumed (next_fire_time unchanged, the schedule still due), and the poller reports the error against
// that schedule id. Once the fault is gone the same slot fires exactly once.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fireFix struct {
	*txFaultFix
	p        *SchedulePoller
	reported []struct {
		id  string
		err error
	}
}

func newFireFix(t *testing.T, owner string, f *txFaultFix) *fireFix {
	t.Helper()
	ff := &fireFix{txFaultFix: f}
	p, err := NewSchedulePoller(f.s, owner, WithScheduleErrorHandler(func(id string, err error) {
		ff.reported = append(ff.reported, struct {
			id  string
			err error
		}{id, err})
	}))
	require.NoError(t, err)
	ff.p = p
	return ff
}

func (ff *fireFix) tick() {
	cutover := true // committed by the fixture before any fault is armed
	ff.p.tick(context.Background(), &cutover)
}

func (ff *fireFix) nextFire(id string) int64 {
	ff.t.Helper()
	var n int64
	require.NoError(ff.t, ff.s.db.QueryRowContext(context.Background(), `SELECT next_fire_time FROM schedules WHERE id=?`, id).Scan(&n))
	return n
}

func (ff *fireFix) queued() int { return ff.count(`SELECT COUNT(*) FROM work_queue`) }

func dueInterval(t *testing.T, s *SQLiteStore, id string) {
	t.Helper()
	spec, err := NewIntervalSchedule(id, "typ", time.Hour, time.Now().Add(-time.Hour-time.Minute))
	require.NoError(t, err)
	created, err := s.CreateSchedule(spec)
	require.NoError(t, err)
	require.True(t, created)
}

func TestCov_ScheduleFire_AnyStepFailureRollsTheWholeFireBack(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess(), WithCaps(Caps{PerType: map[string]int{"typ": 5}, Global: 5}))
	require.NoError(t, f.s.cutoverSchedules(context.Background()))
	dueInterval(t, f.s, "sch")
	ff := newFireFix(t, "poller", f)
	due := ff.nextFire("sch")

	for _, p := range []*faultPlan{
		{kind: "begin", err: errFaultInjected},
		{kind: "query", sqlSubstr: "SELECT kind, spec, target_type, next_fire_time", err: errFaultInjected},
		{kind: "query", sqlSubstr: "FROM work_queue WHERE type=? AND ((state='claimed'", err: errFaultInjected},
		{kind: "query", sqlSubstr: "FROM work_queue WHERE ((state='claimed'", err: errFaultInjected},
		{kind: "query", sqlSubstr: "SELECT (SELECT COUNT(*) FROM work_queue WHERE workflow_id=?)", err: errFaultInjected},
		{kind: "exec", sqlSubstr: "INSERT INTO work_queue(workflow_id, type, input, enqueued_at, state, attempts, updated_at, business_key, sched_id", err: errFaultInjected},
		{kind: "exec", sqlSubstr: "UPDATE schedules SET next_fire_time", err: errFaultInjected},
	} {
		n := len(ff.reported)
		disarm := armFaultFor(t, p)
		ff.tick()
		disarm()
		require.Len(t, ff.reported, n+1, "the failed fire (%s %q) is reported", p.kind, p.sqlSubstr)
		got := ff.reported[n]
		require.Equal(t, "sch", got.id)
		requireInjected(t, got.err)
		require.Equal(t, 0, ff.queued(), "a failed fire (%s %q) enqueued nothing", p.kind, p.sqlSubstr)
		require.Equal(t, due, ff.nextFire("sch"), "a failed fire (%s %q) did not consume the slot", p.kind, p.sqlSubstr)
	}
	decisions, err := f.s.SlotDecisions(context.Background(), "sch", 0, 10)
	require.NoError(t, err)
	require.Empty(t, decisions, "no failed fire left a decision")

	n := len(ff.reported)
	ff.tick()
	require.Len(t, ff.reported, n, "the clean fire reports nothing")
	require.Equal(t, 1, ff.queued(), "the slot fires once the faults are gone")
	require.Greater(t, ff.nextFire("sch"), due, "and is consumed")
}

func TestCov_ScheduleFire_ALiveForeignScheduleLeaseBacksOff(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess())
	require.NoError(t, f.s.cutoverSchedules(context.Background()))
	dueInterval(t, f.s, "sch")
	a := newFireFix(t, "poller-a", f)
	b := newFireFix(t, "poller-b", f)

	a.tick()
	require.Equal(t, 1, a.queued(), "poller-a fired and holds the schedule lease")
	// Make the schedule due again while poller-a's lease is live: poller-b must not fire it.
	f.exec(`UPDATE schedules SET next_fire_time=?, revision=revision+1 WHERE id='sch'`, time.Now().Add(-time.Minute).UnixNano())
	b.tick()
	require.Empty(t, b.reported, "backing off is not an error")
	require.Equal(t, 1, b.queued(), "the foreign live lease kept poller-b from firing")
	a.tick()
	require.Equal(t, 2, a.queued(), "the lease holder fires the due slot")
}

func TestCov_ScheduleFire_CorruptRowIsRefusedOrQuarantined(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess())
	ctx := context.Background()
	require.NoError(t, f.s.cutoverSchedules(ctx))
	dueInterval(t, f.s, "sch")
	ff := newFireFix(t, "poller", f)
	due := ff.nextFire("sch")

	// A registration with no generation after the cutover is corrupt: refused, nothing fired.
	f.exec(`UPDATE schedules SET generation=0, revision=revision+1 WHERE id='sch'`)
	ff.tick()
	require.Len(t, ff.reported, 1)
	require.ErrorIs(t, ff.reported[0].err, ErrCorruptData)
	require.Equal(t, 0, ff.queued())
	f.exec(`UPDATE schedules SET generation=1, revision=revision+1 WHERE id='sch'`)

	// A corrupt interval spec is quarantined (paused + a paused-invalid decision) in one transaction:
	// when recording the decision or pausing the row fails, neither lands.
	f.exec(`UPDATE schedules SET spec='garbage', revision=revision+1 WHERE id='sch'`)
	for _, p := range []*faultPlan{
		{kind: "exec", sqlSubstr: "UPDATE schedule_registry SET last_sequence", err: errFaultInjected},
		{kind: "exec", sqlSubstr: "UPDATE schedules SET paused=?", err: errFaultInjected},
	} {
		n := len(ff.reported)
		disarm := armFaultFor(t, p)
		ff.tick()
		disarm()
		require.Len(t, ff.reported, n+1)
		requireInjected(t, ff.reported[n].err)
		st, err := f.s.ScheduleState(ctx, "sch")
		require.NoError(t, err)
		require.False(t, st.Paused, "a failed quarantine (%q) did not pause", p.sqlSubstr)
		decisions, err := f.s.SlotDecisions(ctx, "sch", 0, 10)
		require.NoError(t, err)
		require.Empty(t, decisions, "a failed quarantine (%q) recorded no decision", p.sqlSubstr)
	}
	n := len(ff.reported)
	ff.tick()
	require.Len(t, ff.reported, n+1)
	require.ErrorIs(t, ff.reported[n].err, ErrSchedule, "the quarantine reports the corrupt spec")
	st, err := f.s.ScheduleState(ctx, "sch")
	require.NoError(t, err)
	require.True(t, st.Paused, "the corrupt schedule is quarantined")
	decisions, err := f.s.SlotDecisions(ctx, "sch", 0, 10)
	require.NoError(t, err)
	require.Len(t, decisions, 1)
	require.Equal(t, SlotPausedInvalid, decisions[0].Reason)
	require.Equal(t, due, ff.nextFire("sch"), "the slot is not consumed")
	require.Equal(t, 0, ff.queued())
}

func TestCov_ScheduleFire_OneshotDeleteFailureKeepsTheSlot(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess())
	ctx := context.Background()
	require.NoError(t, f.s.cutoverSchedules(ctx))
	created, err := f.s.CreateSchedule(mustOneshot(t, "one", "typ", time.Now().Add(-time.Minute)))
	require.NoError(t, err)
	require.True(t, created)
	ff := newFireFix(t, "poller", f)

	disarm := armFaultFor(t, &faultPlan{kind: "exec", sqlSubstr: "DELETE FROM schedules WHERE id=? AND generation", err: errFaultInjected})
	ff.tick()
	disarm()
	require.Len(t, ff.reported, 1)
	requireInjected(t, ff.reported[0].err)
	require.Equal(t, 0, ff.queued(), "the one-shot run was not enqueued")
	_, err = f.s.ScheduleState(ctx, "one")
	require.NoError(t, err, "the one-shot is still registered")

	ff.tick()
	require.Len(t, ff.reported, 1)
	require.Equal(t, 1, ff.queued(), "the one-shot fires once")
	_, err = f.s.ScheduleState(ctx, "one")
	require.True(t, errors.Is(err, ErrNotFound), "a fired one-shot is deleted")
}
