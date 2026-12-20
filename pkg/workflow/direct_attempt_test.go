package workflow

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func retryFixture(t *testing.T, s *SQLiteStore, id string, p DurableRetryPolicy, fn ActionFunc) (*Workflow, DriveRef) {
	t.Helper()
	ref, e := s.PrepareDrive(t.Context(), id)
	require.NoError(t, e)
	b := readyBuilder().WithWorkflowID(id)
	b.AddNode("a").WithAction(fn).WithDurableRetry(p)
	return readyWF(t, b, s), ref
}

func TestPreparedRetry_Backoff(t *testing.T) {
	ctx := t.Context()
	s := readySQLite(t)
	p := ddPolicy(3)
	p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
	var calls atomic.Int32
	w, ref := retryFixture(t, s, preparedID, p, func(context.Context, *WorkflowData) error {
		if calls.Add(1) == 1 {
			return errors.New("secret")
		}
		return nil
	})
	clock := NewFakeClock(dtEpoch)
	w.Clock = clock
	st, err := w.ExecuteDrive(ctx, ref)
	require.ErrorIs(t, err, ErrSuspended)
	require.Equal(t, dtEpoch.Add(time.Hour).UTC(), st.NextWake)
	runs, err := s.AttemptRuns(ctx, "", 10)
	require.NoError(t, err)
	require.Empty(t, runs)
	again, err := w.ExecuteDrive(ctx, ref)
	require.ErrorIs(t, err, ErrRunNotDue)
	require.Equal(t, st, again)
	// Another handle may have consumed an earlier deferral. Evict even a stale bound.
	stale := deferKey{id: preparedID, gen: 1, node: "a", used: 2}
	s.bounds.note(stale, time.Now())
	clock.Advance(365 * 24 * time.Hour)
	st, err = w.ExecuteDrive(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, DriveSucceeded, st.Outcome)
	require.EqualValues(t, 2, st.Epoch)
	require.EqualValues(t, 2, calls.Load())
	require.True(t, st.NextWake.IsZero())
	_, known := s.bounds.bound(deferKey{id: preparedID, gen: 1, node: "a", used: 1})
	require.False(t, known)
	_, known = s.bounds.bound(stale)
	require.False(t, known)
}

func retryEvents(t *testing.T, s *SQLiteStore, want ...AttemptKind) {
	t.Helper()
	p, e := s.AttemptEvents(t.Context(), preparedID, "a", 0, 100)
	require.NoError(t, e)
	var got []AttemptKind
	for _, v := range p.Events {
		got = append(got, v.Kind)
	}
	require.Equal(t, want, got)
}

func retryReserve(r *directRun) (currentAttempt, error) {
	r.data.beginDeltaCapture()
	defer r.data.endDeltaCapture()
	x := &readyDrive{w: r.w, direct: r, base: r.data, ledger: r.ledger, commit: func() error { return r.ledger.commit(r.data) }}
	return x.reserveDurable("a")
}

func TestPreparedRetry_RequestOrders(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		ctx := t.Context()
		s, peer, _ := directPeers(t)
		w, ref := retryFixture(t, s, preparedID, ddPolicy(1), func(context.Context, *WorkflowData) error { panic("must not invoke") })
		r := directPass(t, w, ref.ref)
		_, err := retryReserve(r)
		require.NoError(t, err)
		r.close()
		st, err := w.ExecuteDrive(ctx, ref)
		require.ErrorIs(t, err, ErrAttemptIndeterminate)
		require.True(t, st.Indeterminate)
		require.True(t, st.PredecessorUnknown)
		require.False(t, st.Terminal)
		again, err := w.ExecuteDrive(ctx, ref)
		require.ErrorIs(t, err, ErrRunNotDue)
		require.Equal(t, st, again)
		req := func(store *SQLiteStore, f DriveRef, key string) (ResolutionRecord, error) {
			return store.RequestDriveAttemptResolution(ctx, f, "a", 1, ResolveFailed, key)
		}
		_, err = peer.RequestAttemptResolution(ctx, preparedID, "a", 1, ResolveFailed, "key")
		require.ErrorIs(t, err, ErrDirectDriveBound)
		rec, err := req(peer, ref, "key")
		require.NoError(t, err)
		require.Equal(t, ResolutionPending, rec.State)
		bad := ref
		bad.ref.Generation++
		_, err = req(peer, bad, "key")
		require.ErrorIs(t, err, ErrDriveRefStale)
		_, err = req(readySQLite(t), ref, "key")
		require.ErrorIs(t, err, ErrDriveStoreMismatch)
		if cancel {
			_, err = peer.RequestCancel(ctx, ref, 1)
			require.NoError(t, err)
		}
		st, err = w.ExecuteDrive(ctx, ref)
		require.Error(t, err)
		require.True(t, st.Terminal, "%v", err)
		require.Equal(t, cancel, st.Indeterminate)
		rec, err = req(peer, ref, "key")
		require.NoError(t, err)
		if cancel {
			require.Equal(t, DriveCancelled, st.Outcome)
			require.True(t, st.Drained)
			require.Equal(t, ResolutionSuperseded, rec.State)
			retryEvents(t, s, AttemptStarted, AttemptInterrupted)
		} else {
			require.Equal(t, DriveFailed, st.Outcome)
			require.Equal(t, ResolutionApplied, rec.State)
			retryEvents(t, s, AttemptStarted, AttemptInterrupted, AttemptResolved)
		}
		_, err = req(peer, ref, "other")
		require.ErrorIs(t, err, ErrConflict)
	}
}

