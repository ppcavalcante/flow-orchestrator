package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- M26 R6: claimed id and durable disposition from RunNext ---

// r6Case builds one dispatch scenario on a fresh queue store: it registers type "job" (and enqueues "wf" unless
// noItem) and returns the maxAttempts budget to dispatch with.
type r6Case struct {
	name     string
	setup    func(t *testing.T, s *SQLiteStore, reg *Registry)
	max      int
	want     Disposition
	executed bool
	wantErr  bool // the drive's own error (non-nil for every failure path)
	terminal string
}

func okJob() DAGFactory {
	return func() (*DAG, error) {
		d := newDAGForTest("job")
		return d, d.addNode(newNode("n", ActionFunc(func(context.Context, *WorkflowData) error { return nil })))
	}
}

func builtJob(t *testing.T, build func(b *WorkflowBuilder)) DAGFactory {
	return func() (*DAG, error) {
		b := NewWorkflowBuilder()
		build(b)
		return b.Build()
	}
}

func r6Cases() []r6Case {
	enqueue := func(t *testing.T, s *SQLiteStore) {
		_, err := s.Enqueue("wf", "job", nil)
		require.NoError(t, err)
	}
	return []r6Case{
		{name: "success", want: DispositionDone, executed: true, terminal: wqDone,
			setup: func(t *testing.T, s *SQLiteStore, reg *Registry) {
				require.NoError(t, reg.Register("job", okJob()))
				enqueue(t, s)
			}},
		{name: "pre-drive cancellation", want: DispositionCancelled, terminal: wqCancelled,
			setup: func(t *testing.T, s *SQLiteStore, reg *Registry) {
				require.NoError(t, reg.Register("job", okJob()))
				enqueue(t, s)
				// The cancel lands between the claim and the drive: set by the claim's own transaction.
				_, err := s.db.Exec(`CREATE TRIGGER r6_cancel AFTER UPDATE OF attempts ON work_queue
					BEGIN UPDATE work_queue SET cancel_requested = 1 WHERE workflow_id = NEW.workflow_id; END`)
				require.NoError(t, err)
			}},
		{name: "factory failure", want: DispositionFailed, wantErr: true, terminal: wqFailed,
			setup: func(t *testing.T, s *SQLiteStore, reg *Registry) {
				require.NoError(t, reg.Register("job", func() (*DAG, error) { return nil, errors.New("no graph") }))
				enqueue(t, s)
			}},
		{name: "seed failure", want: DispositionFailed, wantErr: true, terminal: wqFailed,
			setup: func(t *testing.T, s *SQLiteStore, reg *Registry) {
				require.NoError(t, reg.Register("job", okJob()))
				_, err := s.Enqueue("wf", "job", []byte(`{"k":"v"}`))
				require.NoError(t, err)
				_, err = s.db.Exec(`CREATE TRIGGER r6_seed BEFORE INSERT ON data_kv WHEN NEW.key='k'
					BEGIN SELECT RAISE(ABORT, 'seed refused'); END`)
				require.NoError(t, err)
			}},
		{name: "park", want: DispositionParked, executed: true, terminal: wqClaimed,
			setup: func(t *testing.T, s *SQLiteStore, reg *Registry) {
				require.NoError(t, reg.Register("job", builtJob(t, func(b *WorkflowBuilder) { b.AddWaitForSignal("wait", "go") })))
				enqueue(t, s)
			}},
		{name: "requeue", want: DispositionRequeued, executed: true, wantErr: true, terminal: wqPending, max: 3,
			setup: func(t *testing.T, s *SQLiteStore, reg *Registry) {
				require.NoError(t, reg.Register("job", okJob()))
				enqueue(t, s)
				failCheckpoints(t, s)
			}},
		{name: "budget exhausted", want: DispositionFailed, executed: true, wantErr: true, terminal: wqFailed, max: 1,
			setup: func(t *testing.T, s *SQLiteStore, reg *Registry) {
				require.NoError(t, reg.Register("job", okJob()))
				enqueue(t, s)
				failCheckpoints(t, s)
			}},
		{name: "poison", want: DispositionFailed, executed: true, wantErr: true, terminal: wqFailed,
			setup: func(t *testing.T, s *SQLiteStore, reg *Registry) {
				require.NoError(t, reg.Register("job", builtJob(t, func(b *WorkflowBuilder) {
					b.AddStartNode("n").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("poison") }))
				})))
				enqueue(t, s)
			}},
		{name: "compensation failure", want: DispositionFailed, executed: true, wantErr: true, terminal: wqFailed,
			setup: func(t *testing.T, s *SQLiteStore, reg *Registry) {
				require.NoError(t, reg.Register("job", builtJob(t, func(b *WorkflowBuilder) {
					b.AddStartNode("a").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return nil })).
						WithCompensation(ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("undo failed") }))
					b.AddNode("b").DependsOn("a").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return errors.New("b fails") }))
				})))
				enqueue(t, s)
			}},
	}
}

