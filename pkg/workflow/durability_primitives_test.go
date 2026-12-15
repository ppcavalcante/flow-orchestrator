package workflow

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"
)

// M26 R3 prerequisites: three defects in the durability primitives the ready-node executor builds on (found by the
// R3 design review, reproduced before any R3 code existed).

// A drive's writes are fenced by the claim it STARTED under: after the same handle reclaims the workflow (a new
// token), every write path of the older drive is refused.
func TestDriveFence_SameHandleReclaimFencesTheOlderDrive(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	_, err := s.Enqueue("w", "job", nil)
	require.NoError(t, err)
	a, err := s.ClaimNext("A")
	require.NoError(t, err)
	fenceA := mustBind(t, s, "w")
	require.Equal(t, claimedFence("w", a.Token, nil), fenceA)
	d := NewWorkflowData("w")
	d.SetNodeStatus("n", Completed)
	require.NoError(t, s.saveDeltaBound(ChangeSet{Nodes: []string{"n"}}, d, fenceA), "the live drive writes")

	clk.Advance(6 * time.Second)
	b, err := s.ClaimNext("B")
	require.NoError(t, err)
	require.Greater(t, b.Token, a.Token)
	for name, write := range map[string]func() error{
		"delta":    func() error { return s.saveDeltaBound(ChangeSet{Nodes: []string{"n"}}, d, fenceA) },
		"full":     func() error { return s.saveCheckpointBound(d, fenceA) },
		"save":     func() error { return s.saveBound(d, fenceA) },
		"identity": func() error { return s.saveIfIdentityBound(d, 0, fenceA) },
		"verify":   func() error { return s.verifyOwnershipBound("w", fenceA) },
	} {
		assert.ErrorIs(t, write(), ErrFencedOut, name)
	}
	require.NoError(t, s.saveDeltaBound(ChangeSet{Nodes: []string{"n"}}, d, mustBind(t, s, "w")), "the new drive writes")
	assert.NoError(t, s.SaveDeltaCheckpoint(ChangeSet{Nodes: []string{"n"}}, d), "unbound: the handle's current claim")
}

// End to end: a drive whose claim the same handle re-takes mid-run cannot checkpoint its later results.
func TestDriveFence_ReclaimMidDriveStopsTheOlderDrive(t *testing.T) {
	orig := leaseHeartbeatIntervalForTest
	leaseHeartbeatIntervalForTest = time.Hour // no renewal: the claim lapses on the fake clock
	t.Cleanup(func() { leaseHeartbeatIntervalForTest = orig })
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	entered, release := make(chan struct{}), make(chan struct{})
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", builtJob(t, func(b *WorkflowBuilder) {
		b.AddNode("slow").WithAction(ActionFunc(func(context.Context, *WorkflowData) error {
			close(entered)
			<-release
			return nil
		}))
	})))
	_, err := s.Enqueue("w", "job", nil)
	require.NoError(t, err)
	type out struct {
		res DispatchResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := RunNextResult(context.Background(), s, reg, "A")
		done <- out{res, err}
	}()
	<-entered
	clk.Advance(6 * time.Second)
	b, err := s.ClaimNext("B") // the same handle takes the workflow over
	require.NoError(t, err)
	require.Equal(t, "w", b.WorkflowID)
	close(release)
	o := <-done
	require.Truef(t, o.err == nil || errors.Is(o.err, ErrFencedOut), "%v", o.err)
	assert.Equal(t, DispositionSuperseded, o.res.Disposition)
	saved, err := s.Load("w")
	if err == nil {
		status, _ := saved.GetNodeStatus("slow")
		assert.NotEqual(t, Completed, status, "the superseded drive's result was not written")
	} else {
		require.ErrorIs(t, err, ErrNotFound)
	}
}

// countBarriers counts the Batched durability barriers for one test; while *fail is non-nil they fail with it.
func countBarriers(t *testing.T) (*int, *error) {
	t.Helper()
	n, fail := new(int), new(error)
	durabilityBarrierHook = func(*sql.Conn) error { *n++; return *fail }
	t.Cleanup(func() { durabilityBarrierHook = nil })
	return n, fail
}

// pinWAL holds a read snapshot on a second handle, so a TRUNCATE checkpoint by s cannot complete.
func pinWAL(t *testing.T, s, reader *SQLiteStore) {
	t.Helper()
	_, err := s.db.Exec("PRAGMA busy_timeout=1")
	require.NoError(t, err)
	rows, err := reader.db.Query("SELECT name FROM sqlite_master")
	require.NoError(t, err)
	require.True(t, rows.Next())
	t.Cleanup(func() { _ = rows.Close() }) //nolint:errcheck // test cleanup
}

// A reader that pins the WAL makes the checkpoint incomplete. Strict commits were synced already, so Sync succeeds
// with no barrier; Batched passes the barrier (a synchronous=FULL commit) and fails with ErrIO only when it fails.
func TestSync_ReaderPinnedWALIsMadeDurableNotReportedBusy(t *testing.T) {
	for name, mode := range map[string]SQLiteOption{"strict": SQLiteStrict(), "batched": SQLiteBatched(100)} {
		t.Run(name, func(t *testing.T) {
			h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)), mode)
			s := h[0]
			pinWAL(t, s, h[1])
			d := NewWorkflowData("w")
			d.SetNodeStatus("n", Completed)
			require.NoError(t, s.SaveDeltaCheckpoint(ChangeSet{Nodes: []string{"n"}}, d))
			barriers, fail := countBarriers(t)
			require.NoError(t, s.Sync("w"))
			if name == "strict" {
				assert.Zero(t, *barriers)
				return
			}
			assert.Equal(t, 1, *barriers, "the frames the checkpoint could not copy were synced")
			*fail = errFaultInjected
			require.ErrorIs(t, s.Sync("w"), ErrIO)
		})
	}
}

// The barrier is a real SQLite commit on the writer connection made with synchronous=FULL: it rewrites its row, and
// the connection is back at synchronous=NORMAL afterwards.
func TestBarrier_IsASQLiteCommitAndRestoresNormal(t *testing.T) {
	s := openSharedLeaseStores(t, 1, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(100))[0]
	var during []int
	durabilityBarrierHook = func(conn *sql.Conn) error {
		var v int
		err := conn.QueryRowContext(context.Background(), `PRAGMA synchronous`).Scan(&v)
		during = append(during, v)
		return err
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	defer func() { assert.Equal(t, []int{2, 2}, during, "FULL during the barrier commit") }()
	for want := 1; want <= 2; want++ {
		require.NoError(t, s.Save(NewWorkflowData("w")))
		var n, sync int
		require.NoError(t, s.db.QueryRow(`SELECT n FROM durability_barrier WHERE id = 1`).Scan(&n))
		require.NoError(t, s.db.QueryRow(`PRAGMA synchronous`).Scan(&sync))
		assert.Equal(t, want, n)
		assert.Equal(t, 1, sync, "NORMAL")
	}
}

// Batched(K) passes the durability barrier on a handle's first commit of a workflow and on every Kth commit even
// while a reader pins the WAL, so at most K commits are ever unconfirmed.
func TestBatched_EveryKthCommitIsDurableUnderAPinnedReader(t *testing.T) {
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(2))
	s := h[0]
	require.NoError(t, s.Sync("w"))
	pinWAL(t, s, h[1])
	barriers, _ := countBarriers(t)
	d := NewWorkflowData("w")
	for i := range 6 {
		d.Set("level", i)
		require.NoError(t, s.SaveCheckpoint(d))
	}
	assert.Equal(t, 1+3, *barriers)
}

// A failed boundary barrier stays owed: the next commit pays it first, and writes nothing while it cannot.
func TestBatched_FailedBarrierIsPaidBeforeMoreProgress(t *testing.T) {
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(2))
	s := h[0]
	pinWAL(t, s, h[1])
	barriers, fail := countBarriers(t)
	d := NewWorkflowData("w")
	d.Set("level", 1)
	require.NoError(t, s.SaveCheckpoint(d))
	*fail = errFaultInjected
	d.Set("level", 2)
	require.ErrorIs(t, s.SaveCheckpoint(d), ErrIO)
	d.Set("level", 3)
	require.ErrorIs(t, s.SaveCheckpoint(d), ErrIO, "no progress past an unconfirmed boundary")
	loaded, err := s.Load("w")
	require.NoError(t, err)
	v, _ := loaded.Get("level")
	assert.EqualValues(t, 2, v, "level 3 was not written")
	*fail = nil
	before := *barriers
	require.NoError(t, s.SaveCheckpoint(d))
	assert.Equal(t, before+1, *barriers, "the owed barrier was paid")
}

// A takeover on another handle passes a barrier before its first commit, so it never adds its own K commits on top
// of the unconfirmed ones it inherits.
func TestBatched_TakeoverOnAnotherHandleStartsFromADurableBaseline(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 4, clk, SQLiteBatched(2))
	pinWAL(t, h[0], h[3])
	barriers, _ := countBarriers(t)
	d := NewWorkflowData("w")
	for i, s := range h[:3] {
		_, err := s.db.Exec("PRAGMA busy_timeout=1")
		require.NoError(t, err)
		_, err = s.Claim(context.Background(), "w", []string{"A", "B", "C"}[i])
		require.NoError(t, err)
		d.Set("level", i)
		require.NoError(t, s.SaveCheckpoint(d))
		clk.Advance(6 * time.Second)
	}
	assert.Equal(t, 3, *barriers)
}

// A full Save whose barrier fails still leaves the incremental baseline matching what it committed.
func TestSave_FailedBarrierKeepsTheShadowInStep(t *testing.T) {
	s := mkFaultStore(t, SQLiteBatched(10))
	a := NewWorkflowData("w")
	a.Set("v", "old")
	require.NoError(t, s.Save(a))
	b := NewWorkflowData("w")
	b.Set("v", "new")
	_, fail := countBarriers(t)
	*fail = errFaultInjected
	require.ErrorIs(t, s.Save(b), ErrIO)
	*fail = nil
	require.NoError(t, s.SaveCheckpoint(a))
	d, err := s.Load("w")
	require.NoError(t, err)
	v, _ := d.Get("v")
	assert.Equal(t, "old", v)
}

