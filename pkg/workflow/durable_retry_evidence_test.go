package workflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Behind one driver error, either the reservation rolled back or its reply was lost.
func TestDurableEvidence_ReservationCommit(t *testing.T) {
	for _, kind := range []string{"reserveRollback", "reserveAck"} {
		t.Run(kind, func(t *testing.T) {
			s := mkFaultStore(t, WithSQLiteDurability(SQLiteBatched(3)))
			var calls atomic.Int32
			w := ddWorkflow(t, s, ddPolicy(1), counting(&calls, nil), nil)
			disarm := armFault(&faultPlan{kind: kind, err: errFaultInjected})
			defer disarm()
			err := w.Execute(t.Context())
			disarm()
			require.ErrorIs(t, err, ErrIO)
			require.Zero(t, calls.Load())
			if kind == "reserveRollback" {
				require.Equal(t, AttemptStateNever, ddSummary(t, s, "a").State)
				require.Empty(t, ddEvents(t, s, "a"))
				require.NoError(t, w.Execute(t.Context()))
				require.EqualValues(t, 1, calls.Load())
				require.Equal(t, []AttemptKind{AttemptStarted, AttemptSucceeded}, ddEvents(t, s, "a"))
				return
			}
			require.Equal(t, AttemptStateOpen, ddSummary(t, s, "a").State)
			require.Equal(t, []AttemptKind{AttemptStarted}, ddEvents(t, s, "a"))
			require.ErrorIs(t, w.Execute(t.Context()), ErrAttemptIndeterminate)
			require.Zero(t, calls.Load())
			require.Equal(t, []AttemptKind{AttemptStarted, AttemptInterrupted}, ddEvents(t, s, "a"))
		})
	}
}

func TestDurableEvidence_SkippedAnchor(t *testing.T) {
	for _, target := range []string{"anchor", "revision", "close"} {
		t.Run(target, func(t *testing.T) {
			s, _ := ledgerStore(t)
			snap := lwBound(t, s)
			snap.data.SetNodeStatus("a", Pending)
			trigger := map[string]string{
				"anchor":   "UPDATE OF attempt_rev ON workflows",
				"revision": "UPDATE OF rev ON journal_revs",
				"close":    "UPDATE OF committed_rev ON attempt_runs",
			}[target]
			require.NoError(t, rawExec(s, "CREATE TRIGGER skip_r4e BEFORE "+trigger+" BEGIN SELECT RAISE(IGNORE); END"))
			reserve := func() error {
				return s.saveDeltaLedger(ChangeSet{Nodes: []string{"a"}}, snap.data, driveFence{}, lwWrite(snap, lwReserve(snap)))
			}
			require.ErrorIs(t, reserve(), ErrCorruptData)
			require.Equal(t, snap.rev, lwAtRest(t, s))
			require.Empty(t, lwEvents(t, s))
			require.Equal(t, AttemptStateNever, lwSnap(t, s).attempts["a"].state)
			require.NoError(t, rawExec(s, "DROP TRIGGER skip_r4e"))
			require.NoError(t, reserve())
			require.Equal(t, snap.rev+1, lwAtRest(t, s))
			require.Equal(t, []AttemptKind{AttemptStarted}, lwEvents(t, s))
		})
	}
}