// failCheckpoints makes every node checkpoint fail with a bare store error (retryable infrastructure).
func failCheckpoints(t *testing.T, s *SQLiteStore) {
	t.Helper()
	_, err := s.db.Exec(`CREATE TRIGGER r6_ckpt BEFORE INSERT ON nodes BEGIN SELECT RAISE(ABORT, 'checkpoint refused'); END`)
	require.NoError(t, err)
}

func r6Dispatch(t *testing.T, s *SQLiteStore, reg *Registry, owner string, maxAttempts int) (DispatchResult, error) {
	t.Helper()
	if maxAttempts == 0 {
		return RunNextResult(context.Background(), s, reg, owner)
	}
	return dispatch(context.Background(), s, reg, owner, "", "", maxAttempts)
}

// assertReceipt: the durable receipt of res's claim reads back as res (DispatchOutcome and DispatchHistory).
func assertReceipt(t *testing.T, s *SQLiteStore, owner string, res DispatchResult) {
	t.Helper()
	got, err := s.DispatchOutcome(context.Background(), res.WorkflowID, res.ClaimSequence)
	require.NoError(t, err)
	assert.Equal(t, res, got, "the receipt records what the dispatch reported")
	hist, err := s.DispatchHistory(context.Background(), owner, res.ClaimSequence-1, 1)
	require.NoError(t, err)
	require.Len(t, hist, 1)
	assert.Equal(t, res, hist[0])
}

func TestRunNextResult_EveryDisposition(t *testing.T) {
	for _, tc := range r6Cases() {
		t.Run(tc.name, func(t *testing.T) {
			s := mkDispatchStore(t)
			reg := NewRegistry()
			tc.setup(t, s, reg)
			res, err := r6Dispatch(t, s, reg, "W", tc.max)
			assert.Equal(t, tc.wantErr, err != nil, "drive error: %v", err)
			assert.NotErrorIs(t, err, ErrDispositionUnknown)
			assert.Equal(t, DispatchResult{WorkflowID: "wf", Type: "job", Claimed: true, Executed: tc.executed,
				Disposition: tc.want, ClaimSequence: res.ClaimSequence}, res)
			assert.Positive(t, res.ClaimSequence)
			assert.Equal(t, tc.terminal, wqState(t, s, "wf"))
			assertReceipt(t, s, "W", res)
		})
	}
}

func TestRunNextResult_GracefulHandoffIsLeftClaimed(t *testing.T) {
	s := mkDispatchStore(t)
	reg := NewRegistry()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, reg.Register("job", builtJob(t, func(b *WorkflowBuilder) {
		b.AddStartNode("a").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { cancel(); return nil }))
		b.AddNode("b").DependsOn("a").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return nil }))
	})))
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	res, err := RunNextResult(ctx, s, reg, "W")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, DispositionLeftClaimed, res.Disposition)
	assert.True(t, res.Executed)
	assert.Equal(t, wqClaimed, wqState(t, s, "wf"), "no terminal write")
	assertReceipt(t, s, "W", res)
}

