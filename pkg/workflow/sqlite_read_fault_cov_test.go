package workflow

// Coverage round (pkg/workflow 90% floor): the read model's failure taxonomy. A failed query is
// ErrIO wrapping the driver error; a row that cannot be decoded (a non-numeric value stored in an
// INTEGER column — SQLite keeps it as TEXT) is ErrCorruptData. Neither is ever a partial or zero
// result, and the same read succeeds once the fault is gone / the row is repaired.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// readFaultFix: a multi-process fault-driver store with one claimed and one pending queue item.
func readFaultFix(t *testing.T, opts ...SQLiteOption) *txFaultFix {
	t.Helper()
	f := newTxFaultFix(t, append([]SQLiteOption{WithMultiProcess()}, opts...)...)
	for _, id := range []string{"claimed", "pending"} {
		queued, err := f.s.Enqueue(id, "typ", nil)
		require.NoError(t, err)
		require.True(t, queued)
	}
	item, err := f.s.ClaimNext("worker", "typ")
	require.NoError(t, err)
	require.Equal(t, "claimed", item.WorkflowID)
	d := NewWorkflowData("claimed")
	d.SetNodeStatus("n", Completed)
	require.NoError(t, f.s.Save(d))
	return f
}

func (f *txFaultFix) exec(query string, args ...any) {
	f.t.Helper()
	_, err := f.s.db.ExecContext(context.Background(), query, args...)
	require.NoError(f.t, err)
}

func TestCov_ReadFault_QueryFailureIsErrIO(t *testing.T) {
	f := readFaultFix(t, WithCaps(Caps{Global: 10}))
	reads := []struct {
		name, sqlSubstr string
		call            func() error
	}{
		{"QueueCounts", "SELECT state, count(*) FROM work_queue", func() error { _, e := f.s.QueueCounts(""); return e }},
		{"InFlight", "FROM work_queue q JOIN leases l", func() error { _, e := f.s.InFlight(); return e }},
		{"StuckWork", "FROM work_queue q LEFT JOIN leases l", func() error { _, e := f.s.StuckWork(0, nil); return e }},
		// "pending" is stuck as an unregistered type, so the capped store reads its cap usage.
		{"StuckWork cap usage", "SELECT type, COUNT(*) FROM work_queue", func() error { _, e := f.s.StuckWork(0, []string{"other"}); return e }},
		{"WorkflowStatus nodes", "FROM nodes WHERE workflow_id = ? AND status", func() error { _, e := f.s.WorkflowStatus("claimed"); return e }},
		{"WorkerHealth", "FROM leases WHERE owner_id<>'' GROUP BY owner_id", func() error { _, e := f.s.WorkerHealth(); return e }},
		{"ListSubmissions", "ORDER BY q.enqueued_at, q.workflow_id LIMIT", func() error { _, e := f.s.ListSubmissions(nil, 10, nil); return e }},
		{"ListRollingBack", "FROM workflows WHERE rolling_back = 1", func() error { _, e := f.s.ListRollingBack(0); return e }},
		{"Snapshot counts", "SELECT state, count(*) FROM work_queue GROUP BY state", func() error { _, e := f.s.Snapshot(0, nil); return e }},
		{"Snapshot in-flight", "FROM work_queue q JOIN leases l", func() error { _, e := f.s.Snapshot(0, nil); return e }},
		{"Snapshot stuck", "FROM work_queue q LEFT JOIN leases l", func() error { _, e := f.s.Snapshot(0, nil); return e }},
		{"Snapshot workers", "FROM leases WHERE owner_id<>'' GROUP BY owner_id", func() error { _, e := f.s.Snapshot(0, nil); return e }},
	}
	for _, r := range reads {
		err := withFault(&faultPlan{kind: "query", sqlSubstr: r.sqlSubstr, err: errFaultInjected}, r.call)
		require.ErrorIs(t, err, ErrIO, r.name)
		require.ErrorIs(t, err, errFaultInjected, r.name)
		require.NoError(t, r.call(), "%s succeeds once the fault is gone", r.name)
	}
	// The happy reads still see the fixture (the faults changed nothing).
	snap, err := f.s.Snapshot(0, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]int{"claimed": 1, "pending": 1}, snap.Counts)
	require.Len(t, snap.InFlight, 1)
	require.Len(t, snap.Workers, 1)
}

func TestCov_ReadCorrupt_NonNumericQueueColumnIsErrCorruptData(t *testing.T) {
	f := readFaultFix(t)

	// A claimed row whose attempts is not a number: every reader of claimed rows refuses it.
	f.exec(`UPDATE work_queue SET attempts='x' WHERE workflow_id='claimed'`)
	_, err := f.s.InFlight()
	require.ErrorIs(t, err, ErrCorruptData, "InFlight")
	_, err = f.s.Snapshot(0, nil)
	require.ErrorIs(t, err, ErrCorruptData, "Snapshot in-flight")
	_, err = f.s.ListSubmissions(nil, 10, nil)
	require.ErrorIs(t, err, ErrCorruptData, "ListSubmissions")
	f.exec(`UPDATE work_queue SET attempts=1 WHERE workflow_id='claimed'`)

	// A pending row likewise: the stuck-work readers refuse it.
	f.exec(`UPDATE work_queue SET attempts='x' WHERE workflow_id='pending'`)
	_, err = f.s.StuckWork(0, nil)
	require.ErrorIs(t, err, ErrCorruptData, "StuckWork")
	_, err = f.s.Snapshot(0, nil)
	require.ErrorIs(t, err, ErrCorruptData, "Snapshot stuck")
	f.exec(`UPDATE work_queue SET attempts=0 WHERE workflow_id='pending'`)

	// A lease whose expiry is not a number: the in-flight readers refuse it.
	f.exec(`UPDATE leases SET expiry='x', lease_rev=lease_rev+1 WHERE workflow_id='claimed'`)
	_, err = f.s.InFlight()
	require.ErrorIs(t, err, ErrCorruptData, "InFlight expiry")

	// Repaired (and the lease now lapsed): the readers succeed again.
	f.exec(`UPDATE leases SET expiry=0, lease_rev=lease_rev+1 WHERE workflow_id='claimed'`)
	stuck, err := f.s.StuckWork(0, nil)
	require.NoError(t, err, "repaired rows read again")
	require.Len(t, stuck, 1, "the lapsed claim is reported stuck")
}

func TestCov_ReadCorrupt_ScheduleRowIsErrCorruptData(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess())
	spec, err := NewIntervalSchedule("sch", "typ", time.Hour, time.Now().Add(time.Hour))
	require.NoError(t, err)
	created, err := f.s.CreateSchedule(spec)
	require.NoError(t, err)
	require.True(t, created)

	requireInjected(t, withFault(&faultPlan{kind: "query", sqlSubstr: "FROM schedules ORDER BY next_fire_time", err: errFaultInjected},
		func() error { _, e := f.s.ListSchedules(); return e }))

	f.exec(`UPDATE schedules SET created_at='x', revision=revision+1 WHERE id='sch'`)
	_, err = f.s.ListSchedules()
	require.ErrorIs(t, err, ErrCorruptData)
	f.exec(`UPDATE schedules SET created_at=1, revision=revision+1 WHERE id='sch'`)
	list, err := f.s.ListSchedules()
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "sch", list[0].ID)
}