func TestPreparedRetry_ReserveRefusal(t *testing.T) {
	for _, due := range []bool{false, true} {
		s, peer, _ := directPeers(t)
		p := ddPolicy(2)
		p.MaxDelay, p.InitialDelay = time.Hour, time.Hour
		w, ref := retryFixture(t, s, preparedID, p, func(context.Context, *WorkflowData) error { return errors.New("again") })
		clock := NewFakeClock(dtEpoch)
		w.Clock = clock
		if due {
			_, e := w.ExecuteDrive(t.Context(), ref)
			require.ErrorIs(t, e, ErrSuspended)
			clock.Advance(2 * time.Hour)
		}
		r := directPass(t, w, ref.ref)
		_, err := peer.RequestCancel(t.Context(), ref, 2)
		require.NoError(t, err)
		_, err = retryReserve(r)
		require.ErrorIs(t, err, errAdmissionCancelled)
		if !due {
			retryEvents(t, s)
		} else {
			retryEvents(t, s, AttemptStarted, AttemptRetrying)
		}
	}
}

func TestPreparedRetry_CancelBackoff(t *testing.T) {
	ctx := t.Context()
	s, peer, ref := directPeers(t)
	p := ddPolicy(2)
	p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
	b := readyBuilder().WithWorkflowID(preparedID)
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("again") }).WithDurableRetry(p)
	started := make(chan struct{})
	b.AddNode("b").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { close(started); <-ctx.Done(); return ctx.Err() })
	w := readyWF(t, b, s)
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan DriveStatus, 1)
	go func() {
		st, e := w.ExecuteDrive(run, DriveRef{ref})
		if !errors.Is(e, context.Canceled) {
			t.Errorf("cancel returned %v", e)
		}
		done <- st
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("sibling did not start")
	}
	require.Eventually(t, func() bool {
		a, e := peer.AttemptSummary(ctx, preparedID, "a")
		return e == nil && a.State == AttemptStateDeferred
	}, 5*time.Second, 10*time.Millisecond)
	_, e := peer.RequestCancel(ctx, DriveRef{ref}, 2)
	require.NoError(t, e)
	select {
	case st := <-done:
		require.Equal(t, DriveCancelled, st.Outcome)
		require.True(t, st.Drained)
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not interrupt sibling")
	}
	retryEvents(t, s, AttemptStarted, AttemptRetrying)
	a, e := s.AttemptSummary(ctx, preparedID, "a")
	require.NoError(t, e)
	require.Equal(t, AttemptStateClosed, a.State)
	require.Zero(t, a.Reserved)
	require.EqualValues(t, 1, a.Used)
	require.EqualValues(t, 1, retryCountRows(t, s, "SELECT count(*) FROM nodes WHERE node_name='a' AND status='skipped'"))
}