// A boundary whose barrier fails reports ErrIO to the committing caller (the drive stops at its committed frontier).
func TestBatched_BoundaryBarrierFailureIsErrIO(t *testing.T) {
	s := mkFaultStore(t, SQLiteBatched(2))
	d := NewWorkflowData("w")
	require.NoError(t, s.SaveCheckpoint(d))
	disarm := armFault(&faultPlan{kind: "query", sqlSubstr: "wal_checkpoint", err: errFaultInjected})
	defer disarm()
	require.ErrorIs(t, s.SaveCheckpoint(d), ErrIO)
}

// A full Save (a run's final save) is durable under Batched: it passes the barrier. Strict commits are durable already.
func TestSave_BatchedFullSaveIsDurable(t *testing.T) {
	for name, want := range map[string]int{"strict": 0, "batched": 1} {
		t.Run(name, func(t *testing.T) {
			mode := SQLiteStrict()
			if want == 1 {
				mode = SQLiteBatched(100)
			}
			s := openSharedLeaseStores(t, 1, NewFakeClock(time.Unix(1000, 0)), mode)[0]
			barriers, _ := countBarriers(t)
			require.NoError(t, s.Save(NewWorkflowData("w")))
			assert.Equal(t, want, *barriers)
		})
	}
}

// A Strict park under a reader that pins the WAL parks (it does not fail the run and dead-letter it).
func TestDispatch_StrictParkUnderAPinnedReaderParks(t *testing.T) {
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	s := h[0]
	_, err := s.Enqueue("w", "job", nil)
	require.NoError(t, err)
	pinWAL(t, s, h[1])
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", builtJob(t, func(b *WorkflowBuilder) { b.AddWaitForSignal("wait", "go") })))
	r, err := dispatch(context.Background(), s, reg, "A", "", "", 1)
	require.Equal(t, DispositionParked, r.Disposition, "%v", err)
	d, err := s.Load("w")
	require.NoError(t, err)
	st, _ := d.GetNodeStatus("wait")
	assert.Equal(t, Waiting, st)
}

// A claim taken while dispatch builds the graph (the claimed run's lease lapsed meanwhile) fences the whole run: the
// input seed and the drive use the claim dispatch took, never the handle's newer one.
func TestDriveFence_ReclaimDuringFactoryFencesTheClaimedRun(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	_, err := s.Enqueue("w", "job", []byte(`{"k":true}`))
	require.NoError(t, err)
	reg := NewRegistry()
	ran := false
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		clk.Advance(6 * time.Second)
		if _, err := s.ClaimNext("B"); err != nil {
			return nil, err
		}
		b := NewWorkflowBuilder()
		b.AddNode("n").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { ran = true; return nil }))
		return b.Build()
	}))
	r, err := RunNextResult(context.Background(), s, reg, "A")
	require.Equal(t, DispositionSuperseded, r.Disposition, "%v", err)
	assert.False(t, ran)
	_, err = s.Load("w")
	assert.ErrorIs(t, err, ErrNotFound)
}

// A parent whose claim is superseded while it runs a child neither enqueues the child (queued) nor writes the child's
// journal (inline).
func TestDriveFence_SupersededParentWritesNoChildWork(t *testing.T) {
	for _, queued := range []bool{false, true} {
		t.Run(map[bool]string{true: "queued", false: "inline"}[queued], func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1000, 0))
			s := openSharedLeaseStores(t, 1, clk)[0]
			_, err := s.Enqueue("w", "job", nil)
			require.NoError(t, err)
			reg := NewRegistry()
			reclaim := func() error { clk.Advance(6 * time.Second); _, err := s.ClaimNext("B", "job"); return err }
			require.NoError(t, reg.Register("child", func() (*DAG, error) {
				if e := reclaim(); e != nil {
					return nil, e
				}
				return okJob()()
			}))
			child, err := builtJob(t, func(b *WorkflowBuilder) {
				b.AddNode("n").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return reclaim() }))
			})()
			require.NoError(t, err)
			require.NoError(t, reg.Register("job", builtJob(t, func(b *WorkflowBuilder) {
				if queued {
					b.AddSubWorkflowQueued("sub", "child")
				} else {
					b.AddSubWorkflow("sub", child)
				}
			})))
			r, err := RunNextResult(context.Background(), s, reg, "A")
			require.Equal(t, DispositionSuperseded, r.Disposition, "%v", err)
			cid := SubWorkflowChildID("w", "sub")
			if queued {
				_, exists, err := s.queueTerminalState(cid)
				require.NoError(t, err)
				assert.False(t, exists, "no child was enqueued")
			} else {
				_, err := s.Load(cid)
				assert.ErrorIs(t, err, ErrNotFound)
			}
		})
	}
}

// A drive's acknowledgement deletes its consumed signals only while it still holds its claim: a successor that
// re-delivered the same signal id keeps it.
func TestDriveFence_AckAfterReclaimKeepsTheSuccessorSignal(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	ctx := context.Background()
	_, err := s.Claim(ctx, "w", "A")
	require.NoError(t, err)
	f := mustBind(t, s, "w")
	require.NoError(t, s.DeliverSignal("w", Signal{ID: "event", Name: "go", Payload: "first"}))
	clk.Advance(6 * time.Second)
	_, err = s.Claim(ctx, "w", "B")
	require.NoError(t, err)
	require.NoError(t, s.DeliverSignal("w", Signal{ID: "event", Name: "go", Payload: "second"}))

	require.ErrorIs(t, s.ackSignalsBound("w", []string{"event"}, f), ErrFencedOut)
	box, err := s.TakeSignals("w")
	require.NoError(t, err)
	assert.Len(t, box, 1)

	require.NoError(t, s.ackSignalsBound("w", []string{"event"}, mustBind(t, s, "w")))
	box, err = s.TakeSignals("w")
	require.NoError(t, err)
	assert.Empty(t, box)
}

type saveRefusingStore struct{ *SQLiteStore }

func (s *saveRefusingStore) Save(*WorkflowData) error { return ErrValidation }

// A store that embeds *SQLiteStore keeps its own Save: drive binding applies only to the concrete store.
func TestDriveFence_DecoratorKeepsItsSaveOverride(t *testing.T) {
	s := mkFaultStore(t)
	dag, err := okJob()()
	require.NoError(t, err)
	w := &Workflow{WorkflowID: "w", Store: &saveRefusingStore{s}, dag: dag}
	assert.ErrorIs(t, w.Execute(context.Background()), ErrValidation)
}

// A skipped journal write is corruption, not retryable I/O: dispatch does not requeue the run.
func TestJournalWrite_SkippedRowIsNotRetried(t *testing.T) {
	s := mkDispatchStore(t)
	_, err := s.Enqueue("w", "job", nil)
	require.NoError(t, err)
	_, err = s.db.Exec("CREATE TRIGGER skip_row BEFORE INSERT ON nodes BEGIN SELECT RAISE(IGNORE); END")
	require.NoError(t, err)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", okJob()))
	r, err := RunNextResult(context.Background(), s, reg, "A")
	require.ErrorIs(t, err, ErrCorruptData)
	assert.NotErrorIs(t, err, ErrIO)
	assert.NotEqual(t, DispositionRequeued, r.Disposition)
}

// A journal row write that does not happen fails the checkpoint and rolls it back, on every write path.
func TestJournalWrite_SkippedRowFailsTheCheckpoint(t *testing.T) {
	cases := map[string]struct {
		trigger string
		write   func(s *SQLiteStore, d *WorkflowData) error
	}{
		"delta data": {"data_kv", func(s *SQLiteStore, d *WorkflowData) error {
			return s.SaveDeltaCheckpoint(ChangeSet{Nodes: []string{"n"}, DataKeys: []string{"result"}}, d)
		}},
		"delta status": {"nodes", func(s *SQLiteStore, d *WorkflowData) error {
			return s.SaveDeltaCheckpoint(ChangeSet{Nodes: []string{"n"}, DataKeys: []string{"result"}}, d)
		}},
		"incremental data": {"data_kv", func(s *SQLiteStore, d *WorkflowData) error { return s.SaveCheckpoint(d) }},
		"full data":        {"data_kv", func(s *SQLiteStore, d *WorkflowData) error { return s.Save(d) }},
		"full status":      {"nodes", func(s *SQLiteStore, d *WorkflowData) error { return s.Save(d) }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := mkSchedStore(t, NewFakeClock(time.Unix(1000, 0)))
			_, err := s.db.Exec("CREATE TRIGGER skip_row BEFORE INSERT ON " + tc.trigger + " BEGIN SELECT RAISE(IGNORE); END")
			require.NoError(t, err)
			d := NewWorkflowData("w")
			d.SetNodeStatus("n", Completed)
			d.Set("result", "ok")
			require.ErrorIs(t, tc.write(s, d), ErrCorruptData)
			_, err = s.Load("w")
			require.ErrorIs(t, err, ErrNotFound, "nothing of the checkpoint committed")
		})
	}
}

// A drive that started without a claim stops writing once another owner claims the workflow.
func TestDriveFence_UnclaimedDriveIsRefusedOnceTheWorkflowIsClaimed(t *testing.T) {
	s := openSharedLeaseStores(t, 1, NewFakeClock(time.Unix(1000, 0)))[0]
	dag, err := builtJob(t, func(b *WorkflowBuilder) {
		b.AddNode("n").WithAction(ActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			_, err := s.Claim(ctx, "w", "B")
			return err
		}))
	})()
	require.NoError(t, err)
	w := &Workflow{WorkflowID: "w", Store: s, dag: dag}
	require.ErrorIs(t, w.Execute(context.Background()), ErrFencedOut)
	if d, err := s.Load("w"); err == nil {
		st, _ := d.GetNodeStatus("n")
		assert.NotEqual(t, Completed, st)
	}
}

