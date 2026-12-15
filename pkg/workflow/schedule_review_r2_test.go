package workflow

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Regression tests for the R2 code review (probes by the reviewer, tightened).

const legacyScheduleInsertSQL = "INSERT INTO schedules(id,kind,spec,target_type,next_fire_time,missed_policy,paused,created_at,updated_at) VALUES('x',?,?,'job',1,'skip',0,1,1)"

// An older poller that scanned a due legacy one-shot before the cutover cannot fire it after — also when a legacy
// workflow named like the schedule lease exists (the collision the lease fences used to exempt), on a fresh lease
// and on an expired one, and for an id with an embedded NUL.
func TestScheduleCutover_StaleOlderPollerCannotFire(t *testing.T) {
	for _, id := range []string{"x", "x\x00y"} { // an accepted id may embed a NUL, which a text substr truncates at
		for _, expired := range []bool{false, true} {
			t.Run(map[bool]string{false: "fresh", true: "expired"}[expired], func(t *testing.T) {
				ctx := context.Background()
				clk := NewFakeClock(time.Unix(1000, 0))
				s := mkSchedStore(t, clk)
				require.NoError(t, validateWorkflowID(id))
				key := scheduleLeaseKey(id)
				_, err := s.db.Exec("INSERT INTO workflows(id, updated_at) VALUES (?,1)", key)
				require.NoError(t, err)
				_, err = s.db.Exec(`INSERT INTO schedules(id,kind,spec,target_type,next_fire_time,missed_policy,paused,created_at,updated_at)
					VALUES(?,'oneshot','','job',1,'skip',0,1,1)`, id)
				require.NoError(t, err)
				if expired {
					_, err = s.db.Exec(prem26ClaimInsertSQL, key, "old", 1, 1)
					require.NoError(t, err, "a lease an older poller took before the cutover")
				}
				ids, err := s.dueScheduleIDs(ctx)
				require.NoError(t, err)
				require.Contains(t, ids, id)
				require.NoError(t, s.cutoverSchedules(ctx))
				if expired {
					_, err = s.db.Exec(prem26ReclaimSQL, "old", clk.Now().Add(time.Minute).UnixNano(), 2, key)
				} else {
					_, err = s.db.Exec(prem26ClaimInsertSQL, key, "old", clk.Now().Add(time.Minute).UnixNano(), 1)
				}
				require.ErrorContains(t, err, sqlPreM26ScheduleWriterMsg, "id %q", id)
				fired, err := s.fireDueLocked(ctx, id, "new")
				require.NoError(t, err)
				require.True(t, fired)
				assert.Len(t, decisions(t, s, id), 1)
			})
		}
	}
}

func firedOneShot(t *testing.T) *SQLiteStore {
	t.Helper()
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkSchedStore(t, clk)
	_, err := s.CreateSchedule(mustSpec(t)(NewOneshotSchedule("x", "job", clk.Now())))
	require.NoError(t, err)
	ok, err := s.fireDueLocked(context.Background(), "x", "p")
	require.NoError(t, err)
	require.True(t, ok)
	return s
}

// An older binary's unfenced settlement cannot end another worker's claim of a scheduled run.
func TestScheduledRun_OlderUnfencedSettleIsRefused(t *testing.T) {
	for _, state := range []string{wqDone, wqFailed, wqPending} {
		s := firedOneShot(t)
		item, err := s.ClaimNext("new")
		require.NoError(t, err)
		_, err = s.db.Exec(prem26SettleNoClaimSQL, state, 1, item.WorkflowID, wqClaimed)
		require.ErrorContains(t, err, sqlScheduledSettleMsg, state)
		var st string
		require.NoError(t, s.db.QueryRow(`SELECT state FROM work_queue WHERE workflow_id=?`, item.WorkflowID).Scan(&st))
		assert.Equal(t, wqClaimed, st)
		ok, err := s.MarkDone(item.WorkflowID)
		require.NoError(t, err)
		assert.True(t, ok, "the live claim still settles")
	}
}

// An inline child of a scheduled run is not itself scheduled.
func TestScheduledSlot_NotInheritedByAnInlineChild(t *testing.T) {
	s := firedOneShot(t)
	reg := NewRegistry()
	seen := make(chan bool, 2)
	child := newDAGForTest("child")
	require.NoError(t, child.addNode(newNode("n", ActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		_, ok := ScheduledSlot(ctx)
		seen <- ok
		return nil
	}))))
	require.NoError(t, reg.Register("job", builtJob(t, func(b *WorkflowBuilder) {
		b.AddSubWorkflow("sub", child)
		b.AddNode("own").WithAction(ActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			_, ok := ScheduledSlot(ctx)
			seen <- ok
			return nil
		})).DependsOn("sub")
	})))
	_, err := RunNextResult(context.Background(), s, reg, "worker")
	require.NoError(t, err)
	assert.False(t, <-seen, "the inline child")
	assert.True(t, <-seen, "the scheduled run's own node")
}

