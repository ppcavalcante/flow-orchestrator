package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Wake failure and lost settlement acknowledgement both leave a result that
// the parent can find at cap one, without a child factory or a signal.
func TestReview2d_DroppedWake(t *testing.T) {
	for _, mode := range []string{"ack", "full"} {
		t.Run(mode, func(t *testing.T) {
			withMailboxCap(t, 1)
			clk := NewFakeClock(time.Unix(1000, 0))
			handles := openSharedLeaseStores(t, 2, clk, WithCaps(Caps{Global: 1}))
			a, b := handles[0], handles[1]
			ctx := context.Background()
			id := SubWorkflowChildID("p", "sub")
			reg, only := NewRegistry(), NewRegistry()
			makeParent := func() (*DAG, error) {
				pb := NewWorkflowBuilder()
				pb.AddSubWorkflowQueued("sub", "child").WithResult("answer", "result")
				return pb.Build()
			}
			require.NoError(t, reg.Register("parent", makeParent))
			require.NoError(t, only.Register("parent", makeParent))
			require.NoError(t, reg.Register("child", func() (*DAG, error) {
				cb := readyBuilder()
				cb.AddNode("produce").WithActionFunc(func(_ context.Context, d *WorkflowData) error { d.Set("result", "final"); return nil }).WritesKeys("result")
				return cb.Build()
			}))
			_, err := a.Enqueue("p", "parent", nil)
			require.NoError(t, err)
			r, err := RunNextResult(ctx, a, reg, "A")
			require.NoError(t, err)
			require.Equal(t, DispositionParked, r.Disposition)
			if mode == "full" {
				require.NoError(t, a.DeliverSignal("p", Signal{ID: "full", Name: "other"}))
			} else {
				b.settleFaultForTest = func(stage string) error {
					if stage == "ack" {
						return ErrIO
					}
					return nil
				}
			}
			r, err = RunNextResult(ctx, b, reg, "B")
			b.settleFaultForTest = nil
			require.Equal(t, id, r.WorkflowID)
			if mode == "full" {
				require.ErrorIs(t, err, ErrParentNotification)
				require.Equal(t, DispositionDone, r.Disposition)
			} else {
				require.ErrorIs(t, err, ErrDispositionUnknown)
				require.NotErrorIs(t, err, ErrParentNotification)
				require.Equal(t, DispositionUnknown, r.Disposition)
			}
			got, err := a.DispatchOutcome(ctx, id, r.ClaimSequence)
			require.NoError(t, err)
			require.Equal(t, DispositionDone, got.Disposition)
			sigs, err := a.TakeSignals("p")
			require.NoError(t, err)
			if mode == "full" {
				require.Len(t, sigs, 1)
				require.Equal(t, "full", sigs[0].ID)
			} else {
				require.Empty(t, sigs)
			}
			clk.Advance(10 * time.Second)
			r, err = RunNextResult(ctx, a, only, "A")
			require.NoError(t, err)
			require.Equal(t, DispositionDone, r.Disposition)
			parent, err := a.Load("p")
			require.NoError(t, err)
			answer, _ := parent.Get("answer")
			require.Equal(t, "final", answer)
		})
	}
}

func TestReview2d_OldClaimDoesNotResend(t *testing.T) {
	for _, mode := range []string{"drive", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			q := newRCFix(t)
			require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended)
			old := NewRegistry()
			require.NoError(t, old.Register("child", func() (*DAG, error) {
				q.clk.Advance(10 * time.Second)
				r, err := q.dispatch(q.b, "B")
				require.NoError(t, err)
				require.Equal(t, DispositionDone, r.Disposition)
				require.Equal(t, 1, q.wakes())
				require.NoError(t, q.b.AckSignals(q.parent, []string{"subworkflow-complete:" + q.childID}))
				require.Zero(t, q.wakes())
				if mode == "unavailable" {
					return nil, errors.New("old factory failed")
				}
				cb := readyBuilder()
				cb.AddNode("a").WithAction(readyNoop())
				return cb.Build()
			}))
			r, err := RunNextResult(context.Background(), q.a, old, "A")
			require.Error(t, err)
			require.Equal(t, DispositionSuperseded, r.Disposition)
			require.Zero(t, q.wakes(), "old claim re-sent the successor's already consumed wake")
		})
	}
}