func TestPreparedRetry_InvocationRefusal(t *testing.T) {
	for _, how := range []string{"intent", "watcher", "lost", "stop"} {
		t.Run(how, func(t *testing.T) {
			ctx := t.Context()
			s, peer, _ := directPeers(t)
			var calls atomic.Int32
			b := readyBuilder().WithWorkflowID(preparedID)
			b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { calls.Add(1); return nil }).WithDurableRetry(ddPolicy(1))
			ref, e := s.PrepareDrive(ctx, preparedID)
			require.NoError(t, e)
			r := directPass(t, readyWF(t, b, s), ref.ref)
			a, e := retryReserve(r)
			require.NoError(t, e)
			switch how {
			case "lost":
				_, e = peer.db.Exec("UPDATE direct_pin_receipts SET nonce=randomblob(16)")
			case "stop":
				_, e = peer.db.Exec("UPDATE direct_drives SET state=6,stop_trigger=2")
			default:
				_, e = peer.RequestCancel(ctx, ref, 1)
				if how == "watcher" {
					r.interrupt(errAdmissionCancelled)
				}
			}
			require.NoError(t, e)
			x := &readyDrive{w: r.w, direct: r, base: r.data, ledger: r.ledger, resumable: &resumableInvocation{w: r.w}}
			result := x.executeDurable(r.ctx, r.w.dag.nodes["a"], r.data.Clone(), nil, newRecordingProvider().Tracer("test"), a)
			defer endDurableSpan(result, 0, false)
			require.Zero(t, calls.Load())
			if how == "lost" {
				require.ErrorIs(t, r.check(), ErrFencedOut)
				require.ErrorIs(t, r.save(r.data), ErrFencedOut)
				retryEvents(t, s, AttemptStarted)
				return
			}
			require.True(t, result.refused)
			kind, _ := x.acceptDurable(result, true)
			require.Equal(t, AttemptAbandoned, kind)
			require.NoError(t, r.save(r.data))
			retryEvents(t, s, AttemptStarted, AttemptAbandoned)
		})
	}
}

func TestPreparedRetry_AtomicExit(t *testing.T) {
	ctx := t.Context()
	s, peer, _ := directPeers(t)
	var calls atomic.Int32
	w, ref := retryFixture(t, s, preparedID, ddPolicy(1), func(context.Context, *WorkflowData) error { calls.Add(1); return nil })
	_, e := peer.db.Exec("CREATE TRIGGER refuse_exit BEFORE UPDATE ON direct_drives WHEN NEW.state=7 BEGIN SELECT RAISE(IGNORE); END")
	require.NoError(t, e)
	_, e = w.ExecuteDrive(ctx, ref)
	require.Error(t, e)
	require.EqualValues(t, 1, retryCountRows(t, s, "SELECT active FROM attempt_runs"))
	require.EqualValues(t, 1, retryCountRows(t, s, "SELECT active_epoch FROM direct_drives"))
	retryEvents(t, s, AttemptStarted, AttemptSucceeded)
	_, e = peer.db.Exec("DROP TRIGGER refuse_exit")
	require.NoError(t, e)
	st, e := w.ExecuteDrive(ctx, ref)
	require.NoError(t, e)
	require.True(t, st.Terminal && st.PredecessorUnknown)
	require.EqualValues(t, 0, retryCountRows(t, s, "SELECT active FROM attempt_runs"))
	require.EqualValues(t, 1, calls.Load())
}

func TestPreparedRetry_WriterGaps(t *testing.T) {
	ctx := t.Context()
	s, peer, _ := directPeers(t)
	w, ref := retryFixture(t, s, preparedID, ddPolicy(2), func(context.Context, *WorkflowData) error { return nil })
	r := directPass(t, w, ref.ref)
	e := s.directImmediate(ctx, preparedID, nil, func(q directDB) error {
		require.NoError(t, s.openDirectWriter(ctx, q, r.auth, directFull, r.rev))
		require.NoError(t, openAttemptGap(ctx, q, q.id))
		_, err := q.ExecContext(ctx, "UPDATE direct_drives SET w_open=0,w_op=NULL,w_journal_rev=NULL")
		return err
	})
	require.ErrorIs(t, e, ErrCorruptData)
	require.NoError(t, r.verifyGrant(ctx, s.db))
	_, e = peer.db.Exec("CREATE TRIGGER suppress_event BEFORE INSERT ON attempt_events BEGIN SELECT RAISE(IGNORE); END")
	require.NoError(t, e)
	_, e = retryReserve(r)
	require.Error(t, e)
	retryEvents(t, s)
	require.EqualValues(t, 0, retryCountRows(t, s, "SELECT used FROM node_attempts"))
	require.NoError(t, r.verifyGrant(ctx, s.db))
}

func TestPreparedRetry_Telemetry(t *testing.T) {
	const secret = "never-store-error-text-5130"
	tp := newRecordingProvider()
	ctx := t.Context()
	s, _, ref := directPeers(t)
	b := readyBuilder().WithWorkflowID(preparedID).WithTracerProvider(tp)
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New(secret) }).WithDurableRetry(ddPolicy(1))
	st, e := readyWF(t, b, s).executeDrive(ctx, ref)
	require.Error(t, e)
	require.True(t, st.Terminal, "%v", e)
	require.NotNil(t, tp.findByName("a"))
	require.NotContains(t, tp.allRecordedText(), secret)
	retryEvents(t, s, AttemptStarted, AttemptExhausted)
	for _, file := range []string{s.path, s.path + "-wal"} {
		raw, err := os.ReadFile(file)
		require.NoError(t, err)
		require.NotContains(t, string(raw), secret)
	}
}

