package workflow

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func decisions(t *testing.T, s *SQLiteStore, id string) []SlotDecision {
	t.Helper()
	ds, err := s.SlotDecisions(context.Background(), id, 0, MaxSlotDecisions)
	require.NoError(t, err)
	return ds
}

func reasons(ds []SlotDecision) []SlotReason {
	out := make([]SlotReason, len(ds))
	for i, d := range ds {
		out[i] = d.Reason
	}
	return out
}

func TestSlotDecisions_CreatedSkippedHeldJoined(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := mkSchedCapStore(t, clk, map[string]int{"job": 1}, 0)

	_, err := s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("r", "job", time.Minute, clk.Now())))
	require.NoError(t, err)
	clk.Advance(time.Minute)
	fired, err := s.fireDueLocked(ctx, "r", "p")
	require.NoError(t, err)
	require.True(t, fired)
	clk.Advance(time.Minute) // the cap (1) is now full with the first run
	fired, err = s.fireDueLocked(ctx, "r", "p")
	require.NoError(t, err)
	require.False(t, fired)
	ds := decisions(t, s, "r")
	require.Equal(t, []SlotReason{SlotCreated, SlotSkippedByCap}, reasons(ds))
	assert.Equal(t, scheduledRunID("r", ds[0].Slot.UnixNano()), ds[0].WorkflowID)
	assert.Equal(t, []uint64{1, 2}, []uint64{ds[0].Sequence, ds[1].Sequence})
	assert.Equal(t, clk.Now(), ds[1].ObservedAt, "observed on the engine clock")
	assert.Equal(t, ds[1].Slot.Add(time.Minute), ds[1].Next)

	// A held one-shot: observed twice, recorded once; then it fires for the same slot.
	_, err = s.CreateSchedule(mustSpec(t)(NewOneshotSchedule("o", "job", clk.Now())))
	require.NoError(t, err)
	for range 3 {
		fired, err = s.fireDueLocked(ctx, "o", "p")
		require.NoError(t, err)
		require.False(t, fired)
	}
	require.Equal(t, []SlotReason{SlotHeldByCap}, reasons(decisions(t, s, "o")), "repeated blocked observations coalesce")
	_, err = s.db.Exec(`UPDATE work_queue SET state='done', wq_rev=wq_rev+1 WHERE state='pending'`) // drain the cap
	require.NoError(t, err)
	fired, err = s.fireDueLocked(ctx, "o", "p")
	require.NoError(t, err)
	require.True(t, fired)
	od := decisions(t, s, "o")
	require.Equal(t, []SlotReason{SlotHeldByCap, SlotCreated}, reasons(od), "the held slot is admitted later")
	assert.Equal(t, od[0].Slot, od[1].Slot)
	assert.True(t, od[1].Next.IsZero(), "exhausted")
	_, err = s.ScheduleState(ctx, "o")
	require.ErrorIs(t, err, ErrNotFound, "a fired one-shot is deleted; its decisions remain")

	// Joined: a keyed schedule whose key has an active run.
	_, err = s.EnqueueOrJoin(ctx, Admission{RequestID: "m", WorkflowID: "manual", Type: "job", BusinessKey: "k"})
	require.NoError(t, err)
	_, err = s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("kj", "job", time.Minute, clk.Now())).WithBusinessKey("k"))
	require.NoError(t, err)
	clk.Advance(time.Minute)
	fired, err = s.fireDueLocked(ctx, "kj", "p")
	require.NoError(t, err)
	require.False(t, fired)
	kd := decisions(t, s, "kj")
	require.Equal(t, []SlotReason{SlotJoined}, reasons(kd))
	assert.Equal(t, "manual", kd[0].WorkflowID)
}

func TestSchedule_DeleteAndRecreateTakesANewGeneration(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := mkSchedStore(t, clk)
	spec := mustSpec(t)(NewIntervalSchedule("x", "job", time.Minute, clk.Now()))
	_, err := s.CreateSchedule(spec)
	require.NoError(t, err)
	clk.Advance(time.Minute)
	_, err = s.fireDueLocked(ctx, "x", "p")
	require.NoError(t, err)
	ok, err := s.DeleteSchedule("x")
	require.NoError(t, err)
	require.True(t, ok)

	created, err := s.CreateSchedule(spec) // the same spec, so the same first slot
	require.NoError(t, err)
	require.True(t, created)
	st, err := s.ScheduleState(ctx, "x")
	require.NoError(t, err)
	assert.EqualValues(t, 2, st.Generation)
	fired, err := s.fireDueLocked(ctx, "x", "p")
	require.NoError(t, err)
	require.True(t, fired, "the earlier generation's run of the same slot does not collide")
	ds := decisions(t, s, "x")
	require.Len(t, ds, 2)
	assert.Equal(t, ds[0].Slot, ds[1].Slot)
	assert.Equal(t, []uint64{1, 2}, []uint64{ds[0].Generation, ds[1].Generation})
	assert.Equal(t, []uint64{1, 2}, []uint64{ds[0].Sequence, ds[1].Sequence}, "one sequence per id across generations")
	assert.Equal(t, ds[0].WorkflowID+":g2", ds[1].WorkflowID)

	// A re-register over an existing id is a no-op: same generation, nothing written.
	created, err = s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("x", "job", time.Hour, clk.Now())))
	require.NoError(t, err)
	require.False(t, created)
	st2, err := s.ScheduleState(ctx, "x")
	require.NoError(t, err)
	assert.Equal(t, st.Generation, st2.Generation)
	assert.Equal(t, st.SpecDigest, st2.SpecDigest, "the stored registration is unchanged")
}

