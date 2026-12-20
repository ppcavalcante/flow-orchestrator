package workflow

// Coverage round (pkg/workflow 90% floor): smaller public surfaces whose failure or instrumented paths
// had no test — the metrics-enabled WorkflowData operations, the JSON→FlatBuffers migration's refusal
// of an unreadable file, the OTel bridge's instrument-registration failures, the read-only reader's
// schema check, and the schedule poller's scan/cutover error reporting.

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ppcavalcante/flow-orchestrator/pkg/workflow/metrics"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

func TestCov_WorkflowData_MetricsEnabledOperationsAreTracked(t *testing.T) {
	cfg := WorkflowDataConfig{MetricsConfig: metrics.ConfigFromLiteral(true, 1.0)}
	d := NewWorkflowDataWithConfig("wf", cfg)
	count := func(op metrics.OperationType) int64 {
		st, _ := d.GetMetrics().GetOperationStats(op)
		return st.Count
	}

	require.True(t, d.IsNodeRunnable("a"), "an unknown node is runnable")
	d.SetNodeStatus("a", Completed)
	require.False(t, d.IsNodeRunnable("a"), "a completed node is not")
	require.Equal(t, int64(2), count(metrics.OpIsNodeRunnable))

	d.Set("n", int64(42))
	v, ok := d.GetInt64("n")
	require.True(t, ok)
	require.Equal(t, int64(42), v)
	_, ok = d.GetInt64("missing")
	require.False(t, ok)
	require.Equal(t, int64(2), count(metrics.OpGetInt64))

	src := NewWorkflowData("wf")
	src.SetNodeStatus("b", Failed)
	src.Set("k", "v")
	snap, err := src.Snapshot()
	require.NoError(t, err)
	require.NoError(t, d.LoadSnapshot(snap))
	require.Equal(t, int64(1), count(metrics.OpLoadSnapshot))
	st, _ := d.GetNodeStatus("b")
	require.Equal(t, Failed, st)
	got, _ := d.Get("k")
	require.Equal(t, "v", got)
	require.Error(t, d.LoadSnapshot([]byte("{not json")), "a malformed snapshot is refused on the tracked path too")
	require.Equal(t, int64(2), count(metrics.OpLoadSnapshot))
}

func TestCov_JSONMigration_UnreadableFileAbortsWithoutDeleting(t *testing.T) {
	dir := t.TempDir()
	js, err := NewJSONFileStore(dir)
	require.NoError(t, err)
	good := NewWorkflowData("good")
	good.SetNodeStatus("n", Completed)
	require.NoError(t, js.Save(good))
	bad := filepath.Join(dir, "bad.json")
	require.NoError(t, os.WriteFile(bad, []byte("{not json"), 0o600))

	_, err = js.MigrateToFlatBuffers(true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to load workflow bad")
	_, statErr := os.Stat(bad)
	require.NoError(t, statErr, "a failed migration deletes no JSON file")
	_, statErr = os.Stat(filepath.Join(dir, "good.json"))
	require.NoError(t, statErr, "cleanup never ran for the files converted before the failure")

	// A file over the store's size ceiling is refused at the bounded read.
	require.NoError(t, os.WriteFile(bad, make([]byte, 64), 0o600))
	small, err := NewJSONFileStore(dir, WithJSONMaxFileSize(32))
	require.NoError(t, err)
	_, err = small.MigrateToFlatBuffers(true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to read workflow")
	_, statErr = os.Stat(bad)
	require.NoError(t, statErr)
}

// failingMeter fails the instrument (or callback registration) numbered failAt, counting from 1.
type failingMeter struct {
	noop.Meter
	mu     sync.Mutex
	calls  int
	failAt int
}

var errMeterInjected = errors.New("meter: injected failure")

func (m *failingMeter) next() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.calls == m.failAt {
		return errMeterInjected
	}
	return nil
}

func (m *failingMeter) Int64ObservableGauge(name string, opts ...metric.Int64ObservableGaugeOption) (metric.Int64ObservableGauge, error) {
	if err := m.next(); err != nil {
		return nil, err
	}
	return m.Meter.Int64ObservableGauge(name, opts...)
}

func (m *failingMeter) Int64ObservableCounter(name string, opts ...metric.Int64ObservableCounterOption) (metric.Int64ObservableCounter, error) {
	if err := m.next(); err != nil {
		return nil, err
	}
	return m.Meter.Int64ObservableCounter(name, opts...)
}

func (m *failingMeter) RegisterCallback(f metric.Callback, insts ...metric.Observable) (metric.Registration, error) {
	if err := m.next(); err != nil {
		return nil, err
	}
	return m.Meter.RegisterCallback(f, insts...)
}

type failingMeterProvider struct {
	noop.MeterProvider
	meter *failingMeter
}

func (p failingMeterProvider) Meter(string, ...metric.MeterOption) metric.Meter { return p.meter }

func TestCov_OTelBridge_InstrumentFailureIsErrIOAndRegistersNothing(t *testing.T) {
	want := []string{"queue.depth gauge", "inflight gauge", "reclaim counter", "fence counter", "superseded counter",
		"retry counter", "dead-letter counter", "missed-fire counter", "register dispatch OTel callback"}
	for i, label := range want {
		m := &failingMeter{failAt: i + 1}
		b, err := NewOTelDispatchBridge(nil, NewDispatchMetrics(), failingMeterProvider{meter: m})
		require.Nil(t, b, label)
		require.ErrorIs(t, err, ErrIO, label)
		require.ErrorIs(t, err, errMeterInjected, label)
		require.Contains(t, err.Error(), label)
		require.Equal(t, i+1, m.calls, "%s: construction stops at the first failure", label)
	}
	// The nil bridge a failed construction returns is safe to shut down.
	var b *OTelDispatchBridge
	require.NoError(t, b.Shutdown(context.Background()))
}

func TestCov_SQLiteReader_ForeignDatabaseIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "foreign.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE workflows (id TEXT PRIMARY KEY)`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	r, err := OpenSQLiteReader(path)
	require.Nil(t, r)
	require.ErrorIs(t, err, ErrCorruptData)
	require.Contains(t, err.Error(), "incompatible workflow reader tables")
}