func TestRunNextResult_NoWorkAndClaimError(t *testing.T) {
	s := mkDispatchStore(t)
	res, err := RunNextResult(context.Background(), s, NewRegistry(), "W")
	require.NoError(t, err)
	assert.Equal(t, DispatchResult{Disposition: DispositionNoWork}, res, "empty registry")

	reg := NewRegistry()
	require.NoError(t, reg.Register("job", okJob()))
	res, err = RunNextResult(context.Background(), s, reg, "W")
	require.NoError(t, err)
	assert.Equal(t, DispatchResult{Disposition: DispositionNoWork}, res, "no eligible item")

	_, err = s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	_, err = s.db.Exec(`CREATE TRIGGER r6_claim BEFORE UPDATE OF attempts ON work_queue BEGIN SELECT RAISE(ABORT, 'claim refused'); END`)
	require.NoError(t, err)
	res, err = RunNextResult(context.Background(), s, reg, "W")
	require.Error(t, err, "a claim error is an error, never an empty poll")
	assert.False(t, res.Claimed)
	assert.NotEqual(t, DispositionNoWork, res.Disposition)
}

// A failed settlement write is reported unknown (nothing recorded; the receipt stays open), and a lost
// acknowledgement is reported unknown although the settlement committed — DispatchOutcome then reconciles it.
// Both preserve the settlement cause and the drive's own error.
func TestRunNextResult_UnconfirmedSettlementIsUnknown(t *testing.T) {
	injected := errors.New("injected settlement fault")
	for _, stage := range []string{"commit", "ack"} {
		for _, tc := range r6Cases() {
			t.Run(stage+"/"+tc.name, func(t *testing.T) {
				s := mkDispatchStore(t)
				reg := NewRegistry()
				tc.setup(t, s, reg)
				s.settleFaultForTest = func(st string) error {
					if st == stage {
						return injected
					}
					return nil
				}
				res, err := r6Dispatch(t, s, reg, "W", tc.max)
				require.ErrorIs(t, err, ErrDispositionUnknown)
				require.ErrorIs(t, err, injected, "the settlement cause is preserved")
				var due *DispositionUnknownError
				require.ErrorAs(t, err, &due)
				assert.Equal(t, tc.wantErr, due.ExecErr != nil, "the drive's own error is preserved: %v", due.ExecErr)
				assert.Equal(t, DispositionUnknown, res.Disposition)
				assert.Equal(t, "wf", res.WorkflowID, "the claimed id is known")
				assert.Equal(t, res.ClaimSequence, due.ClaimSequence)

				s.settleFaultForTest = nil
				got, err := s.DispatchOutcome(context.Background(), "wf", res.ClaimSequence)
				require.NoError(t, err)
				if stage == "commit" {
					assert.Equal(t, DispositionUnknown, got.Disposition, "nothing was recorded")
					assert.Equal(t, wqClaimed, wqState(t, s, "wf"), "the row stays claimed for a successor")
				} else {
					assert.Equal(t, tc.want, got.Disposition, "the lost reply reconciles to what committed")
					assert.Equal(t, tc.terminal, wqState(t, s, "wf"))
				}
			})
		}
	}
}

