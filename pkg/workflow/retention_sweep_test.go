//go:build unix

package workflow

import (
	"context"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type pruneClocks struct{ wall, mono *FakeClock }

func sweepFixture(t *testing.T, opts ...SQLiteOption) (*SQLiteStore, pruneClocks) {
	t.Helper()
	s, _ := retainedTestStore(t, opts...)
	return s, attestSweep(t, s)
}

func attestSweep(t *testing.T, s *SQLiteStore) pruneClocks {
	t.Helper()
	c := pruneClocks{NewFakeClock(time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)), NewFakeClock(SystemClock().Now())}
	c.bind(s)
	require.NoError(t, s.confirmClock(t.Context(), c.wall.Now()))
	return c
}

func (c pruneClocks) bind(s *SQLiteStore)     { s.clock = c.wall; s.monoForTest = c.mono.Now }
func (c pruneClocks) advance(d time.Duration) { c.wall.Advance(d); c.mono.Advance(d) }
func (c pruneClocks) opts() pruneOptions {
	return pruneOptions{FinishedBefore: c.wall.Now().Add(48 * time.Hour), MaxRows: 1000, MaxFamilies: 10}
}
func pruneCount(t *testing.T, s *SQLiteStore, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, s.db.QueryRow(query, args...).Scan(&n))
	return n
}

func TestPrune_Budget(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	require.NoError(t, retentionWorkflow(t, s, "one").Execute(ctx))
	require.Positive(t, retainedSequence(t, s, "one"))
	c.advance(retentionFloor)
	o := c.opts()
	o.DryRun = true
	version := pruneVersion(t, s)
	before := version()
	dry, err := s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Equal(t, 1, dry.Retired)
	require.Equal(t, before, version())
	o.DryRun = false
	o.MaxRows = dry.Rows - 1
	p, err := s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"one"}, p.Oversized)
	require.Zero(t, p.Retired)
	o.MaxRows++
	p, err = s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Equal(t, dry, p)
	require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM retired_ids"))
	require.ErrorIs(t, retentionWorkflow(t, s, "one").Execute(ctx), errRetiredID)
}

func TestPrune_Prepared(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	peer := directTestStore(t, s.path)
	c.bind(peer)
	ref, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("n").WithAction(readyNoop())
	w := readyWF(t, g, s)
	r := directPass(t, w, ref)
	require.NoError(t, r.runPass())
	delayed := *r.directOpening
	require.NoError(t, delayed.confirm(ctx, errDirectCommit))
	status, err := r.finishPass(nil)
	require.NoError(t, err)
	require.True(t, status.Terminal)
	c.advance(25 * time.Hour)
	// Break the persisted proof without modifying the independent receipt.
	_, err = s.db.Exec("UPDATE member_terminals SET pin_nonce=zeroblob(16)")
	require.NoError(t, err)
	p, err := peer.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Zero(t, p.Retired)
	_, err = s.db.Exec("UPDATE member_terminals SET pin_nonce=?", delayed.nonce[:])
	require.NoError(t, err)
	p, err = peer.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Retired)
	require.ErrorIs(t, delayed.confirm(ctx, errDirectCommit), ErrFencedOut)
	_, err = delayed.observeGrant(ctx, s.db, nil)
	require.ErrorIs(t, err, ErrFencedOut)
	got, err := s.driveStatus(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, status, got)
	got, err = w.executeDrive(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, status, got)
	got, err = peer.requestCancel(ctx, ref, 1)
	require.NoError(t, err)
	require.Equal(t, status, got)
	require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM direct_pin_receipts"))
}

func TestPrune_Attempts(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	pin, err := s.pinFamily(ctx, "rw", 0)
	require.NoError(t, err)
	require.NoError(t, pin.finish(ctx, func() {}))
	var calls atomic.Int32
	w := rsCombo(t, s, &calls)
	var ee *ExecutionError
	require.ErrorAs(t, w.Execute(ctx), &ee)
	require.Positive(t, retainedSequence(t, s, "rw"))
	applied := rsRequest(t, s, "a1", "k-a1")
	c.advance(25 * time.Hour)
	p, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Retired)
	require.Equal(t, applied, rsRequest(t, s, "a1", "k-a1"))
	for _, node := range []string{"a0", "a1", "a2", "a3", "a4", "d"} {
		n := ddSummary(t, s, node)
		require.Positive(t, n.LastSequence)
		require.Equal(t, n.LastSequence, n.RemovedThrough)
	}
	require.ErrorIs(t, w.Execute(ctx), errRetiredID)
	require.Zero(t, calls.Load())
}