func TestCov_SchedulePoller_ScanAndCutoverFailuresAreReportedAndFireNothing(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess())
	// First fire = anchor + period, a minute ago: due on the first successful tick.
	spec, err := NewIntervalSchedule("sch", "typ", time.Hour, time.Now().Add(-time.Hour-time.Minute))
	require.NoError(t, err)
	created, err := f.s.CreateSchedule(spec)
	require.NoError(t, err)
	require.True(t, created)

	var reported []error
	p, err := NewSchedulePoller(f.s, "poller", WithScheduleErrorHandler(func(id string, err error) {
		require.Empty(t, id, "a scan-level failure names no schedule")
		reported = append(reported, err)
	}))
	require.NoError(t, err)
	queued := func() int { return f.count(`SELECT COUNT(*) FROM work_queue`) }

	// A cancelled context ticks nothing (no cutover, no scan, no fire, no report).
	cutover := false
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	p.tick(cancelled, &cutover)
	require.False(t, cutover)
	require.Empty(t, reported)
	require.Equal(t, 0, queued())

	// The cutover fails to begin: reported, retried next tick, nothing scanned.
	disarm := armFaultFor(t, &faultPlan{kind: "begin", err: errFaultInjected})
	p.tick(context.Background(), &cutover)
	disarm()
	require.False(t, cutover, "the cutover is not marked done when it failed")
	require.Len(t, reported, 1)
	requireInjected(t, reported[0])
	require.Equal(t, 0, queued())

	// The due scan fails: reported, nothing fired.
	disarm = armFaultFor(t, &faultPlan{kind: "query", sqlSubstr: "SELECT id FROM (", err: errFaultInjected})
	p.tick(context.Background(), &cutover)
	disarm()
	require.True(t, cutover, "the cutover committed before the scan failed")
	require.Len(t, reported, 2)
	requireInjected(t, reported[1])
	require.Equal(t, 0, queued())

	// With the faults gone the due schedule fires once.
	p.tick(context.Background(), &cutover)
	require.Len(t, reported, 2, "no further error")
	require.Equal(t, 1, queued(), "the due slot fired")
}

func TestCov_Workflow_TypedNilStoreIsRefusedNotPanicking(t *testing.T) {
	for name, store := range map[string]WorkflowStore{
		"sqlite":    (*SQLiteStore)(nil),
		"in-memory": (*InMemoryStore)(nil),
	} {
		b := NewWorkflowBuilder().WithWorkflowID("wf")
		b.AddStartNode("n").WithAction(ActionFunc(func(context.Context, *WorkflowData) error {
			t.Fatalf("%s: no node may run on a typed-nil store", name)
			return nil
		}))
		dag, err := b.Build()
		require.NoError(t, err)
		w := newWorkflowForTest(nil)
		w.WorkflowID, w.dag, w.Store = "wf", dag, store
		require.ErrorIs(t, w.Execute(context.Background()), ErrValidation, name)
	}
}