func retryCountRows(t *testing.T, s *SQLiteStore, sql string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, s.db.QueryRow(sql).Scan(&n))
	return n
}

func TestPreparedRetry_ModesAndDiscovery(t *testing.T) {
	ctx := t.Context()
	s := readySQLite(t)
	fn := func(context.Context, *WorkflowData) error { return errors.New("again") }
	p := ddPolicy(2)
	p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
	w, ref := retryFixture(t, s, preparedID, p, fn)
	_, err := w.ExecuteDrive(ctx, ref)
	require.ErrorIs(t, err, ErrSuspended)
	_, err = w.RepairDeferred(ctx)
	require.ErrorIs(t, err, ErrDirectDriveBound)
	require.ErrorIs(t, w.Execute(ctx), ErrDirectDriveBound)
	b := readyBuilder().WithWorkflowID(preparedID + "raw")
	b.AddNode("a").WithActionFunc(fn).WithDurableRetry(p)
	require.ErrorIs(t, readyWF(t, b, s).Execute(ctx), ErrSuspended)
	runs, err := s.AttemptRuns(ctx, "", 1)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, preparedID+"raw", runs[0].WorkflowID)
	tx, err := s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck // discard test writer
	_, err = tx.Exec("UPDATE direct_drives SET prepared_at=prepared_at")
	require.NoError(t, err)
	peer := directTestStore(t, s.path)
	again, err := wWithStore(t, peer, p, fn).ExecuteDrive(ctx, ref)
	require.ErrorIs(t, err, ErrRunNotDue)
	require.EqualValues(t, 1, again.Epoch)
}

func wWithStore(t *testing.T, s *SQLiteStore, p DurableRetryPolicy, fn ActionFunc) *Workflow {
	t.Helper()
	b := readyBuilder().WithWorkflowID(preparedID)
	b.AddNode("a").WithAction(fn).WithDurableRetry(p)
	return readyWF(t, b, s)
}

func TestPreparedRetry_BindingVsEpoch(t *testing.T) {
	ctx := t.Context()
	s, peer, _ := directPeers(t)
	p := ddPolicy(2)
	p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
	fn := func(context.Context, *WorkflowData) error { return errors.New("again") }
	w, ref := retryFixture(t, s, preparedID, p, fn)
	_, e := w.ExecuteDrive(ctx, ref)
	require.ErrorIs(t, e, ErrSuspended)
	p.PolicyVersion = "changed"
	_, e = wWithStore(t, peer, p, fn).ExecuteDrive(ctx, ref)
	require.ErrorIs(t, e, ErrDefinitionChanged)
	require.EqualValues(t, 1, retryCountRows(t, s, "SELECT epoch FROM direct_drives"))
	_, e = peer.db.Exec("DROP TRIGGER trg_direct_attempt_marker;UPDATE direct_drives SET attempt_gen=NULL")
	require.NoError(t, e)
	// A damaged marker must not look like a healthy, not-yet-due park.
	_, e = w.ExecuteDrive(ctx, ref)
	require.ErrorIs(t, e, ErrCorruptData)
	_, e = peer.RequestCancel(ctx, ref, 1)
	require.NoError(t, e)
	_, e = w.ExecuteDrive(ctx, ref)
	require.ErrorIs(t, e, ErrFencedOut)
	require.EqualValues(t, 1, retryCountRows(t, s, "SELECT epoch FROM direct_drives"))
	retryEvents(t, s, AttemptStarted, AttemptRetrying)
}

func TestPreparedRetry_BackwardClock(t *testing.T) {
	ctx := t.Context()
	s := readySQLite(t)
	mono := NewFakeClock(dtEpoch)
	s.monoForTest = mono.Now
	p := ddPolicy(2)
	p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
	var calls atomic.Int32
	w, ref := retryFixture(t, s, preparedID, p, func(context.Context, *WorkflowData) error {
		if calls.Add(1) == 1 {
			return errors.New("again")
		}
		return nil
	})
	wall := NewFakeClock(dtEpoch)
	w.Clock = wall
	_, e := w.ExecuteDrive(ctx, ref)
	require.ErrorIs(t, e, ErrSuspended)
	wall.Set(dtEpoch.Add(-24 * time.Hour))
	st, e := w.ExecuteDrive(ctx, ref)
	require.ErrorIs(t, e, ErrSuspended)
	require.Equal(t, wall.Now().Add(time.Hour).UTC(), st.NextWake)
	wall.Set(dtEpoch.Add(-48 * time.Hour))
	early, e := w.ExecuteDrive(ctx, ref)
	require.ErrorIs(t, e, ErrRunNotDue)
	require.Equal(t, st, early)
	mono.Advance(time.Hour)
	st, e = w.ExecuteDrive(ctx, ref)
	require.NoError(t, e)
	require.Equal(t, DriveSucceeded, st.Outcome)
	retryEvents(t, s, AttemptStarted, AttemptRetrying, AttemptRebased, AttemptStarted, AttemptSucceeded)
}

