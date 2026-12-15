package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// M26 R1 — keyed admission ("atomic enqueue or join by business key"). The relay's acceptance criterion:
// three concurrent triggers produce one active id and no backlog for that key; a retried request returns the
// original decision even after the winner finished; an old writer can never bypass the key rules.

func admit(t *testing.T, s *SQLiteStore, req, id, key string, input []byte) AdmissionResult {
	t.Helper()
	res, err := s.EnqueueOrJoin(context.Background(), Admission{RequestID: req, WorkflowID: id, Type: "job", BusinessKey: key, Input: input})
	require.NoError(t, err)
	return res
}

func activeRowsForKey(t *testing.T, s *SQLiteStore, key string) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT workflow_id FROM work_queue WHERE business_key=? AND state IN ('pending','claimed') ORDER BY workflow_id`, []byte(key))
	require.NoError(t, err)
	defer rows.Close() //nolint:errcheck // test
	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

func TestEnqueueOrJoin_FirstWinsOthersJoinWithInputUnused(t *testing.T) {
	s := mkQueueStore(t)
	first := admit(t, s, "req-timer", "run-timer", "nightly", []byte(`{"by":"timer"}`))
	require.Equal(t, AdmissionResult{WorkflowID: "run-timer", Created: true}, first)

	op := admit(t, s, "req-operator", "run-operator", "nightly", []byte(`{"by":"operator"}`))
	cli := admit(t, s, "req-cli", "run-cli", "nightly", nil)
	require.Equal(t, AdmissionResult{WorkflowID: "run-timer"}, op, "joined: the active id, Created=false (input unused)")
	require.Equal(t, AdmissionResult{WorkflowID: "run-timer"}, cli)

	require.Equal(t, []string{"run-timer"}, activeRowsForKey(t, s, "nightly"), "no backlog for the key")
	sub, err := s.InspectSubmission("run-timer")
	require.NoError(t, err)
	require.Equal(t, `{"by":"timer"}`, string(sub.Input), "a join never modifies the winner's input")
	require.Equal(t, "nightly", sub.BusinessKey)
	for _, id := range []string{"run-operator", "run-cli"} {
		_, err := s.InspectSubmission(id)
		require.ErrorIs(t, err, ErrNotFound, "a joiner's proposed id is never inserted")
	}
}

// Three triggers race through SEPARATE store handles on one database (the cross-process shape: each handle has
// its own connection and in-process mutex, so only the database serializes them).
func TestEnqueueOrJoin_ConcurrentTriggersOneActiveID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "race.db")
	const n = 3
	handles := make([]*SQLiteStore, n)
	for i := range handles {
		h, err := NewSQLiteStore(path, WithMultiProcess())
		require.NoError(t, err)
		t.Cleanup(func() { _ = h.Close() }) //nolint:errcheck // cleanup
		handles[i] = h
	}
	fireWins := 0
	defer func() { t.Logf("the schedule fire won %d of 20 rounds; triggers won the rest", fireWins) }()
	for round := range 20 {
		key := fmt.Sprintf("job-%d", round)
		// A keyed schedule that is ALREADY due races the three triggers through a fourth path (the poller's fire).
		schedID := fmt.Sprintf("sched-%d", round)
		_, err := handles[0].CreateSchedule(mustSpec(t)(NewIntervalSchedule(schedID, "job", time.Hour, time.Now().Add(-2*time.Hour))).WithBusinessKey(key))
		require.NoError(t, err)
		results := make([]AdmissionResult, n)
		errs := make([]error, n)
		var fireErr error
		var start, wg sync.WaitGroup
		start.Add(1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			start.Wait()
			_, fireErr = handles[round%n].fireDueLocked(context.Background(), schedID, "poller")
		}()
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				start.Wait()
				results[i], errs[i] = handles[i].EnqueueOrJoin(context.Background(), Admission{
					RequestID: fmt.Sprintf("%s-req-%d", key, i), WorkflowID: fmt.Sprintf("%s-run-%d", key, i),
					Type: "job", BusinessKey: key, Input: []byte(fmt.Sprintf(`{"i":%d}`, i)),
				})
			}()
		}
		start.Done()
		wg.Wait()
		require.NoError(t, fireErr)
		var nextFire int64
		require.NoError(t, handles[0].db.QueryRow(`SELECT next_fire_time FROM schedules WHERE id=?`, schedID).Scan(&nextFire))
		require.Greater(t, nextFire, time.Now().UnixNano(), "the fire took part every round: it joined or inserted, consuming its slot")
		active := activeRowsForKey(t, handles[0], key)
		require.Len(t, active, 1, "one active run for the key, whichever of the four writers won")
		created := 0
		for i := range n {
			require.NoError(t, errs[i])
			require.Equal(t, active[0], results[i].WorkflowID, "every trigger learns the active id")
			if results[i].Created {
				created++
			}
		}
		if strings.HasPrefix(active[0], "sched:") {
			fireWins++
			require.Zero(t, created, "the fire won: every trigger joined it")
		} else {
			require.Equal(t, 1, created, "a trigger won: exactly one created the run")
		}
	}
}

func TestEnqueueOrJoin_ReplayReturnsOriginalDecisionAfterWinnerFinishes(t *testing.T) {
	s := mkQueueStore(t)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		b := NewWorkflowBuilder()
		b.AddStartNode("n").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return nil }))
		return b.Build()
	}))
	winner := admit(t, s, "r1", "run-1", "k", nil)
	joiner := admit(t, s, "r2", "run-2", "k", nil)

	ran, err := RunNext(context.Background(), s, reg, "worker")
	require.NoError(t, err)
	require.True(t, ran)
	sub, err := s.InspectSubmission("run-1")
	require.NoError(t, err)
	require.Equal(t, "done", sub.State)

	// Lost responses: the identical requests return their ORIGINAL decisions, flagged as replays.
	require.Equal(t, AdmissionResult{WorkflowID: winner.WorkflowID, Created: true, Replayed: true}, admit(t, s, "r1", "run-1", "k", nil))
	require.Equal(t, AdmissionResult{WorkflowID: joiner.WorkflowID, Created: false, Replayed: true}, admit(t, s, "r2", "run-2", "k", nil))

	// The terminal transition released the key: a FRESH request creates a new run.
	require.Equal(t, AdmissionResult{WorkflowID: "run-3", Created: true}, admit(t, s, "r3", "run-3", "k", nil))
}

func TestEnqueueOrJoin_RejectsChangedRequestsAndUnrelatedIDs(t *testing.T) {
	s := mkQueueStore(t)
	ctx := context.Background()
	admit(t, s, "r1", "run-1", "k", []byte(`{"a":1}`))

	for name, changed := range map[string]Admission{
		"input":    {RequestID: "r1", WorkflowID: "run-1", Type: "job", BusinessKey: "k", Input: []byte(`{"a":2}`)},
		"key":      {RequestID: "r1", WorkflowID: "run-1", Type: "job", BusinessKey: "k2", Input: []byte(`{"a":1}`)},
		"id":       {RequestID: "r1", WorkflowID: "run-x", Type: "job", BusinessKey: "k", Input: []byte(`{"a":1}`)},
		"type":     {RequestID: "r1", WorkflowID: "run-1", Type: "other", BusinessKey: "k", Input: []byte(`{"a":1}`)},
		"nilInput": {RequestID: "r1", WorkflowID: "run-1", Type: "job", BusinessKey: "k"},
	} {
		_, err := s.EnqueueOrJoin(ctx, changed)
		require.ErrorIs(t, err, ErrAdmissionRequestConflict, name)
		require.ErrorIs(t, err, ErrValidation, name)
	}

	// An id owned by an unrelated queued run, by a direct-drive journal, or by this key's FINISHED run.
	_, err := s.Enqueue("plain", "job", nil)
	require.NoError(t, err)
	_, err = s.EnqueueOrJoin(ctx, Admission{RequestID: "r2", WorkflowID: "plain", Type: "job", BusinessKey: "k"})
	require.ErrorIs(t, err, ErrAdmissionIDConflict)
	require.NoError(t, s.Save(NewWorkflowData("direct")))
	_, err = s.EnqueueOrJoin(ctx, Admission{RequestID: "r3", WorkflowID: "direct", Type: "job", BusinessKey: "k9"})
	require.ErrorIs(t, err, ErrAdmissionIDConflict)

	// Proposing the active winner's own id is a join, not a collision.
	require.Equal(t, AdmissionResult{WorkflowID: "run-1"}, admit(t, s, "r4", "run-1", "k", nil))
	require.Equal(t, []string{"run-1"}, activeRowsForKey(t, s, "k"))

	// Rejected requests leave no receipt: the same id with a valid request is admitted normally.
	require.Equal(t, AdmissionResult{WorkflowID: "run-1"}, admit(t, s, "r2", "fresh-id", "k", nil))
}

func TestEnqueueOrJoin_Validation(t *testing.T) {
	s := mkQueueStore(t)
	ctx := context.Background()
	long := string(make([]byte, MaxBusinessKeyLen+1))
	for name, a := range map[string]Admission{
		"noRequest": {WorkflowID: "w", Type: "job", BusinessKey: "k"},
		"longReq":   {RequestID: string(make([]byte, MaxAdmissionRequestIDLen+1)), WorkflowID: "w", Type: "job", BusinessKey: "k"},
		"badID":     {RequestID: "r", WorkflowID: "../x", Type: "job", BusinessKey: "k"},
		"noType":    {RequestID: "r", WorkflowID: "w", BusinessKey: "k"},
		"noKey":     {RequestID: "r", WorkflowID: "w", Type: "job"},
		"longKey":   {RequestID: "r", WorkflowID: "w", Type: "job", BusinessKey: long},
	} {
		_, err := s.EnqueueOrJoin(ctx, a)
		require.ErrorIs(t, err, ErrValidation, name)
	}
	sp, err := NewSQLiteStore(filepath.Join(t.TempDir(), "sp.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sp.Close() }) //nolint:errcheck // cleanup
	_, err = sp.EnqueueOrJoin(ctx, Admission{RequestID: "r", WorkflowID: "w", Type: "job", BusinessKey: "k"})
	require.ErrorIs(t, err, ErrValidation, "single-process store refused")
}

// The key is held through every non-terminal stage and released ONLY by a committed terminal transition.
func TestEnqueueOrJoin_KeyHeldUntilCommittedTerminal(t *testing.T) {
	s := mkQueueStore(t)
	mustJoin := func(stage string) {
		t.Helper()
		res, err := s.EnqueueOrJoin(context.Background(), Admission{RequestID: "probe-" + stage, WorkflowID: "probe-" + stage, Type: "job", BusinessKey: "k"})
		require.NoError(t, err, stage)
		require.Equal(t, AdmissionResult{WorkflowID: "run-1"}, res, "key still held while %s", stage)
	}
	admit(t, s, "r1", "run-1", "k", nil)
	mustJoin("pending")

	item, err := s.ClaimNext("w1", "job")
	require.NoError(t, err)
	require.Equal(t, "run-1", item.WorkflowID)
	mustJoin("claimed")

	marked, err := s.markWorkQueueParked("run-1")
	require.NoError(t, err)
	require.True(t, marked)
	mustJoin("parked")

	requested, err := s.CancelRunning("run-1")
	require.NoError(t, err)
	require.True(t, requested)
	mustJoin("cancel-requested (draining)")

	// The park settled w1's claim (a claim settles once, M26 R6), so w1 cannot also fail it: the drain belongs to the
	// next claim. Once w1's lease lapses, the reclaim scan terminalizes the cancel-requested row cancelled.
	flipped, err := s.MarkFailed("run-1")
	require.NoError(t, err)
	require.False(t, flipped, "a settled (parked) claim settles nothing more")
	mustJoin("parked claim cannot settle again")
	_, err = s.db.Exec(`UPDATE leases SET expiry=1, lease_rev=lease_rev+1 WHERE workflow_id='run-1'`)
	require.NoError(t, err)
	_, err = s.ClaimNext("w2", "job")
	require.ErrorIs(t, err, ErrNoWork, "the reclaim drained the cancel-requested row instead of claiming it")
	require.Equal(t, wqCancelled, wqState(t, s, "run-1"))
	require.Equal(t, AdmissionResult{WorkflowID: "run-2", Created: true}, admit(t, s, "r2", "run-2", "k", nil), "terminal released the key")

	// Delayed retry (claimed -> pending) keeps holding it.
	_, err = s.ClaimNext("w2", "job")
	require.NoError(t, err)
	requeued, err := s.MarkForRetry("run-2", 5)
	require.NoError(t, err)
	require.True(t, requeued)
	res, err := s.EnqueueOrJoin(context.Background(), Admission{RequestID: "probe-retry", WorkflowID: "probe-retry", Type: "job", BusinessKey: "k"})
	require.NoError(t, err)
	require.Equal(t, AdmissionResult{WorkflowID: "run-2"}, res, "key held across a delayed retry")
}

// A key is an exclusion domain across types within the store.
func TestEnqueueOrJoin_KeySpansTypes(t *testing.T) {
	s := mkQueueStore(t)
	admit(t, s, "r1", "run-1", "shared", nil)
	res, err := s.EnqueueOrJoin(context.Background(), Admission{RequestID: "r2", WorkflowID: "run-2", Type: "other", BusinessKey: "shared"})
	require.NoError(t, err)
	require.Equal(t, AdmissionResult{WorkflowID: "run-1"}, res)
}

func TestRequireBusinessKey_EveryUnkeyedWriterRefused(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkSchedStore(t, clk)
	ctx := context.Background()
	require.NoError(t, s.RequireBusinessKey(ctx, "job"))
	require.NoError(t, s.RequireBusinessKey(ctx, "job"), "idempotent")

	_, err := s.Enqueue("a", "job", nil)
	require.ErrorIs(t, err, ErrBusinessKeyRequired)
	_, err = s.EnqueueForHost("b", "job", nil, "host-1")
	require.ErrorIs(t, err, ErrBusinessKeyRequired)
	_, err = s.EnqueueSubWorkflow("c", "job", nil, "parent", "done", 1)
	require.ErrorIs(t, err, ErrBusinessKeyRequired)
	_, err = s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("sched", "job", time.Minute, clk.Now())))
	require.ErrorIs(t, err, ErrBusinessKeyRequired)

	// An OLDER engine binary knows nothing about keys: it inserts without the column. The database refuses it.
	_, err = s.db.Exec(`INSERT INTO work_queue(workflow_id, type, input, enqueued_at, state, attempts, updated_at)
		VALUES ('old', 'job', NULL, 1, 'pending', 0, 1)`)
	require.ErrorContains(t, err, sqlKeyRequiredMsg, "an old writer fails instead of bypassing the requirement")
	_, err = s.db.Exec(`INSERT INTO schedules(id, kind, spec, target_type, next_fire_time, missed_policy, paused, created_at, updated_at)
		VALUES ('old-sched', 'interval', '60000000000', 'job', 1, 'skip', 0, 1, 1)`)
	require.ErrorContains(t, err, sqlKeyRequiredMsg)

	// Keyed submissions and other types are unaffected.
	admit(t, s, "r1", "run-1", "k", nil)
	created, err := s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("keyed", "job", time.Minute, clk.Now())).WithBusinessKey("k"))
	require.NoError(t, err)
	require.True(t, created)
	queued, err := s.Enqueue("free", "other", nil)
	require.NoError(t, err)
	require.True(t, queued)
}

func TestRequireBusinessKey_IsACheckedMigration(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkSchedStore(t, clk)
	ctx := context.Background()

	_, err := s.Enqueue("legacy", "job", nil)
	require.NoError(t, err)
	require.ErrorIs(t, s.RequireBusinessKey(ctx, "job"), ErrBusinessKeyNotQuiescent, "unkeyed pending work blocks it")
	cancelled, err := s.CancelPending("legacy")
	require.NoError(t, err)
	require.True(t, cancelled)

	_, err = s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("legacy-sched", "job", time.Minute, clk.Now())))
	require.NoError(t, err)
	require.ErrorIs(t, s.RequireBusinessKey(ctx, "job"), ErrBusinessKeyNotQuiescent, "an unkeyed schedule blocks it")
	deleted, err := s.DeleteSchedule("legacy-sched")
	require.NoError(t, err)
	require.True(t, deleted)

	require.NoError(t, s.RequireBusinessKey(ctx, "job"), "terminal work and no unkeyed schedules: enabled")
}

// The two invariants live in the database, so they hold even for SQL no engine version would issue.
func TestBusinessKey_DatabaseEnforcedInvariants(t *testing.T) {
	s := mkQueueStore(t)
	admit(t, s, "r1", "run-1", "k", nil)
	_, err := s.db.Exec(`INSERT INTO work_queue(workflow_id, type, enqueued_at, state, attempts, updated_at, business_key)
		VALUES ('dup', 'job', 1, 'pending', 0, 1, ?)`, []byte("k"))
	require.ErrorContains(t, err, "UNIQUE", "a second non-terminal row for a key is impossible")
	_, err = s.ClaimNext("w", "job")
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO work_queue(workflow_id, type, enqueued_at, state, attempts, updated_at, business_key)
		VALUES ('dup2', 'job', 1, 'pending', 0, 1, ?)`, []byte("k"))
	require.ErrorContains(t, err, "UNIQUE", "the database holds the key while the winner is RUNNING (claimed), too")
	_, err = s.db.Exec(`UPDATE work_queue SET business_key=? WHERE workflow_id='run-1'`, []byte("other"))
	require.ErrorContains(t, err, "immutable")
	_, err = s.db.Exec(`INSERT INTO work_queue(workflow_id, type, enqueued_at, state, attempts, updated_at, business_key)
		VALUES ('old-done', 'job', 1, 'done', 0, 1, ?)`, []byte("k"))
	require.NoError(t, err, "terminal rows may share a key (history)")
}

