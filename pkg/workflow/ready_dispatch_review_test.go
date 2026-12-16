package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReview2c_TinyLease(t *testing.T) {
	q := newRDFix(t, WithLeaseTTL(time.Nanosecond))
	q.parkManaged()
}

func TestReview2c_BindTakeover(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "ready"
		if fail {
			name = "factoryFailure"
		}
		t.Run(name, func(t *testing.T) {
			m := NewDispatchMetrics()
			q := newRDFix(t, WithDispatchMetrics(m))
			ctx := context.Background()
			_, err := q.a.Enqueue("rw", "job", nil)
			require.NoError(t, err)
			first := NewRegistry()
			var after queueSnapshot
			require.NoError(t, first.Register("job", func() (*DAG, error) {
				q.clk.Advance(10 * time.Second)
				bres, berr := RunNextResult(ctx, q.b, q.reg, "B")
				require.NoError(t, berr)
				require.Equal(t, DispositionParked, bres.Disposition)
				after = snapshotQueue(t, q.b, "rw")
				if fail {
					return nil, errors.New("old build failed")
				}
				b := readyBuilder()
				b.AddNode("a").WithAction(readyNoop())
				return b.Build()
			}))
			res, err := RunNextResult(ctx, q.a, first, "A")
			t.Logf("result %+v, err %v, superseded aborts %d", res, err, m.SupersededAborts())
			got, rerr := q.a.DispatchOutcome(ctx, "rw", res.ClaimSequence)
			require.NoError(t, rerr)
			require.Equal(t, DispositionSuperseded, got.Disposition)
			require.Equal(t, after, snapshotQueue(t, q.a, "rw"))
			assert.Equal(t, got, res)
			assert.NotErrorIs(t, err, ErrDispositionUnknown)
			if !fail {
				assert.ErrorIs(t, err, ErrFencedOut)
			}
			assert.EqualValues(t, 1, m.SupersededAborts())
		})
	}
}

func TestReview2c_TopLevelNull(t *testing.T) {
	q := newRDFix(t)
	_, err := q.a.Enqueue("rw", "job", []byte(" null "))
	require.NoError(t, err)
	res, err := RunNextResult(context.Background(), q.a, q.reg, "A")
	t.Logf("result %+v err %v calls %d", res, err, q.ran.Load())
	require.ErrorIs(t, err, ErrValidation)
	require.Equal(t, DispositionFailed, res.Disposition)
	require.False(t, res.Executed)
	require.Zero(t, q.ran.Load())
}

func TestReview2c_ScheduledHoldReclaim(t *testing.T) {
	q := newRDFix(t, WithCaps(Caps{Global: 1}))
	ctx := context.Background()
	spec := mustSpec(t)(NewIntervalSchedule("sched", "scheduled", time.Minute, q.clk.Now())).WithBusinessKey("key").WithInput([]byte(`{"k":7}`))
	_, err := q.a.CreateSchedule(spec)
	require.NoError(t, err)
	q.clk.Advance(time.Minute)
	fired, err := q.a.fireDueLocked(ctx, "sched", "P")
	require.NoError(t, err)
	require.True(t, fired)
	slot := decisions(t, q.a, "sched")[0]
	var observed []SlotDecision
	broken := false
	require.NoError(t, q.reg.Register("scheduled", func() (*DAG, error) {
		if broken {
			q.clk.Advance(9 * time.Second)
			return nil, errors.New("offline")
		}
		b := readyBuilder()
		record := func(ctx context.Context, d *WorkflowData) error {
			got, ok := ScheduledSlot(ctx)
			if !ok {
				return errors.New("missing slot")
			}
			observed = append(observed, got)
			if v, _ := d.Get("k"); v != int64(7) {
				return errors.New("lost input")
			}
			return nil
		}
		b.AddNode("a").WithActionFunc(record).WithCompensation(readyNoop())
		b.AddWaitForSignal("w", "go").DependsOn("a")
		b.AddNode("b").WithActionFunc(record).DependsOn("w")
		return b.Build()
	}))
	res, err := RunNextResult(ctx, q.a, q.reg, "A")
	require.NoError(t, err)
	require.Equal(t, DispositionParked, res.Disposition)
	broken = true
	for n := 1; n <= 4; n++ {
		q.clk.Advance(6 * time.Second)
		res, err = RunNextResult(ctx, q.b, q.reg, "B")
		require.Error(t, err)
		require.Equal(t, DispositionLeftClaimed, res.Disposition)
		got, err := q.a.DispatchOutcome(ctx, slot.WorkflowID, res.ClaimSequence)
		require.NoError(t, err)
		require.Equal(t, res, got)
		snap := snapshotQueue(t, q.a, slot.WorkflowID)
		require.EqualValues(t, n, snap.Attempts)
		require.Greater(t, snap.LeaseExpiry, q.clk.Now().UnixNano())
	}
	join, err := q.a.EnqueueOrJoin(ctx, Admission{RequestID: "join", WorkflowID: "other", Type: "scheduled", BusinessKey: "key"})
	require.NoError(t, err)
	require.False(t, join.Created)
	require.Equal(t, slot.WorkflowID, join.WorkflowID)
	_, err = q.a.Enqueue("holder", "job", nil)
	require.NoError(t, err)
	_, err = q.a.ClaimSpecific("C", "holder")
	require.NoError(t, err)
	q.clk.Advance(6 * time.Second)
	before := snapshotQueue(t, q.a, slot.WorkflowID)
	ran, err := RunSpecific(ctx, q.b, q.reg, "B", slot.WorkflowID)
	require.ErrorIs(t, err, ErrAtCapacity)
	require.False(t, ran)
	require.Equal(t, before, snapshotQueue(t, q.a, slot.WorkflowID))
	_, err = q.a.MarkDone("holder")
	require.NoError(t, err)
	broken = false
	require.NoError(t, q.a.DeliverSignal(slot.WorkflowID, Signal{ID: "1", Name: "go"}))
	res, err = RunNextResult(ctx, q.b, q.reg, "B")
	require.NoError(t, err)
	require.Equal(t, DispositionDone, res.Disposition)
	require.Equal(t, []SlotDecision{slot, slot}, observed)
	require.Equal(t, []SlotDecision{slot}, decisions(t, q.a, "sched"))
}