// A stale owner racing a successor: the successor's success is its own; the stale owner reports superseded. (The
// successor completes the item inside A's action without driving it: Execute serializes drives of one id within a
// process.)
func TestRunNextResult_StaleOwnerCannotReportTheSuccessorsSuccess(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	a, b := h[0], h[1]
	var bSeq uint64
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", builtJob(t, func(bld *WorkflowBuilder) {
		bld.AddStartNode("n").WithAction(ActionFunc(func(context.Context, *WorkflowData) error {
			clk.Advance(6 * time.Second) // A stalls past its lease; B reclaims and completes the item
			item, err := b.ClaimNext("B", "job")
			require.NoError(t, err)
			bSeq = item.claimSeq
			done, err := b.MarkDone("wf")
			require.NoError(t, err)
			require.True(t, done)
			return nil
		}))
	})))
	_, err := a.Enqueue("wf", "job", nil)
	require.NoError(t, err)

	aRes, aErr := RunNextResult(context.Background(), a, reg, "A")
	assert.Equal(t, DispositionSuperseded, aRes.Disposition, "the stale owner did not complete it: %v", aErr)
	assert.ErrorIs(t, aErr, ErrFencedOut)
	assert.NotErrorIs(t, aErr, ErrDispositionUnknown)
	assertReceipt(t, a, "A", aRes)
	bGot, err := b.DispatchOutcome(context.Background(), "wf", bSeq)
	require.NoError(t, err)
	assert.Equal(t, DispositionDone, bGot.Disposition, "the successor's receipt holds its own success")
	assert.Greater(t, bSeq, aRes.ClaimSequence)
	assert.Equal(t, wqDone, wqState(t, a, "wf"))
}

// A stale owner settling after the successor already completed the item matches no row and reports superseded —
// never the successor's done — whichever settlement it attempts.
func TestSettleClaim_AfterTheSuccessorCompletedIsSuperseded(t *testing.T) {
	for _, want := range []Disposition{DispositionDone, DispositionFailed, DispositionCancelled, DispositionRequeued,
		DispositionParked, DispositionLeftClaimed} {
		t.Run(want.String(), func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1000, 0))
			h := openSharedLeaseStores(t, 2, clk)
			a, b := h[0], h[1]
			_, err := a.Enqueue("wf", "job", nil)
			require.NoError(t, err)
			itA, err := a.ClaimNext("A", "job")
			require.NoError(t, err)
			clk.Advance(6 * time.Second)
			itB, err := b.ClaimNext("B", "job")
			require.NoError(t, err)
			_, err = b.MarkDone("wf")
			require.NoError(t, err)

			got, err := a.settleClaim("wf", claimRef{token: itA.Token, seq: itA.claimSeq}, want, 5, true)
			require.NoError(t, err)
			assert.Equal(t, DispositionSuperseded, got)
			ra, err := a.DispatchOutcome(context.Background(), "wf", itA.claimSeq)
			require.NoError(t, err)
			assert.Equal(t, DispositionSuperseded, ra.Disposition)
			rb, err := a.DispatchOutcome(context.Background(), "wf", itB.claimSeq)
			require.NoError(t, err)
			assert.Equal(t, DispositionDone, rb.Disposition)
		})
	}
}

// While the successor still holds the claim, the stale owner's settlement is fenced: superseded, nothing written,
// the row stays claimed under the successor with its receipt open.
func TestSettleClaim_WhileTheSuccessorHoldsIsFenced(t *testing.T) {
	for _, want := range []Disposition{DispositionDone, DispositionFailed, DispositionCancelled, DispositionRequeued,
		DispositionParked, DispositionLeftClaimed} {
		t.Run(want.String(), func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1000, 0))
			h := openSharedLeaseStores(t, 2, clk)
			a, b := h[0], h[1]
			_, err := a.Enqueue("wf", "job", nil)
			require.NoError(t, err)
			itA, err := a.ClaimNext("A", "job")
			require.NoError(t, err)
			clk.Advance(6 * time.Second)
			itB, err := b.ClaimNext("B", "job")
			require.NoError(t, err)
			var parkedBefore any
			require.NoError(t, a.db.QueryRow(`SELECT parked FROM work_queue WHERE workflow_id='wf'`).Scan(&parkedBefore))

			got, err := a.settleClaim("wf", claimRef{token: itA.Token, seq: itA.claimSeq}, want, 5, true)
			require.NoError(t, err)
			assert.Equal(t, DispositionSuperseded, got)
			assert.Equal(t, wqClaimed, wqState(t, a, "wf"))
			var parkedAfter any
			require.NoError(t, a.db.QueryRow(`SELECT parked FROM work_queue WHERE workflow_id='wf'`).Scan(&parkedAfter))
			assert.Equal(t, parkedBefore, parkedAfter, "not parked by the stale owner")
			rb, err := b.DispatchOutcome(context.Background(), "wf", itB.claimSeq)
			require.NoError(t, err)
			assert.Equal(t, DispositionUnknown, rb.Disposition, "the successor's claim is still open")
		})
	}
}

