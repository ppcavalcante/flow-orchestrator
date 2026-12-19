package workflow

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReviewR4d2b_Remaining(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			f := newAQ(t)
			m := f.mono()
			f.retryPark(f.now() + int64(time.Minute))
			openRetryDispatch(t)
			f.clk.Advance(50 * time.Second)
			_, err := f.claim()
			require.ErrorIs(t, err, ErrNoWork)
			if reverse {
				f.clk.Set(f.clk.Now().Add(-time.Minute))
			}
			*m = m.Add(9 * time.Second)
			_, err = f.claim()
			require.ErrorIs(t, err, ErrNoWork)
			*m = m.Add(time.Second)
			_, err = f.claim()
			require.NoError(t, err, "first observation left only ten seconds")
		})
	}
}

func TestReviewR4d2b_PollReversal(t *testing.T) {
	f := newAQ(t)
	m := f.mono()
	f.bind(nil)
	f.parkWith(&parkWake{journalRev: f.journalRev(), external: true})
	openRetryDispatch(t)
	ttl := f.a.leaseTTL
	f.clk.Advance(ttl / 2)
	_, err := f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	f.clk.Set(f.clk.Now().Add(-time.Minute))
	*m = m.Add(ttl - ttl/2)
	_, err = f.claim()
	require.NoError(t, err, "reversal cannot extend an observed poll")
	c := f.b.handleClaim("rq")
	d, err := f.b.settleReadyClaim("rq", c, readySettle{outcome: readyParked, maxAttempts: 3}, true)
	require.NoError(t, err)
	require.Equal(t, DispositionParked, d)
	_, err = f.claim()
	require.ErrorIs(t, err, ErrNoWork, "a new claim must not inherit the previous poll deadline")
}

func TestReviewR4d2b_StopWins(t *testing.T) {
	f := newAQ(t)
	f.mono()
	f.retryPark(f.now() + int64(time.Minute))
	require.NoError(t, rawExec(f.b, "UPDATE ready_runs SET halted=1 WHERE workflow_id='rq'"))
	f.clk.Set(f.clk.Now().Add(-time.Minute))
	openRetryDispatch(t)
	_, err := f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	require.Zero(t, f.rebasedEvents("rq"))
}

func TestReviewR4d2b_WallDueSurvivesClaim(t *testing.T) {
	f := newAQ(t)
	m := f.mono()
	f.retryPark(f.now() + int64(time.Minute))
	f.clk.Advance(time.Minute)
	openRetryDispatch(t)
	_, err := f.claim()
	require.NoError(t, err)
	f.clk.Set(f.clk.Now().Add(-2 * time.Minute))
	k := deferKey{id: "rq", gen: 1, node: "b", used: 1}
	bound, ok := f.b.bounds.bound(k)
	require.True(t, ok && !bound.After(*m), "queued coordinator needs the observed eligibility")
}

func TestReviewR4d2b_PageProgress(t *testing.T) {
	f := newAQ(t)
	f.mono()
	ids := f.parkSuspects(timedParkRepairBatch + 1)
	f.unguard("trg_node_attempts_insert_v1")
	require.NoError(t, rawExec(f.b, "UPDATE node_attempts SET max_attempts=3 WHERE workflow_id=? AND node_name='b'", ids[1]))
	// An entire 4*batch prefix of invalid rows. The cursor has to advance on the run, independently of decoding.
	require.NoError(t, rawExec(f.b, `WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<32)
      INSERT INTO node_attempts(workflow_id,node_name,policy_version,max_attempts,state,used,decided_at,delay,next_eligible)
      SELECT ?, 'a'||i,'p',2,3,1,?,0,? FROM seq`, ids[0], f.now()+1000, f.now()+1000))
	_, err := f.a.Enqueue("due", "job", nil)
	require.NoError(t, err)
	openRetryDispatch(t)
	it, err := f.claim()
	require.NoError(t, err)
	require.Equal(t, "due", it.WorkflowID)
	_, err = f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	require.Equal(t, 1, f.rebasedEvents(ids[len(ids)-1]))
	// Fix an earlier invalid manifest. Only the wrapped page will reach it.
	require.Zero(t, f.rebasedEvents(ids[1]))
	require.NoError(t, rawExec(f.b, "UPDATE node_attempts SET max_attempts=2 WHERE workflow_id=? AND node_name='b'", ids[1]))
	_, err = f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	require.Equal(t, 1, f.rebasedEvents(ids[1]))
}

func TestReviewR4d2b_NoOversizedIN(t *testing.T) {
	f := newAQ(t)
	m := f.mono()
	f.retryPark(f.now() + int64(time.Minute))
	openRetryDispatch(t)
	for i := range 33000 {
		f.b.bounds.note(deferKey{id: fmt.Sprintf("old%d", i), gen: 1, node: "b", used: 1}, *m)
	}
	f.b.bounds.note(deferKey{id: "rq", gen: 1, node: "b", used: 1}, *m)
	it, err := f.claim()
	require.NoError(t, err)
	require.Equal(t, "rq", it.WorkflowID)
}

func TestReviewR4d2b_CorruptStorageClass(t *testing.T) {
	f := newAQ(t)
	f.mono()
	ids := f.parkSuspects(2)
	require.NoError(t, rawExec(f.b, "UPDATE node_attempts SET delay='broken' WHERE workflow_id=? AND node_name='b'", ids[0]))
	openRetryDispatch(t)
	_, err := f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	require.Equal(t, 1, f.rebasedEvents(ids[1]))
}