func TestPreparedRetry_ExternalWakes(t *testing.T) {
	ctx := t.Context()
	s, peer, ref := directPeers(t)
	b := readyBuilder().WithWorkflowID(preparedID)
	b.AddNode("a").WithAction(readyNoop()).WithDurableRetry(ddPolicy(1))
	b.AddWaitForSignalTimeout("mail", "go", time.Hour)
	b.AddTimer("clock", time.Minute)
	w := readyWF(t, b, s)
	wall := NewFakeClock(dtEpoch)
	w.Clock = wall
	st, e := w.executeDrive(ctx, ref)
	require.ErrorIs(t, e, ErrSuspended)
	require.Equal(t, wall.Now().Add(time.Minute).UTC(), st.NextWake)
	require.NoError(t, peer.DeliverSignal(preparedID, Signal{ID: "first", Name: "different"}))
	early, e := w.executeDrive(ctx, ref)
	require.ErrorIs(t, e, ErrRunNotDue)
	require.Equal(t, st, early)
	wall.Advance(time.Minute)
	st, e = w.executeDrive(ctx, ref)
	require.ErrorIs(t, e, ErrSuspended)
	require.Equal(t, dtEpoch.Add(time.Hour).UTC(), st.NextWake)
	require.NoError(t, peer.DeliverSignal(preparedID, Signal{ID: "second", Name: "go"}))
	st, e = w.executeDrive(ctx, ref)
	require.NoError(t, e)
	require.True(t, st.Terminal)
	signals, e := peer.TakeSignals(preparedID)
	require.NoError(t, e)
	require.Len(t, signals, 1)
	require.Equal(t, "different", signals[0].Name)
	retryEvents(t, s, AttemptStarted, AttemptSucceeded)
}

func TestPreparedRetry_StaleGrant(t *testing.T) {
	s, peer, ref := directPeers(t)
	p := ddPolicy(1)
	w := wWithStore(t, s, p, func(context.Context, *WorkflowData) error { return nil })
	r := directPass(t, w, ref)
	require.NoError(t, peer.DeliverSignal(preparedID, Signal{ID: "sig", Name: "later"}))
	_, e := peer.db.Exec("UPDATE direct_pin_receipts SET nonce=randomblob(16)")
	require.NoError(t, e)
	require.ErrorIs(t, r.checkpoint(directWrite{op: directAck, ack: []string{"sig"}}, false), ErrFencedOut)
	require.ErrorIs(t, r.reconcile(), ErrFencedOut)
	_, e = retryReserve(r)
	require.ErrorIs(t, e, ErrFencedOut)
	_, e = r.finalize()
	require.ErrorIs(t, e, ErrFencedOut)
	retryEvents(t, s)
	require.EqualValues(t, 1, retryCountRows(t, s, "SELECT count(*) FROM signals"))
	require.EqualValues(t, 1, retryCountRows(t, s, "SELECT active FROM attempt_runs"))
}

func TestPreparedRetry_StopBeforeRequest(t *testing.T) {
	ctx := t.Context()
	s, peer, ref := directPeers(t)
	w := wWithStore(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { panic("must not invoke") })
	r := directPass(t, w, ref)
	_, e := retryReserve(r)
	require.NoError(t, e)
	r.close()
	_, e = w.executeDrive(ctx, ref)
	require.ErrorIs(t, e, ErrAttemptIndeterminate)
	_, e = peer.requestCancel(ctx, ref, 1)
	require.NoError(t, e)
	_, e = s.RequestDriveAttemptResolution(ctx, DriveRef{ref}, "a", 1, ResolveFailed, "key")
	require.ErrorIs(t, e, ErrValidation)
	require.ErrorContains(t, e, "cancellation requested")
	// The R4 trigger alone accepts this exact last blocking attempt.
	_, e = peer.db.Exec("INSERT INTO attempt_resolutions(workflow_id,node_name,attempt,generation,decision,key,requested_at,state) VALUES(?,'a',1,1,1,x'41',1,1)", preparedID)
	require.ErrorContains(t, e, sqlDirectBound)
	st, e := w.executeDrive(ctx, ref)
	require.ErrorIs(t, e, context.Canceled)
	require.True(t, st.Indeterminate && st.Drained)
	require.EqualValues(t, 0, retryCountRows(t, s, "SELECT count(*) FROM attempt_resolutions"))
}