// Both workers open after the park. Exactly one claim, one new token and one retry.
func TestDurableEvidence_Contenders(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	path := t.TempDir() + "/contend.db"
	open := func() *SQLiteStore {
		s, err := NewSQLiteStore(path, WithMultiProcess(), withSQLiteClock(clk))
		require.NoError(t, err)
		return s
	}
	s := open()
	var runs atomic.Int32
	reg := qeRegistry(t, &runs, 1, qdPolicy(2), nil)
	_, err := s.Enqueue("rq", "qd", nil)
	require.NoError(t, err)
	first, err := RunNextResult(t.Context(), s, reg, "first")
	require.NoError(t, err)
	require.Equal(t, DispositionParked, first.Disposition)
	before := snapshotQueue(t, s, "rq")
	require.NoError(t, s.Close())
	clk.Advance(24 * time.Hour)
	a, b := open(), open()
	t.Cleanup(func() { require.NoError(t, a.Close()); require.NoError(t, b.Close()) })
	type result struct {
		r   DispatchResult
		err error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	ctx := t.Context()
	for owner, store := range map[string]*SQLiteStore{"a": a, "b": b} {
		go func() {
			<-start
			r, e := RunNextResult(ctx, store, reg, owner)
			results <- result{r, e}
		}()
	}
	close(start)
	x, y := <-results, <-results
	require.NoError(t, x.err)
	require.NoError(t, y.err)
	require.ElementsMatch(t, []Disposition{DispositionDone, DispositionNoWork}, []Disposition{x.r.Disposition, y.r.Disposition})
	after := snapshotQueue(t, b, "rq")
	require.Equal(t, before.Receipts+1, after.Receipts)
	require.Greater(t, after.Token, before.Token)
	require.EqualValues(t, 2, runs.Load())
}

// The early signal is observed by the external poll. Neither its timeout nor
// the later retry may be pulled forward or replace the original schedule slot.
func TestDurableEvidence_ScheduledMixedPark(t *testing.T) {
	q := newRDFix(t)
	ctx := t.Context()
	spec := mustSpec(t)(NewIntervalSchedule("sched", "scheduled", time.Minute, q.clk.Now())).WithBusinessKey("key")
	_, err := q.a.CreateSchedule(spec)
	require.NoError(t, err)
	q.clk.Advance(time.Minute)
	fired, err := q.a.fireDueLocked(ctx, "sched", "P")
	require.NoError(t, err)
	require.True(t, fired)
	slots := decisions(t, q.a, "sched")
	require.Len(t, slots, 1)
	slot := slots[0]
	var observed []SlotDecision
	var delivered atomic.Int32
	require.NoError(t, q.reg.Register("scheduled", func() (*DAG, error) {
		b := readyBuilder()
		b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			got, ok := ScheduledSlot(ctx)
			if !ok {
				return errors.New("missing slot")
			}
			observed = append(observed, got)
			if len(observed) == 1 {
				return errors.New("transient")
			}
			return nil
		}).WithDurableRetry(qdPolicy(2))
		b.AddWaitForSignalTimeout("w", "go", time.Hour)
		b.AddNode("received").WithActionFunc(counting(&delivered, nil)).DependsOn("w")
		return b.Build()
	}))
	drive := func(s *SQLiteStore, owner string, want Disposition) {
		res, e := RunNextResult(ctx, s, q.reg, owner)
		require.NoError(t, e)
		require.Equal(t, want, res.Disposition)
	}
	drive(q.a, "A", DispositionParked)
	var poll, wake int64
	require.NoError(t, q.a.db.QueryRow("SELECT poll_at,wake_at FROM work_queue WHERE workflow_id=?", slot.WorkflowID).Scan(&poll, &wake))
	require.Equal(t, q.clk.Now().Add(time.Minute).UnixNano(), wake)
	require.Equal(t, q.clk.Now().Add(5*time.Second).UnixNano(), poll)
	require.NoError(t, q.b.DeliverSignal(slot.WorkflowID, Signal{ID: "early", Name: "go"}))
	q.clk.Advance(5 * time.Second)
	drive(q.b, "B", DispositionParked)
	require.EqualValues(t, 1, delivered.Load())
	require.Zero(t, snapshotQueue(t, q.b, slot.WorkflowID).Signals)
	require.Equal(t, slots, observed)
	q.clk.Advance(55 * time.Second)
	drive(q.a, "A", DispositionDone)
	require.EqualValues(t, 1, delivered.Load())
	require.Equal(t, []SlotDecision{slot, slot}, observed)
	require.Equal(t, slots, decisions(t, q.a, "sched"))
}