// The drive acknowledges its consumed signals under its claim: when a reclaim commits together with the drive's final
// save (simulated by a trigger), the acknowledgement that follows deletes nothing.
func TestDriveFence_DriveAckIsFencedByItsClaim(t *testing.T) {
	s := openSharedLeaseStores(t, 1, NewFakeClock(time.Unix(1000, 0)))[0]
	ctx := context.Background()
	_, err := s.Claim(ctx, "w", "A")
	require.NoError(t, err)
	require.NoError(t, s.DeliverSignal("w", Signal{ID: "event", Name: "go", Payload: "first"}))
	_, err = s.db.Exec(`CREATE TRIGGER reclaim_at_final_save AFTER DELETE ON nodes
		WHEN OLD.workflow_id = 'w' AND OLD.node_name = 'wait' AND OLD.status = 'completed'
		BEGIN UPDATE leases SET fencing_token = fencing_token + 1, lease_rev = lease_rev + 1 WHERE workflow_id = 'w'; END`)
	require.NoError(t, err)
	dag, err := builtJob(t, func(b *WorkflowBuilder) { b.AddWaitForSignal("wait", "go") })()
	require.NoError(t, err)
	w := &Workflow{WorkflowID: "w", Store: s, dag: dag}
	require.NoError(t, w.Execute(ctx))
	box, err := s.TakeSignals("w")
	require.NoError(t, err)
	assert.Len(t, box, 1, "the superseded drive acknowledged nothing")
}

// Without an input to seed, the claimed run itself is fenced by the claim dispatch took.
func TestDriveFence_ReclaimDuringFactoryFencesARunWithoutInput(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	_, err := s.Enqueue("w", "job", nil)
	require.NoError(t, err)
	reg := NewRegistry()
	ran := false
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		clk.Advance(6 * time.Second)
		if _, err := s.ClaimNext("B"); err != nil {
			return nil, err
		}
		b := NewWorkflowBuilder()
		b.AddNode("n").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { ran = true; return nil }))
		return b.Build()
	}))
	r, err := RunNextResult(context.Background(), s, reg, "A")
	require.Equal(t, DispositionSuperseded, r.Disposition, "%v", err)
	assert.False(t, ran)
}

func mustBind(t *testing.T, s *SQLiteStore, id string) driveFence {
	t.Helper()
	f, err := s.bindDrive(id, nil)
	require.NoError(t, err)
	return f
}

// An unclaimed parent whose workflow is claimed while it runs a child neither enqueues the child nor writes its journal.
func TestDriveFence_UnclaimedParentClaimedMidChildWritesNoChildWork(t *testing.T) {
	for _, queued := range []bool{false, true} {
		t.Run(map[bool]string{true: "queued", false: "inline"}[queued], func(t *testing.T) {
			s := openSharedLeaseStores(t, 1, NewFakeClock(time.Unix(1000, 0)))[0]
			take := func() error { _, err := s.Claim(context.Background(), "w", "B"); return err }
			reg := NewRegistry()
			require.NoError(t, reg.Register("child", func() (*DAG, error) {
				if e := take(); e != nil {
					return nil, e
				}
				return okJob()()
			}))
			child, err := builtJob(t, func(b *WorkflowBuilder) {
				b.AddNode("n").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return take() }))
			})()
			require.NoError(t, err)
			dag, err := builtJob(t, func(b *WorkflowBuilder) {
				if queued {
					b.AddSubWorkflowQueued("sub", "child")
				} else {
					b.AddSubWorkflow("sub", child)
				}
			})()
			require.NoError(t, err)
			w := &Workflow{WorkflowID: "w", Store: s, dag: dag, registry: reg}
			require.ErrorIs(t, w.Execute(context.Background()), ErrFencedOut)
			cid := SubWorkflowChildID("w", "sub")
			if queued {
				_, exists, err := s.queueTerminalState(cid)
				require.NoError(t, err)
				assert.False(t, exists)
			} else {
				_, err := s.Load(cid)
				assert.ErrorIs(t, err, ErrNotFound)
			}
		})
	}
}

// An unclaimed drive is bound to the lease generation it saw: a claim taken and released meanwhile still fences it.
func TestDriveFence_UnclaimedDriveIsRefusedAfterAClaimAndRelease(t *testing.T) {
	ss := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	a, b := ss[0], ss[1]
	dag, err := builtJob(t, func(bb *WorkflowBuilder) {
		bb.AddNode("n").WithAction(ActionFunc(func(ctx context.Context, d *WorkflowData) error {
			token, e := b.Claim(ctx, "w", "B")
			if e != nil {
				return e
			}
			successor := NewWorkflowData("w")
			successor.Set("v", "B")
			successor.SetNodeStatus("n", Completed)
			if e := b.Save(successor); e != nil {
				return e
			}
			if e := b.Release("w", token); e != nil {
				return e
			}
			d.Set("v", "A")
			return nil
		}))
	})()
	require.NoError(t, err)
	w := &Workflow{WorkflowID: "w", Store: a, dag: dag}
	assert.ErrorIs(t, w.Execute(context.Background()), ErrFencedOut)
	saved, err := b.Load("w")
	require.NoError(t, err)
	v, _ := saved.Get("v")
	assert.Equal(t, "B", v)
}

// A drive started by a host action on another database inherits nothing from the action's drive.
func TestDriveFence_UnrelatedDriveOnAnotherStoreInheritsNothing(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	a := openSharedLeaseStores(t, 1, clk)[0]
	b := openSharedLeaseStores(t, 1, clk)[0]
	child, err := okJob()()
	require.NoError(t, err)
	other := (&Workflow{WorkflowID: "other", Store: b, dag: child}).WithMultiProcessLocker("B")
	dag, err := builtJob(t, func(bb *WorkflowBuilder) {
		bb.AddNode("n").WithAction(ActionFunc(func(ctx context.Context, _ *WorkflowData) error { return other.Execute(ctx) }))
	})()
	require.NoError(t, err)
	w := (&Workflow{WorkflowID: "w", Store: a, dag: dag}).WithMultiProcessLocker("A")
	require.NoError(t, w.Execute(context.Background()))
}

type reclaimAfterClaimStore struct {
	*SQLiteStore
	clk *FakeClock
}

func (s *reclaimAfterClaimStore) Claim(ctx context.Context, id, owner string) (FencingToken, error) {
	tok, err := s.SQLiteStore.Claim(ctx, id, owner)
	if err != nil {
		return 0, err
	}
	s.clk.Advance(6 * time.Second)
	_, err = s.SQLiteStore.Claim(ctx, id, "B")
	return tok, err
}

// A drive driven through the multi-process locker is bound to the claim the locker acquired, even when the handle
// was re-claimed before the drive started.
func TestDriveFence_LockerClaimIsTheDrivesClaim(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	dag, err := okJob()()
	require.NoError(t, err)
	w := (&Workflow{WorkflowID: "w", Store: s, dag: dag}).WithMultiProcessLocker("A")
	cl, ok := w.Locker.(*compositeLocker)
	require.True(t, ok)
	inner, ok := cl.outer.(*claimLocker)
	require.True(t, ok)
	inner.store = &reclaimAfterClaimStore{s, clk}
	require.ErrorIs(t, w.Execute(context.Background()), ErrFencedOut)
	_, err = s.Load("w")
	require.ErrorIs(t, err, ErrNotFound)
}

// Every lease state against every condition kind (see fenceCond).
func TestCheckConds_EveryLeaseState(t *testing.T) {
	s := openSharedLeaseStores(t, 1, NewFakeClock(time.Unix(1000, 0)))[0]
	ctx := context.Background()
	set := func(id string, token int, owner string) {
		if token > 0 {
			_, err := s.db.Exec(`INSERT INTO leases(workflow_id, owner_id, expiry, fencing_token, lease_rev) VALUES (?, ?, 0, ?, 1)`, id, owner, token)
			require.NoError(t, err)
		}
	}
	cases := []struct {
		name  string
		token int
		owner string
		cond  fenceCond
		holds bool
	}{
		{"owned, no row", 0, "", fenceCond{id: "w", token: 3}, false},
		{"owned, released", 3, "", fenceCond{id: "w", token: 3}, false},
		{"owned, same token", 3, "A", fenceCond{id: "w", token: 3}, true},
		{"owned, newer token", 4, "B", fenceCond{id: "w", token: 3}, false},
		{"unowned initial, no row", 0, "", fenceCond{id: "w", unowned: true}, true},
		{"unowned initial, claimed", 1, "B", fenceCond{id: "w", unowned: true}, false},
		{"unowned initial, claimed and released", 1, "", fenceCond{id: "w", unowned: true}, false},
		{"unowned gen 3, row gone", 0, "", fenceCond{id: "w", token: 3, unowned: true}, false},
		{"unowned gen 3, still released", 3, "", fenceCond{id: "w", token: 3, unowned: true}, true},
		{"unowned gen 3, re-claimed", 4, "B", fenceCond{id: "w", token: 3, unowned: true}, false},
		{"unowned gen 3, re-claimed and released", 4, "", fenceCond{id: "w", token: 3, unowned: true}, false},
	}
	for i, c := range cases {
		id := fmt.Sprintf("w%d", i)
		set(id, c.token, c.owner)
		c.cond.id = id
		err := checkCondsLocked(ctx, s.db, []fenceCond{c.cond})
		if c.holds {
			assert.NoError(t, err, c.name)
		} else {
			assert.ErrorIs(t, err, ErrFencedOut, c.name)
		}
	}
}