func TestCov_FanOut_ClearedBranchRetriesRunTheBranchOnceAndNeedAStore(t *testing.T) {
	var calls int
	var mu sync.Mutex
	failing := ActionFunc(func(context.Context, *WorkflowData) error {
		mu.Lock()
		calls++
		mu.Unlock()
		return errors.New("branch failed")
	})
	build := func(clear bool) *DAG {
		b := NewWorkflowBuilder().WithWorkflowID("fan")
		nb := b.AddFanOut("fan", intItemsExpander(1), failing).WithBranchRetries(2, time.Millisecond)
		if clear {
			nb.WithBranchRetries(0, 0) // count <= 0 clears the policy again
		}
		dag, err := b.Build()
		require.NoError(t, err)
		return dag
	}
	run := func(clear bool) int {
		calls = 0
		w := newWorkflowForTest(NewInMemoryStore())
		w.WorkflowID, w.dag = "fan", build(clear)
		require.Error(t, w.Execute(context.Background()))
		return calls
	}
	require.Equal(t, 3, run(false), "the policy retries the failing branch twice")
	require.Equal(t, 1, run(true), "with the policy cleared the branch runs exactly once")

	// A fan-out driven with no parent store fails loudly before expanding anything.
	calls = 0
	err := build(true).Execute(context.Background(), NewWorkflowData("bare"))
	require.ErrorIs(t, err, ErrSubWorkflowRequiresStore)
	require.Zero(t, calls)
}

func TestCov_InspectSubmission_OutOfRangeTriggerCauseIsCorrupt(t *testing.T) {
	f := newTxFaultFix(t, WithMultiProcess())
	_, err := f.s.Enqueue("wf", "typ", nil)
	require.NoError(t, err)
	require.NoError(t, f.s.Save(NewWorkflowData("wf")))
	f.exec(`UPDATE workflows SET trigger_cause=99 WHERE id='wf'`)
	_, err = f.s.InspectSubmission("wf")
	require.ErrorIs(t, err, ErrCorruptData)
	require.Contains(t, err.Error(), "trigger cause 99")
	f.exec(`UPDATE workflows SET trigger_cause=0 WHERE id='wf'`)
	sub, err := f.s.InspectSubmission("wf")
	require.NoError(t, err)
	require.Equal(t, TriggerNone, sub.RollbackTrigger)
}

func TestCov_FileStores_UncreatableDirectoryFails(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
	js, err := NewJSONFileStore(filepath.Join(blocker, "json"))
	require.Nil(t, js)
	require.ErrorContains(t, err, "failed to create directory")
	fb, err := NewFlatBuffersStore(filepath.Join(blocker, "fb"))
	require.Nil(t, fb)
	require.ErrorContains(t, err, "failed to create directory")
}

func TestCov_SQLiteQuery_ListRollingBackSince(t *testing.T) {
	s := mkSQLiteCovStore(t)
	d := NewWorkflowData("rb")
	d.SetNodeStatus("n", Failed)
	require.NoError(t, s.Save(d))
	// Pin updated_at so the cut-off boundary is exact: since is inclusive (updated_at >= since).
	const at = int64(1_000_000)
	_, err := s.db.ExecContext(context.Background(), `UPDATE workflows SET rolling_back=1, updated_at=? WHERE id='rb'`, at)
	require.NoError(t, err)
	ids, err := s.ListRollingBack(at)
	require.NoError(t, err)
	require.Equal(t, []string{"rb"}, ids, "a workflow updated exactly at the cut-off is included")
	ids, err = s.ListRollingBack(at + 1)
	require.NoError(t, err)
	require.Empty(t, ids, "nothing updated after a later cut-off")
	ids, err = s.ListRollingBack(math.MaxInt64)
	require.NoError(t, err)
	require.Empty(t, ids, "nothing updated after a future cut-off")
}

// An ordinary action runs on a sealed view: arming or disarming a wait, or journaling a rollback cause, is a
// forge attempt that fails the node with ErrSealed — and none of it reaches the journal.
func TestCov_Sealed_ActionCannotForgeWaitsOrTheTriggerCause(t *testing.T) {
	for name, forge := range map[string]func(d *WorkflowData){
		"SetWait":         func(d *WorkflowData) { d.SetWait("timer", 1) },
		"ClearWait":       func(d *WorkflowData) { d.ClearWait("timer") },
		"SetTriggerCause": func(d *WorkflowData) { d.SetTriggerCause(TriggerDeadlineExceeded) },
	} {
		store := NewInMemoryStore()
		seed := NewWorkflowData("wf")
		seed.SetWait("timer", 7) // an engine-armed wait the forge would clear
		require.NoError(t, store.Save(seed))
		b := NewWorkflowBuilder().WithWorkflowID("wf")
		b.AddStartNode("forger").WithAction(ActionFunc(func(_ context.Context, d *WorkflowData) error {
			forge(d)
			return nil // the action claims success; the seal fault overrides it
		}))
		dag, err := b.Build()
		require.NoError(t, err)
		w := newWorkflowForTest(store)
		w.WorkflowID, w.dag = "wf", dag
		require.ErrorIs(t, w.Execute(context.Background()), ErrSealed, name)

		got, err := store.Load("wf")
		require.NoError(t, err)
		st, _ := got.GetNodeStatus("forger")
		require.Equal(t, Failed, st, name)
		at, armed := got.GetWait("timer")
		require.True(t, armed, "%s: the engine's wait survives", name)
		require.Equal(t, int64(7), at, name)
		require.Equal(t, TriggerNone, got.TriggerCause(), "%s: no forged rollback cause", name)
	}
}