func TestPrune_Kill(t *testing.T) {
	ctx := t.Context()
	if path := os.Getenv("R7_TEST_DB"); path != "" {
		s := directTestStore(t, path)
		c := attestSweep(t, s)
		c.advance(25 * time.Hour)
		s.pruneHook = func(after bool) {
			if after == (os.Getenv("R7_EDGE") == "after") {
				require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGKILL))
				// Self-delivery can lag under load: never let this goroutine reach
				// the COMMIT the hook is meant to precede.
				time.Sleep(time.Hour)
			}
		}
		_, err := s.pruneFamilies(ctx, c.opts(), nil)
		t.Fatalf("missed kill: %v", err)
	}
	for _, edge := range []string{"before", "after"} {
		t.Run(edge, func(t *testing.T) {
			s, _ := sweepFixture(t)
			require.NoError(t, retentionWorkflow(t, s, "kill").Execute(ctx))
			require.NoError(t, s.Close())
			child, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(child, os.Args[0], "-test.run=^TestPrune_Kill$")
			cmd.Env = append(os.Environ(), "R7_TEST_DB="+s.path, "R7_EDGE="+edge)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, string(out))
			require.NoError(t, child.Err())
			st, ok := exit.Sys().(syscall.WaitStatus)
			require.True(t, ok)
			require.Equal(t, syscall.SIGKILL, st.Signal(), string(out))
			a := directTestStore(t, s.path)
			intact := int64(boolToInt(edge == "before"))
			for _, table := range []string{"workflows", "nodes", "family_terminals", "family_members"} {
				require.Equal(t, intact, pruneCount(t, a, "SELECT count(*) FROM "+table))
			}
			require.Equal(t, 1-intact, pruneCount(t, a, "SELECT count(*) FROM retired_ids"))
			require.Zero(t, pruneCount(t, a, "SELECT count(*) FROM retention_scope"))
			c := attestSweep(t, a)
			c.advance(25 * time.Hour)
			p, e := a.pruneFamilies(ctx, c.opts(), nil)
			require.NoError(t, e)
			require.EqualValues(t, intact, p.Retired)
		})
	}
}

func TestPrune_Expiry(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t, WithMultiProcess())
	peer := directTestStore(t, s.path, WithMultiProcess())
	c.bind(peer)
	orig := Admission{RequestID: "first", WorkflowID: "winner", Type: "job", BusinessKey: "key"}
	_, err := s.EnqueueOrJoin(ctx, orig)
	require.NoError(t, err)
	for _, key := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		r, e := s.EnqueueOrJoin(ctx, Admission{RequestID: key, WorkflowID: key, Type: "job", BusinessKey: "key"})
		require.NoError(t, e)
		require.Equal(t, "winner", r.WorkflowID)
	}
	item, err := s.ClaimNext("host")
	require.NoError(t, err)
	token := pruneCount(t, s, "SELECT fencing_token FROM leases WHERE workflow_id='winner'")
	done, err := s.MarkDone("winner")
	require.NoError(t, err)
	require.True(t, done)
	_, err = s.EnqueueOrJoin(ctx, Admission{RequestID: "next", WorkflowID: "live", Type: "job", BusinessKey: "key"})
	require.NoError(t, err)
	c.advance(25 * time.Hour)
	p, err := peer.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Retired)
	require.Equal(t, token, pruneCount(t, s, "SELECT token_floor FROM retention_policy"))
	require.Zero(t, pruneCount(t, s, "SELECT count(*) FROM leases WHERE workflow_id='winner'"))
	require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM work_queue WHERE workflow_id='live' AND state='pending' AND business_key IS NOT NULL"))
	result, err := s.DispatchOutcome(ctx, "winner", item.claimSeq)
	require.NoError(t, err)
	require.Equal(t, DispositionDone, result.Disposition)
	replay, err := s.EnqueueOrJoin(ctx, orig)
	require.NoError(t, err)
	require.True(t, replay.Replayed)
	require.Equal(t, "winner", replay.WorkflowID)
	o := c.opts()
	o.MaxRows = 6
	o.ReplayWindow = 48 * time.Hour
	p, err = peer.expireReceipts(ctx, o, nil)
	require.NoError(t, err)
	require.Zero(t, p.Expired)
	o.ReplayWindow = 0
	p, err = peer.expireReceipts(ctx, o, nil)
	require.NoError(t, err)
	require.Zero(t, p.Expired)
	c.advance(24 * time.Hour)
	o.DryRun = true
	dry, err := peer.expireReceipts(ctx, o, nil)
	require.NoError(t, err)
	require.Equal(t, 3, dry.Expired)
	require.Equal(t, 6, dry.Rows)
	require.NotNil(t, dry.Next)
	require.EqualValues(t, 8, pruneCount(t, s, "SELECT count(*) FROM admission_receipts WHERE workflow_id='winner'"))
	o.DryRun = false
	var next *pruneCursor
	for i := 0; i < 3; i++ {
		p, err = peer.expireReceipts(ctx, o, next)
		require.NoError(t, err)
		require.Equal(t, 3, p.Expired)
		require.Equal(t, 6, p.Rows)
		next = p.Next
		require.Equal(t, i == 2, next == nil)
	}
	_, err = s.DispatchOutcome(ctx, "winner", item.claimSeq)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.EnqueueOrJoin(ctx, orig)
	require.ErrorIs(t, err, errRetiredID)
	require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM admission_receipts"))
	require.Zero(t, pruneCount(t, s, "SELECT count(*) FROM retention_expiry"))
}

