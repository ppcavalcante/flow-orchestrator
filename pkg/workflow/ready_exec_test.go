package workflow

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readyWF(t *testing.T, b *WorkflowBuilder, s WorkflowStore) *Workflow {
	t.Helper()
	w, err := FromBuilder(b.WithStore(s))
	require.NoError(t, err)
	return w
}

func readySQLite(t *testing.T) *SQLiteStore {
	t.Helper()
	s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "ready.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // test cleanup
	return s
}

// statusNow is a node's persisted status, "" when nothing is stored yet (safe inside Eventually).
func statusNow(s WorkflowStore, node string) NodeStatus {
	d, err := s.Load("rw")
	if err != nil {
		return ""
	}
	st, _ := d.GetNodeStatus(node)
	return st
}

func readyStatus(t *testing.T, s WorkflowStore, node string) NodeStatus {
	t.Helper()
	d, err := s.Load("rw")
	require.NoError(t, err)
	st, _ := d.GetNodeStatus(node)
	return st
}

// The consumer's acceptance, in one process: B and its dependent commit while A still runs.
func TestReadyExec_DependentLaunchesWhileASlowSiblingRuns(t *testing.T) {
	s := readySQLite(t)
	release := make(chan struct{})
	cRan := make(chan NodeStatus, 1)
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { <-release; return nil })
	b.AddNode("b").WithAction(readyNoop())
	b.AddNode("c").DependsOn("b").WithActionFunc(func(context.Context, *WorkflowData) error {
		d, err := s.Load("rw") // b's result is durable before c starts
		if err != nil {
			return err
		}
		st, _ := d.GetNodeStatus("b")
		cRan <- st
		return nil
	})
	w := readyWF(t, b, s)
	done := make(chan error, 1)
	go func() { done <- w.Execute(context.Background()) }()
	var bAtC NodeStatus
	select {
	case bAtC = <-cRan:
	case <-time.After(10 * time.Second):
		t.Fatal("c did not start while a was running")
	}
	assert.Equal(t, Completed, bAtC)
	require.Eventually(t, func() bool { return statusNow(s, "c") == Completed }, 10*time.Second, 5*time.Millisecond,
		"c commits while a still runs")
	select {
	case err := <-done:
		t.Fatalf("the drive ended before a finished: %v", err)
	default:
	}
	close(release)
	require.NoError(t, <-done)
	for _, n := range []string{"a", "b", "c"} {
		assert.Equal(t, Completed, readyStatus(t, s, n), n)
	}
}

// A cancelled drive keeps what committed; the next drive runs only what did not.
func TestReadyExec_RestartSkipsCommittedAndResumesUnfinished(t *testing.T) {
	s := readySQLite(t)
	var aRuns, bRuns atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		if aRuns.Add(1) == 1 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	b.AddNode("b").WithActionFunc(func(context.Context, *WorkflowData) error { bRuns.Add(1); return nil })
	b.AddNode("c").DependsOn("b").WithAction(readyNoop())
	w := readyWF(t, b, s)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Execute(ctx) }()
	require.Eventually(t, func() bool { return statusNow(s, "c") == Completed }, 10*time.Second, 5*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	assert.Equal(t, Pending, readyStatus(t, s, "a"), "an interrupted node is not published")

	require.NoError(t, readyWF(t, b, s).Execute(context.Background()))
	assert.Equal(t, int32(1), bRuns.Load(), "b committed: it does not run again")
	assert.Equal(t, int32(2), aRuns.Load())
	assert.Equal(t, Completed, readyStatus(t, s, "a"))
}

const (
	readyCrashDBEnv     = "M26_READY_CRASH_DB"
	readyCrashMarkerEnv = "M26_READY_CRASH_DIR"
)

func readyCrashBuilder(dir string, aBlocks bool) *WorkflowBuilder {
	mark := func(name string) {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			panic(err)
		}
		_, _ = f.WriteString("x") //nolint:errcheck // a missing mark fails the assertions
		_ = f.Close()             //nolint:errcheck // as above
	}
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
		mark("a")
		if aBlocks {
			select {} // until the process is killed
		}
		return nil
	})
	b.AddNode("b").WithActionFunc(func(context.Context, *WorkflowData) error { mark("b"); return nil })
	b.AddNode("c").DependsOn("b").WithActionFunc(func(context.Context, *WorkflowData) error { mark("c"); return nil })
	return b
}