func TestScheduleBusinessKey_FireJoinsActiveRunBeforeCaps(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "sk.db"), WithMultiProcess(), withSQLiteClock(clk),
		WithCaps(Caps{PerType: map[string]int{"job": 1}}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // cleanup
	ctx := context.Background()

	// The winner occupies the type's only cap slot (pending counts toward the schedule backlog cap).
	admit(t, s, "manual", "run-manual", "nightly", nil)

	_, err = s.CreateSchedule(mustSpec(t)(NewOneshotSchedule("once", "job", clk.Now().Add(time.Minute))).WithBusinessKey("nightly"))
	require.NoError(t, err)
	_, err = s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("every", "job", time.Minute, clk.Now())).WithBusinessKey("nightly"))
	require.NoError(t, err)
	clk.Advance(2 * time.Minute)

	fired, err := s.fireDueLocked(ctx, "once", "poller")
	require.NoError(t, err)
	require.False(t, fired, "joined: nothing enqueued")
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM schedules WHERE id='once'`).Scan(&n))
	require.Zero(t, n, "a joined one-shot is CONSUMED — had the cap been checked first it would be retained as cap-blocked")

	var before int64
	require.NoError(t, s.db.QueryRow(`SELECT next_fire_time FROM schedules WHERE id='every'`).Scan(&before))
	fired, err = s.fireDueLocked(ctx, "every", "poller")
	require.NoError(t, err)
	require.False(t, fired)
	var after int64
	require.NoError(t, s.db.QueryRow(`SELECT next_fire_time FROM schedules WHERE id='every'`).Scan(&after))
	require.Greater(t, after, before, "a joined recurring slot advances")
	require.Equal(t, []string{"run-manual"}, activeRowsForKey(t, s, "nightly"))

	// Once the winner is terminal the next due fire enqueues ONE keyed run.
	_, err = s.ClaimNext("w", "job")
	require.NoError(t, err)
	_, err = s.MarkDone("run-manual")
	require.NoError(t, err)
	clk.Advance(2 * time.Minute)
	fired, err = s.fireDueLocked(ctx, "every", "poller")
	require.NoError(t, err)
	require.True(t, fired)
	active := activeRowsForKey(t, s, "nightly")
	require.Len(t, active, 1)
	sub, err := s.InspectSubmission(active[0])
	require.NoError(t, err)
	require.Equal(t, "nightly", sub.BusinessKey)
}

func TestScheduleBusinessKey_Validation(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkSchedStore(t, clk)
	_, err := s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("e", "job", time.Minute, clk.Now())).WithBusinessKey(""))
	require.ErrorIs(t, err, ErrSchedule, "an explicit empty key is refused")
	_, err = s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("l", "job", time.Minute, clk.Now())).WithBusinessKey(string(make([]byte, MaxBusinessKeyLen+1))))
	require.ErrorIs(t, err, ErrSchedule)
	created, err := s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("opt", "job", time.Minute, clk.Now())).WithBusinessKey("k"))
	require.NoError(t, err, "a keyed schedule may target a type that does not require keys")
	require.True(t, created)
}

// Mixed fleet (reviews m26-r1-F1 and the second review's blocker 1): an OLDER engine's poller ignores business
// keys, so it must never fire a keyed schedule — not unkeyed, not cap-before-join, not into a silent wedge. A keyed
// schedule is stored with paused=2, which older pollers skip. The two SQL strings below are copied VERBATIM from the
// pre-M26 engine (74d5e28: schedule_poller.go dueScheduleIDs and schedule.go setSchedulePaused).
const (
	prem26DueScanSQL   = `SELECT id FROM schedules WHERE paused=0 AND next_fire_time <= ? ORDER BY next_fire_time`
	prem26SetPausedSQL = `UPDATE schedules SET paused=?, updated_at=? WHERE id=?`
)

func TestScheduleBusinessKey_HiddenFromOlderPollers(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkSchedStore(t, clk)
	ctx := context.Background()
	_, err := s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("keyed", "job", time.Minute, clk.Now())).WithBusinessKey("nightly"))
	require.NoError(t, err)
	_, err = s.CreateSchedule(mustSpec(t)(NewIntervalSchedule("plain", "job", time.Minute, clk.Now())))
	require.NoError(t, err)
	clk.Advance(2 * time.Minute)

	scan := func(q string) []string {
		rows, qerr := s.db.Query(q, clk.Now().UnixNano())
		require.NoError(t, qerr)
		defer rows.Close() //nolint:errcheck // test
		var ids []string
		for rows.Next() {
			var id string
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		return ids
	}
	// Since M26 R2, a created schedule is the schedule cutover: every active schedule is hidden from older pollers,
	// keyed or not (they cannot record slot decisions).
	require.Empty(t, scan(prem26DueScanSQL), "an older poller sees no schedule after the cutover")
	due, err := s.dueScheduleIDs(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"keyed", "plain"}, due, "this engine's poller fires both")

	_, err = s.db.Exec(prem26SetPausedSQL, 0, 1, "keyed") // an older ResumeSchedule
	require.ErrorContains(t, err, sqlPreM26ScheduleWriterMsg, "an older binary cannot expose it either (M26 R2 fence)")
	// The keyed-hidden triggers bite on their own, for a writer the R2 fence lets through.
	_, err = s.db.Exec(`UPDATE schedules SET paused=0, revision=revision+1 WHERE id='keyed'`)
	require.ErrorContains(t, err, sqlKeyedScheduleVisibleMsg, "no writer can expose a keyed schedule")
	_, err = s.db.Exec(`INSERT INTO schedules(id, kind, spec, target_type, next_fire_time, missed_policy, paused, created_at, updated_at, business_key, generation)
		VALUES ('raw', 'interval', '60000000000', 'job', 1, 'skip', 0, 1, 1, X'6B', 1)`)
	require.ErrorContains(t, err, sqlKeyedScheduleVisibleMsg, "nor can any writer create a visible keyed schedule")

	// This engine's pause/resume keep it hidden; listings report the user-visible state.
	ok, err := s.PauseSchedule("keyed")
	require.NoError(t, err)
	require.True(t, ok)
	due, err = s.dueScheduleIDs(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"plain"}, due, "a paused keyed schedule does not fire")
	infos, err := s.ListSchedules()
	require.NoError(t, err)
	for _, si := range infos {
		require.Equal(t, si.ID == "keyed", si.Paused, si.ID)
	}
	ok, err = s.ResumeSchedule("keyed")
	require.NoError(t, err)
	require.True(t, ok)
	require.Empty(t, scan(prem26DueScanSQL), "resumed, it is still hidden from older pollers")
	var paused int
	require.NoError(t, s.db.QueryRow(`SELECT paused FROM schedules WHERE id='keyed'`).Scan(&paused))
	require.Equal(t, schedPausedKeyedActive, paused)
	fired, err := s.fireDueLocked(ctx, "keyed", "poller")
	require.NoError(t, err)
	require.True(t, fired, "resumed, this engine fires it")
}

// Second review should-fix 6: a child that finished BEFORE its type was made keyed is re-enqueued by its parked parent
// on resume (the dedupe path). That insert of an existing id is a no-op, not a new unkeyed run, so it must not fail.
func TestRequireBusinessKey_DedupeReenqueueOfAFinishedChildStillWorks(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkSchedStore(t, clk)
	queued, err := s.EnqueueSubWorkflow("child-1", "job", nil, "parent", "sig", 1)
	require.NoError(t, err)
	require.True(t, queued)
	_, err = s.ClaimNext("w", "job")
	require.NoError(t, err)
	ok, err := s.MarkDone("child-1")
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, s.RequireBusinessKey(context.Background(), "job"))

	queued, err = s.EnqueueSubWorkflow("child-1", "job", nil, "parent", "sig", 1)
	require.NoError(t, err, "re-enqueueing an existing child is a dedupe no-op")
	require.False(t, queued)
	_, err = s.EnqueueSubWorkflow("child-2", "job", nil, "parent", "sig", 1)
	require.ErrorIs(t, err, ErrBusinessKeyRequired, "a NEW unkeyed child is still refused")
}

// Second review nit: one storage class and length for keys, enforced for every writer; and no retyping a row into a
// keyed type without a key.
func TestBusinessKey_SchemaRefusesMalformedKeysAndRetype(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkSchedStore(t, clk)
	ins := `INSERT INTO work_queue(workflow_id, type, input, enqueued_at, state, attempts, updated_at, business_key)
		VALUES (?, 'job', NULL, 1, 'pending', 0, 1, ?)`
	_, err := s.db.Exec(ins, "text-key", "k") // a TEXT, not a BLOB
	require.ErrorContains(t, err, sqlKeyShapeMsg)
	_, err = s.db.Exec(ins, "empty-key", []byte{})
	require.ErrorContains(t, err, sqlKeyShapeMsg)
	_, err = s.db.Exec(ins, "long-key", make([]byte, MaxBusinessKeyLen+1))
	require.ErrorContains(t, err, sqlKeyShapeMsg)
	_, err = s.db.Exec(ins, "ok-key", make([]byte, MaxBusinessKeyLen))
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO schedules(id, kind, spec, target_type, next_fire_time, missed_policy, paused, created_at, updated_at, business_key)
		VALUES ('s', 'interval', '60000000000', 'job', 1, 'skip', 2, 1, 1, 'k')`)
	require.ErrorContains(t, err, sqlKeyShapeMsg, "schedules too")

	_, err = s.Enqueue("plain", "other", nil)
	require.NoError(t, err)
	require.NoError(t, s.RequireBusinessKey(context.Background(), "job"))
	_, err = s.db.Exec(`UPDATE work_queue SET type='job' WHERE workflow_id='plain'`)
	require.ErrorContains(t, err, sqlKeyRequiredMsg, "retyping an unkeyed row into a keyed type is refused")
}