// A bound drive's checkpoint renews its own lease (renew-on-checkpoint), so a live drive through the multi-process
// locker is not taken over between levels.
func TestDriveFence_BoundCheckpointRenewsTheLease(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	ss := openSharedLeaseStores(t, 2, clk)
	a, b := ss[0], ss[1]
	var takeoverErr error
	dag, err := builtJob(t, func(bb *WorkflowBuilder) {
		bb.AddNode("first").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { clk.Advance(3 * time.Second); return nil }))
		bb.AddNode("second").DependsOn("first").WithAction(ActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			clk.Advance(3 * time.Second)
			_, takeoverErr = b.Claim(ctx, "w", "B")
			return nil
		}))
	})()
	require.NoError(t, err)
	w := (&Workflow{WorkflowID: "w", Store: a, dag: dag}).WithMultiProcessLocker("A")
	require.NoError(t, w.Execute(context.Background()))
	assert.ErrorIs(t, takeoverErr, ErrClaimLost)
}

// A handle returning to a workflow after another handle's takeover passes a new baseline barrier (one per claim
// generation), so the levels committed since the last barrier never exceed K.
func TestBatched_ReturningHandlePassesANewBaseline(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	ss := openSharedLeaseStores(t, 3, clk, SQLiteBatched(4))
	a, b := ss[0], ss[1]
	require.NoError(t, a.Sync("w"))
	pinWAL(t, a, ss[2])
	barriers, _ := countBarriers(t)
	d := NewWorkflowData("w")
	for i, s := range []*SQLiteStore{a, b, a} {
		_, err := s.Claim(context.Background(), "w", []string{"A", "B", "A"}[i])
		require.NoError(t, err)
		for j := range []int{1, 3, 2}[i] {
			d.Set("level", 10*i+j)
			require.NoError(t, s.SaveCheckpoint(d))
		}
		clk.Advance(6 * time.Second)
	}
	assert.Equal(t, 3, *barriers, "one baseline per claim generation, no K boundary reached")
}

// A barrier write that changes no row (here skipped by a trigger) commits without syncing the WAL: it fails as
// corruption instead of reporting durability.
func TestBarrier_SkippedWriteIsNotDurable(t *testing.T) {
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(4))
	s := h[0]
	_, err := s.db.Exec("CREATE TRIGGER skip_barrier BEFORE INSERT ON durability_barrier BEGIN SELECT RAISE(IGNORE); END")
	require.NoError(t, err)
	require.NoError(t, s.Sync("w"))
	pinWAL(t, s, h[1])
	d := NewWorkflowData("w")
	d.Set("v", "x")
	require.ErrorIs(t, s.Save(d), ErrCorruptData)
	require.ErrorIs(t, s.Sync("w"), ErrCorruptData)
}

// nestedOtherStore builds workflow "w" on store a whose action drives workflow "other" on store b; "other" runs an
// inline sub-workflow whose single node is childAction.
func nestedOtherStore(t *testing.T, a, b *SQLiteStore, childAction func(context.Context, *WorkflowData) error) *Workflow {
	t.Helper()
	child, err := builtJob(t, func(bb *WorkflowBuilder) { bb.AddNode("n").WithAction(ActionFunc(childAction)) })()
	require.NoError(t, err)
	nested, err := builtJob(t, func(bb *WorkflowBuilder) { bb.AddSubWorkflow("sub", child) })()
	require.NoError(t, err)
	other := (&Workflow{WorkflowID: "other", Store: b, dag: nested}).WithMultiProcessLocker("B")
	dag, err := builtJob(t, func(bb *WorkflowBuilder) {
		bb.AddNode("n").WithAction(ActionFunc(func(ctx context.Context, _ *WorkflowData) error { return other.Execute(ctx) }))
	})()
	require.NoError(t, err)
	return (&Workflow{WorkflowID: "w", Store: a, dag: dag}).WithMultiProcessLocker("A")
}

// A workflow a host action drives with the action's ctx spawns its children on its own store.
func TestDriveFence_NestedWorkflowSpawnsChildrenOnItsOwnStore(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	a := openSharedLeaseStores(t, 1, clk)[0]
	b := openSharedLeaseStores(t, 1, clk)[0]
	w := nestedOtherStore(t, a, b, func(context.Context, *WorkflowData) error { return nil })
	require.NoError(t, w.Execute(context.Background()))
	cid := SubWorkflowChildID("other", "sub")
	_, err := a.Load(cid)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = b.Load(cid)
	assert.NoError(t, err)
}

// ... and that child is fenced by its own parent's claim on that store.
func TestDriveFence_NestedWorkflowChildIsFencedByItsParent(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	a := openSharedLeaseStores(t, 1, clk)[0]
	b := openSharedLeaseStores(t, 1, clk)[0]
	w := nestedOtherStore(t, a, b, func(ctx context.Context, _ *WorkflowData) error {
		clk.Advance(6 * time.Second)
		_, err := b.Claim(ctx, "other", "C")
		return err
	})
	require.ErrorIs(t, w.Execute(context.Background()), ErrFencedOut)
	cid := SubWorkflowChildID("other", "sub")
	_, err := a.Load(cid)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = b.Load(cid)
	assert.ErrorIs(t, err, ErrNotFound)
}

// A multi-process locker's claim covers only the store that issued it: a workflow whose Store was reassigned to
// another database is refused before anything runs.
func TestDriveFence_LockerOnAnotherStoreIsRefused(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	a := openSharedLeaseStores(t, 1, clk)[0]
	h := openSharedLeaseStores(t, 2, clk)
	b, owner := h[0], h[1]
	ctx := context.Background()
	_, err := owner.Claim(ctx, "w", "B")
	require.NoError(t, err)
	dag, err := okJob()()
	require.NoError(t, err)
	w := (&Workflow{WorkflowID: "w", Store: a, dag: dag}).WithMultiProcessLocker("A")
	w.Store = b
	require.ErrorIs(t, w.Execute(ctx), ErrValidation)
	_, err = owner.Load("w")
	assert.ErrorIs(t, err, ErrNotFound)
}

// Delete keeps the lease generation: an unclaimed drive that saw generation g is still fenced after a claim, release
// and Delete, while a drive starting afterwards writes.
func TestDriveFence_UnclaimedGenerationSurvivesDelete(t *testing.T) {
	ss := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	a, b := ss[0], ss[1]
	ctx := context.Background()
	d := NewWorkflowData("w")
	require.NoError(t, a.Save(d))
	f := mustBind(t, a, "w")
	tok, err := b.Claim(ctx, "w", "B")
	require.NoError(t, err)
	require.NoError(t, b.Release("w", tok))
	require.NoError(t, b.Delete("w"))
	require.ErrorIs(t, a.saveBound(d, f), ErrFencedOut)
	require.NoError(t, a.saveBound(d, mustBind(t, a, "w")))
}

// A storeless workflow driven from inside another drive's action does not inherit that drive's checkpoint callback:
// it cannot write its journal through the outer drive's store and fence.
func TestDriveFence_InnerDriveDoesNotInheritTheOuterCheckpoint(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	ss := openSharedLeaseStores(t, 2, clk)
	a, b := ss[0], ss[1]
	ctx := context.Background()
	_, err := a.Claim(ctx, "inner", "old")
	require.NoError(t, err)
	clk.Advance(6 * time.Second)
	_, err = b.Claim(ctx, "inner", "owner")
	require.NoError(t, err)
	orig := NewWorkflowData("inner")
	orig.Set("v", "successor")
	require.NoError(t, b.Save(orig))
	innerDag, err := okJob()()
	require.NoError(t, err)
	inner := &Workflow{WorkflowID: "inner", dag: innerDag}
	outerDag, err := builtJob(t, func(bb *WorkflowBuilder) {
		bb.AddNode("outerNode").WithAction(ActionFunc(func(ctx context.Context, _ *WorkflowData) error { return inner.Execute(ctx) }))
	})()
	require.NoError(t, err)
	outer := (&Workflow{WorkflowID: "outer", Store: a, dag: outerDag}).WithMultiProcessLocker("outerowner")
	require.NoError(t, outer.Execute(ctx))
	got, err := b.Load("inner")
	require.NoError(t, err)
	v, _ := got.Get("v")
	assert.Equal(t, "successor", v)
}

// A bound write must be for the drive's own workflow.
func TestDriveFence_WriteOfAnotherWorkflowIsRefused(t *testing.T) {
	s := openSharedLeaseStores(t, 1, NewFakeClock(time.Unix(1000, 0)))[0]
	assert.ErrorIs(t, s.saveBound(NewWorkflowData("other"), mustBind(t, s, "w")), ErrValidation)
}

// An inline child's baseline follows its parent's claim generation: a parent takeover (A, B, back to A) is a new
// generation for the child, so its unconfirmed commits never exceed K.
func TestBatched_ChildBaselineFollowsParentTakeovers(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	ss := openSharedLeaseStores(t, 3, clk, SQLiteBatched(4))
	a, b := ss[0], ss[1]
	pinWAL(t, a, ss[2])
	barriers, _ := countBarriers(t)
	child := SubWorkflowChildID("p", "sub")
	d := NewWorkflowData(child)
	for i, s := range []*SQLiteStore{a, b, a} {
		tok, err := s.Claim(context.Background(), "p", []string{"A", "B", "A"}[i])
		require.NoError(t, err)
		f, err := s.bindDrive(child, claimedFence("p", tok, nil).conds)
		require.NoError(t, err)
		for j := range []int{1, 3, 2}[i] {
			d.Set("level", 10*i+j)
			require.NoError(t, s.saveDeltaBound(ChangeSet{DataKeys: []string{"level"}}, d, f))
		}
		clk.Advance(6 * time.Second)
	}
	assert.Equal(t, 3, *barriers)
}

