package workflow

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReview2bR2_TimeoutDuringAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := readyBuilder()
		var calls atomic.Int32
		b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(counting(&calls, nil))
		w := readyWF(t, b, NewInMemoryStore()).WithRollbackTimeout(time.Second)
		d := NewWorkflowData("rw")
		d.SetNodeStatus("a", Completed)
		d.SetRollingBack(true)
		d.SetTriggerCause(TriggerCanceled)
		var level, final atomic.Int32
		entered, release := make(chan struct{}), make(chan struct{})
		opts := rollbackOpts{isolate: true, strict: true, admit: func(context.Context) error {
			close(entered)
			<-release // ownership verification outlives the deadline
			return errClaimUnverified
		}, finalSave: func(*WorkflowData) error { final.Add(1); return nil }}
		done := make(chan error, 1)
		go func() {
			done <- w.finishRollbackWith(d, nil, func(*WorkflowData) error { level.Add(1); return nil }, opts)
		}()
		<-entered
		time.Sleep(2 * time.Second) // virtual time
		close(release)
		err := <-done
		synctest.Wait()
		st, _ := d.GetNodeStatus("a")
		t.Logf("status=%v calls=%d level=%d final=%d err=%v", st, calls.Load(), level.Load(), final.Load(), err)
		require.Equal(t, Completed, st)
		require.Zero(t, level.Load())
		require.Zero(t, final.Load())
		require.Zero(t, calls.Load())
	})
}

func TestReview2bR2_OwnTimeoutFirst(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithTimeout(time.Nanosecond)
	w := readyWF(t, b, nil)
	r := readyAttempts(ctx, w.dag.nodes["a"], NewWorkflowData("rw"), nil, nil, true, nil, func(ctx context.Context) error {
		cancel() // parent stopped while the gate was reading ownership, after node deadline
		return ctx.Err()
	})
	require.Equal(t, readyFailed, r.kind)
	require.ErrorIs(t, r.err, errNodeTimeout)
}

func TestReview2bR2_IdentityRetry(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder().WithDefinitionVersion("v1")
	b.AddNode("a").WithAction(readyNoop())
	require.NoError(t, rawExec(q.b, "CREATE TRIGGER reject_identity BEFORE INSERT ON workflows BEGIN SELECT RAISE(ABORT,'injected'); END"))
	r := q.drive(readyWF(t, b, q.a))
	t.Logf("result %+v", r)
	require.ErrorIs(t, r.Err, ErrIO)
	require.Equal(t, DispositionRequeued, r.Disposition)
	require.False(t, r.Executed)
}

type reviewMigrationJSON struct{ target *WorkflowData }

func (m reviewMigrationJSON) MarshalJSON() ([]byte, error) {
	m.target.SetNodeStatus("a", Compensated)
	return []byte("1"), nil
}
func TestReview2bR2_MigrationNormalization(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, b, q.a), func(*WorkflowData) {})
	rev := q.snap().JournalRev
	nb := readyBuilder()
	nb.AddNode("a").WithAction(readyNoop())
	nb.AddNode("new").WithAction(readyNoop())
	w := readyWF(t, nb, q.a).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error {
		d.Set("value", reviewMigrationJSON{d})
		return nil
	})
	r := q.drive(w)
	t.Logf("result %+v, status %v", r, statusNow(q.a, "a"))
	if r.Err == nil {
		require.Equal(t, Completed, statusNow(q.a, "a"))
		return
	}
	require.ErrorIs(t, r.Err, ErrValidation)
	require.Equal(t, rev, q.snap().JournalRev)
}

func TestReview2bR2_SecondFacts(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	var tx *sql.Tx
	require.NoError(t, rawExec(q.a, "PRAGMA busy_timeout=1"))
	w := readyWF(t, b, q.a).WithLocker(r3BindAtLock(func() error {
		var err error
		tx, err = q.b.db.Begin()
		return err
	}))
	q.a.settleFaultForTest = func(stage string) error {
		if stage == "begin" {
			return tx.Rollback()
		}
		return nil
	}
	r, err := w.driveQueued(context.Background(), q.a, q.c, 3)
	t.Logf("result %+v settlement=%v", r, err)
	require.ErrorIs(t, err, errQueueUnsettled)
	require.ErrorIs(t, r.Err, ErrBusy)
	require.Equal(t, DispositionUnknown, receiptOf(t, q.a, q.c))
}

func TestReview2bR2_RecheckBeforeTx(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
		if err := rawExec(q.a, "CREATE TEMP VIEW leases AS SELECT * FROM absent"); err != nil {
			return err
		}
		return rawExec(q.a, "BEGIN IMMEDIATE") // prevent the checkpoint from reaching its transaction
	})
	q.a.settleFaultForTest = func(stage string) error {
		if stage == "begin" {
			if err := rawExec(q.a, "ROLLBACK"); err != nil {
				return err
			}
			return rawExec(q.a, "DROP VIEW temp.leases")
		}
		return nil
	}
	r, err := readyWF(t, b, q.a).driveQueued(context.Background(), q.a, q.c, 3)
	t.Logf("result %+v settlement=%v", r, err)
	require.ErrorIs(t, err, errQueueUnsettled)
	require.ErrorIs(t, r.Err, errClaimUnverified)
	require.Equal(t, DispositionUnknown, receiptOf(t, q.a, q.c))
}