func TestSchedule_RevisionAdvancesOnEveryWrite(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := mkSchedStore(t, clk)
	_, err := s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("x", "job", time.Minute, clk.Now())))
	require.NoError(t, err)
	rev := func() uint64 {
		st, err := s.ScheduleState(ctx, "x")
		require.NoError(t, err)
		return st.Revision
	}
	require.Zero(t, rev())
	_, err = s.PauseSchedule("x")
	require.NoError(t, err)
	st, err := s.ScheduleState(ctx, "x")
	require.NoError(t, err)
	assert.True(t, st.Paused)
	assert.EqualValues(t, 1, st.Revision)
	_, err = s.ResumeSchedule("x")
	require.NoError(t, err)
	assert.EqualValues(t, 2, rev())
	clk.Advance(time.Minute)
	_, err = s.fireDueLocked(ctx, "x", "p")
	require.NoError(t, err)
	assert.EqualValues(t, 3, rev())
}

func TestSlotDecisions_ValidatesAndPages(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := mkSchedStore(t, clk)
	_, err := s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("x", "job", time.Minute, clk.Now())))
	require.NoError(t, err)
	for range 5 {
		clk.Advance(time.Minute)
		_, err = s.fireDueLocked(ctx, "x", "p")
		require.NoError(t, err)
	}
	page, err := s.SlotDecisions(ctx, "x", 2, 2)
	require.NoError(t, err)
	require.Len(t, page, 2)
	assert.Equal(t, []uint64{3, 4}, []uint64{page[0].Sequence, page[1].Sequence})
	for _, bad := range []int{0, MaxSlotDecisions + 1} {
		_, err = s.SlotDecisions(ctx, "x", 0, bad)
		assert.ErrorIs(t, err, ErrValidation)
	}
	_, err = s.SlotDecisions(ctx, "../x", 0, 1)
	assert.ErrorIs(t, err, ErrValidation)
	none, err := s.SlotDecisions(ctx, "x", 1<<63, 1)
	require.NoError(t, err)
	assert.Empty(t, none)
}