// A drive that loses its claim during rollback compensates nothing more: the successor owns the rollback.
func TestSaga_RollbackStopsWhenTheClaimIsLost(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	ran := false
	dag, err := builtJob(t, func(b *WorkflowBuilder) {
		noop := ActionFunc(func(context.Context, *WorkflowData) error { return nil })
		b.AddNode("first").WithAction(noop).WithCompensation(ActionFunc(func(context.Context, *WorkflowData) error { ran = true; return nil }))
		b.AddNode("second").DependsOn("first").WithAction(noop).WithCompensation(ActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			clk.Advance(6 * time.Second)
			_, e := s.Claim(ctx, "w", "B")
			return e
		}))
		b.AddNode("third").DependsOn("second").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("fail") }))
	})()
	require.NoError(t, err)
	w := (&Workflow{WorkflowID: "w", Store: s, dag: dag}).WithMultiProcessLocker("A")
	require.ErrorIs(t, w.Execute(context.Background()), ErrFencedOut)
	assert.False(t, ran, "first was not compensated after the claim was lost")
}

// A rollback marker that committed but whose durability barrier failed is in the journal: the drive compensates as
// for any committed marker (the owed barrier is paid by the next save), and dispatch settles the failed run.
func TestSaga_CommittedMarkerWithAFailedBarrierStillCompensates(t *testing.T) {
	s := openSharedLeaseStores(t, 1, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(20))[0]
	reg := NewRegistry()
	compensated := 0
	require.NoError(t, reg.Register("job", builtJob(t, func(b *WorkflowBuilder) {
		b.AddNode("first").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return nil })).
			WithCompensation(ActionFunc(func(context.Context, *WorkflowData) error { compensated++; return nil }))
		b.AddNode("second").DependsOn("first").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("fail") }))
	})))
	_, err := s.Enqueue("w", "job", nil)
	require.NoError(t, err)
	n := 0
	durabilityBarrierHook = func(*sql.Conn) error {
		n++
		if n == 2 { // 1 = the drive's baseline, 2 = after the rollback marker's commit
			return errFaultInjected
		}
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	res, err := dispatch(context.Background(), s, reg, "A", "", "", 3)
	require.ErrorIs(t, err, ErrRolledBack)
	assert.Equal(t, 1, compensated)
	assert.Equal(t, DispositionFailed, res.Disposition)
	d, err := s.Load("w")
	require.NoError(t, err)
	st, _ := d.GetNodeStatus("first")
	assert.Equal(t, Compensated, st)
}

// The same holds for an inline child: its committed marker leads to its compensation in the same drive.
func TestSaga_InlineChildCommittedMarkerStillCompensates(t *testing.T) {
	s := mkFaultStore(t, WithMultiProcess(), SQLiteBatched(20))
	reg := NewRegistry()
	comp := 0
	child, err := builtJob(t, func(b *WorkflowBuilder) {
		b.AddNode("first").WithAction(benchNoopAction()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp++; return nil })
		b.AddNode("second").DependsOn("first").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("failure") }))
	})()
	require.NoError(t, err)
	require.NoError(t, reg.Register("job", builtJob(t, func(b *WorkflowBuilder) { b.AddSubWorkflow("sub", child) })))
	_, err = s.Enqueue("w", "job", nil)
	require.NoError(t, err)
	n := 0
	durabilityBarrierHook = func(*sql.Conn) error {
		n++
		if n == 3 { // the child's rollback-marker barrier
			return errFaultInjected
		}
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	_, err = dispatch(context.Background(), s, reg, "A", "", "", 3)
	require.Error(t, err)
	assert.Equal(t, 1, comp)
	d, err := s.Load(SubWorkflowChildID("w", "sub"))
	require.NoError(t, err)
	st, _ := d.GetNodeStatus("first")
	assert.Equal(t, Compensated, st)
}

type claimAndStore struct {
	WorkflowStore
	ClaimStore
}

// A locker whose claims do not positively come from the SQLite store the workflow writes to is refused.
func TestDriveFence_LockerWithoutAMatchingIssuerIsRefused(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	a := openSharedLeaseStores(t, 1, clk)[0]
	ss := openSharedLeaseStores(t, 2, clk)
	b, owner := ss[0], ss[1]
	_, err := owner.Claim(context.Background(), "w", "other")
	require.NoError(t, err)
	dag, err := okJob()()
	require.NoError(t, err)
	w := (&Workflow{WorkflowID: "w", Store: claimAndStore{a, a}, dag: dag}).WithMultiProcessLocker("A")
	w.Store = b
	require.ErrorIs(t, w.Execute(context.Background()), ErrValidation)
	_, err = owner.Load("w")
	assert.ErrorIs(t, err, ErrNotFound)
}

// A re-drive runs no action until the journal it resumes (its definition identity included) is durable: an identity
// save whose barrier failed is paid at the next drive's start.
func TestBatched_RedriveRunsNothingBeforeTheIdentityIsDurable(t *testing.T) {
	s := openSharedLeaseStores(t, 1, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(10))[0]
	f := &resumeFixture{store: s}
	w := f.workflow(t, "v1")
	n := 0
	durabilityBarrierHook = func(*sql.Conn) error {
		n++
		if n == 2 || n == 3 { // 2 = after the identity commit, 3 = the re-drive's owed barrier
			return errFaultInjected
		}
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	require.ErrorIs(t, w.Execute(context.Background()), ErrIO)
	require.ErrorIs(t, w.Execute(context.Background()), ErrIO)
	assert.Zero(t, f.aN.Load(), "no action before the identity is durable")
	require.NoError(t, w.Execute(context.Background()))
	assert.EqualValues(t, 1, f.aN.Load())
}

// Corruption is never retried, even when a further save error (I/O) is joined to it.
func TestDispatch_CorruptionWithAnIOErrorIsNotRetried(t *testing.T) {
	s := mkDispatchStore(t)
	_, err := s.Enqueue("w", "job", nil)
	require.NoError(t, err)
	_, err = s.db.Exec(`CREATE TRIGGER skip_update BEFORE UPDATE ON nodes WHEN NEW.node_name='second' AND NEW.status='completed' BEGIN SELECT RAISE(IGNORE); END;
 CREATE TRIGGER abort_save BEFORE DELETE ON nodes BEGIN SELECT RAISE(ABORT,'save failed'); END;`)
	require.NoError(t, err)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", builtJob(t, func(b *WorkflowBuilder) {
		noop := ActionFunc(func(context.Context, *WorkflowData) error { return nil })
		b.AddNode("first").WithAction(noop)
		b.AddNode("second").DependsOn("first").WithAction(noop)
	})))
	r, err := dispatch(context.Background(), s, reg, "A", "", "", 3)
	require.ErrorIs(t, err, ErrCorruptData)
	require.ErrorIs(t, err, ErrIO)
	assert.NotEqual(t, DispositionRequeued, r.Disposition)
}

// Delete forgets the workflow's barrier baseline.
func TestBatched_DeleteForgetsTheBaseline(t *testing.T) {
	s := mkFaultStore(t, SQLiteBatched(100))
	require.NoError(t, s.SaveCheckpoint(NewWorkflowData("w")))
	require.NoError(t, s.Delete("w"))
	assert.Empty(t, s.barrierGen)
}

// A fresh versioned run with input passes four barriers: the input seed, the drive start (every drive confirms the
// journal it resumes), the identity save (a baseline for the claim generation, so the first checkpoint needs none) and
// the final save.
func TestBatched_FreshRunBarrierCount(t *testing.T) {
	s := openSharedLeaseStores(t, 1, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(100))[0]
	n, _ := countBarriers(t)
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", builtJob(t, func(b *WorkflowBuilder) {
		b.WithDefinitionVersion("v1")
		b.AddNode("n").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return nil }))
	})))
	_, err := s.Enqueue("w", "job", []byte(`{"k":true}`))
	require.NoError(t, err)
	_, err = RunNextResult(context.Background(), s, reg, "A")
	require.NoError(t, err)
	assert.Equal(t, 4, *n)
}

// A single-process Batched store also pays an owed identity barrier before a re-drive runs anything: the identity
// committed (its barrier failed), and the re-drive refuses to act until that barrier is paid.
func TestBatched_SingleProcessRedriveRunsNothingBeforeTheIdentityIsDurable(t *testing.T) {
	s := mkFaultStore(t, SQLiteBatched(10))
	f := &resumeFixture{store: s}
	w := f.workflow(t, "v1")
	n := 0
	durabilityBarrierHook = func(*sql.Conn) error {
		n++
		if n == 2 || n == 3 { // 2 = after the identity commit, 3 = the re-drive's owed barrier
			return errFaultInjected
		}
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	require.ErrorIs(t, w.Execute(context.Background()), errCommittedNotDurable)
	d, err := s.Load("dv-run")
	require.NoError(t, err)
	digest, ok := d.Get(defDigestKey)
	require.True(t, ok)
	require.Equal(t, w.dag.DefinitionDigest(), digest)
	require.ErrorIs(t, w.Execute(context.Background()), ErrIO)
	assert.Zero(t, f.aN.Load())
	require.NoError(t, w.Execute(context.Background()))
	assert.EqualValues(t, 1, f.aN.Load())
}

// A drive refused for another owner's claim records no baseline: after that owner saved (with a failed barrier) and
// released, the refused handle's next drive still pays a barrier before running anything.
func TestBatched_RefusedDriveRecordsNoBaseline(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(10))
	a, b := h[0], h[1]
	tok, err := b.Claim(ctx, "dv-run", "B")
	require.NoError(t, err)
	f := &resumeFixture{store: a}
	w := f.workflow(t, "v1")
	require.ErrorIs(t, w.Execute(ctx), ErrFencedOut)
	assert.Empty(t, a.barrierGen)
	n := 0
	durabilityBarrierHook = func(*sql.Conn) error {
		n++
		if n >= 2 {
			return errFaultInjected
		}
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	owner := &resumeFixture{store: b}
	require.ErrorIs(t, owner.workflow(t, "v1").Execute(ctx), ErrIO)
	require.NoError(t, b.Release("dv-run", tok))
	require.ErrorIs(t, w.Execute(ctx), ErrIO)
	assert.Zero(t, f.aN.Load())
}

// Unclaimed drives on two handles in turn: each drive pays a barrier first, so A never runs version 2's action on a
// migration B committed but could not confirm.
func TestBatched_SequentialUnclaimedDrivesEachPassABarrier(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(10))
	a, b := h[0], h[1]
	b1 := NewWorkflowBuilder().WithWorkflowID("dv-run").WithStore(a).WithDefinitionVersion("v1")
	b1.AddNode("a").WithAction(benchNoopAction())
	w1, err := FromBuilder(b1)
	require.NoError(t, err)
	require.NoError(t, w1.Execute(ctx))
	fb := &resumeFixture{store: b}
	wb := fb.workflow(t, "v2").WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { return nil })
	n := 0
	durabilityBarrierHook = func(*sql.Conn) error {
		n++
		if n >= 2 {
			return errFaultInjected
		}
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	require.ErrorIs(t, wb.Execute(ctx), ErrIO)
	fa := &resumeFixture{store: a}
	require.ErrorIs(t, fa.workflow(t, "v2").Execute(ctx), ErrIO)
	assert.Zero(t, fa.bN.Load())
}