func TestReview2bR2_LostOverCorrupt(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	w := readyWF(t, b, q.a)
	q.seed(w, func(d *WorkflowData) { d.SetNodeStatus("a", Pending) })
	require.NoError(t, rawExec(q.a, "UPDATE nodes SET status='bad' WHERE workflow_id='rw'"))
	w.WithLocker(review2bLocker(func(ctx context.Context) (func(), error) {
		offer := ctx.Value(driveFenceOfferKey{}).(*driveFenceOffer) //nolint:errcheck,forcetypeassert // present in a queue drive
		return func() {
			q.clk.Advance(10 * time.Second)
			_, err := q.b.claimNext("B", "", "rw", nil, readyCapQueue)
			require.NoError(t, err)
			require.ErrorIs(t, q.a.renewQueued(offer.f.queue, offer.f), ErrFencedOut)
		}, nil
	}))
	r, err := w.driveQueued(context.Background(), q.a, q.c, 3)
	require.NoError(t, err)
	require.ErrorIs(t, r.Err, ErrCorruptData)
	require.Equal(t, DispositionSuperseded, r.Disposition)
}

func TestReview2bR2_StoppedBeforeRetry(t *testing.T) {
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithRetries(1).WithCompensationFunc(counting(&atomic.Int32{}, errors.New("unused")))
	n := readyWF(t, b, nil).dag.nodes["a"]
	out := &sagaOutcome{opts: rollbackOpts{isolate: true, strict: true, admit: func(context.Context) error { return errClaimUnverified }}}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := runCompensationWithRetry(context.Background(), n, NewWorkflowData("rw"), out)
		require.ErrorIs(t, err, errClaimUnverified)
		require.Zero(t, time.Since(start), "a control refusal cannot enter retry backoff")
	})
}

func TestReview2bR2_MigrationRetainedBase(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, b, q.a), func(*WorkflowData) {})
	nb := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
	var retained *WorkflowData
	var ran atomic.Int32
	nb.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
		retained.SetNodeStatus("b", Completed)
		return nil
	})
	nb.AddNode("b").WithActionFunc(counting(&ran, nil)).DependsOn("a")
	w := readyWF(t, nb, q.a).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error {
		retained = d
		return nil
	})
	r := q.drive(w)
	t.Logf("result %+v, b status=%v calls=%d", r, statusNow(q.a, "b"), ran.Load())
	require.Equal(t, DispositionDone, r.Disposition)
	require.EqualValues(t, 1, ran.Load())
}

func TestReview2bR2_IdentityBusy(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, b, q.a), func(*WorkflowData) {})
	nb := readyBuilder()
	nb.AddNode("a").WithAction(readyNoop())
	nb.AddNode("new").WithAction(readyNoop())
	var tx *sql.Tx
	require.NoError(t, rawExec(q.a, "PRAGMA busy_timeout=1"))
	w := readyWF(t, nb, q.a).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error {
		var err error
		tx, err = q.b.db.Begin()
		return err
	})
	q.a.settleFaultForTest = func(stage string) error {
		if stage == "begin" {
			return tx.Rollback()
		}
		return nil
	}
	r := q.drive(w)
	t.Logf("result %+v", r)
	require.ErrorIs(t, r.Err, ErrBusy)
	require.Equal(t, DispositionRequeued, r.Disposition)
}

func TestReview2bR2_MigrationCannotSkipUndo(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, b, q.a), func(*WorkflowData) {})
	nb := readyBuilder()
	var retained *WorkflowData
	var undoA atomic.Int32
	nb.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(counting(&undoA, nil))
	nb.AddNode("b").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error {
		retained.SetNodeStatus("a", Compensated)
		return nil
	}).DependsOn("a")
	nb.AddNode("halt").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("stop") }).DependsOn("b")
	w := readyWF(t, nb, q.a).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error {
		retained = d
		return nil
	})
	r := q.drive(w)
	t.Logf("result %+v, a status=%v undo calls=%d", r, statusNow(q.a, "a"), undoA.Load())
	require.Equal(t, DispositionFailed, r.Disposition)
	require.EqualValues(t, 1, undoA.Load())
}

func TestReview2bR2_SecondExactRead(t *testing.T) {
	q := newQueueFix(t)
	f := claimedFence("rw", q.c.token, nil)
	a := &queueAuthority{claim: q.c}
	f.queue = a
	require.NoError(t, q.a.verifyOwnershipBound("rw", f))
	require.NoError(t, rawExec(q.b, "ALTER TABLE dispatch_receipts RENAME TO gone"))
	_, err := q.a.readQueuedFacts("rw", a)
	require.NoError(t, rawExec(q.b, "ALTER TABLE gone RENAME TO dispatch_receipts"))
	require.ErrorIs(t, err, ErrIO)
	require.True(t, a.lost.Load())
	require.Equal(t, DispositionUnknown, receiptOf(t, q.a, q.c))
}