func TestReadyExec_CrashWorkerEntry(t *testing.T) {
	db := os.Getenv(readyCrashDBEnv)
	if db == "" {
		t.Skip("subprocess worker of TestReadyExec_KilledProcessResumesOnlyTheUnfinishedNode")
	}
	s, err := NewSQLiteStore(db)
	require.NoError(t, err)
	w, err := FromBuilder(readyCrashBuilder(os.Getenv(readyCrashMarkerEnv), true).WithStore(s))
	require.NoError(t, err)
	_ = w.Execute(context.Background()) //nolint:errcheck // never returns: a blocks until the process is killed
}

// The acceptance across a real crash (the consumer's §3 evidence): A blocks; B and its dependent C both commit while
// A still runs; the process is killed with both completions durable; the restart runs A alone, never B or C again.
func TestReadyExec_KilledProcessResumesOnlyTheUnfinishedNode(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "crash.db")
	cmd := exec.Command(os.Args[0], "-test.run=^TestReadyExec_CrashWorkerEntry$", "-test.count=1") //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), readyCrashDBEnv+"="+db, readyCrashMarkerEnv+"="+dir)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	defer func() {
		if t.Failed() {
			t.Logf("worker output:\n%s", out.String())
		}
	}()
	require.NoError(t, cmd.Start())
	killed := false
	t.Cleanup(func() {
		if !killed {
			_ = cmd.Process.Kill() //nolint:errcheck // cleanup
			_ = cmd.Wait()         //nolint:errcheck // cleanup
		}
	})
	count := func(name string) int {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return 0
		}
		return len(b)
	}
	// Kill only once both chain completions are committed: read them over a separate read-only connection.
	committed := func() bool {
		raw, err := sql.Open("sqlite", "file:"+db+"?mode=ro")
		if err != nil {
			return false
		}
		defer raw.Close() //nolint:errcheck // read-only probe
		var n int
		err = raw.QueryRow(`SELECT COUNT(*) FROM nodes WHERE workflow_id = 'rw' AND node_name IN ('b', 'c') AND status = ?`,
			string(Completed)).Scan(&n)
		return err == nil && n == 2
	}
	require.Eventually(t, func() bool { return count("a") > 0 && committed() }, 30*time.Second, 10*time.Millisecond,
		"b and c never both committed while a ran")
	require.NoError(t, cmd.Process.Signal(syscall.SIGKILL))
	_ = cmd.Wait() //nolint:errcheck // killed
	killed = true

	s, err := NewSQLiteStore(db)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // test cleanup
	assert.Equal(t, Completed, readyStatus(t, s, "b"))
	w, err := FromBuilder(readyCrashBuilder(dir, false).WithStore(s))
	require.NoError(t, err)
	require.NoError(t, w.Execute(context.Background()))
	assert.Equal(t, 1, count("b"), "b's confirmed completion is never run again")
	assert.Equal(t, 1, count("c"), "c's confirmed completion is never run again")
	assert.Equal(t, 2, count("a"), "a had not committed: it runs again")
	for _, n := range []string{"a", "b", "c"} {
		assert.Equal(t, Completed, readyStatus(t, s, n), n)
	}
}

// syncFailStore is an InMemoryStore whose Sync can be made to fail.
type syncFailStore struct {
	*InMemoryStore
	fail atomic.Bool
}

func (s *syncFailStore) Sync(string) error {
	if s.fail.Load() {
		return errors.New("disk gone")
	}
	return nil
}

// A node's dependents launch only after its result is confirmed; a failed sync stops the drive without recording a
// failure or compensating.
func TestReadyExec_FailedSyncStopsBeforeDependents(t *testing.T) {
	s := &syncFailStore{InMemoryStore: NewInMemoryStore()}
	var aRuns, bRuns, comp atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
		aRuns.Add(1)
		s.fail.Store(true)
		return nil
	}).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp.Add(1); return nil })
	b.AddNode("b").DependsOn("a").WithActionFunc(func(context.Context, *WorkflowData) error { bRuns.Add(1); return nil })
	err := readyWF(t, b, s).Execute(context.Background())
	require.ErrorContains(t, err, "disk gone")
	assert.Zero(t, bRuns.Load(), "b did not launch on an unconfirmed result")
	assert.Zero(t, comp.Load(), "a store fault does not compensate")
	d, lerr := s.Load("rw")
	require.NoError(t, lerr)
	assert.False(t, d.IsRollingBack())

	s.fail.Store(false)
	require.NoError(t, readyWF(t, b, s).Execute(context.Background()))
	assert.Equal(t, int32(1), aRuns.Load())
	assert.Equal(t, int32(1), bRuns.Load())
}

