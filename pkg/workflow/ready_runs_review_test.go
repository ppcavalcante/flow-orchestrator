package workflow

// M26 R3d-2a review round 1: the independent reviewer's reproducers, adopted as regression tests. Each names the
// finding it reproduced (see the commit message); they failed on the round-1 tree and pass after the fixes.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func review1Stores(t *testing.T) (*SQLiteStore, *SQLiteStore, claimRef) {
	return readyRunFixture(t, NewFakeClock(time.Unix(1000, 0)), readyCapQueue)
}
func review1Workflow(t *testing.T, s WorkflowStore) *Workflow {
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	return readyWF(t, b, s)
}

func TestReadyRunsReview1_Ack(t *testing.T) {
	a, b, _ := review1Stores(t)
	require.NoError(t, a.DeliverSignal("rw", Signal{ID: "go", Name: "start"}))
	err := b.AckSignals("rw", []string{"go"})
	t.Log("ack", err, "remaining", snapshotQueue(t, a, "rw").Signals)
	requireManaged(t, err)
}
func TestReadyRunsReview1_Signal(t *testing.T) {
	a, b, _ := review1Stores(t)
	err := review1Workflow(t, b).DeliverAndResume(context.Background(), Signal{ID: "go", Name: "start"})
	requireManaged(t, err)
	require.Zero(t, snapshotQueue(t, a, "rw").Signals)
}
func TestReadyRunsReview1_Tick(t *testing.T) {
	_, b, _ := review1Stores(t)
	_, err := review1Workflow(t, b).Tick(context.Background(), time.Now())
	requireManaged(t, err)
}

type review1Decorator struct{ *SQLiteStore }

func TestReadyRunsReview1_Decorator(t *testing.T) {
	a, _, _ := review1Stores(t)
	for _, mp := range []bool{false, true} {
		t.Run(map[bool]string{true: "mp", false: "single"}[mp], func(t *testing.T) {
			s := a
			if !mp {
				var err error
				s, err = NewSQLiteStore(a.path)
				require.NoError(t, err)
				defer s.Close() //nolint:errcheck // test cleanup
			}
			calls := 0
			b := NewWorkflowBuilder().WithWorkflowID("rw")
			b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { calls++; return nil })
			err := readyWF(t, b, review1Decorator{s}).Execute(context.Background())
			t.Log(err)
			require.Zero(t, calls)
			requireManaged(t, err)
		})
	}
}
func TestReadyRunsReview1_WrongReceipt(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	a, b, c := readyRunFixture(t, clk, readyCapQueue)
	clk.Advance(10 * time.Second)
	_, err := b.claimNext("B", "", "rw", nil, readyCapQueue)
	require.NoError(t, err)
	_, err = a.Enqueue("other", "job", nil)
	require.NoError(t, err)
	_, err = a.ClaimSpecific("A", "other")
	require.NoError(t, err)
	require.NoError(t, bindReady(a, "other", a.handleClaim("other"), readyCapQueue))
	d, err := a.settleReadyClaim("other", c, readySettle{outcome: readyShutdown}, true)
	r, e := a.DispatchOutcome(context.Background(), "rw", c.seq)
	require.NoError(t, e)
	t.Log(d, err, r)
	require.False(t, r.Executed)
}
func TestReadyRunsReview1_SkippedRelease(t *testing.T) {
	a, b, c := review1Stores(t)
	require.NoError(t, rawExec(a, "CREATE TRIGGER skip BEFORE UPDATE ON leases WHEN NEW.owner_id='' BEGIN SELECT RAISE(IGNORE); END"))
	d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyRetry, maxAttempts: 3}, true)
	_, e := b.claimNext("B", "", "rw", nil, readyCapQueue)
	t.Log(d, err, snapshotQueue(t, b, "rw"), e)
	require.ErrorIs(t, err, ErrCorruptData)
}
func TestReadyRunsReview1_InvalidTrigger(t *testing.T) {
	a, _, c := review1Stores(t)
	require.NoError(t, rawExec(a, "INSERT INTO workflows(id,trigger_cause) VALUES ('rw',256)"))
	d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readySucceeded}, true)
	t.Log(d, err)
	require.ErrorIs(t, err, ErrCorruptData)
}
func TestReadyRunsReview1_FactOnAck(t *testing.T) {
	a, _, c := review1Stores(t)
	f := claimedFence("rw", c.token, nil)
	f.queue = &queueAuthority{claim: c, factsOf: func(*WorkflowData) (bool, bool) { return true, false }}
	require.NoError(t, a.DeliverSignal("rw", Signal{ID: "go", Name: "start"}))
	require.NoError(t, a.ackSignalsBound("rw", []string{"go"}, f))
	sub, err := a.InspectSubmission("rw")
	require.NoError(t, err)
	require.False(t, sub.HasCompensableCompletion)
}