func TestPrune_Schedule(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t, WithMultiProcess())
	_, err := s.CreateSchedule(mustSpec(t)(NewOneshotSchedule("once", "job", c.wall.Now())))
	require.NoError(t, err)
	ok, err := s.fireDueLocked(ctx, "once", "p")
	require.NoError(t, err)
	require.True(t, ok)
	before := decisions(t, s, "once")
	require.Len(t, before, 1)
	ok, err = s.CancelPending(before[0].WorkflowID)
	require.NoError(t, err)
	require.True(t, ok)
	old := pruneCount(t, s, "SELECT count(*) FROM leases")
	require.Positive(t, old)
	c.advance(25 * time.Hour)
	p, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Retired)
	require.Equal(t, before, decisions(t, s, "once"))
	require.Equal(t, old, pruneCount(t, s, "SELECT count(*) FROM leases"))
}

func TestPrune_Competition(t *testing.T) {
	ctx := t.Context()
	a, c := sweepFixture(t)
	b := directTestStore(t, a.path)
	c.bind(b)
	for _, id := range []string{"one", "two", "three"} {
		require.NoError(t, retentionWorkflow(t, a, id).Execute(ctx))
	}
	c.advance(25 * time.Hour)
	o := c.opts()
	o.MaxFamilies = 1
	first, err := a.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Equal(t, 1, first.Retired)
	require.NotNil(t, first.Next)
	require.NoError(t, retentionWorkflow(t, b, "late").Execute(ctx))
	c.advance(25 * time.Hour)
	type result struct {
		page prunePage
		err  error
	}
	out := make(chan result, 2)
	for _, s := range []*SQLiteStore{a, b} {
		go func() { p, e := s.pruneFamilies(ctx, o, first.Next); out <- result{p, e} }()
	}
	for range 2 {
		r := <-out
		require.NoError(t, r.err)
		require.Equal(t, 1, r.page.Retired)
	}
	again, err := a.pruneFamilies(ctx, o, first.Next)
	require.NoError(t, err)
	require.Zero(t, again.Retired)
	require.Positive(t, retainedSequence(t, a, "late"))
	require.EqualValues(t, 3, pruneCount(t, a, "SELECT count(*) FROM retired_ids"))
}

func TestPrune_Family(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	child := childProducing(t, "value", nil)
	var calls atomic.Int32
	w := parkedParent(t, s, "parent", child, &calls)
	require.ErrorIs(t, w.Execute(ctx), ErrSuspended)
	runChildOutOfBand(t, s, "parent", "sub", child)
	c.advance(25 * time.Hour)
	p, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Zero(t, p.Retired)
	require.NoError(t, w.DeliverAndResume(ctx, SubWorkflowCompletionSignal("sub", "signal")))
	require.Positive(t, retainedSequence(t, s, "parent"))
	require.NoError(t, retentionWorkflow(t, s, "small").Execute(ctx))
	c.advance(25 * time.Hour)
	o := c.opts()
	o.MaxRows = 20
	p, err = s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"parent"}, p.Oversized)
	require.Equal(t, 1, p.Retired)
	require.EqualValues(t, 2, pruneCount(t, s, "SELECT count(*) FROM family_members"))
	p, err = s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Retired)
	require.EqualValues(t, 3, pruneCount(t, s, "SELECT count(*) FROM retired_ids"))
	require.Zero(t, pruneCount(t, s, "SELECT count(*) FROM family_delivery"))
}