// The first hard failure halts the run: running siblings are cancelled (one that still completes is committed),
// dependents are skipped, and a resumed drive returns the failure without running anything.
func TestReadyExec_HardFailureHaltsDurably(t *testing.T) {
	s := readySQLite(t)
	var runs sync.Map
	count := func(n string) {
		v, _ := runs.LoadOrStore(n, new(atomic.Int32))
		v.(*atomic.Int32).Add(1) //nolint:errcheck,forcetypeassert // test counter
	}
	got := func(n string) int32 {
		v, ok := runs.Load(n)
		if !ok {
			return 0
		}
		return v.(*atomic.Int32).Load() //nolint:errcheck,forcetypeassert // test counter
	}
	started := make(chan struct{}, 2)
	b := readyBuilder()
	b.AddNode("x").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		count("x")
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err() // cancelled by the halt: interrupted, not failed
	})
	b.AddNode("y").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		count("y")
		started <- struct{}{}
		<-ctx.Done()
		return nil // finishes anyway: committed
	})
	b.AddNode("f").WithActionFunc(func(context.Context, *WorkflowData) error {
		count("f")
		<-started
		<-started
		return errors.New("boom")
	})
	b.AddNode("d").DependsOn("f").WithActionFunc(func(context.Context, *WorkflowData) error { count("d"); return nil })
	err := readyWF(t, b, s).Execute(context.Background())
	var ee *ExecutionError
	require.ErrorAs(t, err, &ee)
	require.Len(t, ee.FailedNodes, 1)
	assert.Equal(t, "f", ee.FailedNodes[0].NodeName)
	assert.Equal(t, Failed, readyStatus(t, s, "f"))
	assert.Equal(t, Pending, readyStatus(t, s, "x"))
	assert.Equal(t, Completed, readyStatus(t, s, "y"))
	assert.Equal(t, Skipped, readyStatus(t, s, "d"))

	err = readyWF(t, b, s).Execute(context.Background())
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, "f", ee.FailedNodes[0].NodeName)
	assert.Equal(t, int32(1), got("f"))
	assert.Equal(t, int32(1), got("x"), "nothing runs after a durable halt")
	assert.Zero(t, got("d"))
}

// spyStore records every checkpoint a drive writes.
type spyStore struct {
	*InMemoryStore
	mu    sync.Mutex
	snaps []*WorkflowData
}

func (s *spyStore) SaveCheckpoint(d *WorkflowData) error {
	s.mu.Lock()
	s.snaps = append(s.snaps, d.Clone())
	s.mu.Unlock()
	return s.InMemoryStore.SaveCheckpoint(d)
}

// A saga's halt and its rollback marker land in the same checkpoint; the rollback compensates the committed step.
func TestReadyExec_SagaHaltCarriesTheRollbackMarker(t *testing.T) {
	s := &spyStore{InMemoryStore: NewInMemoryStore()}
	var comp atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp.Add(1); return nil })
	b.AddNode("f").DependsOn("a").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") })
	err := readyWF(t, b, s).Execute(context.Background())
	require.ErrorIs(t, err, ErrRolledBack)
	var ee *ExecutionError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, int32(1), comp.Load())
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	for _, snap := range s.snaps {
		if st, _ := snap.GetNodeStatus("f"); st == Failed {
			found = true
			assert.True(t, snap.IsRollingBack(), "the first checkpoint with the failure carries the marker")
			assert.Equal(t, TriggerFailure, snap.TriggerCause())
			break
		}
	}
	assert.True(t, found)
}