// Before the cutover, an older binary's pause, resume or advance of a backfilled row still changes its revision.
func TestScheduleState_LegacyWritesBeforeCutoverBumpTheRevision(t *testing.T) {
	ctx := context.Background()
	s := mkSchedStore(t, NewFakeClock(time.Unix(1000, 0)))
	_, err := s.db.Exec(legacyScheduleInsertSQL, "interval", "60")
	require.NoError(t, err)
	a, err := s.ScheduleState(ctx, "x")
	require.NoError(t, err)
	_, err = s.db.Exec(prem26SetPausedSQL, 1, 1, "x")
	require.NoError(t, err)
	b, err := s.ScheduleState(ctx, "x")
	require.NoError(t, err)
	assert.True(t, b.Paused)
	assert.Equal(t, a.Revision+1, b.Revision)
	_, err = s.db.Exec(`UPDATE schedules SET next_fire_time=next_fire_time+60, updated_at=2 WHERE id='x'`) // an older advance
	require.NoError(t, err)
	c, err := s.ScheduleState(ctx, "x")
	require.NoError(t, err)
	assert.Equal(t, b.Revision+1, c.Revision)
	assert.Equal(t, a.SpecDigest, c.SpecDigest, "the synthetic first fire is fixed at the first backfill")
}

func TestPlan_ExhaustedStateStillValidatesASuppliedNext(t *testing.T) {
	now := time.Unix(1000, 0)
	spec := mustSpec(t)(NewOneshotSchedule("x", "job", now))
	st := mustState(t, spec)
	st.Exhausted = true
	st.Next = time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err := spec.Plan(st, now)
	require.ErrorIs(t, err, ErrSchedule)
	st.Next = time.Time{}
	p, err := spec.Plan(st, now)
	require.NoError(t, err)
	assert.False(t, p.Due)
}

// A cutover whose feature row does not land fails and commits nothing.
func TestScheduleCutover_UnrecordedFeatureFailsClosed(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkSchedStore(t, clk)
	_, err := s.db.Exec("CREATE TRIGGER skip_feature BEFORE INSERT ON engine_features WHEN NEW.name='schedule_decisions.v1' BEGIN SELECT RAISE(IGNORE); END")
	require.NoError(t, err)
	created, err := s.CreateSchedule(mustSpec(t)(NewOneshotSchedule("x", "job", clk.Now())))
	require.ErrorIs(t, err, ErrCorruptData)
	assert.False(t, created)
	require.ErrorIs(t, s.cutoverSchedules(context.Background()), ErrCorruptData)
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM schedules`).Scan(&n))
	assert.Zero(t, n)
}

func TestScheduleCutover_RevisionOverflowAborts(t *testing.T) {
	ctx := context.Background()
	s := mkSchedStore(t, NewFakeClock(time.Unix(1000, 0)))
	_, err := s.db.Exec(legacyScheduleInsertSQL, "interval", "60")
	require.NoError(t, err)
	_, err = s.ScheduleState(ctx, "x")
	require.NoError(t, err)
	_, err = s.db.Exec("UPDATE schedules SET revision=? WHERE id='x'", int64(math.MaxInt64))
	require.NoError(t, err)
	require.ErrorIs(t, s.cutoverSchedules(ctx), ErrCorruptData)
	on, err := scheduleDecisionsEnabled(ctx, s.db)
	require.NoError(t, err)
	assert.False(t, on)
	_, err = s.db.Exec(prem26SetPausedSQL, 1, 1, "x")
	require.ErrorContains(t, err, sqlScheduleRevisionMsg, "the legacy bump refuses to overflow too")
	st, err := s.ScheduleState(ctx, "x")
	require.NoError(t, err)
	assert.EqualValues(t, uint64(math.MaxInt64), st.Revision)
}

func TestScheduledSlot_CorruptOriginIsRefused(t *testing.T) {
	for name, corrupt := range map[string]string{
		"reason out of range":  "INSERT OR REPLACE INTO schedule_decisions(schedule_id,sequence,generation,slot,reason,consumes,workflow_id,observed_at,next) SELECT schedule_id,sequence,generation,slot,257,consumes,workflow_id,observed_at,next FROM schedule_decisions WHERE schedule_id='x'",
		"partial origin (id)":  "UPDATE work_queue SET sched_id=NULL WHERE sched_id='x'",
		"partial origin (seq)": "UPDATE work_queue SET sched_seq=NULL WHERE sched_id='x'",
	} {
		s := firedOneShot(t)
		if name != "reason out of range" {
			_, err := s.db.Exec("DROP TRIGGER trg_wq_scheduled_origin")
			require.NoError(t, err)
		}
		_, err := s.db.Exec(corrupt)
		require.NoError(t, err, name)
		_, err = s.ClaimNext("worker")
		require.ErrorIs(t, err, ErrCorruptData, name)
	}
}

// The remainder is taken in unsigned arithmetic: a signed remainder of the wrapped difference gives a wrong phase.
func TestPlan_IntervalRemainderIsUnsigned(t *testing.T) {
	next, _, err := nextSlot(schedInterval, "3", math.MinInt64, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, next)
}

// The slot reaches only the drive it was offered to, and only once: another *Workflow (also for the same id) and a
// drive nested inside the offered one see none.
func TestScheduledSlot_ScopedToTheOfferedDrive(t *testing.T) {
	d := &SlotDecision{ScheduleID: "x", Reason: SlotCreated}
	w1, w2 := &Workflow{WorkflowID: "a"}, &Workflow{WorkflowID: "a"}
	ctx := offerScheduledSlot(context.Background(), w1, d)
	_, ok := ScheduledSlot(scopeScheduledSlot(ctx, w2))
	assert.False(t, ok, "another drive of the same id")
	got := scopeScheduledSlot(ctx, w1)
	sd, ok := ScheduledSlot(got)
	require.True(t, ok)
	assert.Equal(t, *d, sd)
	_, ok = ScheduledSlot(scopeScheduledSlot(got, w1))
	assert.False(t, ok, "a drive nested inside the offered one, even through the same *Workflow")
	plain := context.Background()
	assert.Equal(t, plain, scopeScheduledSlot(plain, w1), "an unscheduled drive's context is untouched")
}
