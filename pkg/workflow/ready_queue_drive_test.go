package workflow

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R3d-2b: the queue drive of a ready run, end to end except dispatch. Each test drives the managed run "rw" of the
// 2a fixture (claimed by A on handle a and bound) and asserts the settled disposition, the receipt, the executed bit,
// the sticky facts and the actual call counts.

type queueFix struct {
	t    *testing.T
	clk  *FakeClock
	a, b *SQLiteStore
	c    claimRef
}

func newQueueFix(t *testing.T) *queueFix {
	t.Helper()
	clk := NewFakeClock(time.Unix(1000, 0))
	a, b, c := readyRunFixture(t, clk, readyCapQueue)
	return &queueFix{t: t, clk: clk, a: a, b: b, c: c}
}

func (q *queueFix) drive(w *Workflow) queueDriveResult {
	q.t.Helper()
	res, err := w.driveQueued(context.Background(), q.a, q.c, 3)
	require.NoError(q.t, err)
	return res
}

// seed writes a journal for w under the queue authority (its digest stamped, its facts staged from the snapshot).
func (q *queueFix) seed(w *Workflow, mut func(*WorkflowData)) {
	q.t.Helper()
	d := NewWorkflowData("rw")
	d.setReserved(defDigestKey, w.dag.DefinitionDigest())
	mut(d)
	f := claimedFence("rw", q.c.token, nil)
	f.queue = &queueAuthority{claim: q.c, factsOf: func(x *WorkflowData) (bool, bool) { return readyFactsOf(w.dag, x) }}
	require.NoError(q.t, q.a.saveBound(d, f))
}

func (q *queueFix) snap() queueSnapshot { return snapshotQueue(q.t, q.a, "rw") }

func (q *queueFix) marker() (int, int) {
	q.t.Helper()
	var rb, tc int
	require.NoError(q.t, q.b.db.QueryRow(`SELECT rolling_back, trigger_cause FROM workflows WHERE id = 'rw'`).Scan(&rb, &tc))
	return rb, tc
}

func counting(n *atomic.Int32, err error) func(context.Context, *WorkflowData) error {
	return func(context.Context, *WorkflowData) error { n.Add(1); return err }
}

func TestReadyQueue_ForwardSuccess(t *testing.T) {
	q := newQueueFix(t)
	var runs atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(counting(&runs, nil))
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionDone, res.Disposition)
	assert.True(t, res.Executed)
	s := q.snap()
	assert.Equal(t, wqDone, s.State)
	assert.EqualValues(t, 1, s.Executed)
	assert.EqualValues(t, 1, runs.Load())
}

func TestReadyQueue_Park(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddWaitForSignal("s", "go")
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionParked, res.Disposition)
	assert.Equal(t, DispositionParked, receiptOf(t, q.a, q.c))
}

// A host shutdown is never a cancellation: the claim is left (recoverable) and no marker is written.
func TestReadyQueue_HostShutdownWritesNoCancelMarker(t *testing.T) {
	q := newQueueFix(t)
	ctx, cancel := context.WithCancel(context.Background())
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { cancel(); <-ctx.Done(); return ctx.Err() }).
		WithCompensationFunc(func(context.Context, *WorkflowData) error { t.Error("no compensation on shutdown"); return nil })
	res, err := readyWF(t, b, q.a).driveQueued(ctx, q.a, q.c, 3)
	require.NoError(t, err)
	assert.Equal(t, DispositionLeftClaimed, res.Disposition)
	rb, tc := q.marker()
	assert.Zero(t, rb)
	assert.Zero(t, tc)
}

func TestReadyQueue_NonSagaHalt(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") })
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionFailed, res.Disposition)
	s := q.snap()
	assert.EqualValues(t, 1, s.Halted)
	assert.EqualValues(t, 0, s.Compensable)
}

// A saga halt rolls back under TriggerFailure and settles Failed with proof; each compensation ran once.
func TestReadyQueue_SagaHaltRollsBackWithProof(t *testing.T) {
	q := newQueueFix(t)
	var comp atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(counting(&comp, nil))
	b.AddNode("b").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") }).DependsOn("a")
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionFailed, res.Disposition)
	var se *SagaError
	assert.False(t, errors.As(res.Err, &se), "a clean rollback")
	assert.ErrorIs(t, res.Err, ErrRolledBack)
	assert.EqualValues(t, 1, comp.Load())
	s := q.snap()
	assert.EqualValues(t, 1, s.Compensable)
	assert.EqualValues(t, 1, s.Halted)
	rb, tc := q.marker()
	assert.Equal(t, 1, rb)
	assert.Equal(t, int(TriggerFailure), tc)
}

// A cancellation with no journal settles without a drive: nothing ran, no anchor is written, executed stays false.
func TestReadyQueue_CancelWithNoJournal(t *testing.T) {
	q := newQueueFix(t)
	var runs atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(counting(&runs, nil)).WithCompensationFunc(counting(&runs, nil))
	_, err := q.b.CancelRunning("rw")
	require.NoError(t, err)
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.False(t, res.Executed)
	s := q.snap()
	assert.EqualValues(t, 0, s.Journal)
	assert.EqualValues(t, 0, s.Executed)
	assert.EqualValues(t, 0, runs.Load())
}