func TestPrune_Clock(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	peer := directTestStore(t, s.path)
	c.bind(peer)
	require.NoError(t, retentionWorkflow(t, s, "clock").Execute(ctx))
	c.advance(23 * time.Hour)
	c.wall.Advance(50 * time.Minute)
	p, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Zero(t, p.Retired)
	c.wall.Advance(50 * time.Minute)
	o := c.opts()
	o.DryRun = true
	version := pruneVersion(t, s)
	before := version()
	_, err = s.pruneFamilies(ctx, o, nil)
	require.ErrorIs(t, err, errRetentionClock)
	require.Equal(t, before, version())
	_, err = peer.expireReceipts(ctx, c.opts(), nil)
	require.ErrorIs(t, err, errRetentionClock)
	c.wall.Advance(-100 * time.Minute)
	c.advance(3 * time.Hour)
	_, err = s.pruneFamilies(ctx, c.opts(), nil)
	require.ErrorIs(t, err, errRetentionClock)
	require.NoError(t, peer.confirmClock(ctx, c.wall.Now()))
	p, err = s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Retired, "verified date survived re-attestation")
	c.wall.Advance(-time.Second)
	_, err = s.pruneFamilies(ctx, c.opts(), nil)
	require.ErrorIs(t, err, errRetentionClock)
	require.EqualValues(t, 1, pruneCount(t, peer, "SELECT suspended FROM retention_clock"))
}

func TestPrune_Promise(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	w := retentionWorkflow(t, s, "promise")
	require.NoError(t, w.Execute(ctx))
	o := c.opts()
	o.ReplayWindow = 72 * time.Hour
	p, err := s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Zero(t, p.Retired)
	c.advance(2 * time.Hour)
	require.NoError(t, w.Execute(ctx))
	stamp := c.wall.Now()
	c.advance(71 * time.Hour)
	p, err = s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Zero(t, p.Retired)
	c.advance(time.Hour)
	o = c.opts()
	o.FinishedBefore = stamp
	p, err = s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Zero(t, p.Retired)
	o.FinishedBefore = stamp.Add(time.Nanosecond)
	p, err = s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Retired)
}

func TestPrune_Frozen(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	for _, id := range []string{"a", "b"} {
		require.NoError(t, retentionWorkflow(t, s, id).Execute(ctx))
	}
	o := c.opts()
	o.MaxFamilies = 1
	p, err := s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.NotNil(t, p.Next)
	require.Zero(t, p.Retired)
	c.advance(26 * time.Hour)
	old := p.Next
	p, err = s.pruneFamilies(ctx, o, old)
	require.NoError(t, err)
	require.Zero(t, p.Retired)
	require.Nil(t, p.Next)
	bad := o
	bad.DryRun = true
	_, err = s.pruneFamilies(ctx, bad, old)
	require.ErrorIs(t, err, ErrValidation)
	require.NoError(t, s.confirmClock(ctx, c.wall.Now()))
	_, err = s.pruneFamilies(ctx, o, old)
	require.ErrorIs(t, err, ErrValidation)
	for _, edit := range []func(*pruneOptions){
		func(v *pruneOptions) { v.MaxRows = 0 }, func(v *pruneOptions) { v.MaxRows = maxSweepRows + 1 },
		func(v *pruneOptions) { v.MaxFamilies = 0 }, func(v *pruneOptions) { v.MaxFamilies = maxSweepCandidates + 1 },
		func(v *pruneOptions) { v.FinishedBefore = time.Time{} }, func(v *pruneOptions) { v.ReplayWindow = -1 },
		func(v *pruneOptions) { v.ReplayWindow = 1<<63 - 1 },
	} {
		v := o
		edit(&v)
		_, err = s.pruneFamilies(ctx, v, nil)
		require.ErrorIs(t, err, ErrValidation)
	}
}