func TestAdmissionSchema_KeyLenMatchesConstant(t *testing.T) {
	require.Equal(t, fmt.Sprint(MaxBusinessKeyLen), maxBusinessKeyLenSQL)
}

func TestEngineFeatures_UnknownFeatureRefusesOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gate.db")
	s, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err)
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM engine_features`).Scan(&n))
	require.Zero(t, n, "a store that never used a feature declares none")
	admit(t, s, "r1", "run-1", "k", nil)
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM engine_features WHERE name=?`, featureBusinessKey).Scan(&n))
	require.Equal(t, 1, n, "using keys declares the feature")
	_, err = s.db.Exec(`INSERT INTO engine_features(name, enabled_at) VALUES ('from.the.future', 1)`)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	// Simulate the future store: a schema this binary would otherwise (re)create, and a journal mode it would change.
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.Exec(`DROP TABLE type_policies`)
	require.NoError(t, err)
	_, err = raw.Exec(`ALTER TABLE work_queue DROP COLUMN business_key`) // index first: it references the column
	require.Error(t, err, "sanity: the active-key index pins the column")
	var mode string
	require.NoError(t, raw.QueryRow(`PRAGMA journal_mode=DELETE`).Scan(&mode))
	require.Equal(t, "delete", mode)
	snapshot := func(db *sql.DB) string {
		rows, qerr := db.Query(`SELECT type || ' ' || name || ' ' || coalesce(sql, '') FROM sqlite_schema ORDER BY type, name`)
		require.NoError(t, qerr)
		defer rows.Close() //nolint:errcheck // test
		var out strings.Builder
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			out.WriteString(line + "\n")
		}
		return out.String()
	}
	before := snapshot(raw)
	require.NoError(t, raw.Close())

	_, err = NewSQLiteStore(path, WithMultiProcess())
	require.ErrorIs(t, err, ErrStoreFeatureUnsupported)
	require.ErrorContains(t, err, "from.the.future")

	raw, err = sql.Open("sqlite", path)
	require.NoError(t, err)
	defer raw.Close() //nolint:errcheck // test
	require.Equal(t, before, snapshot(raw), "a refused open changes nothing in the store's schema")
	require.NoError(t, raw.QueryRow(`PRAGMA journal_mode`).Scan(&mode))
	require.Equal(t, "delete", mode, "nor its journal mode (the gate runs before the durability pragmas)")
}