// A decision write that does not happen fails the fire closed: nothing is enqueued and the slot stays due.
func TestSchedule_SkippedDecisionWriteFailsClosed(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := mkSchedStore(t, clk)
	_, err := s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("x", "job", time.Minute, clk.Now())))
	require.NoError(t, err)
	_, err = s.db.Exec(`CREATE TRIGGER skip_decision BEFORE INSERT ON schedule_decisions BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	clk.Advance(time.Minute)
	before, err := s.ScheduleState(ctx, "x")
	require.NoError(t, err)
	_, err = s.fireDueLocked(ctx, "x", "p")
	require.ErrorIs(t, err, ErrCorruptData)
	after, err := s.ScheduleState(ctx, "x")
	require.NoError(t, err)
	assert.Equal(t, before, after, "rolled back: not advanced")
	assert.Empty(t, pendingWorkIDs(t, s))
}

func TestScheduleCutover_FencesOlderBinaries(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := mkSchedStore(t, clk)
	// An older binary's schedule, before any M26 scheduling.
	_, err := s.db.Exec(`INSERT INTO schedules(id,kind,spec,target_type,next_fire_time,missed_policy,paused,created_at,updated_at)
		VALUES('legacy','interval','60000000000','job',?,'skip',0,1,1)`, clk.Now().Add(time.Minute).UnixNano())
	require.NoError(t, err)
	var on bool
	on, err = scheduleDecisionsEnabled(ctx, s.db)
	require.NoError(t, err)
	require.False(t, on)
	// A no-op re-register does not cut over.
	created, err := s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("legacy", "job", time.Minute, clk.Now())))
	require.NoError(t, err)
	require.False(t, created)
	on, err = scheduleDecisionsEnabled(ctx, s.db)
	require.NoError(t, err)
	require.False(t, on, "no schedule was created, so older pollers keep firing")

	require.NoError(t, s.cutoverSchedules(ctx))
	st, err := s.ScheduleState(ctx, "legacy")
	require.NoError(t, err)
	assert.EqualValues(t, 1, st.Generation, "backfilled")
	assert.NotEmpty(t, st.SpecDigest)
	var paused int
	require.NoError(t, s.db.QueryRow(`SELECT paused FROM schedules WHERE id='legacy'`).Scan(&paused))
	assert.Equal(t, schedPausedKeyedActive, paused, "hidden from older pollers")

	// Older writers are refused: create, pause/resume, fire (its schedule lease), and a claim of a scheduled run.
	_, err = s.db.Exec(`INSERT INTO schedules(id,kind,spec,target_type,next_fire_time,missed_policy,paused,created_at,updated_at)
		VALUES('old','interval','60000000000','job',1,'skip',0,1,1)`)
	assert.ErrorContains(t, err, sqlPreM26ScheduleWriterMsg)
	_, err = s.db.Exec(prem26SetPausedSQL, 0, 1, "legacy")
	assert.ErrorContains(t, err, sqlPreM26ScheduleWriterMsg)
	_, err = s.db.Exec(prem26ClaimInsertSQL, scheduleLeaseKey("legacy"), "old-poller", clk.Now().Add(time.Minute).UnixNano(), 1)
	assert.ErrorContains(t, err, sqlPreM26ScheduleWriterMsg)
	clk.Advance(time.Minute)
	fired, err := s.fireDueLocked(ctx, "legacy", "p")
	require.NoError(t, err)
	require.True(t, fired)
	_, err = s.db.Exec(prem26ReclaimSQL, "old-poller", clk.Now().Add(time.Minute).UnixNano(), 99, scheduleLeaseKey("legacy"))
	assert.ErrorContains(t, err, sqlPreM26ScheduleWriterMsg)
	run := decisions(t, s, "legacy")[0].WorkflowID
	_, err = s.db.Exec(`UPDATE work_queue SET state='claimed', attempts=attempts+1, updated_at=1 WHERE workflow_id=? AND state='pending'`, run)
	assert.ErrorContains(t, err, sqlScheduledClaimMsg, "an older worker cannot drive a scheduled run without its slot")
	_, err = s.db.Exec(`UPDATE work_queue SET sched_seq=99 WHERE workflow_id=?`, run)
	assert.ErrorContains(t, err, sqlScheduledOriginMsg)
	// Unrelated work and a plain delete stay allowed.
	_, err = s.db.Exec(prem26ClaimInsertSQL, "plain-run", "old", clk.Now().Add(time.Minute).UnixNano(), 1)
	assert.NoError(t, err, "older binaries keep running unscheduled work")
	_, err = s.db.Exec(`DELETE FROM schedules WHERE id='legacy'`)
	require.NoError(t, err)
	assert.Len(t, decisions(t, s, "legacy"), 1, "a delete is only a deletion")
}

// The poller commits the cutover before its first scan even when nothing is due yet (a future one-shot), and the
// error handler sees errors after the locks are released — it may call back into the store.
func TestSchedulePoller_CutoverAndErrorHandler(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clk := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := mkSchedStore(t, clk)
	_, err := s.db.Exec(`INSERT INTO schedules(id,kind,spec,target_type,next_fire_time,missed_policy,paused,created_at,updated_at)
		VALUES('later','oneshot','','job',?,'skip',0,1,1)`, clk.Now().Add(time.Hour).UnixNano())
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO schedules(id,kind,spec,target_type,next_fire_time,missed_policy,paused,created_at,updated_at)
		VALUES('bad','interval','nope','job',?,'skip',0,1,1)`, clk.Now().UnixNano())
	require.NoError(t, err)

	var (
		mu   sync.Mutex
		seen = map[string]error{}
	)
	got := make(chan struct{}, 1)
	p, err := NewSchedulePoller(s, "p", WithSchedulePollInterval(time.Hour), WithScheduleErrorHandler(func(id string, err error) {
		_, serr := s.ScheduleState(context.Background(), "later") // reentry: no lock is held
		mu.Lock()
		seen[id] = errors.Join(err, serr)
		mu.Unlock()
		select {
		case got <- struct{}{}:
		default:
		}
	}))
	require.NoError(t, err)
	go func() { _ = p.Run(ctx) }() //nolint:errcheck // returns nil on cancel
	select {
	case <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the error handler was not called")
	}
	cancel()
	mu.Lock()
	defer mu.Unlock()
	require.Contains(t, seen, "bad")
	assert.ErrorIs(t, seen["bad"], ErrSchedule, "the unplannable schedule was paused and reported")
	assert.Equal(t, []SlotReason{SlotPausedInvalid}, reasons(decisions(t, s, "bad")))
	on, err := scheduleDecisionsEnabled(context.Background(), s.db)
	require.NoError(t, err)
	assert.True(t, on, "cut over before the first scan")
}