func TestCov_SQLiteLoad_UndecodableJournalRowIsErrCorruptData(t *testing.T) {
	s := mkSQLiteCovStore(t)
	d := NewWorkflowData("wf")
	d.SetNodeStatus("n", Completed)
	d.SetOutput("n", "out")
	d.Set("i", int64(5))
	d.SetWait("w", 100)
	require.NoError(t, s.Save(d))
	ctx := context.Background()
	for _, c := range []struct{ corrupt, repair string }{
		{`UPDATE data_kv SET i_val='x' WHERE key='i'`, `UPDATE data_kv SET i_val=5 WHERE key='i'`},
		{`UPDATE nodes SET has_output='x' WHERE node_name='n'`, `UPDATE nodes SET has_output=1 WHERE node_name='n'`},
		{`UPDATE waits SET fire_at='x' WHERE node_name='w'`, `UPDATE waits SET fire_at=100 WHERE node_name='w'`},
	} {
		_, err := s.db.ExecContext(ctx, c.corrupt)
		require.NoError(t, err)
		_, err = s.Load("wf")
		require.ErrorIs(t, err, ErrCorruptData, c.corrupt)
		_, err = s.db.ExecContext(ctx, c.repair)
		require.NoError(t, err)
	}
	got, err := s.Load("wf")
	require.NoError(t, err)
	v, ok := got.GetInt64("i")
	require.True(t, ok)
	require.Equal(t, int64(5), v)
	require.ErrorIs(t, s.Sync("../bad"), ErrValidation)
}

func TestCov_ExecutionMode_StringOfUnknownMode(t *testing.T) {
	require.Equal(t, "ExecutionMode(9)", ExecutionMode(9).String())
}

// DurableReadyNodes gives every consumed signal one owner: two waits, or a wait and an approval, on one signal
// name are refused at Build.
func TestCov_ReadyGraph_ASignalHasOneConsumer(t *testing.T) {
	build := func(configure func(b *WorkflowBuilder)) error {
		b := NewWorkflowBuilder().WithWorkflowID("r").WithExecutionMode(DurableReadyNodes)
		configure(b)
		_, err := b.Build()
		return err
	}
	err := build(func(b *WorkflowBuilder) {
		b.AddWaitForSignal("w1", "go")
		b.AddWaitForSignal("w2", "go")
	})
	require.ErrorIs(t, err, ErrValidation)
	require.Contains(t, err.Error(), `both consume signal "go"`)

	err = build(func(b *WorkflowBuilder) {
		b.AddWaitForSignal("a-wait", "z")
		b.AddApproval("z") // an approval consumes the signal named after it
	})
	require.ErrorIs(t, err, ErrValidation)
	require.Contains(t, err.Error(), `both consume signal "z"`)

	require.NoError(t, build(func(b *WorkflowBuilder) {
		b.AddWaitForSignal("a-wait", "y")
		b.AddApproval("z")
	}), "distinct signals build")
}

func TestCov_ZeroValueSurfacesAreInert(t *testing.T) {
	var d DAG // never built: no lock, no nodes
	n, ok := d.GetNode("x")
	require.Nil(t, n)
	require.False(t, ok)
	require.Nil(t, d.GetLevels())

	// A workflow with no store has no durable timers to report.
	b := NewWorkflowBuilder().WithWorkflowID("t")
	b.AddTimer("tm", time.Hour)
	dag, err := b.Build()
	require.NoError(t, err)
	w := newWorkflowForTest(nil)
	w.WorkflowID, w.dag = "t", dag
	due, err := w.DueTimers(time.Now())
	require.NoError(t, err)
	require.Nil(t, due)

	// MP mode on a store that cannot fence claims is a programmer error, refused loudly.
	w.Store = NewInMemoryStore()
	require.Panics(t, func() { w.WithMultiProcessLocker("owner") })

	// Batched(0) clamps to the documented minimum k=1 (every checkpoint written).
	fb, err := NewFlatBuffersStore(t.TempDir(), Batched(0))
	require.NoError(t, err)
	require.Equal(t, uint(1), fb.batchK)
}