func TestReadyRunsReview1_CancelProofNoIntent(t *testing.T) {
	a, _, c := review1Stores(t)
	require.NoError(t, rawExec(a, "INSERT INTO workflows(id,rolling_back,trigger_cause) VALUES ('rw',1,?)", int(TriggerCanceled)))
	p := &rollbackProof{claim: c, trigger: TriggerCanceled, journalRev: journalRevOf(t, a, "rw")}
	d, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyRolledBack, proof: p}, true)
	t.Log(d, err)
	require.ErrorIs(t, err, ErrCorruptData)
}
func TestReadyRunsReview1_StaleAuthority(t *testing.T) {
	a, _, c := review1Stores(t)
	calls := 0
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { calls++; return nil })
	w := readyWF(t, b, a)
	f := claimedFence("rw", c.token, nil)
	f.queue = &queueAuthority{claim: c}
	seed := NewWorkflowData("rw")
	seed.setReserved(defDigestKey, w.dag.DefinitionDigest())
	require.NoError(t, a.saveBound(seed, f))
	_, err := a.settleReadyClaim("rw", c, readySettle{outcome: readyFallback}, true)
	require.NoError(t, err)
	err = w.Execute(offerDriveFence(context.Background(), w, f))
	t.Log(err)
	require.Zero(t, calls)
}
func TestReadyRunsReview1_StaleProof(t *testing.T) {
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
	require.NoError(t, rawExec(a, "CREATE TRIGGER skip BEFORE UPDATE ON journal_revs BEGIN SELECT RAISE(IGNORE); END"))
	d.Set("changed", true)
	if e := a.saveBound(d, f); e != nil {
		require.ErrorIs(t, e, ErrCorruptData)
		return
	}
	got, e := a.settleReadyClaim("rw", c, readySettle{outcome: readyRolledBack, proof: p}, true)
	t.Log(got, e, p.journalRev, journalRevOf(t, a, "rw"))
	require.ErrorIs(t, e, ErrCorruptData)
}
func TestReadyRunsReview1_Combined(t *testing.T) {
	ctx := context.Background()
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	a, b := h[0], h[1]
	_, err := a.CreateSchedule(mustSpec(t)(NewOneshotSchedule("s", "job", clk.Now())).WithBusinessKey("key"))
	require.NoError(t, err)
	fired, err := a.fireDueLocked(ctx, "s", "poller")
	require.NoError(t, err)
	require.True(t, fired)
	id := decisions(t, a, "s")[0].WorkflowID
	it, err := a.ClaimSpecific("A", id)
	require.NoError(t, err)
	require.NotNil(t, it.slot)
	c := a.handleClaim(id)
	require.NoError(t, bindReady(a, id, c, readyCapQueue))
	f := claimedFence(id, c.token, nil)
	f.queue = &queueAuthority{claim: c}
	require.NoError(t, a.saveBound(NewWorkflowData(id), f))
	_, err = a.settleReadyClaim(id, c, readySettle{outcome: readyParked}, true)
	require.NoError(t, err)
	require.Equal(t, DispositionParked, receiptOf(t, a, c))
	require.ErrorContains(t, rawExec(b, "DELETE FROM leases WHERE workflow_id=?", id), sqlReadyRunManagedMsg)
	clk.Advance(10 * time.Second)
	it, err = b.claimNext("B", "", id, nil, readyCapQueue)
	require.NoError(t, err)
	require.NotNil(t, it.slot)
	_, err = b.settleReadyClaim(id, b.handleClaim(id), readySettle{outcome: readySucceeded}, true)
	require.NoError(t, err)
	require.Equal(t, wqDone, snapshotQueue(t, a, id).State)
	_, err = a.EnqueueOrJoin(ctx, Admission{RequestID: "m", WorkflowID: "manual", Type: "job", BusinessKey: "key"})
	require.NoError(t, err)
	require.Equal(t, wqPending, snapshotQueue(t, a, "manual").State)
}
func TestReadyRunsReview1_Pinned(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	a, b := h[0], h[1]
	_, err := a.enqueueSubWorkflow("rw", "job", nil, "parent", "wake", 1, "v1", nil, false, nil)
	require.NoError(t, err)
	require.NoError(t, rawExec(a, "INSERT INTO ready_runs(workflow_id, capability, bound_at) VALUES ('rw',2,1)"))
	require.ErrorContains(t, rawExec(a, "INSERT INTO leases(workflow_id,owner_id,expiry,fencing_token,lease_rev) VALUES ('rw','A',12,1,1)"), sqlReadyRunManagedMsg)
	it, err := b.claimNext("B", "", "rw", nil, readyCapChild)
	require.NoError(t, err)
	require.Equal(t, "v1", it.childVersion)
	require.EqualValues(t, 1, snapshotQueue(t, a, "rw").LeaseReadyRev)
	_, err = a.CancelRunning("rw")
	require.NoError(t, err)
	clk.Advance(10 * time.Second)
	_, err = a.claimNext("A", "", "rw", nil, readyCapChild)
	require.NoError(t, err)
	require.EqualValues(t, 2, snapshotQueue(t, a, "rw").LeaseReadyRev)
	signals, err := a.TakeSignals("parent")
	require.NoError(t, err)
	require.Empty(t, signals)
}
func TestReadyRunsReview1_BindRaceAndSkippedWrites(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	a, b := h[0], h[1]
	_, err := a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	_, err = a.ClaimSpecific("A", "rw")
	require.NoError(t, err)
	c := a.handleClaim("rw")
	before := snapshotQueue(t, a, "rw")
	for _, table := range []string{"ready_runs", "engine_features"} {
		require.NoError(t, rawExec(a, "CREATE TRIGGER skip BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(IGNORE); END"))
		require.ErrorIs(t, bindReady(a, "rw", c, readyCapQueue), ErrCorruptData)
		require.Equal(t, before, snapshotQueue(t, b, "rw"))
		require.NoError(t, rawExec(a, "DROP TRIGGER skip"))
	}
	start := make(chan struct{})
	result := make(chan error, 2)
	for _, s := range h {
		go func() { <-start; result <- bindReady(s, "rw", c, readyCapQueue) }()
	}
	close(start)
	for range 2 {
		require.NoError(t, <-result)
	}
	before = snapshotQueue(t, a, "rw")
	require.EqualValues(t, 1, before.Features)
	require.EqualValues(t, 1, before.ReadyRuns)
	require.NoError(t, rawExec(a, "CREATE TRIGGER skip BEFORE UPDATE ON ready_runs BEGIN SELECT RAISE(IGNORE); END"))
	f := claimedFence("rw", c.token, nil)
	f.queue = &queueAuthority{claim: c, factsOf: func(*WorkflowData) (bool, bool) { return true, false }}
	require.ErrorIs(t, a.saveBound(NewWorkflowData("rw"), f), ErrCorruptData)
	require.Equal(t, before, snapshotQueue(t, a, "rw"))
	requireManaged(t, b.SaveDeltaCheckpoint(ChangeSet{}, NewWorkflowData("rw")))
}
func TestReadyRunsReview1_SpecificClassification(t *testing.T) {
	_, b, _ := review1Stores(t)
	_, err := b.ClaimSpecific("B", "rw")
	require.ErrorIs(t, err, ErrReadyRunManaged)
	require.ErrorIs(t, err, ErrValidation)
}
func TestReadyRunsReview1_RollbackMarker(t *testing.T) {
	a, _, c := review1Stores(t)
	f := claimedFence("rw", c.token, nil)
	f.queue = &queueAuthority{claim: c, factsOf: func(*WorkflowData) (bool, bool) { return false, true }}
	d := NewWorkflowData("rw")
	d.SetRollingBack(true)
	d.SetTriggerCause(TriggerFailure)
	require.NoError(t, a.saveBound(d, f))
	// A later checkpoint mistakenly writes an older snapshot without the marker.
	if e := a.saveDeltaBound(ChangeSet{}, NewWorkflowData("rw"), f); e != nil {
		return
	}
	got, e := a.settleReadyClaim("rw", c, readySettle{outcome: readyHalted}, true)
	t.Log(got, e)
	require.Error(t, e)
}
func TestReadyRunsReview1_ReadError(t *testing.T) {
	a, _, c := review1Stores(t)
	require.NoError(t, rawExec(a, "ALTER TABLE ready_runs RENAME TO gone"))
	_, err := a.MarkDone("rw")
	require.ErrorIs(t, err, ErrIO)
	require.ErrorIs(t, a.Save(NewWorkflowData("rw")), ErrIO)
	_, err = a.settleReadyClaim("rw", c, readySettle{outcome: readyPoison}, false)
	require.ErrorIs(t, err, ErrIO)
	require.Equal(t, DispositionUnknown, receiptOf(t, a, c))
}

// Through a store that embeds a *SQLiteStore (its own DeliverSignal, so no guarded delivery), DeliverAndResume of a
// queued ready run is refused before it delivers: a buffered signal with the same id keeps its payload.
func TestReadyRuns_DecoratorDeliverAndResumeRefusesFirst(t *testing.T) {
	a, _, _ := review1Stores(t)
	require.NoError(t, a.DeliverSignal("rw", Signal{ID: "go", Name: "start", Payload: "original"}))
	b := NewWorkflowBuilder().WithWorkflowID("rw") // an ordinary level graph: a ready graph would need the concrete store
	b.AddNode("a").WithAction(readyNoop())
	err := readyWF(t, b, review1Decorator{a}).DeliverAndResume(context.Background(), Signal{ID: "go", Name: "start", Payload: 42})
	requireManaged(t, err)
	got, e := a.TakeSignals("rw")
	require.NoError(t, e)
	require.Len(t, got, 1)
	require.Equal(t, "original", got[0].Payload)
}