// Every drive of a scheduled run — the first and a reclaim — receives its Created decision; nothing else does.
func TestScheduledSlot_DeliveredToEveryDriveOfAScheduledRun(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "slot.db"), WithMultiProcess(), withSQLiteClock(clk),
		withSQLiteLeaseTTL(5*time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // cleanup

	var (
		got    []SlotDecision
		has    []bool
		nested = make(chan bool, 1)
	)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		d := newDAGForTest("job")
		return d, d.addNode(newNode("n", ActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			sd, ok := ScheduledSlot(ctx)
			got, has = append(got, sd), append(has, ok)
			return nil
		})))
	}))
	require.NoError(t, reg.Register("plain", func() (*DAG, error) {
		d := newDAGForTest("plain")
		return d, d.addNode(newNode("n", ActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			_, ok := ScheduledSlot(ctx)
			nested <- ok
			return nil
		})))
	}))
	_, err = s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("x", "job", time.Minute, clk.Now())))
	require.NoError(t, err)
	clk.Advance(time.Minute)
	fired, err := s.fireDueLocked(ctx, "x", "p")
	require.NoError(t, err)
	require.True(t, fired)
	want := decisions(t, s, "x")[0]

	// The first worker claims the run and dies; the reclaim's drive still receives the slot.
	dead, err := s.ClaimNext("dead")
	require.NoError(t, err)
	require.Equal(t, want.WorkflowID, dead.WorkflowID)
	require.Equal(t, &want, dead.slot, "resolved in the claim transaction")
	clk.Advance(6 * time.Second)
	res, err := RunNextResult(ctx, s, reg, "w")
	require.NoError(t, err)
	require.Equal(t, DispositionDone, res.Disposition)
	require.Equal(t, []bool{true}, has)
	assert.Equal(t, []SlotDecision{want}, got)

	// A manual run with a scheduled-looking id, dispatched from inside a scheduled drive, gets no slot.
	_, err = s.Enqueue("sched:x:1", "plain", nil)
	require.NoError(t, err)
	inner := withScheduledSlot(ctx, &want)
	_, err = RunNextResult(inner, s, reg, "w")
	require.NoError(t, err)
	assert.False(t, <-nested, "an inherited slot is masked and a manual id carries none")
}

// A scheduled run whose Created decision cannot be resolved is not claimed (nothing would run without its slot).
func TestScheduledSlot_UnresolvableOriginRefusesTheClaim(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := mkSchedStore(t, clk)
	_, err := s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("x", "job", time.Minute, clk.Now())))
	require.NoError(t, err)
	clk.Advance(time.Minute)
	_, err = s.fireDueLocked(ctx, "x", "p")
	require.NoError(t, err)
	_, err = s.db.Exec(`DELETE FROM schedule_decisions`)
	require.NoError(t, err)
	_, err = s.ClaimNext("w")
	require.ErrorIs(t, err, ErrCorruptData)
	assert.Equal(t, []string{decisionRunID(t, clk)}, pendingWorkIDs(t, s), "still pending: the claim rolled back")
}

func decisionRunID(t *testing.T, clk *FakeClock) string {
	t.Helper()
	return scheduledRunID("x", clk.Now().UnixNano())
}

// Two pollers on two handles race every slot: each consumed slot has exactly one decision and one run.
func TestSchedule_RacingPollersRecordOneDecisionPerSlot(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	h := openSharedLeaseStores(t, 2, clk)
	_, err := h[0].CreateSchedule(mustSpec(t)(NewIntervalSchedule("x", "job", time.Minute, clk.Now())))
	require.NoError(t, err)
	for range 20 {
		clk.Advance(time.Minute)
		var wg sync.WaitGroup
		for i, s := range h {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = s.fireDueLocked(ctx, "x", "p"+string(rune('a'+i))) //nolint:errcheck // a busy store retries next tick
			}()
		}
		wg.Wait()
		_, _ = h[0].fireDueLocked(ctx, "x", "pa") //nolint:errcheck // liveness: whoever lost to a lease takes it next
	}
	ds := decisions(t, h[0], "x")
	slots := map[int64]int{}
	for _, d := range ds {
		require.Equal(t, SlotCreated, d.Reason)
		slots[d.Slot.UnixNano()]++
	}
	for slot, n := range slots {
		assert.Equal(t, 1, n, "slot %d decided once", slot)
	}
	var runs int
	require.NoError(t, h[0].db.QueryRow(`SELECT COUNT(*) FROM work_queue WHERE sched_id='x'`).Scan(&runs))
	assert.Equal(t, len(ds), runs, "one run per created decision")
}