// A journal with no compensable completion owes nothing: Cancelled with no undo and no drive entered.
func TestReadyQueue_CancelNothingOwed(t *testing.T) {
	q := newQueueFix(t)
	var runs atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(counting(&runs, nil))
	b.AddNode("b").WithActionFunc(counting(&runs, nil)).WithCompensationFunc(counting(&runs, nil)).DependsOn("a")
	w := readyWF(t, b, q.a)
	q.seed(w, func(d *WorkflowData) { d.SetNodeStatus("a", Completed) })
	_, err := q.b.CancelRunning("rw")
	require.NoError(t, err)
	res := q.drive(w)
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.False(t, res.Executed)
	assert.EqualValues(t, 0, runs.Load())
}

// Committed compensable work under a cancellation: the marker is durable before the first compensation, which runs
// once; the rollback is proven and settles Cancelled.
func TestReadyQueue_CancelCompensable(t *testing.T) {
	q := newQueueFix(t)
	var comp, fwd atomic.Int32
	var sawMarker atomic.Bool
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(counting(&fwd, nil)).WithCompensationFunc(func(context.Context, *WorkflowData) error {
		comp.Add(1)
		rb, tc := q.marker()
		sawMarker.Store(rb == 1 && tc == int(TriggerCanceled))
		return nil
	})
	b.AddNode("b").WithActionFunc(counting(&fwd, nil)).DependsOn("a")
	w := readyWF(t, b, q.a)
	q.seed(w, func(d *WorkflowData) { d.SetNodeStatus("a", Completed) })
	_, err := q.b.CancelRunning("rw")
	require.NoError(t, err)
	res := q.drive(w)
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.True(t, res.Executed)
	assert.True(t, sawMarker.Load(), "the cancellation marker was durable before the compensation ran")
	assert.EqualValues(t, 1, comp.Load())
	assert.EqualValues(t, 0, fwd.Load(), "cancellation-only never runs forward")
	assert.EqualValues(t, 1, q.snap().Executed)
}

// A success racing a cancellation is redirected: one cancellation pass under the same claim, from a fresh load.
func TestReadyQueue_RedirectToCancellation(t *testing.T) {
	q := newQueueFix(t)
	var comp, fwd atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
		fwd.Add(1)
		_, err := q.b.CancelRunning("rw")
		return err
	}).WithCompensationFunc(counting(&comp, nil))
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.True(t, res.Executed)
	assert.EqualValues(t, 1, fwd.Load())
	assert.EqualValues(t, 1, comp.Load())
	_, tc := q.marker()
	assert.Equal(t, int(TriggerCanceled), tc)
}