// An invalid workflow id is refused before any barrier or cached baseline.
func TestBatched_InvalidIDPassesNoBarrier(t *testing.T) {
	s := mkFaultStore(t, WithMultiProcess(), SQLiteBatched(20))
	dag, err := okJob()()
	require.NoError(t, err)
	w := &Workflow{WorkflowID: "bad/id", Store: s, dag: dag}
	n, _ := countBarriers(t)
	require.ErrorIs(t, w.Execute(context.Background()), ErrValidation)
	assert.Zero(t, *n)
	assert.Empty(t, s.barrierGen)
}

// interleaveCtx runs run once, at the drive's first clock lookup (before it reads the journal revision).
type interleaveCtx struct {
	context.Context
	run func()
}

func (c *interleaveCtx) Value(key any) any {
	if _, ok := key.(clockCtxKey); ok && c.run != nil {
		fn := c.run
		c.run = nil
		fn()
	}
	return c.Context.Value(key)
}

// An unclaimed drive whose journal another unclaimed drive changed (identity committed, barrier failed) just before
// it read the revision runs nothing: its own barrier must cover that commit first.
func TestBatched_UnclaimedDriveCoversACommitJustBeforeItsRevisionRead(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(10))
	fa, fb := &resumeFixture{store: h[0]}, &resumeFixture{store: h[1]}
	wa := fa.workflow(t, "v1")
	wb := fb.workflow(t, "v1").WithLocker(NewInProcessLocker())
	n := 0
	durabilityBarrierHook = func(*sql.Conn) error {
		n++
		if n >= 2 {
			return errFaultInjected
		}
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	trigger := &interleaveCtx{Context: ctx, run: func() {
		require.ErrorIs(t, wb.Execute(ctx), errCommittedNotDurable)
	}}
	require.Error(t, wa.Execute(trigger))
	require.Nil(t, trigger.run, "the interleaving ran")
	assert.Zero(t, fa.aN.Load())
}

type embeddingStore struct{ *SQLiteStore }

// Handles taking turns without claims (single-process, multi-process through an embedding type, concrete
// multi-process): A never runs version 2's action on a migration B committed but could not confirm.
func TestBatched_HandlesTakingTurnsEachPassABarrier(t *testing.T) {
	for _, mode := range []string{"single", "decorated-mp", "concrete-mp"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "state.db")
			opts := []SQLiteOption{SQLiteBatched(10)}
			if mode != "single" {
				opts = append(opts, WithMultiProcess())
			}
			open := func() WorkflowStore {
				s, err := NewSQLiteStore(path, opts...)
				require.NoError(t, err)
				t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // test cleanup
				if mode == "decorated-mp" {
					return embeddingStore{s}
				}
				return s
			}
			a, b := open(), open()
			b1 := NewWorkflowBuilder().WithWorkflowID("dv-run").WithStore(a).WithDefinitionVersion("v1")
			b1.AddNode("a").WithAction(benchNoopAction())
			w1, err := FromBuilder(b1)
			require.NoError(t, err)
			require.NoError(t, w1.Execute(ctx))
			fb := &resumeFixture{store: b}
			wb := fb.workflow(t, "v2").WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { return nil })
			n := 0
			durabilityBarrierHook = func(*sql.Conn) error {
				n++
				if n >= 2 {
					return errFaultInjected
				}
				return nil
			}
			t.Cleanup(func() { durabilityBarrierHook = nil })
			require.ErrorIs(t, wb.Execute(ctx), errCommittedNotDurable)
			fa := &resumeFixture{store: a}
			require.ErrorIs(t, fa.workflow(t, "v2").Execute(ctx), ErrIO)
			assert.Zero(t, fa.bN.Load())
		})
	}
}

// A takeover during a rollback whose barriers fail is seen before the next barrier attempt: the old drive
// compensates nothing for a workflow it no longer owns.
func TestSaga_TakeoverIsNotHiddenByAnOwedBarrier(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk, SQLiteBatched(20))
	s, b := h[0], h[1]
	comp := 0
	dag, err := builtJob(t, func(bb *WorkflowBuilder) {
		bb.AddNode("first").WithAction(benchNoopAction()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp++; return nil })
		bb.AddNode("second").DependsOn("first").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("failure") }))
	})()
	require.NoError(t, err)
	w := (&Workflow{WorkflowID: "w", Store: s, dag: dag}).WithMultiProcessLocker("A")
	n := 0
	durabilityBarrierHook = func(*sql.Conn) error {
		n++
		if n == 2 { // the marker's barrier: B takes over meanwhile
			clk.Advance(6 * time.Second)
			_, err := b.Claim(context.Background(), "w", "B")
			require.NoError(t, err)
		}
		if n == 2 || n == 3 {
			return errFaultInjected
		}
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	require.ErrorIs(t, w.Execute(context.Background()), ErrFencedOut)
	assert.Zero(t, comp)
}

// A takeover while the drive is paying an owed barrier (which then fails) is seen by that failed save: the rollback
// stops instead of compensating another level.
func TestSaga_TakeoverDuringAFailedOwedBarrierStopsTheRollback(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk, SQLiteBatched(20))
	s, b := h[0], h[1]
	comp := 0
	dag, err := builtJob(t, func(bb *WorkflowBuilder) {
		bb.AddNode("first").WithAction(benchNoopAction()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp++; return nil })
		bb.AddNode("second").DependsOn("first").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("failure") }))
	})()
	require.NoError(t, err)
	w := (&Workflow{WorkflowID: "w", Store: s, dag: dag}).WithMultiProcessLocker("A")
	n := 0
	durabilityBarrierHook = func(*sql.Conn) error {
		n++
		if n == 3 { // the reverse-level save paying the marker's owed barrier: B takes over meanwhile
			clk.Advance(6 * time.Second)
			_, err := b.Claim(context.Background(), "w", "B")
			require.NoError(t, err)
		}
		if n == 2 || n == 3 {
			return errFaultInjected
		}
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	require.ErrorIs(t, w.Execute(context.Background()), ErrFencedOut)
	assert.Zero(t, comp)
}

// Two handles in one process sharing the same live claim (same owner, same token) take turns: A does not reuse its
// old baseline and run version 2 on a migration B committed but could not confirm.
func TestBatched_SameOwnerHandlesDoNotReuseABaseline(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(10))
	a, b := h[0], h[1]
	tok, err := a.Claim(ctx, "dv-run", "worker")
	require.NoError(t, err)
	b1 := NewWorkflowBuilder().WithWorkflowID("dv-run").WithStore(a).WithDefinitionVersion("v1")
	b1.AddNode("a").WithAction(benchNoopAction())
	w1, err := FromBuilder(b1)
	require.NoError(t, err)
	require.NoError(t, w1.Execute(ctx))
	tokB, err := b.Claim(ctx, "dv-run", "worker")
	require.NoError(t, err)
	require.Equal(t, tok, tokB)
	fb := &resumeFixture{store: b}
	wb := fb.workflow(t, "v2").WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { return nil })
	n := 0
	durabilityBarrierHook = func(*sql.Conn) error {
		n++
		if n >= 2 {
			return errFaultInjected
		}
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	require.ErrorIs(t, wb.Execute(ctx), errCommittedNotDurable)
	fa := &resumeFixture{store: a}
	require.ErrorIs(t, fa.workflow(t, "v2").Execute(ctx), ErrIO)
	assert.Zero(t, fa.bN.Load())
}

// A takeover during a failed write whose claim re-read fails too: the drive cannot tell it lost the claim, so the
// rollback stops rather than compensate another level; the error keeps its I/O class for the retry.
func TestSaga_UnverifiableClaimAfterAFailedWriteStopsTheRollback(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk, SQLiteBatched(20), withSQLiteDriverName(registerFaultDriver()))
	s, b := h[0], h[1]
	comp := 0
	dag, err := builtJob(t, func(bb *WorkflowBuilder) {
		bb.AddNode("first").WithAction(benchNoopAction()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp++; return nil })
		bb.AddNode("second").DependsOn("first").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("failure") }))
	})()
	require.NoError(t, err)
	w := (&Workflow{WorkflowID: "w", Store: s, dag: dag}).WithMultiProcessLocker("A")
	n := 0
	durabilityBarrierHook = func(*sql.Conn) error {
		n++
		if n == 3 { // the reverse-level save paying the marker's owed barrier: B takes over, and A's lease reads fail
			clk.Advance(6 * time.Second)
			_, err := b.Claim(context.Background(), "w", "B")
			require.NoError(t, err)
			t.Cleanup(armFault(&faultPlan{kind: "query", sqlSubstr: "SELECT fencing_token, owner_id FROM leases", err: errFaultInjected}))
		}
		if n == 2 || n == 3 {
			return errFaultInjected
		}
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	err = w.Execute(context.Background())
	require.ErrorIs(t, err, ErrIO)
	assert.Zero(t, comp)
}