func TestReviewR4d2b_NonSuspectEquation(t *testing.T) {
	f := newAQ(t)
	f.mono()
	f.retryPark(f.now() + int64(time.Minute))
	require.NoError(t, rawExec(f.b, "UPDATE node_attempts SET delay=delay+1 WHERE workflow_id='rq' AND node_name='b'"))
	openRetryDispatch(t)
	_, err := f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	require.Equal(t, "rq", f.b.repairCursor, "validation sweep must visit contradicting equations even when decided_at <= now")
	_, known := f.b.bounds.bound(deferKey{id: "rq", gen: 1, node: "b", used: 1})
	require.False(t, known)
}

func TestReviewR4d2b_SettlingHandleBoundsPoll(t *testing.T) {
	f := newAQ(t)
	m := f.mono()
	f.bind(nil)
	f.parkWith(&parkWake{journalRev: f.journalRev(), external: true})
	openRetryDispatch(t)
	f.clk.Set(f.clk.Now().Add(-time.Minute))
	*m = m.Add(f.a.leaseTTL)
	_, err := f.a.claimNext("A2", "", "rq", nil, readyCapQueue)
	require.NoError(t, err)
}

func TestReviewR4d2b_StalePlan(t *testing.T) {
	f := newAQ(t)
	f.mono()
	f.retryPark(f.now() + int64(time.Minute))
	f.clk.Set(f.clk.Now().Add(-time.Minute))
	ctx := context.Background()
	f.b.mu.Lock()
	plans, err := f.b.repairPageLocked(ctx)
	f.b.mu.Unlock()
	require.NoError(t, err)
	require.Len(t, plans, 1)
	require.NoError(t, rawExec(f.a, "UPDATE work_queue SET retry_rev=retry_rev+1 WHERE workflow_id='rq'"))
	f.b.mu.Lock()
	err = f.b.fullTxLocked(ctx, func(ctx context.Context, tx *sql.Tx) error { return f.b.repairTimedParkTx(ctx, tx, plans[0]) })
	f.b.mu.Unlock()
	require.ErrorIs(t, err, errRepairSkip)
	require.Zero(t, f.rebasedEvents("rq"))
}

func TestReviewR4d2b_AtomicWake(t *testing.T) {
	f := newAQ(t)
	f.mono()
	f.bind(nil)
	f.deferAt(f.now() + int64(time.Hour))
	timer := f.now() + int64(time.Minute)
	require.NoError(t, rawExec(f.b, "INSERT INTO nodes(workflow_id,node_name,status,output,has_output) VALUES ('rq','timer','waiting','',0)"))
	require.NoError(t, rawExec(f.b, "INSERT INTO waits(workflow_id,node_name,fire_at) VALUES ('rq','timer',?)", timer))
	f.parkWith(&parkWake{journalRev: f.journalRev(), external: true})
	before, r, rev := f.deferral("rq"), f.park(), f.journalRev()
	f.clk.Set(f.clk.Now().Add(-time.Minute))
	openRetryDispatch(t)
	require.NoError(t, rawExec(f.b, "CREATE TRIGGER skip_wake BEFORE UPDATE OF wake_at ON work_queue BEGIN SELECT RAISE(IGNORE); END"))
	_, err := f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	require.Equal(t, rev, f.journalRev())
	require.Equal(t, r, f.park())
	require.Equal(t, before, f.deferral("rq"))
	require.Zero(t, f.rebasedEvents("rq"))
	f.unguard("skip_wake")
	_, err = f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	require.Equal(t, rev+1, f.journalRev())
	require.Equal(t, 1, f.rebasedEvents("rq"))
	after := f.park()
	require.Equal(t, timer, after.wakeAt.Int64)
	require.Equal(t, r.pollAt, after.pollAt)
	require.Equal(t, r.pollBase, after.pollBase)
}

// A run can contain more than the old row limit. The earlier attempts have
// already rebased, but the last one still needs repair and an earlier wake.
func TestReviewR4d2b_WideRun(t *testing.T) {
	f := newAQ(t)
	f.mono()
	nodes := make([]attemptNodePolicy, 4*timedParkRepairBatch+1)
	for i := range nodes {
		nodes[i] = attemptNodePolicy{node: fmt.Sprintf("n%03d", i), policyVersion: "p", maxAttempts: 2}
	}
	_, err := f.a.bindQueuedDurable("rq", f.c, readyCapQueue, "digest-1", nodes, nil)
	require.NoError(t, err)
	f.unguard("trg_node_attempts_update_v1")
	last := nodes[len(nodes)-1].node
	decided := f.now() + int64(time.Minute)
	require.NoError(t, rawExec(f.b, `UPDATE node_attempts SET state=3,used=1,decided_at=?1,
      delay=CASE WHEN node_name=?2 THEN ?3 ELSE ?4 END,
      next_eligible=?1+CASE WHEN node_name=?2 THEN ?3 ELSE ?4 END,
      rebased_for=CASE WHEN node_name=?2 THEN 0 ELSE 1 END WHERE workflow_id='rq'`, decided, last, int64(time.Second), int64(time.Hour)))
	require.NoError(t, rawExec(f.b, `INSERT INTO nodes(workflow_id,node_name,status,output,has_output)
      SELECT workflow_id,node_name,'waiting','',0 FROM node_attempts WHERE workflow_id='rq'`))
	require.NoError(t, rawExec(f.b, `INSERT INTO waits(workflow_id,node_name,fire_at)
      SELECT workflow_id,node_name,next_eligible FROM node_attempts WHERE workflow_id='rq'`))
	f.parkWith(&parkWake{journalRev: f.journalRev()})
	openRetryDispatch(t)
	_, err = f.claim()
	require.ErrorIs(t, err, ErrNoWork)
	require.Equal(t, 1, f.rebasedEvents("rq"))
	require.Equal(t, f.now()+int64(time.Second), f.park().wakeAt.Int64)
	_, known := f.b.bounds.bound(deferKey{id: "rq", gen: 1, node: last, used: 1})
	require.True(t, known)
}