func TestPreparedRetry_StaleResolutionPlan(t *testing.T) {
	ctx := t.Context()
	s, peer, ref := directPeers(t)
	w := wWithStore(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { panic("must not invoke") })
	r := directPass(t, w, ref)
	_, e := retryReserve(r)
	require.NoError(t, e)
	r.close()
	_, e = w.executeDrive(ctx, ref)
	require.ErrorIs(t, e, ErrAttemptIndeterminate)
	request := func() (ResolutionRecord, error) {
		return peer.RequestDriveAttemptResolution(ctx, DriveRef{ref}, "a", 1, ResolveFailed, "key")
	}
	_, e = request()
	require.NoError(t, e)
	r = directPass(t, w, ref)
	_, e = peer.requestCancel(ctx, ref, 1)
	require.NoError(t, e)
	r.data.beginDeltaCapture()
	e = w.reconcileDurable(r.data, r.ledger, nil)
	r.data.endDeltaCapture()
	require.ErrorIs(t, e, errResolutionsChanged)
	rec, e := request()
	require.NoError(t, e)
	require.Equal(t, ResolutionPending, rec.State)
	st, e := r.finishPass(r.runPass())
	require.ErrorIs(t, e, context.Canceled)
	require.True(t, st.Drained && st.Indeterminate)
	rec, e = request()
	require.NoError(t, e)
	require.Equal(t, ResolutionSuperseded, rec.State)
	retryEvents(t, s, AttemptStarted, AttemptInterrupted)
}

func TestPreparedRetry_UncertainExit(t *testing.T) {
	ctx := t.Context()
	s := mkFaultStore(t)
	w, ref := retryFixture(t, s, preparedID, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil })
	r := directPass(t, w, ref.ref)
	require.NoError(t, r.runPass())
	for _, stage := range []string{"exec", "afterExec"} {
		// The retirement UPDATE matches committed_rev before the actual COMMIT.
		p := &faultPlan{kind: stage, sqlSubstr: "COMMIT", skip: int(boolToInt(stage == "exec")), err: errFaultInjected}
		disarm := armFault(p)
		st, err := r.finalize()
		disarm()
		require.True(t, p.fired)
		if stage == "exec" {
			require.ErrorIs(t, err, errDirectCommit)
			require.NoError(t, r.verifyGrant(ctx, s.db))
			require.EqualValues(t, 1, retryCountRows(t, s, "SELECT active FROM attempt_runs"))
		} else {
			require.NoError(t, err)
			require.True(t, st.Terminal)
			require.EqualValues(t, 0, retryCountRows(t, s, "SELECT active FROM attempt_runs"))
		}
	}
}

func TestPreparedRetry_RejectChangedGuard(t *testing.T) {
	s, peer, ref := directPeers(t)
	_, err := peer.db.Exec(`DROP TRIGGER trg_direct_attempt_runs_workflow_id_INSERT;
 CREATE TRIGGER trg_direct_attempt_runs_workflow_id_INSERT BEFORE INSERT ON attempt_runs BEGIN SELECT 1; END`)
	require.NoError(t, err)
	var calls atomic.Int32
	w := wWithStore(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { calls.Add(1); return nil })
	_, err = w.executeDrive(t.Context(), ref)
	require.Zero(t, calls.Load())
	require.ErrorIs(t, err, ErrCorruptData)
	require.Zero(t, retryCountRows(t, s, "SELECT epoch FROM direct_drives"))
	require.Zero(t, retryCountRows(t, s, "SELECT count(*) FROM engine_features WHERE name='direct_attempt.v1'"))
}

