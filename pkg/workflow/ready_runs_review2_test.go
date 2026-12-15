package workflow

// M26 R3d-2a review round 2: the reviewer's reproducers, adopted as regression tests. The two bind tests place a
// second handle's committed first bind exactly between two steps of a drive through synchronous hooks (no timing).

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func r2BeforeBind(t *testing.T) (*SQLiteStore, func() error) {
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	a, b := h[0], h[1]
	_, err := a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	_, err = a.ClaimSpecific("A", "rw")
	require.NoError(t, err)
	c := a.handleClaim("rw")
	return a, func() error { return bindReady(b, "rw", c, readyCapQueue) }
}

type r2BindingStore struct {
	*SQLiteStore
	bind func() error
}

func (s r2BindingStore) Load(id string) (*WorkflowData, error) {
	if e := s.bind(); e != nil {
		return nil, e
	}
	return s.SQLiteStore.Load(id)
}
func TestReadyRunsReview2_BindDuringLoad(t *testing.T) {
	a, bind := r2BeforeBind(t)
	calls := 0
	b := NewWorkflowBuilder().WithWorkflowID("rw")
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { calls++; return nil })
	err := readyWF(t, b, r2BindingStore{a, bind}).Execute(context.Background())
	requireManaged(t, err)
	require.Zero(t, calls)
}

type r2Payload struct{ bind func() error }

func (p r2Payload) MarshalJSON() ([]byte, error) { return []byte("42"), p.bind() }
func TestReadyRunsReview2_BindDuringDelivery(t *testing.T) {
	a, bind := r2BeforeBind(t)
	require.NoError(t, a.DeliverSignal("rw", Signal{ID: "go", Name: "start", Payload: "original"}))
	err := review1Workflow(t, a).DeliverAndResume(context.Background(), Signal{ID: "go", Name: "start", Payload: r2Payload{bind}})
	requireManaged(t, err)
	got, e := a.TakeSignals("rw")
	require.NoError(t, e)
	require.Len(t, got, 1)
	require.Equal(t, "original", got[0].Payload)
}
func TestReadyRunsReview2_LostRevisionOnWrite(t *testing.T) {
	a, _, c := review1Stores(t)
	_, err := a.CancelRunning("rw")
	require.NoError(t, err)
	f := claimedFence("rw", c.token, nil)
	f.queue = &queueAuthority{claim: c}
	d := NewWorkflowData("rw")
	d.SetRollingBack(true)
	d.SetTriggerCause(TriggerCanceled)
	require.NoError(t, a.saveBound(d, f))
	p := &rollbackProof{claim: c, trigger: TriggerCanceled, journalRev: journalRevOf(t, a, "rw")}
	require.NoError(t, rawExec(a, "DELETE FROM journal_revs WHERE workflow_id='rw'"))
	d.SetNodeStatus("step", Completed)
	if e := a.saveBound(d, f); e != nil {
		require.ErrorIs(t, e, ErrCorruptData)
		return
	}
	got, e := a.settleReadyClaim("rw", c, readySettle{outcome: readyRolledBack, proof: p}, true)
	t.Log(got, e, p.journalRev, journalRevOf(t, a, "rw"))
	require.ErrorIs(t, e, ErrCorruptData)
}
func TestReadyRunsReview2_InspectBadFlag(t *testing.T) {
	a, _, _ := review1Stores(t)
	require.NoError(t, rawExec(a, "INSERT INTO workflows(id,rolling_back) VALUES ('rw',2)"))
	_, e := a.InspectSubmission("rw")
	require.ErrorIs(t, e, ErrCorruptData)
}
