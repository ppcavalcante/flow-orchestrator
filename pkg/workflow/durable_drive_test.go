package workflow

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4b-2: the durable direct drive (durable_drive.go, ready_exec.go).

func ddPolicy(max uint32) DurableRetryPolicy {
	return DurableRetryPolicy{MaxAttempts: max, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond, Factor: 1,
		PolicyVersion: "v1"}
}

// ddWorkflow builds "rw" with a durable node "a" running fn and a dependent "b", opted into durable drives.
func ddWorkflow(t *testing.T, s *SQLiteStore, p DurableRetryPolicy, fn func(context.Context, *WorkflowData) error,
	more func(*WorkflowBuilder)) *Workflow {
	t.Helper()
	b := readyBuilder()
	b.AddNode("a").WithAction(ActionFunc(fn)).WithDurableRetry(p)
	b.AddNode("b").WithAction(readyNoop()).DependsOn("a")
	if more != nil {
		more(b)
	}
	w := readyWF(t, b, s)
	w.durableOptIn = true
	return w
}

func ddEvents(t *testing.T, s *SQLiteStore, node string) []AttemptKind {
	t.Helper()
	page, err := s.AttemptEvents(context.Background(), "rw", node, 0, 100)
	require.NoError(t, err)
	var kinds []AttemptKind
	for _, e := range page.Events {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

func ddSummary(t *testing.T, s *SQLiteStore, node string) AttemptSummary {
	t.Helper()
	sum, err := s.AttemptSummary(context.Background(), "rw", node)
	require.NoError(t, err)
	return sum
}

// ddDrive re-drives until the run stops parking (each park waits out its 1ms retry delay).
func ddDrive(t *testing.T, w *Workflow) error {
	t.Helper()
	for range 20 {
		err := w.Execute(context.Background())
		if !errors.Is(err, ErrSuspended) || errors.Is(err, ErrAttemptIndeterminate) {
			return err
		}
		time.Sleep(3 * time.Millisecond)
	}
	t.Fatal("the run kept parking")
	return nil
}

func TestDurableDrive_RefusedWithoutOptIn(t *testing.T) {
	s := readySQLite(t)
	w := ddWorkflow(t, s, ddPolicy(2), func(context.Context, *WorkflowData) error { return nil }, nil)
	w.durableOptIn = false
	require.ErrorIs(t, w.Execute(context.Background()), errDurableRetryUnavailable)
	w.durableOptIn = true
	require.ErrorIs(t, w.DeliverAndResume(context.Background(), Signal{ID: "x", Name: "n"}), errDurableRetryUnavailable,
		"combined delivery waits for R4b-3")
}

func TestDurableDrive_RetryThenSucceed(t *testing.T) {
	s := readySQLite(t)
	var calls atomic.Int32
	var seen []uint32
	var badAttempt atomic.Bool
	w := ddWorkflow(t, s, ddPolicy(3), func(ctx context.Context, _ *WorkflowData) error {
		n, rem, ok := CurrentAttempt(ctx)
		if !ok || rem != 3-n {
			badAttempt.Store(true)
		}
		seen = append(seen, n)
		if calls.Add(1) < 3 {
			return errors.New("transient")
		}
		return nil
	}, nil)
	require.NoError(t, ddDrive(t, w))
	assert.False(t, badAttempt.Load(), "CurrentAttempt inside each attempt")
	assert.Equal(t, []uint32{1, 2, 3}, seen)
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptStarted, AttemptRetrying, AttemptStarted,
		AttemptSucceeded}, ddEvents(t, s, "a"))
	sum := ddSummary(t, s, "a")
	assert.Equal(t, AttemptStateSucceeded, sum.State)
	assert.Equal(t, uint32(0), sum.Remaining)
	assert.Equal(t, Completed, statusNow(s, "b"))
	require.ErrorIs(t, w.Execute(context.Background()), ErrAttemptRunBound, "a finished run is retired (R4b-3b)")
	assert.Equal(t, int32(3), calls.Load())
}

// A retry falls due while a sibling still runs: the same drive reserves it.
func TestDurableDrive_RetryInTheSameDrive(t *testing.T) {
	s := readySQLite(t)
	var calls atomic.Int32
	release := make(chan struct{})
	w := ddWorkflow(t, s, ddPolicy(3), func(context.Context, *WorkflowData) error {
		if calls.Add(1) == 1 {
			return errors.New("transient")
		}
		close(release)
		return nil
	}, func(b *WorkflowBuilder) {
		b.AddNode("slow").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			select {
			case <-release:
				return nil
			case <-time.After(5 * time.Second):
				return errors.New("the retry never ran during this drive")
			}
		})
	})
	require.NoError(t, w.Execute(context.Background()))
	assert.Equal(t, int32(2), calls.Load())
	assert.Equal(t, Completed, statusNow(s, "slow"))
}