// Request order is independent of arrival. Apply the tolerated failure and
// first hard failure in name order. Retain the remaining unknown.
func TestPreparedRetry_ResolutionBatch(t *testing.T) {
	ctx := t.Context()
	s, peer, ref := directPeers(t)
	b := readyBuilder().WithWorkflowID(preparedID)
	for _, name := range []string{"a", "b", "c"} {
		n := b.AddNode(name).WithAction(readyNoop()).WithDurableRetry(ddPolicy(1))
		if name == "a" {
			n.WithContinueOnError()
		}
	}
	w := readyWF(t, b, s)
	r := directPass(t, w, ref)
	r.data.beginDeltaCapture()
	x := &readyDrive{w: r.w, direct: r, base: r.data, ledger: r.ledger, commit: func() error { return r.ledger.commit(r.data) }}
	for _, name := range []string{"a", "b", "c"} {
		_, e := x.reserveDurable(name)
		require.NoError(t, e)
	}
	r.data.endDeltaCapture()
	r.close()
	_, e := w.executeDrive(ctx, ref)
	require.ErrorIs(t, e, ErrAttemptIndeterminate)
	request := func(name string) ResolutionRecord {
		rec, err := peer.RequestDriveAttemptResolution(ctx, DriveRef{ref}, name, 1, ResolveFailed, "key-"+name)
		require.NoError(t, err)
		return rec
	}
	require.Equal(t, ResolutionPending, request("c").State)
	r = directPass(t, w, ref)
	require.Equal(t, ResolutionPending, request("b").State)
	require.Equal(t, ResolutionPending, request("a").State)
	// The old snapshot cannot apply c while a and b are pending.
	r.data.beginDeltaCapture()
	e = w.reconcileDurable(r.data, r.ledger, nil)
	r.data.endDeltaCapture()
	require.ErrorIs(t, e, errResolutionsChanged)
	st, e := r.finishPass(r.runPass())
	require.Error(t, e)
	require.True(t, st.Terminal && st.Indeterminate, "%v", e)
	require.Equal(t, directFailure, st.Outcome)
	a, brec, c := request("a"), request("b"), request("c")
	require.Equal(t, ResolutionApplied, a.State)
	require.Equal(t, ResolutionApplied, brec.State)
	require.Less(t, a.AppliedSequence, brec.AppliedSequence)
	require.Equal(t, ResolutionSuperseded, c.State)
}