func TestReview2c_HoldAtomicity(t *testing.T) {
	for _, stage := range []string{"park", "lease", "ack"} {
		t.Run(stage, func(t *testing.T) {
			q := newRDFix(t)
			q.parkManaged()
			q.mode.Store(rdFail)
			switch stage {
			case "park":
				require.NoError(t, rawExec(q.b, "CREATE TRIGGER skippark BEFORE UPDATE OF parked ON work_queue WHEN NEW.parked IS NOT NULL BEGIN SELECT RAISE(IGNORE); END"))
			case "lease":
				require.NoError(t, rawExec(q.b, "CREATE TRIGGER skiprenew BEFORE UPDATE OF expiry ON leases WHEN OLD.fencing_token=NEW.fencing_token BEGIN SELECT RAISE(IGNORE); END"))
			case "ack":
				q.b.settleFaultForTest = func(s string) error {
					if s == "ack" {
						return ErrIO
					}
					return nil
				}
			}
			res, err := q.reclaim()
			require.ErrorIs(t, err, ErrDispositionUnknown)
			require.Equal(t, DispositionUnknown, res.Disposition)
			got, err := q.a.DispatchOutcome(context.Background(), "rw", res.ClaimSequence)
			require.NoError(t, err)
			snap := snapshotQueue(t, q.a, "rw")
			if stage == "ack" {
				require.Equal(t, DispositionLeftClaimed, got.Disposition)
				require.EqualValues(t, 1, snap.Parked)
			} else {
				require.Equal(t, DispositionUnknown, got.Disposition)
				require.Zero(t, snap.Parked)
			}
		})
	}
}

func TestReview2c_HostAndPool(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := newRDFix(t)
	_, err := q.a.EnqueueForHost("target", "job", nil, "host")
	require.NoError(t, err)
	ran, err := RunSpecificForHost(ctx, q.a, q.reg, "A", "host", "target")
	require.NoError(t, err)
	require.True(t, ran)
	q.clk.Advance(6 * time.Second)
	ran, err = RunSpecificForHost(ctx, q.a, q.reg, "A", "foreign", "target")
	require.ErrorIs(t, err, ErrRunBoundElsewhere)
	require.False(t, ran)
	require.NoError(t, q.b.DeliverSignal("target", Signal{ID: "s", Name: "go"}))
	ran, err = RunNextForHost(ctx, q.b, q.reg, "B", "host")
	require.NoError(t, err)
	require.True(t, ran)
	require.Equal(t, wqDone, snapshotQueue(t, q.a, "target").State)
	_, err = q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	q.nodeAction = func(c context.Context, _ *WorkflowData) error { cancel(); <-c.Done(); return c.Err() }
	var observed DispatchResult
	p, err := NewPool(func() (*SQLiteStore, error) { return q.b, nil }, q.reg, "P", WithPoolSize(1), WithResultObserver(func(_ int, res DispatchResult, _ error) { observed = res }))
	require.NoError(t, err)
	require.NoError(t, p.Run(ctx))
	require.Equal(t, DispositionLeftClaimed, observed.Disposition)
	require.True(t, observed.Executed)
	require.Zero(t, snapshotQueue(t, q.a, "rw").Parked)
}

func TestReview2c_UnprovenFallbackKeepsSlot(t *testing.T) {
	q := newRDFix(t, WithCaps(Caps{Global: 1}))
	q.parkManaged()
	_, err := q.a.CancelRunning("rw")
	require.NoError(t, err)
	previous := queueFinalSaveFaultForTest
	t.Cleanup(func() { queueFinalSaveFaultForTest = previous })
	queueFinalSaveFaultForTest = func() error { return ErrIO }
	res, err := q.reclaim()
	require.ErrorIs(t, err, ErrIO)
	require.Equal(t, DispositionLeftClaimed, res.Disposition)
	require.Zero(t, snapshotQueue(t, q.a, "rw").Parked)
	_, err = q.a.Enqueue("other", "job", nil)
	require.NoError(t, err)
	ran, err := RunSpecific(context.Background(), q.a, q.reg, "C", "other")
	require.False(t, ran)
	require.ErrorIs(t, err, ErrAtCapacity)
}