// Two handles sharing one live claim write public checkpoints in turn (A 1, B 3, A 2 at K=4): each handle that
// writes after the other passes a new baseline, so no more than K commits are ever unconfirmed.
func TestBatched_HandlesSharingAClaimKeepTheKWindow(t *testing.T) {
	for _, delta := range []bool{false, true} {
		t.Run(map[bool]string{true: "delta", false: "checkpoint"}[delta], func(t *testing.T) {
			ss := openSharedLeaseStores(t, 3, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(4))
			a, b := ss[0], ss[1]
			ctx := context.Background()
			ta, err := a.Claim(ctx, "w", "worker")
			require.NoError(t, err)
			tb, err := b.Claim(ctx, "w", "worker")
			require.NoError(t, err)
			require.Equal(t, ta, tb)
			require.NoError(t, a.Sync("w"))
			pinWAL(t, a, ss[2])
			_, err = b.db.Exec("PRAGMA busy_timeout=1")
			require.NoError(t, err)
			n, _ := countBarriers(t)
			d := NewWorkflowData("w")
			for i, s := range []*SQLiteStore{a, b, a} {
				if i > 0 {
					d, err = s.Load("w")
					require.NoError(t, err)
				}
				for j := range []int{1, 3, 2}[i] {
					d.Set("level", 10*i+j)
					if delta {
						err = s.SaveDeltaCheckpoint(ChangeSet{DataKeys: []string{"level"}}, d)
					} else {
						err = s.SaveCheckpoint(d)
					}
					require.NoError(t, err)
				}
			}
			assert.Equal(t, 3, *n, "one baseline per handle segment: A, B, A again")
		})
	}
}

// A committed rollback marker whose barrier failed while the drive's claim could not be checked: the drive stops before
// any compensation (a completed sibling in the failing level included), as for a lost claim mid-rollback.
func TestSaga_UnverifiableClaimAtTheMarkerStopsBeforeAnyCompensation(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	ss := openSharedLeaseStores(t, 2, clk, SQLiteBatched(20), withSQLiteDriverName(registerFaultDriver()))
	a, b := ss[0], ss[1]
	comp := 0
	dag, err := builtJob(t, func(bb *WorkflowBuilder) {
		bb.AddNode("first").WithAction(benchNoopAction()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp++; return nil })
		bb.AddNode("second").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("failure") }))
	})()
	require.NoError(t, err)
	d := NewWorkflowData("w")
	d.SetNodeStatus("first", Completed)
	require.NoError(t, a.Save(d))
	w := (&Workflow{WorkflowID: "w", Store: a, dag: dag}).WithMultiProcessLocker("A")
	n := 0
	durabilityBarrierHook = func(*sql.Conn) error {
		n++
		if n == 2 { // the marker's barrier: B takes over, and A's lease reads fail
			clk.Advance(6 * time.Second)
			_, err := b.Claim(context.Background(), "w", "B")
			require.NoError(t, err)
			t.Cleanup(armFault(&faultPlan{kind: "query", sqlSubstr: "SELECT fencing_token, owner_id FROM leases", err: errFaultInjected}))
			return errFaultInjected
		}
		return nil
	}
	t.Cleanup(func() { durabilityBarrierHook = nil })
	err = w.Execute(context.Background())
	require.ErrorIs(t, err, errClaimUnverified)
	require.ErrorIs(t, err, ErrIO)
	assert.Zero(t, comp)
}

// pauseDriver runs beforeBegin once, as a connection begins its next transaction.
type pauseDriver struct{ beforeBegin func() }

type pauseConn struct {
	*faultConn
	d *pauseDriver
}

func (d *pauseDriver) Open(name string) (driver.Conn, error) {
	c, err := (&sqlite.Driver{}).Open(name)
	if err != nil {
		return nil, err
	}
	return &pauseConn{&faultConn{real: c}, d}, nil
}

func (c *pauseConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if f := c.d.beforeBegin; f != nil {
		c.d.beforeBegin = nil
		f()
	}
	return c.faultConn.BeginTx(ctx, opts)
}

// Another handle's whole segment of checkpoints landing between a checkpoint's revision read and its transaction is
// caught under the write lock: the checkpoint rolls back unwritten and starts over from a new baseline.
func TestBatched_ForeignWritesBeforeTheTransactionAreCaught(t *testing.T) {
	for _, delta := range []bool{false, true} {
		t.Run(map[bool]string{true: "delta", false: "checkpoint"}[delta], func(t *testing.T) {
			drv := new(pauseDriver)
			name := fmt.Sprintf("pause%p", drv)
			sql.Register(name, drv)
			ss := openSharedLeaseStores(t, 3, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(10), withSQLiteDriverName(name))
			a, b := ss[0], ss[1]
			ctx := context.Background()
			ta, err := a.Claim(ctx, "w", "worker")
			require.NoError(t, err)
			tb, err := b.Claim(ctx, "w", "worker")
			require.NoError(t, err)
			require.Equal(t, ta, tb)
			require.NoError(t, a.Sync("w"))
			pinWAL(t, a, ss[2])
			_, err = b.db.Exec("PRAGMA busy_timeout=1")
			require.NoError(t, err)
			n, _ := countBarriers(t)
			cp := func(s *SQLiteStore, i int) error {
				d := NewWorkflowData("w")
				d.Set("level", i)
				if delta {
					return s.SaveDeltaCheckpoint(ChangeSet{DataKeys: []string{"level"}}, d)
				}
				return s.SaveCheckpoint(d)
			}
			require.NoError(t, cp(a, 1))
			drv.beforeBegin = func() { // A read the revision and is about to begin: B writes nine checkpoints
				for i := 2; i <= 10; i++ {
					require.NoError(t, cp(b, i))
				}
			}
			for i := 11; i <= 18; i++ {
				require.NoError(t, cp(a, i))
			}
			require.Nil(t, drv.beforeBegin, "the pause ran")
			assert.Equal(t, 3, *n, "A's baseline, B's baseline, and A's new baseline before it writes over B's nine")
		})
	}
}

// boundaryDriver holds the first wal_checkpoint(TRUNCATE) (a handle's Kth-commit barrier) until resume, and runs
// inspect at every later one.
type boundaryDriver struct {
	pauseDriver
	atK, resume chan struct{}
	inspect     func()
}

type boundaryConn struct {
	*pauseConn
	drv *boundaryDriver
}

func (d *boundaryDriver) Open(name string) (driver.Conn, error) {
	c, err := d.pauseDriver.Open(name)
	if err != nil {
		return nil, err
	}
	pc, ok := c.(*pauseConn)
	if !ok {
		return nil, fmt.Errorf("unexpected connection %T", c)
	}
	return &boundaryConn{pc, d}, nil
}

func (c *boundaryConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	d := c.drv
	if q == "PRAGMA wal_checkpoint(TRUNCATE)" && d.inspect != nil {
		select {
		case <-d.atK:
			d.inspect()
		default:
			close(d.atK)
			<-d.resume
		}
	}
	return c.pauseConn.QueryContext(ctx, q, args)
}

// A checkpoint whose transaction opens while another handle sits at exactly K unconfirmed commits (its Kth barrier
// not yet run) does not add a K+1th: it starts over from a baseline that confirms them first.
func TestBatched_NoCommitLandsOnAnotherHandlesKUnconfirmed(t *testing.T) {
	for _, delta := range []bool{false, true} {
		t.Run(map[bool]string{true: "delta", false: "checkpoint"}[delta], func(t *testing.T) {
			drv := &boundaryDriver{atK: make(chan struct{}), resume: make(chan struct{})}
			name := fmt.Sprintf("boundary%p", drv)
			sql.Register(name, drv)
			ss := openSharedLeaseStores(t, 3, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(4), withSQLiteDriverName(name))
			a, b, r := ss[0], ss[1], ss[2]
			ctx := context.Background()
			ta, err := a.Claim(ctx, "w", "worker")
			require.NoError(t, err)
			tb, err := b.Claim(ctx, "w", "worker")
			require.NoError(t, err)
			require.Equal(t, ta, tb)
			require.NoError(t, a.Sync("w"))
			cp := func(s *SQLiteStore, i int) error {
				d := NewWorkflowData("w")
				d.Set("level", i)
				if delta {
					return s.SaveDeltaCheckpoint(ChangeSet{DataKeys: []string{"level"}}, d)
				}
				return s.SaveCheckpoint(d)
			}
			require.NoError(t, cp(a, 1))
			var confirmed, maxGap int64
			drv.inspect = func() { // the unconfirmed run since the last barrier, measured before each barrier
				rev, err := r.journalRevision("w")
				require.NoError(t, err)
				maxGap = max(maxGap, rev-confirmed)
				confirmed = rev
			}
			durabilityBarrierHook = func(*sql.Conn) error { drv.inspect(); return nil }
			t.Cleanup(func() { durabilityBarrierHook = nil })
			bDone := make(chan error, 1)
			drv.beforeBegin = func() { // A read the revision; B writes up to its Kth commit and stops before its barrier
				for i := 2; i <= 4; i++ {
					require.NoError(t, cp(b, i))
				}
				go func() { bDone <- cp(b, 5) }()
				select {
				case <-drv.atK:
				case err := <-bDone:
					t.Fatalf("B did not reach its boundary: %v", err)
				case <-time.After(5 * time.Second):
					t.Fatal("B did not reach its boundary")
				}
			}
			require.NoError(t, cp(a, 6))
			drv.inspect() // a commit no barrier followed counts too
			close(drv.resume)
			require.NoError(t, <-bDone)
			assert.LessOrEqual(t, maxGap, int64(4), "never more than K=4 commits unconfirmed")
		})
	}
}