func TestDurableEvidence_Telemetry(t *testing.T) {
	const (
		input  = "sentinel-4e-input"
		output = "sentinel-4e-output"
		secret = "sentinel-4e-error"
		boom   = "sentinel-4e-classifier"
		key    = "sentinel-4e-key"
		other  = "sentinel-4e-conflict"
	)
	clean := func(text string) {
		t.Helper()
		for _, marker := range []string{input, output, secret, boom, key, other} {
			require.NotContains(t, text, marker)
		}
	}
	ctx := t.Context()
	// Positive recorder control. A noop AddEvent would hide this leak.
	control := newRecordingProvider()
	_, span := control.Tracer("test").Start(ctx, "control")
	span.AddEvent(boom, trace.WithAttributes(attribute.String("field", secret)))
	span.End()
	require.Contains(t, control.allRecordedText(), boom)
	require.Contains(t, control.allRecordedText(), secret)

	tp := newRecordingProvider()
	f := newQD(t)
	var seen atomic.Int32
	build := func(s *SQLiteStore) *Workflow {
		return qdWorkflow(t, s, qdPolicy(2), func(_ context.Context, d *WorkflowData) error {
			if v, _ := d.Get("x"); v == input {
				seen.Add(1)
			}
			d.SetOutput("a", output)
			return errors.New(secret)
		}, func(b *WorkflowBuilder) { b.WithTracerProvider(tp) })
	}
	require.Equal(t, DispositionParked, f.driveA(build(f.a), []byte(`{"x":"sentinel-4e-input"}`)).Disposition)
	f.clk.Advance(time.Minute)
	require.Equal(t, DispositionFailed, f.reclaimB(build(f.b)).Disposition)
	require.EqualValues(t, 2, seen.Load())
	require.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptStarted, AttemptExhausted}, f.events("a"))
	attempts := 0
	for _, sp := range tp.finishedSpans() {
		require.True(t, sp.ended)
		require.Empty(t, sp.errs)
		if sp.name == "a" {
			attempts++
			require.Len(t, sp.attrs, 4)
			for _, field := range []string{"attempt", "remaining", "kind", "code"} {
				_, ok := sp.attrInt(field)
				require.True(t, ok, field)
			}
		}
	}
	require.Equal(t, 2, attempts)
	clean(tp.allRecordedText())

	s := readySQLite(t)
	tp = newRecordingProvider()
	p := ddPolicy(2)
	p.Classify = func(error) RetryDecision { panic(boom) }
	w := ddWorkflow(t, s, p, func(context.Context, *WorkflowData) error { return errors.New(secret) }, func(b *WorkflowBuilder) { b.WithTracerProvider(tp) })
	require.Error(t, w.Execute(ctx))
	require.Equal(t, []AttemptKind{AttemptStarted, AttemptFailed}, ddEvents(t, s, "a"))
	require.NotNil(t, tp.findByName("a"))
	clean(tp.allRecordedText())

	classified := s
	s = readySQLite(t)
	tp = newRecordingProvider()
	b := readyBuilder().WithTracerProvider(tp)
	b.AddNode("a").WithAction(readyNoop()).WithDurableRetry(ddPolicy(1)).WithContinueOnError()
	b.AddNode("later").WithAction(readyNoop()).DependsOn("a")
	w = readyWF(t, b, s)
	rsBind(t, s, w)
	rsLedger(t, s, w, "a", AttemptStateOpen, nil)
	require.ErrorIs(t, w.Execute(ctx), ErrAttemptIndeterminate)
	_, err := s.RequestAttemptResolution(ctx, "rw", "a", 1, ResolveFailed, key)
	require.NoError(t, err)
	_, err = s.RequestAttemptResolution(ctx, "rw", "a", 1, ResolveFailed, other)
	require.ErrorIs(t, err, ErrConflict)
	clean(err.Error())
	require.NoError(t, w.Execute(ctx))
	require.NotNil(t, tp.findByName("later"))
	clean(tp.allRecordedText())
	for _, v := range []struct {
		s  *SQLiteStore
		id string
	}{{f.b, "rq"}, {classified, "rw"}, {s, "rw"}} {
		page, e := v.s.AttemptEvents(ctx, v.id, "a", 0, 100)
		require.NoError(t, e)
		raw, e := json.Marshal(page)
		require.NoError(t, e)
		clean(string(raw))
	}
}

// Pin one connection on the pre-ledger schema. Its SQL exercises the old
// writer protocol even after a second connection migrates and binds.
func TestDurableEvidence_PreopenedWriter(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir() + "/up.db"
	s, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err)
	for _, id := range []string{"old1", "old2", "rq"} {
		_, err = s.Enqueue(id, "job", nil)
		require.NoError(t, err)
	}
	require.NoError(t, rawExec(s, `
        DROP TRIGGER trg_wq_retry_writer_v1;
        DROP TRIGGER trg_wq_retry_rev_v1;
        DROP TRIGGER trg_wq_wake_v1;
        DROP TRIGGER trg_wq_wake_insert_v1;
        DROP TRIGGER trg_ready_runs_retry_v1;
        DROP TRIGGER trg_ready_runs_retry_insert_v1;
        DROP TRIGGER trg_attempt_anchor_insert_v1;
        DROP TRIGGER trg_attempt_anchor_update_v1;
        DROP TRIGGER trg_attempt_anchor_delete_v1;
        DROP TRIGGER trg_attempt_wq_insert_v1;
        DROP TABLE attempt_resolutions;
        DROP TABLE attempt_events;
        DROP TABLE node_attempts;
        DROP TABLE attempt_runs;
        ALTER TABLE workflows DROP COLUMN attempt_rev;
        ALTER TABLE ready_runs DROP COLUMN retry;
        ALTER TABLE work_queue DROP COLUMN retry_rev;
        ALTER TABLE work_queue DROP COLUMN wake_at;
        ALTER TABLE work_queue DROP COLUMN decided_max;
        ALTER TABLE work_queue DROP COLUMN poll_at;
        ALTER TABLE work_queue DROP COLUMN poll_base;
        ALTER TABLE work_queue DROP COLUMN park_reason;
        INSERT INTO ready_runs(workflow_id,capability,bound_at) VALUES ('old1',1,1),('old2',2,2);`))
	require.NoError(t, s.Close())
	old, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer old.Close() //nolint:errcheck // cleanup
	c, err := old.Conn(ctx)
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // cleanup
	var count int
	require.NoError(t, c.QueryRowContext(ctx, "SELECT COUNT(*) FROM ready_runs").Scan(&count))
	require.Equal(t, 2, count)
	require.NoError(t, c.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_schema WHERE name='attempt_runs'").Scan(&count))
	require.Zero(t, count)

	upgraded, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err)
	defer upgraded.Close() //nolint:errcheck // cleanup
	require.NoError(t, c.QueryRowContext(ctx, `SELECT COUNT(*) FROM ready_runs WHERE retry=0 AND
        ((workflow_id='old1' AND capability=1) OR (workflow_id='old2' AND capability=2))`).Scan(&count))
	require.Equal(t, 2, count)
	require.NoError(t, reviewBind(upgraded, "direct", nodeA))
	for _, stmt := range []string{"UPDATE workflows SET updated_at=1 WHERE id='direct'", "DELETE FROM workflows WHERE id='direct'"} {
		_, err = c.ExecContext(ctx, stmt)
		require.ErrorContains(t, err, sqlAttemptBoundMsg)
	}
	_, err = upgraded.ClaimSpecific("A", "rq")
	require.NoError(t, err)
	_, err = upgraded.bindQueuedDurable("rq", upgraded.handleClaim("rq"), readyCapQueue, "digest-1", aqNodes, nil)
	require.NoError(t, err)
	before := snapshotQueue(t, upgraded, "rq")
	tx, err := c.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck // assertion failure
	_, err = tx.ExecContext(ctx, "UPDATE leases SET owner_id='old',lease_rev=lease_rev+1,ready_rev=ready_rev+1 WHERE workflow_id='rq'")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "UPDATE work_queue SET attempts=attempts+1,claim_rev=claim_rev+1,ready_rev=ready_rev+1 WHERE workflow_id='rq'")
	require.ErrorContains(t, err, sqlRetryRunMsg)
	require.NoError(t, tx.Rollback())
	require.Equal(t, before, snapshotQueue(t, upgraded, "rq"))
}