func TestBusinessKey_PreMigrationDBGainsColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mig-key.db")
	s1, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err)
	// Simulate a pre-M26 database: drop the new objects and rebuild work_queue without business_key.
	for _, stmt := range []string{
		`DROP TABLE work_queue`, `DROP TABLE type_policies`, `DROP TABLE admission_receipts`, `DROP TABLE engine_features`,
		`DROP TABLE schedules`,
		`CREATE TABLE schedules (id TEXT PRIMARY KEY, kind TEXT NOT NULL, spec TEXT NOT NULL, target_type TEXT NOT NULL,
			next_fire_time INTEGER NOT NULL, missed_policy TEXT NOT NULL, paused INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, input BLOB)`,
		`INSERT INTO schedules(id,kind,spec,target_type,next_fire_time,missed_policy,paused,created_at,updated_at)
			VALUES ('old-sched','interval','60000000000','job',1,'skip',0,1,1)`,
		`CREATE TABLE work_queue (workflow_id TEXT PRIMARY KEY, type TEXT NOT NULL, input BLOB, enqueued_at INTEGER NOT NULL,
			state TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL)`,
		`INSERT INTO work_queue(workflow_id, type, enqueued_at, state, attempts, updated_at) VALUES ('legacy', 'job', 1, 'pending', 0, 1)`,
	} {
		_, err = s1.db.Exec(stmt)
		require.NoError(t, err, stmt)
	}
	require.NoError(t, s1.Close())

	s2, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err)
	t.Cleanup(func() { _ = s2.Close() }) //nolint:errcheck // cleanup
	sub, err := s2.InspectSubmission("legacy")
	require.NoError(t, err)
	require.Empty(t, sub.BusinessKey, "existing rows backfill unkeyed")
	var schedKey []byte
	require.NoError(t, s2.db.QueryRow(`SELECT business_key FROM schedules WHERE id='old-sched'`).Scan(&schedKey))
	require.Nil(t, schedKey, "the schedules ALTER ran; existing schedules backfill unkeyed")
	require.Equal(t, AdmissionResult{WorkflowID: "run-1", Created: true}, admit(t, s2, "r1", "run-1", "k", nil))
}

func TestAdmissionFingerprint_IsUnambiguous(t *testing.T) {
	base := Admission{Type: "ab", BusinessKey: "c", WorkflowID: "w"}
	shifted := Admission{Type: "a", BusinessKey: "bc", WorkflowID: "w"}
	require.NotEqual(t, admissionFingerprint(base), admissionFingerprint(shifted), "field boundaries are delimited")
	withEmpty := base
	withEmpty.Input = []byte{}
	require.NotEqual(t, admissionFingerprint(base), admissionFingerprint(withEmpty), "nil and empty input differ")
	require.Equal(t, admissionFingerprint(base), admissionFingerprint(base))
	require.False(t, errors.Is(ErrStoreFeatureUnsupported, ErrValidation), "an incompatible store is not a caller validation error")
}