// A tolerated failure publishes nothing; an ordinary dependent runs, a success-only dependent is skipped.
func TestReadyExec_ToleratedFailurePublishesNothing(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	b.AddNode("a").WritesKeys("k").WithContinueOnError().WithActionFunc(func(_ context.Context, d *WorkflowData) error {
		d.Set("k", "v")
		d.SetOutput("a", "out")
		return errors.New("tolerated")
	})
	b.AddNode("b").DependsOn("a").WithAction(readyNoop())
	b.AddNode("c").DependsOnSuccess("a").WithAction(readyNoop())
	require.NoError(t, readyWF(t, b, s).Execute(context.Background()))
	d, err := s.Load("rw")
	require.NoError(t, err)
	_, has := d.Get("k")
	assert.False(t, has)
	_, has = d.GetOutput("a")
	assert.False(t, has)
	assert.Equal(t, Failed, readyStatus(t, s, "a"))
	assert.Equal(t, Completed, readyStatus(t, s, "b"))
	assert.Equal(t, Skipped, readyStatus(t, s, "c"))
}

// A write outside the declared set fails the node and discards its whole result.
func TestReadyExec_UndeclaredWriteFailsTheNode(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	b.AddNode("a").WritesKeys("k").WithActionFunc(func(_ context.Context, d *WorkflowData) error {
		d.Set("k", "v")
		d.Set("other", "v")
		d.SetOutput("a", "out")
		return nil
	})
	err := readyWF(t, b, s).Execute(context.Background())
	require.ErrorIs(t, err, ErrUndeclaredWrite)
	d, lerr := s.Load("rw")
	require.NoError(t, lerr)
	_, has := d.Get("k")
	assert.False(t, has)
	_, has = d.GetOutput("a")
	assert.False(t, has)
	assert.Equal(t, Failed, readyStatus(t, s, "a"))
}

// Each retry starts from the launch snapshot: a failed attempt's writes are not published by a later success.
func TestReadyExec_RetryStartsFromTheLaunchSnapshot(t *testing.T) {
	s := readySQLite(t)
	attempt := 0
	b := readyBuilder()
	b.AddNode("a").WritesKeys("k").WithRetries(1).WithActionFunc(func(_ context.Context, d *WorkflowData) error {
		attempt++
		if attempt == 1 {
			d.Set("k", "bad")
			d.SetOutput("a", "bad")
			return errors.New("transient")
		}
		_, saw := d.Get("k")
		if saw {
			return errors.New("the retry saw the failed attempt's write")
		}
		return nil
	})
	require.NoError(t, readyWF(t, b, s).Execute(context.Background()))
	d, err := s.Load("rw")
	require.NoError(t, err)
	_, has := d.Get("k")
	assert.False(t, has)
	_, has = d.GetOutput("a")
	assert.False(t, has)
	assert.Equal(t, 2, attempt)
}

// Values are frozen at the node's return in the representation a reload gives; a retained reference cannot change
// them, and a successor sees the same value with or without a restart.
func TestReadyExec_ValuesAreFrozenInTheDurableRepresentation(t *testing.T) {
	stores := map[string]func(t *testing.T) WorkflowStore{
		"sqlite": func(t *testing.T) WorkflowStore { return readySQLite(t) },
		"memory": func(*testing.T) WorkflowStore { return NewInMemoryStore() },
		"flatbuffers": func(t *testing.T) WorkflowStore {
			s, err := NewFlatBuffersStore(t.TempDir())
			require.NoError(t, err)
			return s
		},
	}
	for name, mk := range stores {
		t.Run(name, func(t *testing.T) {
			s := mk(t)
			var retained map[string]any
			seen := map[string]any{}
			b := readyBuilder()
			b.AddNode("a").WritesKeys("m", "n", "z").WithActionFunc(func(_ context.Context, d *WorkflowData) error {
				retained = map[string]any{"x": 1}
				d.Set("m", retained)
				d.Set("n", 7)
				d.Set("z", nil)
				d.SetOutput("a", map[string]any{"o": true})
				return nil
			})
			b.AddNode("b").DependsOn("a").WithActionFunc(func(context.Context, *WorkflowData) error {
				retained["x"] = 2 // a reference the action kept
				return nil
			})
			b.AddNode("c").DependsOn("b").WithActionFunc(func(_ context.Context, d *WorkflowData) error {
				for _, k := range []string{"m", "n", "z"} {
					seen[k], _ = d.Get(k)
				}
				seen["out"], _ = d.GetOutput("a")
				return nil
			})
			require.NoError(t, readyWF(t, b, s).Execute(context.Background()))
			assert.Equal(t, `{"x":1}`, seen["m"])
			assert.Equal(t, int64(7), seen["n"])
			assert.Equal(t, "null", seen["z"])
			assert.Equal(t, `{"o":true}`, seen["out"])
			d, err := s.Load("rw")
			require.NoError(t, err)
			for _, k := range []string{"m", "n", "z"} {
				v, _ := d.Get(k)
				assert.Equal(t, seen[k], v, "reload of %s", k)
			}
			out, _ := d.GetOutput("a")
			assert.Equal(t, seen["out"], out)
		})
	}
}