func TestPrune_QueuedLedger(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t, WithMultiProcess())
	var calls atomic.Int32
	reg := qeRegistry(t, &calls, 0, ddPolicy(2), nil)
	_, err := s.Enqueue("q", "qd", nil)
	require.NoError(t, err)
	result, err := RunNextResult(ctx, s, reg, "worker")
	require.NoError(t, err)
	require.Equal(t, DispositionDone, result.Disposition)
	require.Positive(t, retainedSequence(t, s, "q"))
	require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM ready_runs"))
	c.advance(retentionFloor)
	// Simulate older/missing invalidation code. Deletion must authenticate
	// the binding again even if publication survived.
	tx, err := s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck // also on fatal assertion
	var original string
	require.NoError(t, tx.QueryRow("SELECT manifest FROM attempt_runs WHERE workflow_id='q'").Scan(&original))
	restore := suspendRetentionGuards(t, tx, "trg_retention_invalidate_attempt_runs_UPDATE", "trg_attempt_runs_manifest_v1")
	_, err = tx.Exec("UPDATE attempt_runs SET manifest=hex(zeroblob(32)) WHERE workflow_id='q'")
	require.NoError(t, err)
	restore()
	require.NoError(t, tx.Commit())
	require.Positive(t, retainedSequence(t, s, "q"))
	p, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Zero(t, p.Retired)
	tx, err = s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck // also on fatal assertion
	restore = suspendRetentionGuards(t, tx, "trg_retention_invalidate_attempt_runs_UPDATE", "trg_attempt_runs_manifest_v1")
	_, err = tx.Exec("UPDATE attempt_runs SET manifest=? WHERE workflow_id='q'", original)
	require.NoError(t, err)
	restore()
	require.NoError(t, tx.Commit())
	p, err = s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Retired)
	require.Zero(t, pruneCount(t, s, "SELECT count(*) FROM ready_runs"))
	require.Zero(t, pruneCount(t, s, "SELECT count(*) FROM leases"))
	require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM attempt_runs WHERE removed_through>0"))
	require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM dispatch_receipts"))
}

func TestPrune_RollbackAndResume(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t, SQLiteBatched(3))
	for _, id := range []string{"a", "b"} {
		require.NoError(t, retentionWorkflow(t, s, id).Execute(ctx))
	}
	c.advance(retentionFloor)
	_, err := s.db.Exec(`CREATE TRIGGER skip_node BEFORE DELETE ON nodes WHEN OLD.workflow_id='b' BEGIN SELECT RAISE(ABORT,'write failure'); END`)
	require.NoError(t, err)
	s.barrierOwed = true
	o := c.opts()
	o.DryRun = true
	estimate, err := s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.True(t, s.barrierOwed)
	require.Equal(t, 2, estimate.Retired)
	o.DryRun = false
	p, err := s.pruneFamilies(ctx, o, nil)
	require.ErrorContains(t, err, "write failure")
	require.Equal(t, 1, p.Retired)
	require.False(t, s.barrierOwed)
	require.NotNil(t, p.Next)
	require.Positive(t, retainedSequence(t, s, "b"))
	require.Zero(t, pruneCount(t, s, "SELECT count(*) FROM retention_scope"))
	_, err = s.db.Exec("DROP TRIGGER skip_node")
	require.NoError(t, err)
	last, err := s.pruneFamilies(ctx, o, p.Next)
	require.NoError(t, err)
	require.Equal(t, 1, last.Retired)
	require.Equal(t, estimate.Rows, p.Rows+last.Rows)
}

func TestPrune_Remainder(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	for _, id := range []string{"a", "b"} {
		require.NoError(t, retentionWorkflow(t, s, id).Execute(ctx))
	}
	c.advance(retentionFloor)
	o := c.opts()
	o.MaxRows = 21
	p, err := s.pruneFamilies(ctx, o, nil)
	require.NoError(t, err)
	require.Empty(t, p.Oversized)
	require.Equal(t, 1, p.Retired)
	require.NotNil(t, p.Next)
	require.Positive(t, retainedSequence(t, s, "b"))
	last, err := s.pruneFamilies(ctx, o, p.Next)
	require.NoError(t, err)
	require.Equal(t, 1, last.Retired)
	require.Nil(t, last.Next)
}

func TestPrune_PrepareReplay(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	ref, err := s.PrepareDrive(ctx, preparedID)
	require.NoError(t, err)
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("n").WithAction(readyNoop())
	w := readyWF(t, g, s)
	st, err := w.ExecuteDrive(ctx, ref)
	require.NoError(t, err)
	require.True(t, st.Terminal)
	const raw = directPrefix + "raw"
	require.NoError(t, retentionWorkflow(t, s, raw).Execute(ctx))
	c.advance(25 * time.Hour)
	p, err := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, err)
	require.Equal(t, 2, p.Retired)
	peer := directTestStore(t, s.path)
	recovered, err := peer.PrepareDrive(ctx, preparedID)
	require.NoError(t, err)
	require.Equal(t, ref, recovered)
	got, err := peer.DriveStatus(ctx, recovered)
	require.NoError(t, err)
	require.Equal(t, st, got)
	got, err = w.ExecuteDrive(ctx, recovered)
	require.NoError(t, err)
	require.Equal(t, st, got)
	noRef, err := peer.PrepareDrive(ctx, raw)
	require.ErrorIs(t, err, ErrRetiredID)
	require.Zero(t, noRef)
}