// A claim of any binary opens a receipt (by trigger), and a newer claim marks an older open one superseded — so a
// later completion cannot hide an earlier claim.
func TestDispatchReceipts_EveryClaimIsRecorded(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkDispatchStore(t, withSQLiteClock(clk), withSQLiteLeaseTTL(5*time.Second))
	_, err := s.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	first, err := s.ClaimNext("A")
	require.NoError(t, err)
	// An older binary's reclaim: raw lease and attempts writes, no receipt code of its own.
	_, err = s.db.Exec(`UPDATE leases SET owner_id='OLD', fencing_token=fencing_token+1 WHERE workflow_id='wf'`)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE work_queue SET attempts=attempts+1 WHERE workflow_id='wf'`)
	require.NoError(t, err)

	got, err := s.DispatchOutcome(context.Background(), "wf", first.claimSeq)
	require.NoError(t, err)
	assert.Equal(t, DispositionSuperseded, got.Disposition, "the token bump superseded A's open claim")
	old, err := s.DispatchHistory(context.Background(), "OLD", 0, 10)
	require.NoError(t, err)
	require.Len(t, old, 1, "the older binary's claim is in history")
	assert.Equal(t, DispositionUnknown, old[0].Disposition, "open")
	assert.Greater(t, old[0].ClaimSequence, first.claimSeq)
}

func TestDispatchHistory_ValidatesAndPages(t *testing.T) {
	s := mkDispatchStore(t)
	ctx := context.Background()
	_, err := s.DispatchHistory(ctx, "", 0, 1)
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.DispatchHistory(ctx, "W", 0, 0)
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.DispatchHistory(ctx, "W", 0, MaxDispatchHistory+1)
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.DispatchOutcome(ctx, "wf", 1)
	require.ErrorIs(t, err, ErrNotFound)

	reg := NewRegistry()
	require.NoError(t, reg.Register("job", okJob()))
	var seqs []uint64
	for _, id := range []string{"w1", "w2", "w3"} {
		_, err := s.Enqueue(id, "job", nil)
		require.NoError(t, err)
		res, err := RunNextResult(ctx, s, reg, "W")
		require.NoError(t, err)
		seqs = append(seqs, res.ClaimSequence)
	}
	page, err := s.DispatchHistory(ctx, "W", seqs[0], 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, "w2", page[0].WorkflowID, "after a sequence, oldest first")
	_, err = s.DispatchOutcome(ctx, "w1", seqs[1])
	require.ErrorIs(t, err, ErrNotFound, "a claim sequence belongs to its own workflow")
}

// The pool reports every dispatch through the same core.
func TestPool_ResultObserverSeesEveryDispatch(t *testing.T) {
	path := t.TempDir() + "/pool.db"
	seed, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err)
	_, err = seed.Enqueue("wf", "job", nil)
	require.NoError(t, err)
	require.NoError(t, seed.Close())
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", okJob()))
	got := make(chan DispatchResult, 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p, err := NewPool(func() (*SQLiteStore, error) { return NewSQLiteStore(path, WithMultiProcess()) }, reg, "P",
		WithPoolSize(1), WithPollInterval(5*time.Millisecond),
		WithResultObserver(func(_ int, res DispatchResult, _ error) {
			if res.Claimed {
				got <- res
				cancel()
			}
		}))
	require.NoError(t, err)
	require.NoError(t, p.Run(ctx))
	res := <-got
	assert.Equal(t, "wf", res.WorkflowID)
	assert.Equal(t, DispositionDone, res.Disposition)
}