// A timer parks the run; Tick resumes it once due.
func TestReadyExec_TimerParksAndTickResumes(t *testing.T) {
	s := readySQLite(t)
	clk := NewFakeClock(time.Unix(1000, 0))
	b := readyBuilder()
	b.AddTimer("t", time.Hour)
	b.AddNode("after").DependsOn("t").WithAction(readyNoop())
	b.AddNode("free").WithAction(readyNoop())
	w := readyWF(t, b, s).WithClock(clk)
	require.ErrorIs(t, w.Execute(context.Background()), ErrSuspended)
	assert.Equal(t, Waiting, readyStatus(t, s, "t"))
	assert.Equal(t, Completed, readyStatus(t, s, "free"))
	fired, err := w.Tick(context.Background(), time.Unix(1000, 0).Add(30*time.Minute))
	require.NoError(t, err)
	assert.False(t, fired)
	fired, err = w.Tick(context.Background(), time.Unix(1000, 0).Add(2*time.Hour))
	require.NoError(t, err)
	assert.True(t, fired)
	assert.Equal(t, Completed, readyStatus(t, s, "after"))
}

// A signal is consumed by its node's commit and acknowledged only after it.
func TestReadyExec_SignalIsAckedAfterItsCommit(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	b.AddWaitForSignal("s", "go")
	b.AddNode("after").DependsOn("s").WithAction(readyNoop())
	w := readyWF(t, b, s)
	require.ErrorIs(t, w.Execute(context.Background()), ErrSuspended)
	require.NoError(t, w.DeliverAndResume(context.Background(), Signal{ID: "sig-1", Name: "go", Payload: "p"}))
	assert.Equal(t, Completed, readyStatus(t, s, "after"))
	d, err := s.Load("rw")
	require.NoError(t, err)
	out, _ := d.GetOutput("s")
	assert.Equal(t, "p", out)
	sigs, err := s.TakeSignals("rw")
	require.NoError(t, err)
	assert.Empty(t, sigs, "acknowledged")
}

// mailboxFaultStore fails every mailbox read.
type mailboxFaultStore struct{ *SQLiteStore }

func (s mailboxFaultStore) TakeSignals(string) ([]Signal, error) {
	return nil, ErrIO
}

// A mailbox read fault is the store's: the drive stops without a failure and without compensating.
func TestReadyExec_MailboxFaultIsAStoreFault(t *testing.T) {
	inner := readySQLite(t)
	s := mailboxFaultStore{inner}
	var comp atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp.Add(1); return nil })
	b.AddWaitForSignal("s", "go").DependsOn("a")
	err := readyWF(t, b, s).Execute(context.Background())
	require.ErrorIs(t, err, ErrIO)
	assert.Zero(t, comp.Load())
	assert.Equal(t, Pending, readyStatus(t, inner, "s"))
	d, lerr := inner.Load("rw")
	require.NoError(t, lerr)
	assert.False(t, d.IsRollingBack())
}

// Cancelling an ordinary ready drive of a saga rolls back the committed steps, as a level drive does.
func TestReadyExec_CancelledSagaRollsBackCommittedSteps(t *testing.T) {
	s := readySQLite(t)
	var comp atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp.Add(1); return nil })
	b.AddNode("x").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { <-ctx.Done(); return ctx.Err() })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- readyWF(t, b, s).Execute(ctx) }()
	require.Eventually(t, func() bool { return statusNow(s, "a") == Completed }, 10*time.Second, 5*time.Millisecond)
	cancel()
	err := <-done
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, ErrRolledBack)
	assert.Equal(t, int32(1), comp.Load())
}

