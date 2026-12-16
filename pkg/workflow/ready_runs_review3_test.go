package workflow

// M26 R3d-2a review round 3: the reviewer's additional checks, adopted. TestReadyRunsReview3_EarlyDecoratorRefusal is
// why the early decorator precheck in resolveDriveFence stays: without it a wrapper's failing Load wins over the typed
// refusal. TestReadyRunsReview3_BindAfterDelivery pins the documented contract that a delivery committed before the
// bind stands.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Bind after the SQLite delivery committed and before Execute acquired its lock.
type r3BindAtLock func() error

func (fn r3BindAtLock) Acquire(context.Context, string) (func(), error) { return func() {}, fn() }
func TestReadyRunsReview3_BindAfterDelivery(t *testing.T) {
	a, bind := r2BeforeBind(t)
	require.NoError(t, a.DeliverSignal("rw", Signal{ID: "go", Name: "start", Payload: "original"}))
	w := review1Workflow(t, a).WithLocker(r3BindAtLock(bind))
	requireManaged(t, w.DeliverAndResume(context.Background(), Signal{ID: "go", Name: "start", Payload: "second"}))
	signals, e := a.TakeSignals("rw")
	require.NoError(t, e)
	require.Len(t, signals, 1)
	require.Equal(t, "second", signals[0].Payload, "the delivery committed while unmanaged, before the bind")
}

type r3ReadFailure struct{ *SQLiteStore }

func (s r3ReadFailure) Load(string) (*WorkflowData, error) { return nil, ErrIO }
func TestReadyRunsReview3_EarlyDecoratorRefusal(t *testing.T) {
	a, _, _ := review1Stores(t)
	b := NewWorkflowBuilder().WithWorkflowID("rw")
	b.AddNode("a").WithAction(readyNoop())
	err := readyWF(t, b, r3ReadFailure{a}).Execute(context.Background())
	requireManaged(t, err)
}

func TestReadyRunsReview3_BadCheckpointRevision(t *testing.T) {
	for _, delta := range []bool{false, true} {
		a, _, c := review1Stores(t)
		f := claimedFence("rw", c.token, nil)
		f.queue = &queueAuthority{claim: c}
		d := NewWorkflowData("rw")
		require.NoError(t, a.saveBound(d, f))
		require.NoError(t, rawExec(a, "DELETE FROM journal_revs WHERE workflow_id='rw'"))
		pre := snapshotQueue(t, a, "rw")
		f.queue.factsOf = func(*WorkflowData) (bool, bool) { return true, false }
		if delta {
			require.ErrorIs(t, a.saveDeltaBound(ChangeSet{}, d, f), ErrCorruptData)
		} else {
			require.ErrorIs(t, a.saveCheckpointBound(d, f), ErrCorruptData)
		}
		require.Equal(t, pre, snapshotQueue(t, a, "rw"))
	}
}

func TestReadyRunsReview3_SingleProcessBindDuringLoad(t *testing.T) {
	a, bind := r2BeforeBind(t)
	s, e := NewSQLiteStore(a.path)
	require.NoError(t, e)
	defer s.Close() //nolint:errcheck // test cleanup
	calls := 0
	b := NewWorkflowBuilder().WithWorkflowID("rw")
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { calls++; return nil })
	err := readyWF(t, b, r2BindingStore{s, bind}).Execute(context.Background())
	requireManaged(t, err)
	require.Zero(t, calls)
}

func TestReadyRunsReview3_GuardedDeliveryAtCap(t *testing.T) {
	withMailboxCap(t, 1) // a package global: this test must not take t.Parallel()
	clk := NewFakeClock(time.Unix(1000, 0))
	s := openSharedLeaseStores(t, 1, clk)[0]
	require.NoError(t, s.DeliverSignal("rw", Signal{ID: "go", Payload: "first"}))
	require.NoError(t, s.deliverSignal("rw", Signal{ID: "go", Payload: "second"}, true))
	require.ErrorIs(t, s.deliverSignal("rw", Signal{ID: "other"}, true), ErrValidation)
	sig, e := s.TakeSignals("rw")
	require.NoError(t, e)
	require.Len(t, sig, 1)
	require.Equal(t, "second", sig[0].Payload)
}