// The redirected cancellation cannot write its marker (an injected abort): the claim is verified, so the drive
// settles a fallback — the receipt closes, the lease stays — and nothing was compensated.
func TestReadyQueue_RedirectMarkerFailureFallsBack(t *testing.T) {
	q := newQueueFix(t)
	var comp atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
		if _, err := q.b.CancelRunning("rw"); err != nil {
			return err
		}
		return rawExec(q.b, `CREATE TRIGGER inject_busy BEFORE UPDATE ON workflows WHEN NEW.rolling_back = 1
			BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	}).WithCompensationFunc(counting(&comp, nil))
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionLeftClaimed, res.Disposition)
	assert.EqualValues(t, 0, comp.Load())
	assert.Equal(t, "A", q.snap().LeaseOwner)
}

// A takeover while a sibling compensation waits for its slot: the waiting sibling is never admitted, nothing more is
// saved, and the drive learns only that it was superseded (its own receipt marked executed).
func TestReadyQueue_TakeoverDuringRollbackLevel(t *testing.T) {
	q := newQueueFix(t)
	var comp atomic.Int32
	takeover := func(context.Context, *WorkflowData) error {
		if comp.Add(1) == 1 {
			q.clk.Advance(10 * time.Second)
			_, err := q.b.claimNext("B", "", "rw", nil, readyCapQueue)
			return err
		}
		return nil
	}
	b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
	b.AddNode("x").WithAction(readyNoop()).WithCompensationFunc(takeover)
	b.AddNode("y").WithAction(readyNoop()).WithCompensationFunc(takeover)
	b.AddNode("z").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") }).DependsOn("x", "y")
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionSuperseded, res.Disposition)
	assert.True(t, res.Executed)
	assert.EqualValues(t, 1, comp.Load(), "the sibling waiting for the slot was not admitted")
	s := q.snap()
	assert.Equal(t, "B", s.LeaseOwner)
	assert.EqualValues(t, 1, s.OpenReceipts, "B's claim is untouched")
}

// A takeover during a compensation's retry delay: the retry is not admitted.
func TestReadyQueue_TakeoverDuringCompensationRetry(t *testing.T) {
	q := newQueueFix(t)
	var comp atomic.Int32
	b := readyBuilder()
	b.AddNode("x").WithAction(readyNoop()).WithRetries(2).WithCompensationFunc(func(context.Context, *WorkflowData) error {
		comp.Add(1)
		q.clk.Advance(10 * time.Second)
		if _, err := q.b.claimNext("B", "", "rw", nil, readyCapQueue); err != nil {
			return err
		}
		return errors.New("transient")
	})
	b.AddNode("z").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") }).DependsOn("x")
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionSuperseded, res.Disposition)
	assert.EqualValues(t, 1, comp.Load())
}

// An ownership read that fails while the claim is still current latches the loss: nothing more runs, and the
// receipt stays open (Unknown) — the claim is recovered by expiry, never settled by a drive that cannot see it.
func TestReadyQueue_UnverifiableOwnershipKeepsReceiptOpen(t *testing.T) {
	q := newQueueFix(t)
	var runs atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
		runs.Add(1)
		return rawExec(q.b, `ALTER TABLE dispatch_receipts RENAME TO receipts_gone`)
	})
	b.AddNode("b").WithActionFunc(counting(&runs, nil)).DependsOn("a")
	res, err := readyWF(t, b, q.a).driveQueued(context.Background(), q.a, q.c, 3)
	require.Error(t, err)
	assert.Equal(t, DispositionUnknown, res.Disposition)
	require.NoError(t, rawExec(q.b, `ALTER TABLE receipts_gone RENAME TO dispatch_receipts`))
	assert.EqualValues(t, 1, runs.Load())
	assert.Equal(t, DispositionUnknown, receiptOf(t, q.a, q.c), "the receipt is still open")
	assert.Equal(t, wqClaimed, q.snap().State)
}

// A trigger with no rollback is corrupt: refused before any compensation, with no settlement.
func TestReadyQueue_CorruptTriggerBeforeUndo(t *testing.T) {
	q := newQueueFix(t)
	var comp atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(counting(&comp, nil))
	w := readyWF(t, b, q.a)
	q.seed(w, func(d *WorkflowData) { d.SetNodeStatus("a", Completed) })
	require.NoError(t, rawExec(q.b, `UPDATE workflows SET trigger_cause = ? WHERE id = 'rw'`, int(TriggerCanceled)))
	_, err := q.b.CancelRunning("rw")
	require.NoError(t, err)
	res, err := w.driveQueued(context.Background(), q.a, q.c, 3)
	require.ErrorIs(t, err, ErrCorruptData)
	assert.Equal(t, DispositionUnknown, res.Disposition)
	assert.EqualValues(t, 0, comp.Load())
	assert.Equal(t, DispositionUnknown, receiptOf(t, q.a, q.c))
}

// A journal whose flags disagree with it (a compensated node with no rollback marker) is corrupt before any effect.
func TestReadyQueue_CompensatedWithoutMarkerIsCorrupt(t *testing.T) {
	q := newQueueFix(t)
	var runs atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(counting(&runs, nil)).WithCompensationFunc(counting(&runs, nil))
	b.AddNode("b").WithActionFunc(counting(&runs, nil)).DependsOn("a")
	w := readyWF(t, b, q.a)
	q.seed(w, func(d *WorkflowData) { d.SetNodeStatus("a", Compensated) })
	res, err := w.driveQueued(context.Background(), q.a, q.c, 3)
	require.ErrorIs(t, err, ErrCorruptData)
	assert.Equal(t, DispositionUnknown, res.Disposition)
	assert.EqualValues(t, 0, runs.Load())
}

// A tolerated failure is no halt; a compensable sibling completing after it makes the run compensable, and it is Done.
func TestReadyQueue_ToleratedFailureAndCompensableSibling(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("tol").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("tolerated") }).WithContinueOnError()
	b.AddNode("c").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil }).DependsOn("tol")
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionDone, res.Disposition)
	s := q.snap()
	assert.EqualValues(t, 1, s.Compensable)
	assert.EqualValues(t, 0, s.Halted)
}

// An action's error that wraps a store sentinel, or a store fault from another drive, is the action's failure: the
// run halts (Failed), it is not a lost claim or a retried store fault.
func TestReadyQueue_DisguisedActionErrorsAreFailures(t *testing.T) {
	for name, aerr := range map[string]error{
		"fenced out":   fmt.Errorf("from elsewhere: %w", ErrFencedOut),
		"io":           fmt.Errorf("from elsewhere: %w", ErrIO),
		"nested fault": storeFaultIn(context.Background(), errors.New("a nested drive's mailbox")),
	} {
		t.Run(name, func(t *testing.T) {
			q := newQueueFix(t)
			b := readyBuilder()
			b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { return aerr })
			res := q.drive(readyWF(t, b, q.a))
			assert.Equal(t, DispositionFailed, res.Disposition)
			assert.EqualValues(t, 1, q.snap().Halted)
		})
	}
}

// A final save that landed but was never confirmed proves nothing: the claim is left. A later claim finds the
// partition complete, does its own final save without repeating any compensation, and settles with that proof.
func TestReadyQueue_UnconfirmedFinalSaveThenReclaimProves(t *testing.T) {
	q := newQueueFix(t)
	var comp atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(counting(&comp, nil))
	b.AddNode("b").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") }).DependsOn("a")
	w := readyWF(t, b, q.a)
	queueFinalSaveFaultForTest = func() error { return errors.New("injected: unconfirmed") }
	res := q.drive(w)
	queueFinalSaveFaultForTest = nil
	assert.Equal(t, DispositionLeftClaimed, res.Disposition)
	assert.EqualValues(t, 1, comp.Load())

	q.clk.Advance(10 * time.Second)
	_, err := q.a.claimNext("A2", "", "rw", nil, readyCapQueue)
	require.NoError(t, err)
	c2 := q.a.handleClaim("rw")
	res2, err := readyWF(t, func() *WorkflowBuilder {
		b2 := readyBuilder()
		b2.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(counting(&comp, nil))
		b2.AddNode("b").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") }).DependsOn("a")
		return b2
	}(), q.a).driveQueued(context.Background(), q.a, c2, 3)
	require.NoError(t, err)
	assert.Equal(t, DispositionFailed, res2.Disposition)
	assert.EqualValues(t, 1, comp.Load(), "no compensation ran twice")
}

// A compensation that fails leaves a complete partition: terminal, Failed, with the SagaError kept for the operator.
func TestReadyQueue_FailedCompensationSettlesWithSagaError(t *testing.T) {
	q := newQueueFix(t)
	var comp atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(counting(&comp, errors.New("cannot undo")))
	b.AddNode("b").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") }).DependsOn("a")
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionFailed, res.Disposition)
	var se *SagaError
	require.ErrorAs(t, res.Err, &se)
	assert.Len(t, se.FailedToCompensate, 1)
	assert.EqualValues(t, 1, comp.Load())
}

// A migration that would run on a run with obligations is refused: the hook never runs and the claim is left.
func TestReadyQueue_MigrationRefusedWithObligations(t *testing.T) {
	q := newQueueFix(t)
	old := readyBuilder()
	old.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
	q.seed(readyWF(t, old, q.a), func(d *WorkflowData) { d.SetNodeStatus("a", Completed) })
	var hook atomic.Int32
	nb := readyBuilder()
	nb.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
	nb.AddNode("new").WithAction(readyNoop()).DependsOn("a")
	w := readyWF(t, nb, q.a).WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { hook.Add(1); return nil })
	res := q.drive(w)
	assert.Equal(t, DispositionLeftClaimed, res.Disposition, "poison is blocked by the compensable work; the claim is left")
	assert.ErrorIs(t, res.Err, errQueueMigrationRefused)
	assert.EqualValues(t, 0, hook.Load())
}

func TestReadyQueue_EntryRefusals(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	w := readyWF(t, b, q.a)
	_, err := w.driveQueued(context.Background(), q.a, q.c, 0)
	require.ErrorIs(t, err, ErrValidation)
	_, err = w.driveQueued(context.Background(), q.b, q.c, 3)
	require.ErrorIs(t, err, ErrValidation, "the workflow's store must be the claiming store itself")
	assert.Equal(t, DispositionUnknown, receiptOf(t, q.a, q.c))
}

// Renewal and closure: a renewal is refused once the authority is closed or its claim lost, and a renewal that cannot
// verify the claim latches the loss.
func TestReadyQueue_RenewAndClosure(t *testing.T) {
	q := newQueueFix(t)
	f := claimedFence("rw", q.c.token, nil)
	a := &queueAuthority{claim: q.c}
	f.queue = a
	require.NoError(t, q.a.renewQueued(a, f))
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()
	require.ErrorIs(t, q.a.renewQueued(a, f), ErrFencedOut)

	a2 := &queueAuthority{claim: q.c}
	f.queue = a2
	q.clk.Advance(10 * time.Second)
	_, err := q.b.claimNext("B", "", "rw", nil, readyCapQueue)
	require.NoError(t, err)
	require.ErrorIs(t, q.a.renewQueued(a2, f), ErrFencedOut)
	assert.True(t, a2.lost.Load(), "an unverifiable renewal latches the loss")
	require.ErrorIs(t, q.a.renewQueued(a2, f), ErrFencedOut)
}

// Ready mode isolates each compensation attempt: what it writes (data, another node's status) is discarded, and a
// retry starts from a fresh copy. Pinned on a direct ready drive and on a queue drive.
func TestReadyQueue_CompensationIsolation(t *testing.T) {
	undo := func(seen *atomic.Int32) func(context.Context, *WorkflowData) error {
		return func(_ context.Context, d *WorkflowData) error {
			if _, ok := d.Get("scratch"); ok {
				seen.Add(1) // a retry saw the failed attempt's write
			}
			d.Set("scratch", true)
			d.SetNodeStatus("sib", Pending)
			return errors.New("retry me")
		}
	}
	build := func(seen *atomic.Int32) *WorkflowBuilder {
		b := readyBuilder()
		b.AddNode("sib").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
		b.AddNode("x").WithAction(readyNoop()).WithRetries(1).WithCompensationFunc(undo(seen))
		b.AddNode("z").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") }).DependsOn("x", "sib")
		return b
	}
	check := func(t *testing.T, s *SQLiteStore, seen *atomic.Int32) {
		t.Helper()
		assert.Zero(t, seen.Load(), "each attempt starts from a fresh copy")
		d, err := s.Load("rw")
		require.NoError(t, err)
		_, ok := d.Get("scratch")
		assert.False(t, ok, "a compensation's data write is discarded")
		st, _ := d.GetNodeStatus("sib")
		assert.Equal(t, Compensated, st, "a compensation cannot change another node's status")
	}
	t.Run("direct", func(t *testing.T) {
		var seen atomic.Int32
		s := readySQLite(t)
		err := readyWF(t, build(&seen), s).Execute(context.Background())
		var se *SagaError
		require.ErrorAs(t, err, &se)
		check(t, s, &seen)
	})
	t.Run("queued", func(t *testing.T) {
		var seen atomic.Int32
		q := newQueueFix(t)
		res := q.drive(readyWF(t, build(&seen), q.a))
		assert.Equal(t, DispositionFailed, res.Disposition)
		check(t, q.a, &seen)
	})
}

// A takeover between two forward attempts: the node's first attempt arranges the takeover and fails; its retry is
// not admitted.
func TestReadyQueue_TakeoverBeforeForwardRetry(t *testing.T) {
	q := newQueueFix(t)
	var runs atomic.Int32
	b := readyBuilder()
	b.AddNode("q").WithRetries(1).WithActionFunc(func(context.Context, *WorkflowData) error {
		runs.Add(1)
		q.clk.Advance(10 * time.Second)
		if _, err := q.b.claimNext("B", "", "rw", nil, readyCapQueue); err != nil {
			return err
		}
		return errors.New("retry me")
	})
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionSuperseded, res.Disposition)
	assert.EqualValues(t, 1, runs.Load(), "the retry after the takeover was not admitted")
}

// A running sibling that completes after another node's hard halt is committed, then undone exactly once.
func TestReadyQueue_LateSiblingAfterHaltIsUndoneOnce(t *testing.T) {
	q := newQueueFix(t)
	started := make(chan struct{})
	var undo atomic.Int32
	b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 2})
	b.AddNode("slow").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		close(started)
		<-ctx.Done() // the halt is decided (running siblings are cancelled); it completes anyway
		return nil
	}).WithCompensationFunc(counting(&undo, nil))
	b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error {
		<-started
		return errors.New("boom")
	})
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionFailed, res.Disposition)
	assert.EqualValues(t, 1, undo.Load(), "the late completion was recorded and compensated once")
	assert.Equal(t, Compensated, statusNow(q.a, "slow"))
}

// A level save that fails (not fenced) stops a queue drive's rollback: nothing older is compensated, there is no
// final save and no proof, and the claim is left recoverable.
func TestReadyQueue_FailedLevelSaveStopsThePass(t *testing.T) {
	q := newQueueFix(t)
	var x, y atomic.Int32
	b := readyBuilder()
	b.AddNode("x").WithAction(readyNoop()).WithCompensationFunc(counting(&x, nil))
	b.AddNode("y").WithAction(readyNoop()).WithCompensationFunc(counting(&y, nil)).DependsOn("x")
	b.AddNode("z").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("boom") }).DependsOn("y")
	for _, op := range []string{"INSERT", "UPDATE"} {
		require.NoError(t, rawExec(q.b, `CREATE TRIGGER inject_`+op+` BEFORE `+op+` ON nodes WHEN NEW.status = 'compensated'
			BEGIN SELECT RAISE(ABORT, 'injected'); END`))
	}
	res := q.drive(readyWF(t, b, q.a))
	assert.Equal(t, DispositionLeftClaimed, res.Disposition)
	assert.EqualValues(t, 1, y.Load())
	assert.EqualValues(t, 0, x.Load(), "the pass stopped at the failed level save")
	assert.Equal(t, "A", q.snap().LeaseOwner)
}

// A debt-free migration whose hook writes an obligation (a hard Failed status) is refused before the identity write:
// the journal keeps its old digest.
func TestReadyQueue_MigrationCandidateValidated(t *testing.T) {
	q := newQueueFix(t)
	old := readyBuilder()
	old.AddNode("a").WithAction(readyNoop())
	ow := readyWF(t, old, q.a)
	q.seed(ow, func(d *WorkflowData) {})
	nb := readyBuilder()
	nb.AddNode("a").WithAction(readyNoop())
	nb.AddNode("new").WithAction(readyNoop()).DependsOn("a")
	var hook atomic.Int32
	w := readyWF(t, nb, q.a).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error {
		hook.Add(1)
		d.SetNodeStatus("a", Failed)
		return nil
	})
	res := q.drive(w)
	assert.ErrorIs(t, res.Err, errQueueMigrationRefused)
	assert.EqualValues(t, 1, hook.Load())
	assert.Equal(t, DispositionFailed, res.Disposition, "poison with nothing owed fails the run")
	d, err := q.a.Load("rw")
	require.NoError(t, err)
	digest, _ := d.Get(defDigestKey)
	assert.Equal(t, ow.dag.DefinitionDigest(), digest, "the identity was not rewritten")
}

// The drive renews its claim before running anything (R3d-2c): after a slow build, a migration hook — user code that
// runs before the drive's first write — still runs under a live lease that a sibling cannot reclaim.
func TestReadyQueue_RenewsBeforeTheMigrationHook(t *testing.T) {
	q := newQueueFix(t)
	old := readyBuilder()
	old.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, old, q.a), func(*WorkflowData) {})
	nb := readyBuilder()
	nb.AddNode("a").WithAction(readyNoop())
	nb.AddNode("new").WithAction(readyNoop()).DependsOn("a")
	var live atomic.Bool
	w := readyWF(t, nb, q.a).WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error {
		q.clk.Advance(2 * time.Second) // past the expiry the claim had before the drive started
		var refused *RunRefusedError
		_, err := q.b.claimNext("B", "", "rw", nil, readyCapQueue)
		live.Store(errors.As(err, &refused))
		return nil
	})
	q.clk.Advance(4 * time.Second) // a slow build, of a 5s lease
	res := q.drive(w)
	assert.True(t, live.Load(), "the claim was still live while the hook ran")
	assert.Equal(t, DispositionDone, res.Disposition)
}

// The graph-aware journal check, row by row.
func TestReadyQueue_CheckReadyJournal(t *testing.T) {
	b := readyBuilder()
	b.AddNode("c").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
	b.AddNode("n").WithAction(readyNoop())
	w := readyWF(t, b, nil)
	journal := func(mut func(*WorkflowData)) *WorkflowData {
		d := NewWorkflowData("rw")
		mut(d)
		return d
	}
	none := func(*WorkflowData) {}
	for name, tc := range map[string]struct {
		data *WorkflowData
		f    readyFacts
		ok   bool
	}{
		"agree, empty":               {journal(none), readyFacts{}, true},
		"agree, compensable":         {journal(func(d *WorkflowData) { d.SetNodeStatus("c", Completed) }), readyFacts{compensable: true}, true},
		"flag without completion":    {journal(none), readyFacts{compensable: true}, false},
		"completion without flag":    {journal(func(d *WorkflowData) { d.SetNodeStatus("c", Completed) }), readyFacts{}, false},
		"halt without flag":          {journal(func(d *WorkflowData) { d.SetNodeStatus("n", Failed) }), readyFacts{}, false},
		"saga halt without marker":   {journal(func(d *WorkflowData) { d.SetNodeStatus("n", Failed) }), readyFacts{halted: true}, false},
		"marker disagrees":           {journal(func(d *WorkflowData) { d.SetRollingBack(true); d.SetTriggerCause(TriggerFailure) }), readyFacts{}, false},
		"compensated without marker": {journal(func(d *WorkflowData) { d.SetNodeStatus("c", Compensated) }), readyFacts{compensable: true}, false},
		"compensated, no compensation declared": {journal(func(d *WorkflowData) {
			d.SetNodeStatus("n", Compensated)
			d.SetRollingBack(true)
			d.SetTriggerCause(TriggerCanceled)
		}), readyFacts{rollingBack: true, trigger: TriggerCanceled}, false},
	} {
		err := checkReadyJournal(w.dag, w.hasCompensations(), tc.data, tc.f)
		if tc.ok {
			assert.NoError(t, err, name)
		} else {
			assert.ErrorIs(t, err, ErrCorruptData, name)
		}
	}
}

// A saga halt whose failure marker is missing is corrupt and refused before any effect — not retried or failed.
func TestReadyQueue_SagaHaltWithoutMarkerIsCorrupt(t *testing.T) {
	q := newQueueFix(t)
	var runs atomic.Int32
	b := readyBuilder()
	b.AddNode("c").WithActionFunc(counting(&runs, nil)).WithCompensationFunc(counting(&runs, nil))
	b.AddNode("n").WithActionFunc(counting(&runs, nil))
	w := readyWF(t, b, q.a)
	q.seed(w, func(d *WorkflowData) { d.SetNodeStatus("n", Failed) })
	res, err := w.driveQueued(context.Background(), q.a, q.c, 3)
	require.ErrorIs(t, err, ErrCorruptData)
	assert.Equal(t, DispositionUnknown, res.Disposition)
	assert.EqualValues(t, 0, runs.Load())
	assert.Equal(t, DispositionUnknown, receiptOf(t, q.a, q.c))
}

// A drive that could not read its ownership, while its claim stayed current, only probes: the store recovers before
// settlement, yet the receipt stays open — a fallback settlement would have closed a claim the drive cannot vouch for.
func TestReadyQueue_TransientOwnershipFailureOnlyProbes(t *testing.T) {
	q := newQueueFix(t)
	var runs atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
		runs.Add(1)
		return rawExec(q.b, `ALTER TABLE dispatch_receipts RENAME TO receipts_gone`)
	})
	b.AddNode("b").WithActionFunc(counting(&runs, nil)).DependsOn("a")
	q.a.settleFaultForTest = func(stage string) error {
		if stage == "begin" {
			_ = rawExec(q.b, `ALTER TABLE receipts_gone RENAME TO dispatch_receipts`) //nolint:errcheck // a no-op once restored
		}
		return nil
	}
	res, err := readyWF(t, b, q.a).driveQueued(context.Background(), q.a, q.c, 3)
	require.ErrorIs(t, err, errQueueUnsettled, "Unknown is never silent")
	assert.Equal(t, DispositionUnknown, res.Disposition)
	require.Error(t, res.Err, "the ownership diagnostic is kept")
	assert.EqualValues(t, 1, runs.Load())
	assert.Equal(t, DispositionUnknown, receiptOf(t, q.a, q.c), "the receipt is still open")
	assert.Equal(t, "A", q.snap().LeaseOwner)
}

// Round-1 reversal gaps.

// Under Batched the drive's baseline check runs before the load: an unreadable claim there latches the loss, so the
// drive probes (Unknown, receipt open) rather than retrying or failing the run.
func TestReadyQueue_BatchedBaselineUnverifiableLatches(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk, SQLiteBatched(4))
	a, b := h[0], h[1]
	_, err := a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	_, err = a.ClaimSpecific("A", "rw")
	require.NoError(t, err)
	c := a.handleClaim("rw")
	require.NoError(t, bindReady(a, "rw", c, readyCapQueue))
	var runs atomic.Int32
	bld := readyBuilder()
	bld.AddNode("a").WithActionFunc(counting(&runs, nil))
	w := readyWF(t, bld, a).WithLocker(r3BindAtLock(func() error { return rawExec(b, "ALTER TABLE leases RENAME TO gone") }))
	a.settleFaultForTest = func(stage string) error {
		if stage == "begin" {
			_ = rawExec(b, "ALTER TABLE gone RENAME TO leases") //nolint:errcheck // a no-op once restored
		}
		return nil
	}
	res, err := w.driveQueued(context.Background(), a, c, 1)
	require.ErrorIs(t, err, errQueueUnsettled)
	assert.Equal(t, DispositionUnknown, res.Disposition)
	assert.Equal(t, DispositionUnknown, receiptOf(t, a, c), "the receipt is still open")
	assert.Zero(t, runs.Load())
}

// A host Locker's own error is no store fault: the claim is left recoverable, not retried against the budget.
func TestReadyQueue_LockerErrorFallsBack(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	w := readyWF(t, b, q.a).WithLocker(review2bLocker(func(context.Context) (func(), error) {
		return nil, fmt.Errorf("host locker: %w", ErrIO)
	}))
	res, err := w.driveQueued(context.Background(), q.a, q.c, 1)
	require.NoError(t, err)
	assert.Equal(t, DispositionLeftClaimed, res.Disposition)
	assert.False(t, res.Executed)
}

// A cancellation committed while the drive takes its lock, on a versioned definition with no journal yet: settled
// before the identity write, so no journal is created.
func TestReadyQueue_LockedCancelWritesNoIdentity(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder().WithDefinitionVersion("v1")
	b.AddNode("a").WithAction(readyNoop())
	w := readyWF(t, b, q.a).WithLocker(r3BindAtLock(func() error { _, e := q.b.CancelRunning("rw"); return e }))
	res := q.drive(w)
	assert.Equal(t, DispositionCancelled, res.Disposition)
	assert.EqualValues(t, 0, q.snap().Journal, "no identity was written")
}

// A migration hook that writes a status no store knows is the host's invalid output: refused, journal unchanged.
func TestReadyQueue_MigrationUnknownStatusRefused(t *testing.T) {
	q := newQueueFix(t)
	old := readyBuilder()
	old.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, old, q.a), func(*WorkflowData) {})
	rev := q.snap().JournalRev
	nb := readyBuilder()
	nb.AddNode("a").WithAction(readyNoop())
	nb.AddNode("new").WithAction(readyNoop())
	w := readyWF(t, nb, q.a).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error {
		d.SetNodeStatus("a", NodeStatus("bogus"))
		return nil
	})
	res := q.drive(w)
	assert.ErrorIs(t, res.Err, errQueueMigrationRefused)
	assert.Equal(t, rev, q.snap().JournalRev)
}

// A loss latched after the drive's last check (a heartbeat that could not verify the claim): the settlement probes,
// leaves the receipt open, and reports both a settlement cause and the loss as the drive's diagnostic.
func TestReadyQueue_LossLatchedBeforeSettlementKeepsDiagnostic(t *testing.T) {
	q := newQueueFix(t)
	f := claimedFence("rw", q.c.token, nil)
	a := &queueAuthority{claim: q.c}
	f.queue = a
	run := &queueRun{s: q.a, id: "rw", a: a, fence: f}
	a.run = run
	run.tag(queueEndOutcome, readySucceeded, nil)
	a.lost.Store(true)
	res, err := (&Workflow{WorkflowID: "rw", Store: q.a}).settleQueued(context.Background(), run, 3)
	require.ErrorIs(t, err, errQueueUnsettled)
	assert.Equal(t, DispositionUnknown, res.Disposition)
	assert.ErrorIs(t, res.Err, ErrFencedOut)
	assert.Equal(t, DispositionUnknown, receiptOf(t, q.a, q.c))
}

// A changed definition with no migration hook is poison: with nothing owed the run fails, nothing ran.
func TestReadyQueue_DefinitionMismatchIsPoison(t *testing.T) {
	q := newQueueFix(t)
	old := readyBuilder()
	old.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, old, q.a), func(*WorkflowData) {})
	var runs atomic.Int32
	nb := readyBuilder()
	nb.AddNode("a").WithActionFunc(counting(&runs, nil))
	nb.AddNode("new").WithActionFunc(counting(&runs, nil))
	res, err := readyWF(t, nb, q.a).driveQueued(context.Background(), q.a, q.c, 3)
	require.NoError(t, err)
	assert.Equal(t, DispositionFailed, res.Disposition)
	var dm *DefinitionMismatchError
	assert.ErrorAs(t, res.Err, &dm)
	assert.Zero(t, runs.Load())
}

// A cancellation pass whose definition is rejected (a mismatch) cannot validate the cancellation: with progress, the
// run is held for a worker with the right definition — never failed or cancelled unvalidated (R3d-2c).
func TestReadyQueue_CancelPassWithMismatchIsHeld(t *testing.T) {
	q := newQueueFix(t)
	old := readyBuilder()
	old.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, old, q.a), func(d *WorkflowData) { d.SetNodeStatus("a", Completed) })
	_, err := q.b.CancelRunning("rw")
	require.NoError(t, err)
	nb := readyBuilder()
	nb.AddNode("a").WithAction(readyNoop())
	nb.AddNode("new").WithAction(readyNoop())
	res := q.drive(readyWF(t, nb, q.a))
	assert.Equal(t, DispositionLeftClaimed, res.Disposition)
	var dm *DefinitionMismatchError
	assert.ErrorAs(t, res.Err, &dm)
	assert.NotZero(t, q.snap().Parked, "held off the running slot")
}

// The strict pass under its rollback deadline (virtual time): an attempt the deadline overtook before it was admitted
// publishes nothing for its node — neither when its admission returned late but successfully, nor when the deadline
// had passed before its attempt began (waiting for a slot) — and the pass stops without a level or final save.
func TestReadyQueue_DeadlineBeforeAdmissionPublishesNothing(t *testing.T) {
	strict := func(admit func(context.Context) error, final *atomic.Int32) rollbackOpts {
		return rollbackOpts{isolate: true, strict: true, admit: admit,
			finalSave: func(*WorkflowData) error { final.Add(1); return nil }}
	}
	t.Run("admission returns after the deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var calls, level, final atomic.Int32
			b := readyBuilder()
			b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(counting(&calls, nil))
			w := readyWF(t, b, NewInMemoryStore()).WithRollbackTimeout(time.Second)
			d := NewWorkflowData("rw")
			d.SetNodeStatus("a", Completed)
			d.SetRollingBack(true)
			d.SetTriggerCause(TriggerCanceled)
			admit := func(context.Context) error { time.Sleep(2 * time.Second); return nil } // succeeds, too late
			err := w.finishRollbackWith(d, nil, func(*WorkflowData) error { level.Add(1); return nil }, strict(admit, &final))
			require.Error(t, err)
			st, _ := d.GetNodeStatus("a")
			assert.Equal(t, Completed, st)
			assert.Zero(t, calls.Load())
			assert.Zero(t, level.Load())
			assert.Zero(t, final.Load())
		})
	})
	t.Run("deadline passed while waiting for a slot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var second, level, final atomic.Int32
			b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
			slow := func(ctx context.Context, _ *WorkflowData) error { <-ctx.Done(); return ctx.Err() } // runs past the deadline
			b.AddNode("x").WithAction(readyNoop()).WithCompensationFunc(slow)
			b.AddNode("y").WithAction(readyNoop()).WithCompensationFunc(slow)
			w := readyWF(t, b, NewInMemoryStore()).WithRollbackTimeout(time.Second)
			d := NewWorkflowData("rw")
			d.SetNodeStatus("x", Completed)
			d.SetNodeStatus("y", Completed)
			d.SetRollingBack(true)
			d.SetTriggerCause(TriggerCanceled)
			admit := func(context.Context) error { second.Add(1); return nil }
			err := w.finishRollbackWith(d, nil, func(*WorkflowData) error { level.Add(1); return nil }, strict(admit, &final))
			require.Error(t, err)
			synctest.Wait()
			assert.EqualValues(t, 1, second.Load(), "only the first attempt was admitted")
			sx, _ := d.GetNodeStatus("x")
			sy, _ := d.GetNodeStatus("y")
			assert.Contains(t, []NodeStatus{sx, sy}, Completed, "the node never admitted has no published status")
			assert.Zero(t, level.Load())
			assert.Zero(t, final.Load())
		})
	})
}

// Clone keeps a nested nil map or slice nil, and an empty one empty (a JSON null and an explicit empty collection
// stay distinct through a copy).
func TestClone_PreservesNestedNilCollections(t *testing.T) {
	d := NewWorkflowData("rw")
	d.Set("v", map[string]any{"m": map[string]any(nil), "s": []any(nil), "em": map[string]any{}, "es": []any{}})
	got, _ := d.Clone().Get("v")
	v, ok := got.(map[string]any)
	require.True(t, ok)
	assert.Nil(t, v["m"])
	assert.Nil(t, v["s"])
	assert.NotNil(t, v["em"])
	assert.NotNil(t, v["es"])
	assert.Empty(t, v["em"])
	assert.Empty(t, v["es"])
}