// A choice bypasses its untaken branch through its own commit; the merge fires on the taken tail.
func TestReadyExec_ChoiceAndMerge(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	b.AddChoice("c").When(func(*WorkflowData) bool { return true }, "p").Otherwise("q")
	b.AddNode("p").WithAction(readyNoop())
	b.AddNode("q").WithAction(readyNoop())
	b.AddMerge("m").From("p", "q")
	require.NoError(t, readyWF(t, b, s).Execute(context.Background()))
	for n, want := range map[string]NodeStatus{"c": Completed, "p": Completed, "q": Bypassed, "m": Completed} {
		assert.Equal(t, want, readyStatus(t, s, n), n)
	}
}

func TestReadyExec_ConcurrencyIsBounded(t *testing.T) {
	s := readySQLite(t)
	var inflight, peak atomic.Int32
	b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 2})
	for _, n := range []string{"n1", "n2", "n3", "n4", "n5", "n6"} {
		b.AddNode(n).WithActionFunc(func(context.Context, *WorkflowData) error {
			v := inflight.Add(1)
			for {
				p := peak.Load()
				if v <= p || peak.CompareAndSwap(p, v) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			inflight.Add(-1)
			return nil
		})
	}
	require.NoError(t, readyWF(t, b, s).Execute(context.Background()))
	assert.Equal(t, int32(2), peak.Load())
}

// noMailboxStore is a checkpointing store without a signal mailbox.
type noMailboxStore struct{ inner *InMemoryStore }

func (s noMailboxStore) Save(d *WorkflowData) error            { return s.inner.Save(d) }
func (s noMailboxStore) SaveCheckpoint(d *WorkflowData) error  { return s.inner.SaveCheckpoint(d) }
func (s noMailboxStore) Load(id string) (*WorkflowData, error) { return s.inner.Load(id) }
func (s noMailboxStore) ListWorkflows() ([]string, error)      { return s.inner.ListWorkflows() }
func (s noMailboxStore) Delete(id string) error                { return s.inner.Delete(id) }

// The drive refuses a store it cannot run on, before taking a claim or writing anything.
func TestReadyExec_PreflightRefusesUnsupportedStores(t *testing.T) {
	ctx := context.Background()
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	require.ErrorIs(t, readyWF(t, b, nil).Execute(ctx), ErrValidation, "no store")

	sb := readyBuilder()
	sb.AddWaitForSignal("s", "go")
	require.ErrorIs(t, readyWF(t, sb, noMailboxStore{NewInMemoryStore()}).Execute(ctx), ErrValidation, "no mailbox")

	mp := mkFaultStore(t, WithMultiProcess())
	err := readyWF(t, b, mp).Execute(ctx)
	require.ErrorIs(t, err, ErrValidation, "a multi-process store needs a claim")
	_, lerr := mp.Load("rw")
	require.ErrorIs(t, lerr, ErrNotFound, "nothing written")
	require.ErrorIs(t, readyWF(t, b, mailboxFaultStore{mp}).WithMultiProcessLocker("A").Execute(ctx), ErrValidation,
		"a decorator cannot bind the claim")
	tok, err := mp.Claim(ctx, "rw", "B")
	require.NoError(t, err)
	assert.Equal(t, int64(1), int64(tok), "refused before the locker took a claim")
	require.NoError(t, mp.Release("rw", tok))
	require.NoError(t, readyWF(t, b, mp).WithMultiProcessLocker("A").Execute(ctx))
}

// A deferring store writes out what it still holds before the drive loads: the drive sees the durable halt.
func TestReadyExec_DeferredCheckpointIsFlushedBeforeLoad(t *testing.T) {
	s, err := NewFlatBuffersStore(t.TempDir(), WithDurabilityMode(Batched(10)))
	require.NoError(t, err)
	var ran atomic.Int32
	b := readyBuilder()
	b.AddNode("work").WithActionFunc(func(context.Context, *WorkflowData) error { ran.Add(1); return nil }).
		WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
	w := readyWF(t, b, s)
	d := NewWorkflowData("rw")
	d.setReserved(defDigestKey, w.dag.DefinitionDigest())
	d.SetNodeStatus("work", Pending)
	require.NoError(t, s.Save(d))
	d.SetNodeStatus("work", Failed)
	d.SetRollingBack(true)
	d.SetTriggerCause(TriggerFailure)
	require.NoError(t, s.SaveCheckpoint(d))
	limit := s.maxFileSize
	s.maxFileSize = 1
	require.Error(t, s.Sync("rw"))
	s.maxFileSize = limit

	err = w.Execute(context.Background())
	require.ErrorIs(t, err, ErrRolledBack)
	assert.Zero(t, ran.Load(), "the drive saw the halted run, not the stale file")
}