func TestReview2d_Tolerated(t *testing.T) {
	for _, mode := range []string{"present", "missing"} {
		t.Run(mode, func(t *testing.T) {
			q := newRCFix(t)
			reg := NewRegistry()
			require.NoError(t, reg.Register("child", func() (*DAG, error) {
				b := readyBuilder()
				b.AddNode("soft").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("tolerated") }).WithContinueOnError()
				if mode == "present" {
					b.AddNode("produce").WithActionFunc(func(_ context.Context, d *WorkflowData) error { d.Set("out", 74); return nil }).WritesKeys("out").DependsOn("soft")
				}
				return b.Build()
			}))
			require.ErrorIs(t, q.parentRun(reg), ErrSuspended)
			res, err := RunNextResult(context.Background(), q.b, reg, "B")
			require.NoError(t, err)
			require.Equal(t, DispositionDone, res.Disposition)
			child, err := q.b.Load(q.childID)
			require.NoError(t, err)
			st, _ := child.GetNodeStatus("soft")
			require.Equal(t, Failed, st)
			err = q.parentRun(nil)
			if mode == "missing" {
				require.ErrorIs(t, err, ErrValidation)
				require.ErrorContains(t, err, "not present")
				return
			}
			require.NoError(t, err)
			parent, err := q.a.Load(q.parent)
			require.NoError(t, err)
			v, _ := parent.Get("res")
			require.EqualValues(t, 74, v)
		})
	}
}

func TestReview2d_EnqueueSkipped(t *testing.T) {
	for _, tc := range []struct{ name, table, pred string }{
		{"pending", "work_queue", "NEW.parent_id IS NOT NULL"},
		{"marker", "ready_runs", "NEW.capability=2"},
		{"readyFeature", "engine_features", "NEW.name='" + featureReadyQueue + "'"},
		{"pinFeature", "engine_features", "NEW.name='" + featureChildVersion + "'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newRCFix(t)
			q.pin = "v1"
			require.NoError(t, rawExec(q.a, "CREATE TRIGGER skip BEFORE INSERT ON "+tc.table+" WHEN "+tc.pred+" BEGIN SELECT RAISE(IGNORE); END"))
			err := q.parentRun(q.reg)
			require.ErrorIs(t, err, ErrCorruptData)
			meta, err := q.b.readQueueChildMeta(q.childID)
			require.NoError(t, err)
			require.False(t, meta.exists)
			managed, err := isReadyManaged(context.Background(), q.b.db, q.childID)
			require.NoError(t, err)
			require.False(t, managed)
			require.False(t, featureEnabled(t, q.b, featureReadyQueue))
			require.False(t, featureEnabled(t, q.b, featureChildVersion))
		})
	}
}

func TestReview2d_PinAndCancel(t *testing.T) {
	for _, mode := range []string{"fresh", "debt"} {
		t.Run(mode, func(t *testing.T) {
			q := newRCFix(t)
			q.pin = "v1"
			q.mode.Store(rcPark)
			require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended)
			if mode == "debt" {
				r, err := q.dispatch(q.b, "B")
				require.NoError(t, err)
				require.Equal(t, DispositionParked, r.Disposition)
				q.clk.Advance(10 * time.Second)
			}
			ok, err := q.a.CancelRunning(q.childID)
			require.NoError(t, err)
			require.True(t, ok)
			q.mode.Store(rcVersion)
			r, err := q.dispatch(q.b, "B")
			var mismatch *ChildVersionMismatchError
			require.ErrorAs(t, err, &mismatch)
			require.False(t, r.Executed)
			require.Zero(t, q.undo.Load())
			if mode == "fresh" {
				require.Equal(t, DispositionCancelled, r.Disposition)
				require.Equal(t, 1, q.wakes())
				return
			}
			require.Equal(t, DispositionLeftClaimed, r.Disposition)
			require.NotZero(t, snapshotQueue(t, q.b, q.childID).Parked)
			require.Zero(t, q.wakes())
			require.ErrorIs(t, q.parentRun(nil), ErrSuspended)
			q.mode.Store(rcPark)
			q.clk.Advance(10 * time.Second)
			r, err = q.dispatch(q.b, "B")
			require.ErrorIs(t, err, ErrRolledBack)
			require.Equal(t, DispositionCancelled, r.Disposition)
			require.EqualValues(t, 1, q.undo.Load())
			require.Equal(t, 1, q.wakes())
		})
	}
}