// A workflow another handle keeps writing during every attempt returns ErrJournalChanged (an ErrBusy), unwritten.
func TestBatched_CheckpointGivesUpOnAWorkflowAnotherHandleKeepsWriting(t *testing.T) {
	calls := 0
	err := retryForeignWrite(func() error { calls++; return errForeignWrite })
	require.ErrorIs(t, err, ErrJournalChanged)
	require.ErrorIs(t, err, ErrBusy)
	assert.Equal(t, foreignWriteAttempts, calls)
}

func sharedClaimStores(t *testing.T, drv *pauseDriver, k uint) (*SQLiteStore, *SQLiteStore, *SQLiteStore) {
	t.Helper()
	name := fmt.Sprintf("sharedclaim%p", drv)
	sql.Register(name, drv)
	ss := openSharedLeaseStores(t, 3, NewFakeClock(time.Unix(1000, 0)), SQLiteBatched(k), withSQLiteDriverName(name))
	a, b := ss[0], ss[1]
	ctx := context.Background()
	ta, err := a.Claim(ctx, "w", "worker")
	require.NoError(t, err)
	tb, err := b.Claim(ctx, "w", "worker")
	require.NoError(t, err)
	require.Equal(t, ta, tb)
	return a, b, ss[2]
}

// A checkpoint that starts over after another handle's write diffs against the journal as it now is, not against its
// old cached snapshot: the result equals a full Save of its data (p and r, not q).
func TestCheckpoint_RetryAfterAForeignWriteRebuildsTheSnapshot(t *testing.T) {
	for _, delta := range []bool{false, true} {
		t.Run(map[bool]string{true: "delta-then-snapshot", false: "snapshot"}[delta], func(t *testing.T) {
			drv := new(pauseDriver)
			a, b, r := sharedClaimStores(t, drv, 2)
			d := NewWorkflowData("w")
			d.SetNodeStatus("p", Completed)
			require.NoError(t, a.SaveCheckpoint(d))
			d.SetNodeStatus("r", Completed)
			drv.beforeBegin = func() {
				other := NewWorkflowData("w")
				other.SetNodeStatus("q", Completed)
				require.NoError(t, b.SaveCheckpoint(other))
			}
			if delta {
				require.NoError(t, a.SaveDeltaCheckpoint(ChangeSet{Nodes: []string{"r"}}, d))
			}
			require.NoError(t, a.SaveCheckpoint(d))
			require.Nil(t, drv.beforeBegin, "the foreign write ran")
			got, err := r.Load("w")
			require.NoError(t, err)
			for _, k := range []string{"p", "q", "r"} {
				want, wok := d.GetNodeStatus(k)
				actual, aok := got.GetNodeStatus(k)
				assert.Equal(t, wok, aok, "presence of %s", k)
				if aok && wok {
					assert.Equal(t, want, actual)
				}
			}
		})
	}
}

// A Strict store's checkpoint also rebuilds a snapshot another handle made stale.
func TestCheckpoint_StrictSnapshotFollowsAnotherHandlesWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	open := func() *SQLiteStore {
		s, err := NewSQLiteStore(path, WithMultiProcess())
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // test cleanup
		return s
	}
	a, b := open(), open()
	d := NewWorkflowData("w")
	d.SetNodeStatus("p", Completed)
	require.NoError(t, a.SaveCheckpoint(d))
	other := NewWorkflowData("w")
	other.SetNodeStatus("q", Completed)
	require.NoError(t, b.SaveCheckpoint(other))
	d.SetNodeStatus("r", Completed)
	require.NoError(t, a.SaveCheckpoint(d))
	got, err := b.Load("w")
	require.NoError(t, err)
	_, hasQ := got.GetNodeStatus("q")
	_, hasP := got.GetNodeStatus("p")
	assert.False(t, hasQ)
	assert.True(t, hasP)
}

// A full Save on another handle does not land on that handle's K unconfirmed commits: its baseline must pass first.
func TestSave_FullSaveDoesNotLandOnAnotherHandlesUnconfirmedCommits(t *testing.T) {
	a, b, r := sharedClaimStores(t, new(pauseDriver), 2)
	require.NoError(t, b.Sync("w"))
	pinWAL(t, b, r)
	_, fail := countBarriers(t)
	d := NewWorkflowData("w")
	d.Set("level", 1)
	require.NoError(t, b.SaveCheckpoint(d))
	*fail = errFaultInjected
	d.Set("level", 2)
	require.ErrorIs(t, b.SaveCheckpoint(d), ErrIO)
	d.Set("level", 3)
	require.ErrorIs(t, a.Save(d), ErrIO)
	got, err := a.Load("w")
	require.NoError(t, err)
	level, _ := got.Get("level")
	assert.EqualValues(t, 2, level)
}

// Every attempt meeting a real competing write: the checkpoint gives up with ErrJournalChanged, unwritten.
func TestCheckpoint_GivesUpAfterTheBoundedAttempts(t *testing.T) {
	for _, delta := range []bool{false, true} {
		t.Run(map[bool]string{true: "delta", false: "checkpoint"}[delta], func(t *testing.T) {
			drv := new(pauseDriver)
			a, b, r := sharedClaimStores(t, drv, 2)
			d := NewWorkflowData("w")
			d.Set("level", 1)
			require.NoError(t, a.SaveCheckpoint(d))
			i := 1
			var advance func()
			advance = func() {
				i++
				other := NewWorkflowData("w")
				other.Set("level", i)
				require.NoError(t, b.SaveCheckpoint(other))
				if i <= foreignWriteAttempts {
					drv.beforeBegin = advance
				}
			}
			drv.beforeBegin = advance
			d.Set("level", 100)
			var err error
			if delta {
				err = a.SaveDeltaCheckpoint(ChangeSet{DataKeys: []string{"level"}}, d)
			} else {
				err = a.SaveCheckpoint(d)
			}
			require.ErrorIs(t, err, ErrJournalChanged)
			require.ErrorIs(t, err, ErrBusy)
			got, err := r.Load("w")
			require.NoError(t, err)
			level, _ := got.Get("level")
			assert.EqualValues(t, i, level)
		})
	}
}

// A full Save whose transaction opens just after another handle wrote starts over from a baseline (which here fails),
// rather than commit on top of that handle's unconfirmed write.
func TestSave_FullSaveCatchesAForeignWriteBeforeItsTransaction(t *testing.T) {
	drv := new(pauseDriver)
	a, b, _ := sharedClaimStores(t, drv, 10)
	d := NewWorkflowData("w")
	d.Set("level", 1)
	require.NoError(t, a.Save(d))
	_, fail := countBarriers(t)
	drv.beforeBegin = func() {
		other := NewWorkflowData("w")
		other.Set("level", 2)
		require.NoError(t, b.SaveCheckpoint(other))
		*fail = errFaultInjected
	}
	d.Set("level", 3)
	err := a.Save(d)
	require.Nil(t, drv.beforeBegin, "the foreign write ran")
	require.ErrorIs(t, err, ErrIO)
	require.NotErrorIs(t, err, errCommittedNotDurable)
	got, err := b.Load("w")
	require.NoError(t, err)
	level, _ := got.Get("level")
	assert.EqualValues(t, 2, level)
}

// waitScanDriver runs beforeWaitScan once, as a Load reaches its waits query (its node rows already read).
type waitScanDriver struct {
	pauseDriver
	beforeWaitScan func()
}

type waitScanConn struct {
	*pauseConn
	drv *waitScanDriver
}

func (d *waitScanDriver) Open(name string) (driver.Conn, error) {
	c, err := d.pauseDriver.Open(name)
	if err != nil {
		return nil, err
	}
	pc, ok := c.(*pauseConn)
	if !ok {
		return nil, fmt.Errorf("unexpected connection %T", c)
	}
	return &waitScanConn{pc, d}, nil
}

func (c *waitScanConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if f := c.drv.beforeWaitScan; f != nil && strings.Contains(q, "FROM waits WHERE workflow_id") {
		c.drv.beforeWaitScan = nil
		f()
	}
	return c.pauseConn.QueryContext(ctx, q, args)
}

// Another handle replaces the journal while A's Load is between its node rows and its waits: A's snapshot records the
// revision read before the rows, so its next checkpoint rebuilds and writes exactly A's state (p and r, not q).
func TestCheckpoint_LoadRecordsTheRevisionReadBeforeItsRows(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(map[bool]string{true: "strict", false: "batched"}[strict], func(t *testing.T) {
			mode := SQLiteBatched(3)
			if strict {
				mode = SQLiteStrict()
			}
			drv := new(waitScanDriver)
			name := fmt.Sprintf("waitscan%p", drv)
			sql.Register(name, drv)
			ss := openSharedLeaseStores(t, 3, NewFakeClock(time.Unix(1000, 0)), mode, withSQLiteDriverName(name))
			a, b, r := ss[0], ss[1], ss[2]
			orig := NewWorkflowData("w")
			orig.SetNodeStatus("p", Completed)
			require.NoError(t, b.Save(orig))
			rev, err := r.journalRevision("w")
			require.NoError(t, err)
			drv.beforeWaitScan = func() {
				other := NewWorkflowData("w")
				other.SetNodeStatus("q", Completed)
				require.NoError(t, b.Save(other))
			}
			d, err := a.Load("w")
			require.NoError(t, err)
			require.Nil(t, drv.beforeWaitScan, "the foreign write ran")
			_, hasP := d.GetNodeStatus("p")
			require.True(t, hasP)
			cachedRev := a.shadowRev["w"]
			d.SetNodeStatus("r", Completed)
			require.NoError(t, a.SaveCheckpoint(d))
			got, err := r.Load("w")
			require.NoError(t, err)
			_, p := got.GetNodeStatus("p")
			_, q := got.GetNodeStatus("q")
			_, rr := got.GetNodeStatus("r")
			assert.True(t, p && rr && !q, "p=%v q=%v r=%v", p, q, rr)
			assert.Equal(t, rev, cachedRev)
		})
	}
}