// A resumed saga's cause lists only the failures that halted it.
func TestReadyExec_RecoveredCauseExcludesToleratedFailures(t *testing.T) {
	b := readyBuilder()
	b.AddNode("tol").WithAction(readyNoop()).WithContinueOnError()
	b.AddNode("hard").WithAction(readyNoop())
	dag, err := b.Build()
	require.NoError(t, err)
	d := NewWorkflowData("rw")
	d.SetNodeStatus("tol", Failed)
	d.SetNodeStatus("hard", Failed)
	var ee *ExecutionError
	require.ErrorAs(t, reconstructCause(d, dag), &ee)
	require.Len(t, ee.FailedNodes, 1)
	assert.Equal(t, "hard", ee.FailedNodes[0].NodeName)
	assert.True(t, strings.Contains(ee.Error(), "hard"))
}

// A resumed drive confirms the committed state before acting on it: an unconfirmable halt is not reported as one.
func TestReadyExec_ResumeConfirmsBeforeReportingTheHalt(t *testing.T) {
	s := &syncFailStore{InMemoryStore: NewInMemoryStore()}
	b := readyBuilder()
	b.AddNode("f").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") })
	var ee *ExecutionError
	require.ErrorAs(t, readyWF(t, b, s).Execute(context.Background()), &ee)

	s.fail.Store(true)
	err := readyWF(t, b, s).Execute(context.Background())
	require.ErrorContains(t, err, "disk gone")
	assert.False(t, errors.As(err, &ee), "not reported as the halt")

	s.fail.Store(false)
	require.ErrorAs(t, readyWF(t, b, s).Execute(context.Background()), &ee)
}

// A drive cancelled during a node's retry backoff does not start another attempt: the node stays open.
func TestReadyExec_CancelDuringBackoffStartsNoAttempt(t *testing.T) {
	s := readySQLite(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := 0
	b := readyBuilder()
	b.AddNode("a").WithRetries(2).WithActionFunc(func(context.Context, *WorkflowData) error {
		attempts++
		cancel()
		return errors.New("transient")
	})
	require.ErrorIs(t, readyWF(t, b, s).Execute(ctx), context.Canceled)
	assert.Equal(t, 1, attempts)
	assert.NotEqual(t, Failed, statusNow(s, "a"), "not failed: its outcome is still open")
}

// A ready graph's node names and write keys are persisted: Build refuses ones a JSON store would rewrite.
func TestReadyExec_BuildRefusesInvalidUTF8NamesAndKeys(t *testing.T) {
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WritesKeys("k\xff")
	_, err := b.Build()
	require.ErrorIs(t, err, ErrValidation)

	b = readyBuilder()
	b.AddNode("n\xff").WithAction(readyNoop())
	_, err = b.Build()
	require.ErrorIs(t, err, ErrValidation)
}

// A value the encoder could only replace with a placeholder (here a NaN inside a map, and a channel) fails the node
// instead of publishing the placeholder.
func TestReadyExec_UnencodableValueFailsTheNode(t *testing.T) {
	for name, v := range map[string]any{"nested NaN": map[string]any{"x": math.NaN()}, "channel": make(chan int)} {
		t.Run(name, func(t *testing.T) {
			s := NewInMemoryStore()
			b := readyBuilder()
			b.AddNode("a").WritesKeys("k").WithActionFunc(func(_ context.Context, d *WorkflowData) error {
				d.Set("k", v)
				return nil
			})
			require.ErrorIs(t, readyWF(t, b, s).Execute(context.Background()), ErrValidation)
			d, err := s.Load("rw")
			require.NoError(t, err)
			_, has := d.Get("k")
			assert.False(t, has)
		})
	}
}