func TestDurableDrive_Exhausted(t *testing.T) {
	s := readySQLite(t)
	w := ddWorkflow(t, s, ddPolicy(2), func(context.Context, *WorkflowData) error { return errors.New("always") }, nil)
	err := ddDrive(t, w)
	var ee *ExecutionError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptStarted, AttemptExhausted}, ddEvents(t, s, "a"))
	assert.Equal(t, AttemptStateExhausted, ddSummary(t, s, "a").State)
	assert.Equal(t, Failed, statusNow(s, "a"))
	assert.Equal(t, Skipped, statusNow(s, "b"))
}

func TestDurableDrive_Classifier(t *testing.T) {
	for _, c := range []struct {
		name string
		cls  func(error) RetryDecision
		code uint16
	}{
		{"not retryable", func(error) RetryDecision { return RetryDecision{Code: 7} }, 7},
		{"panics", func(error) RetryDecision { panic("secret") }, 0},
		{"code out of range", func(error) RetryDecision { return RetryDecision{Code: 0xFFFF} }, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := readySQLite(t)
			p := ddPolicy(3)
			p.Classify = c.cls
			w := ddWorkflow(t, s, p, func(context.Context, *WorkflowData) error { return errors.New("boom") }, nil)
			require.Error(t, w.Execute(context.Background()))
			page, err := s.AttemptEvents(context.Background(), "rw", "a", 0, 10)
			require.NoError(t, err)
			require.Len(t, page.Events, 2)
			assert.Equal(t, AttemptFailed, page.Events[1].Kind)
			assert.Equal(t, c.code, page.Events[1].Code)
		})
	}
}

// ddOpenReservation leaves "a" reserved with no outcome, as a crash after the reservation would.
func ddOpenReservation(t *testing.T, s *SQLiteStore, w *Workflow, used uint32) {
	t.Helper()
	policies, _ := durablePolicies(w.dag)
	digest := w.dag.DefinitionDigest()
	_, err := s.bindLedgerRun(driveFence{}, "rw", 0, digest, policies)
	require.NoError(t, err)
	for i := uint32(0); i < used; i++ {
		snap, err := s.readLedgerSnapshot("rw", digest, policies)
		require.NoError(t, err)
		d := snap.data
		d.SetNodeStatus("a", Pending)
		d.SetNodeStatus("b", Pending)
		d.ClearWait("a")
		ops := []ledgerOp{{kind: opReserve, node: "a", expect: snap.attempts["a"], at: time.Now().UnixNano()}}
		if i+1 < used { // close the earlier attempts as retries, already due
			require.NoError(t, s.saveLedger(d, driveFence{}, &attemptWrite{auth: snap.auth, expectRev: snap.rev, ops: ops}))
			snap, err = s.readLedgerSnapshot("rw", digest, policies)
			require.NoError(t, err)
			at := time.Now().Add(-time.Hour).UnixNano()
			d = snap.data
			d.SetNodeStatus("a", Waiting)
			d.SetWait("a", at+int64(time.Millisecond))
			ops = []ledgerOp{{kind: opClose, node: "a", expect: snap.attempts["a"], at: at, event: AttemptRetrying,
				next: AttemptStateDeferred, delay: int64(time.Millisecond)}}
		}
		require.NoError(t, s.saveLedger(d, driveFence{}, &attemptWrite{auth: snap.auth, expectRev: snap.rev, ops: ops}))
	}
}

func TestDurableDrive_RecoversAnOpenReservation(t *testing.T) {
	s := readySQLite(t)
	var calls atomic.Int32
	w := ddWorkflow(t, s, ddPolicy(3), func(context.Context, *WorkflowData) error { calls.Add(1); return nil }, nil)
	ddOpenReservation(t, s, w, 1)
	require.NoError(t, ddDrive(t, w))
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptInterrupted, AttemptStarted, AttemptSucceeded},
		ddEvents(t, s, "a"))
	page, err := s.AttemptEvents(context.Background(), "rw", "a", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, InterruptCrash, page.Events[1].Reason)
	assert.False(t, page.Events[1].ElapsedKnown)
	assert.Equal(t, int32(1), calls.Load(), "the crashed attempt's number is consumed")
}

func TestDurableDrive_LastAttemptUnknownBlocks(t *testing.T) {
	s := readySQLite(t)
	w := ddWorkflow(t, s, ddPolicy(2), func(context.Context, *WorkflowData) error { return nil }, func(b *WorkflowBuilder) {
		b.AddNode("c").WithAction(readyNoop()) // independent: still runs
	})
	ddOpenReservation(t, s, w, 2)
	err := w.Execute(context.Background())
	var ie *IndeterminateError
	require.ErrorAs(t, err, &ie)
	require.ErrorIs(t, err, ErrAttemptIndeterminate)
	assert.Equal(t, []string{"a"}, ie.Nodes)
	assert.Equal(t, AttemptStateIndeterminateBlocking, ddSummary(t, s, "a").State)
	assert.Equal(t, Pending, statusNow(s, "a"))
	assert.Equal(t, Pending, statusNow(s, "b"), "its dependent stays blocked")
	assert.Equal(t, Completed, statusNow(s, "c"))
	require.ErrorIs(t, w.Execute(context.Background()), ErrAttemptIndeterminate, "and stays so")
}