func TestReview2d_StaleParent(t *testing.T) {
	q := newRCFix(t)
	ctx := context.Background()
	_, err := q.a.Claim(ctx, q.parent, "A")
	require.NoError(t, err)
	reg := NewRegistry()
	require.NoError(t, reg.Register("child", func() (*DAG, error) {
		q.clk.Advance(10 * time.Second)
		if _, err := q.b.Claim(ctx, q.parent, "B"); err != nil {
			return nil, err
		}
		b := readyBuilder()
		b.AddNode("n").WithAction(readyNoop())
		return b.Build()
	}))
	err = q.parentRun(reg)
	require.ErrorIs(t, err, ErrFencedOut)
	m, err := q.b.readQueueChildMeta(q.childID)
	require.NoError(t, err)
	require.False(t, m.exists)
	require.False(t, featureEnabled(t, q.b, featureReadyQueue))
}

func TestReview2d_WrongWinner(t *testing.T) {
	for _, mode := range []string{"otherParent", "topLevel", "otherSignal", "differentInput"} {
		t.Run(mode, func(t *testing.T) {
			q := newRCFix(t)
			reg := NewRegistry()
			require.NoError(t, reg.Register("child", func() (*DAG, error) {
				// A concurrent submitter wins the insert and finishes an unrelated run
				// while the parent is between its absence check and its enqueue.
				var err error
				switch mode {
				case "otherParent":
					_, err = q.b.EnqueueSubWorkflow(q.childID, "child", nil, "another", completionSignalName("sub"), 1)
				case "topLevel":
					_, err = q.b.Enqueue(q.childID, "child", nil)
				case "differentInput":
					_, err = q.b.EnqueueSubWorkflow(q.childID, "child", []byte(`{"other":1}`), q.parent, completionSignalName("sub"), 1)
				case "otherSignal":
					_, err = q.b.EnqueueSubWorkflow(q.childID, "child", nil, q.parent, completionSignalName("different"), 1)
				}
				if err != nil {
					return nil, err
				}
				if _, err = q.b.ClaimSpecific("B", q.childID); err != nil {
					return nil, err
				}
				d := NewWorkflowData(q.childID)
				d.Set("out", "foreign result")
				if err = q.b.Save(d); err != nil {
					return nil, err
				}
				if _, err = q.b.MarkDone(q.childID); err != nil {
					return nil, err
				}
				cb := readyBuilder()
				cb.AddNode("produce").WithAction(readyNoop())
				return cb.Build()
			}))
			err := q.parentRun(reg)
			require.False(t, q.managed(), "the conflict winner must stay untouched")
			if err == nil {
				p, e := q.a.Load(q.parent)
				require.NoError(t, e)
				v, _ := p.Get("res")
				t.Logf("parent succeeded with %v", v)
			}
			require.ErrorIs(t, err, ErrValidation)
		})
	}
}

// A process may pause after committing its hold but before reaching the
// notification tail. Once a later worker succeeds, a state-only check would send.
func TestReview2d_DelayedHoldDoesNotNotify(t *testing.T) {
	q := newRCFix(t)
	q.mode.Store(rcPark)
	require.ErrorIs(t, q.parentRun(q.reg), ErrSuspended)
	r, err := q.dispatch(q.a, "A")
	require.NoError(t, err)
	require.Equal(t, DispositionParked, r.Disposition)
	q.clk.Advance(10 * time.Second)
	held, err := q.a.claimNext("A", "", q.childID, nil, readyCapChild)
	require.NoError(t, err)
	d, err := q.a.settleReadyClaim(q.childID, q.a.handleClaim(q.childID), readySettle{outcome: readyUnavailable}, false)
	require.NoError(t, err)
	require.Equal(t, DispositionLeftClaimed, d)
	q.clk.Advance(10 * time.Second)
	require.NoError(t, q.b.DeliverSignal(q.childID, Signal{ID: "go", Name: "go"}))
	r, err = q.dispatch(q.b, "B")
	require.NoError(t, err)
	require.Equal(t, DispositionDone, r.Disposition)
	require.Equal(t, 1, q.wakes())
	require.NoError(t, q.parentRun(nil))
	require.Zero(t, q.wakes())
	require.NoError(t, notifyReadyParent(q.a, held, d, nil))
	require.Zero(t, q.wakes())
}