// The queue proof is issued after the final save, Sync and an exact claim
// check. Take over during the checkpoint query, while A holds its store lock.
func TestDurableEvidence_FinalSync(t *testing.T) {
	for _, takeover := range []bool{false, true} {
		name := "fail"
		if takeover {
			name = "takeover"
		}
		t.Run(name, func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1000, 0))
			h := openSharedLeaseStores(t, 2, clk, withSQLiteDriverName(registerFaultDriver()))
			a, b := h[0], h[1]
			_, err := a.Enqueue("rq", "job", nil)
			require.NoError(t, err)
			_, err = a.ClaimSpecific("A", "rq")
			require.NoError(t, err)
			f := &aqFix{t: t, clk: clk, a: a, b: b, c: a.handleClaim("rq")}
			var undone atomic.Int32
			build := func(s *SQLiteStore) *Workflow {
				builder := NewWorkflowBuilder().WithWorkflowID("rq").WithExecutionMode(DurableReadyNodes)
				builder.AddNode("prep").WithAction(readyNoop()).WithCompensation(ActionFunc(counting(&undone, nil)))
				builder.AddNode("a").WithAction(traceFailAction("fail")).WithDurableRetry(qdPolicy(1)).DependsOn("prep")
				return readyWF(t, builder, s)
			}
			prev := queueFinalSaveFaultForTest
			defer func() { queueFinalSaveFaultForTest = prev }()
			var attempted atomic.Bool
			queueFinalSaveFaultForTest = func() error {
				t.Cleanup(armFault(&faultPlan{kind: "query", sqlSubstr: "wal_checkpoint", beforeQuery: func() error {
					attempted.Store(true)
					if !takeover {
						return errFaultInjected
					}
					clk.Advance(time.Minute)
					_, e := f.claim()
					return e
				}}))
				return nil
			}
			got := f.driveA(build(a), nil)
			queueFinalSaveFaultForTest = prev
			require.True(t, attempted.Load())
			require.Equal(t, 1, f.active())
			require.EqualValues(t, 1, undone.Load())
			if takeover {
				require.Equal(t, DispositionSuperseded, got.Disposition)
			} else {
				require.Equal(t, DispositionLeftClaimed, got.Disposition)
				require.ErrorIs(t, got.Err, ErrIO)
				clk.Advance(time.Minute)
				_, err = f.claim()
				require.NoError(t, err)
			}
			owner := b.handleClaim("rq")
			require.Greater(t, owner.token, f.c.token)
			next, err := build(b).driveQueued(t.Context(), b, owner, 3)
			require.NoError(t, err)
			require.Equal(t, DispositionFailed, next.Disposition)
			require.Zero(t, f.active())
			require.EqualValues(t, 1, undone.Load())
		})
	}
}