func TestPreparedRetry_DefinitionChange(t *testing.T) {
	for _, tc := range []struct{ from, to string }{{"plain", "v1"}, {"v1", "v2"}, {"v1", "plain"}} {
		t.Run(tc.from+"-to-"+tc.to, func(t *testing.T) {
			ctx := t.Context()
			s := readySQLite(t)
			ref, err := s.PrepareDrive(ctx, preparedID)
			require.NoError(t, err)
			build := func(version string) *Workflow {
				b := readyBuilder().WithWorkflowID(preparedID)
				n := b.AddNode("a").WithAction(readyNoop())
				if version != "plain" {
					p := ddPolicy(2)
					p.PolicyVersion = version
					n.WithDurableRetry(p)
				}
				b.AddWaitForSignal("sig", "go")
				return readyWF(t, b, s)
			}
			before, err := build(tc.from).ExecuteDrive(ctx, ref)
			require.ErrorIs(t, err, ErrSuspended)
			_, err = build(tc.to).ExecuteDrive(ctx, ref)
			require.ErrorIs(t, err, ErrDefinitionChanged)
			after, err := s.DriveStatus(ctx, ref)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// An interrupted reservation has no resolution request. Only the stop
// comparison can reject a now-obsolete plan to defer it after a crash.
func TestPreparedRetry_StopDuringRecovery(t *testing.T) {
	ctx := t.Context()
	s, peer, ref := directPeers(t)
	w := wWithStore(t, s, ddPolicy(2), func(context.Context, *WorkflowData) error { panic("must not invoke") })
	r := directPass(t, w, ref)
	_, err := retryReserve(r)
	require.NoError(t, err)
	r.close()
	r = directPass(t, w, ref)
	_, err = peer.requestCancel(ctx, ref, 1)
	require.NoError(t, err)
	r.data.beginDeltaCapture()
	err = w.reconcileDurable(r.data, r.ledger, nil)
	r.data.endDeltaCapture()
	require.ErrorIs(t, err, errResolutionsChanged)
	retryEvents(t, s, AttemptStarted)
	st, err := r.finishPass(r.runPass())
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, st.Drained && st.Indeterminate)
	retryEvents(t, s, AttemptStarted, AttemptInterrupted)
}

func TestPreparedRetry_LossBeforeResult(t *testing.T) {
	s := readySQLite(t)
	var r *directRun
	w, ref := retryFixture(t, s, preparedID, ddPolicy(1), func(context.Context, *WorkflowData) error {
		// Isolate the loss latch from context cancellation. The action
		// succeeds but the coordinator must discard it before merge.
		r.lose(ErrFencedOut)
		return nil
	})
	r = directPass(t, w, ref.ref)
	require.ErrorIs(t, r.runForward(), ErrFencedOut)
	status, _ := r.data.GetNodeStatus("a")
	require.Equal(t, Pending, status)
	retryEvents(t, s, AttemptStarted)
}

func TestPreparedRetry_OpenAtExit(t *testing.T) {
	s := readySQLite(t)
	w, ref := retryFixture(t, s, preparedID, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil })
	r := directPass(t, w, ref.ref)
	_, err := retryReserve(r)
	require.NoError(t, err)
	// Simulate a coordinator incorrectly attesting shutdown before join.
	// An interrupted exit has no terminal retirement to catch this.
	r.result = readyShutdown
	_, err = r.finalize()
	require.ErrorIs(t, err, ErrCorruptData)
	require.NoError(t, r.verifyGrant(t.Context(), s.db))
	retryEvents(t, s, AttemptStarted)
}

func TestPreparedRetry_AdmissionSnapshot(t *testing.T) {
	ctx := t.Context()
	s := mkFaultStore(t)
	w, ref := retryFixture(t, s, preparedID, ddPolicy(2), func(context.Context, *WorkflowData) error { return nil })
	r := directPass(t, w, ref.ref)
	a, err := retryReserve(r)
	require.NoError(t, err)
	for _, p := range []*faultPlan{
		{kind: "query", sqlSubstr: "FROM direct_drives d", err: errors.New("SQLITE_BUSY: database is locked")},
		{kind: "query", sqlSubstr: "FROM node_attempts", err: errFaultInjected},
	} {
		disarm := armFault(p)
		err = r.admitAttempt(ctx, "a", a.number)
		disarm()
		require.True(t, p.fired)
		require.NoError(t, err)
	}
	// The receipt and grant remain valid, but the worker carries the
	// wrong attempt number for this open reservation.
	err = r.admitAttempt(ctx, "a", a.number+1)
	require.ErrorIs(t, err, ErrCorruptData)
	require.ErrorIs(t, r.check(), ErrFencedOut)
	retryEvents(t, s, AttemptStarted)
}

func TestPreparedRetry_AdmissionRetrySeesCancel(t *testing.T) {
	ctx := t.Context()
	s := mkFaultStore(t)
	peer := directTestStore(t, s.path)
	w, ref := retryFixture(t, s, preparedID, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil })
	r := directPass(t, w, ref.ref)
	a, err := retryReserve(r)
	require.NoError(t, err)
	var cancelErr error
	p := &faultPlan{kind: "query", sqlSubstr: "FROM node_attempts", beforeQuery: func() error {
		_, cancelErr = peer.RequestCancel(ctx, ref, 1)
		return errFaultInjected
	}}
	disarm := armFault(p)
	err = r.admitAttempt(ctx, "a", a.number)
	disarm()
	require.True(t, p.fired)
	require.NoError(t, cancelErr)
	require.ErrorIs(t, err, errAdmissionCancelled)
	require.NoError(t, r.check())
}

func TestPreparedRetry_AdmissionGap(t *testing.T) {
	ctx := t.Context()
	s := readySQLite(t)
	w, ref := retryFixture(t, s, preparedID, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil })
	r := directPass(t, w, ref.ref)
	a, err := retryReserve(r)
	require.NoError(t, err)
	require.NoError(t, r.admitAttempt(ctx, "a", a.number))
	// Leave just the inner ledger anchor ahead of the committed revision.
	// The receipt, nonce, outer writer and exact reservation still match.
	_, err = s.db.Exec("DROP TRIGGER trg_direct_workflows_id_UPDATE; DROP TRIGGER trg_direct_journal_revs_workflow_id_UPDATE; DROP TRIGGER trg_direct_journal_revs_workflow_id_INSERT; UPDATE workflows SET attempt_rev=attempt_rev+1")
	require.NoError(t, err)
	require.ErrorIs(t, r.admitAttempt(ctx, "a", a.number), ErrFencedOut)
	require.ErrorIs(t, r.check(), ErrFencedOut)
}

func TestPreparedRetry_ResolutionReasons(t *testing.T) {
	ctx := t.Context()
	s := readySQLite(t)
	w, ref := retryFixture(t, s, preparedID, ddPolicy(1), func(context.Context, *WorkflowData) error { return errors.New("stop") })
	check := func(node string, n uint32, reason string) {
		t.Helper()
		_, err := s.RequestDriveAttemptResolution(ctx, ref, node, n, ResolveFailed, "key")
		require.ErrorIs(t, err, ErrValidation)
		require.ErrorContains(t, err, reason)
	}
	check("", 1, "node name")
	check("a", 0, "attempt 0")
	r := directPass(t, w, ref.ref)
	require.Error(t, r.runPass())
	check("a", 1, "stopping")
	st, err := r.finalize()
	require.NoError(t, err)
	require.True(t, st.Terminal)
	check("a", 1, "settled")
}