// A sibling's hard failure closes a pending retry and runs nothing more.
func TestDurableDrive_HaltClosesAPendingRetry(t *testing.T) {
	s := readySQLite(t)
	p := ddPolicy(3)
	p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
	gate := make(chan struct{})
	w := ddWorkflow(t, s, p, func(context.Context, *WorkflowData) error {
		defer close(gate)
		return errors.New("transient")
	}, func(b *WorkflowBuilder) {
		b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error {
			<-gate
			// a's deferral commits first (bounded: a missing commit fails the assertions below)
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if ddSummaryNow(s) == AttemptStateDeferred {
					break
				}
			}
			return errors.New("hard")
		})
	})
	var ee *ExecutionError
	require.ErrorAs(t, w.Execute(context.Background()), &ee)
	assert.Equal(t, AttemptStateClosed, ddSummary(t, s, "a").State)
	assert.Equal(t, Skipped, statusNow(s, "a"))
	d, err := s.Load("rw")
	require.NoError(t, err)
	_, armed := d.GetWait("a")
	assert.False(t, armed)
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying}, ddEvents(t, s, "a"))
}

// Tick fires a pending retry at its due instant and not before.
func TestDurableDrive_TickFiresADueRetry(t *testing.T) {
	s := readySQLite(t)
	p := ddPolicy(2)
	p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
	var calls atomic.Int32
	w := ddWorkflow(t, s, p, func(context.Context, *WorkflowData) error {
		if calls.Add(1) == 1 {
			return errors.New("transient")
		}
		return nil
	}, nil)
	require.ErrorIs(t, w.Execute(context.Background()), ErrSuspended)
	next := ddSummary(t, s, "a").NextEligible
	fired, err := w.Tick(context.Background(), next.Add(-time.Minute))
	require.NoError(t, err)
	assert.False(t, fired)
	fired, err = w.Tick(context.Background(), next)
	require.NoError(t, err)
	assert.True(t, fired)
	assert.Equal(t, int32(2), calls.Load())
	assert.Equal(t, Completed, statusNow(s, "b"))
}

// Cancelling Execute during an attempt defers it (budget left): the run stays resumable.
func TestDurableDrive_CancelDefers(t *testing.T) {
	s := readySQLite(t)
	started := make(chan struct{})
	var once sync.Once
	var calls atomic.Int32
	w := ddWorkflow(t, s, ddPolicy(3), func(ctx context.Context, _ *WorkflowData) error {
		if calls.Add(1) > 1 {
			return nil
		}
		once.Do(func() { close(started) })
		<-ctx.Done()
		return ctx.Err()
	}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	require.Error(t, w.Execute(ctx))
	page, err := s.AttemptEvents(context.Background(), "rw", "a", 0, 10)
	require.NoError(t, err)
	require.Len(t, page.Events, 2)
	assert.Equal(t, AttemptInterrupted, page.Events[1].Kind)
	assert.Equal(t, InterruptCancel, page.Events[1].Reason)
	assert.Equal(t, AttemptStateDeferred, ddSummary(t, s, "a").State)
	require.NoError(t, ddDrive(t, w))
	assert.Equal(t, Completed, statusNow(s, "b"))
}

// ExecuteResumable's host stop interrupts the attempt with reason host.
func TestDurableDrive_HostStop(t *testing.T) {
	s := readySQLite(t)
	started := make(chan struct{})
	var once sync.Once
	w := ddWorkflow(t, s, ddPolicy(3), func(ctx context.Context, _ *WorkflowData) error {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return ctx.Err()
	}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	require.Error(t, w.ExecuteResumable(ctx))
	page, err := s.AttemptEvents(context.Background(), "rw", "a", 0, 10)
	require.NoError(t, err)
	require.Len(t, page.Events, 2)
	assert.Equal(t, InterruptHost, page.Events[1].Reason)
	assert.Equal(t, AttemptStateDeferred, ddSummary(t, s, "a").State)
}

func TestDurableBackoff(t *testing.T) {
	p := &DurableRetryPolicy{InitialDelay: time.Second, MaxDelay: 10 * time.Second, Factor: 2, Jitter: 0.5}
	half := func() float64 { return 0.5 }
	assert.Equal(t, int64(time.Second), durableBackoff(p, 1, half))
	assert.Equal(t, int64(4*time.Second), durableBackoff(p, 3, half))
	assert.Equal(t, int64(10*time.Second), durableBackoff(p, 50, half), "capped")
	assert.Equal(t, int64(10*time.Second), durableBackoff(p, 4, func() float64 { return 0.999 }), "jitter clamped")
	assert.Equal(t, int64(500*time.Millisecond), durableBackoff(p, 1, func() float64 { return 0 }))
	p.InitialDelay, p.Jitter = time.Millisecond, 1
	assert.Equal(t, int64(MinDurableRetryDelay), durableBackoff(p, 1, func() float64 { return 0 }), "floored")
}
