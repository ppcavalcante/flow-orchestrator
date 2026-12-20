package workflow

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func reviewBind(s *SQLiteStore, id string, policies ...attemptNodePolicy) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		return bindAttemptRunTx(ctx, tx, id, false, "digest", policies, nil, 42)
	})
}

func TestReviewR4a_SkippedBindWrites(t *testing.T) {
	for _, table := range []string{"node_attempts", "engine_features", "journal_revs"} {
		t.Run(table, func(t *testing.T) {
			s, _ := ledgerStore(t)
			_, err := s.db.Exec("CREATE TRIGGER skip BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(IGNORE); END")
			require.NoError(t, err)
			err = reviewBind(s, "wf", nodeA)
			require.Error(t, err, "a partial binding must roll back")
			var n int
			require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM attempt_runs").Scan(&n))
			require.Zero(t, n)
		})
	}
}

func TestReviewR4a_GapRequiresBothRows(t *testing.T) {
	for _, retired := range []bool{false, true} {
		name := "missing"
		if retired {
			name = "retired"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := ledgerStore(t)
			if retired {
				bindForTest(t, s, "wf", nodeA)
				s.mu.Lock()
				err := s.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error { return retireAttemptRunTx(ctx, tx, "wf") })
				s.mu.Unlock()
				require.NoError(t, err)
				require.NoError(t, s.Delete("wf"))
				_, err = s.db.Exec("UPDATE node_attempts SET used=1 WHERE workflow_id='wf'")
				if !isAttemptBoundErr(err) {
					t.Errorf("summary changed without gap: %v", err)
				}
			}
			_, err := s.db.Exec("INSERT INTO attempt_events(workflow_id,node_name,attempt,remaining,kind,at) VALUES ('wf','a',1,2,1,1)")
			require.ErrorContains(t, err, sqlAttemptBoundMsg)
		})
	}
}

func TestReviewR4a_QueuedChildBeforeEnqueue(t *testing.T) {
	q := newRCFix(t)
	reg := NewRegistry()
	require.NoError(t, reg.Register("child", func() (*DAG, error) { return durableBuilder(goodRetryPolicy()).Build() }))
	err := q.parentRun(reg)
	meta, e := q.a.readQueueChildMeta(q.childID)
	require.NoError(t, e)
	require.False(t, meta.exists, "refusal must precede child enqueue; got %v", err)
	require.ErrorIs(t, err, ErrValidation)
}

func TestReviewR4a_QueuedBeforeBinding(t *testing.T) {
	// M26 R4d-3: a top-level queued durable graph is bound to the queue and its attempt ledger at its first dispatch
	// (before R4d-3 it was refused before any bind).
	q := newRDFix(t)
	q.reg = NewRegistry()
	require.NoError(t, q.reg.Register("job", func() (*DAG, error) { return durableBuilder(goodRetryPolicy()).Build() }))
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	res, err := q.run(q.a, "owner")
	require.NoError(t, err)
	assert.Equal(t, DispositionDone, res.Disposition)
	var retry, queued, active int
	require.NoError(t, q.a.db.QueryRow(`SELECT r.retry, a.queued, a.active FROM ready_runs r
		JOIN attempt_runs a ON a.workflow_id = r.workflow_id WHERE r.workflow_id = 'rw'`).Scan(&retry, &queued, &active))
	assert.Equal(t, []int{1, 1, 0}, []int{retry, queued, active}, "bound as a queued durable run, retired when done")
}

func TestReviewR4a_DirectQueueCollision(t *testing.T) {
	q := newRDFix(t)
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	require.Error(t, reviewBind(q.a, "rw", nodeA), "a direct binding cannot take over an enqueued id")
}

func TestReviewR4a_LegacyDriveOfBoundID(t *testing.T) {
	for _, retired := range []bool{false, true} {
		name := "active"
		if retired {
			name = "retired"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := ledgerStore(t)
			bindForTest(t, s, "wf", nodeA)
			if retired {
				s.mu.Lock()
				err := s.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error { return retireAttemptRunTx(ctx, tx, "wf") })
				s.mu.Unlock()
				require.NoError(t, err)
				require.NoError(t, s.Delete("wf"))
			}
			var ran bool
			b := NewWorkflowBuilder().WithWorkflowID("wf")
			b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { ran = true; return nil })
			d, err := b.Build()
			require.NoError(t, err)
			w := newWorkflowForTest(s)
			w.WorkflowID = "wf"
			w.dag = d
			err = w.Execute(context.Background())
			require.False(t, ran, "action got through before the checkpoint refusal: %v", err)
			require.ErrorIs(t, err, ErrAttemptRunBound)
		})
	}
}

func TestReviewR4a_FullModeOnReplacement(t *testing.T) {
	for _, opt := range []SQLiteOption{WithSQLiteDurability(SQLiteStrict()), WithSQLiteDurability(SQLiteBatched(3))} {
		s, _ := ledgerStore(t, opt)
		s.db.SetMaxIdleConns(0)
		s.db.SetMaxIdleConns(1)
		var sync, fs int
		s.mu.Lock()
		err := s.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
			if err := tx.QueryRow("PRAGMA synchronous").Scan(&sync); err != nil {
				return err
			}
			return tx.QueryRow("PRAGMA fullfsync").Scan(&fs)
		})
		s.mu.Unlock()
		require.NoError(t, err)
		if sync != 2 || fs != 1 {
			t.Errorf("strict=%t observed synchronous=%d fullfsync=%d, want 2 and 1", s.dur.strict, sync, fs)
		}
	}
}

func TestReviewR4a_PruneThroughGap(t *testing.T) {
	s, _ := ledgerStore(t)
	ctx := context.Background()
	for _, id := range []string{"x", "y"} {
		bindForTest(t, s, id, nodeA)
		require.NoError(t, ledgerWrite(s, id, func(ctx context.Context, tx *sql.Tx) error { return insertEvent(ctx, tx, id, "a", 1, AttemptStarted) }))
	}
	pruneAttemptEventsForTest(t, s, "x", 2)
	for _, node := range []string{"", "a"} {
		page, err := s.AttemptEvents(ctx, "x", node, 1, 10)
		require.NoError(t, err)
		if page.Truncated {
			t.Errorf("node %q claims a removed x event after 1, but 2 belongs to y", node)
		}
	}
}

func TestReviewR4a_BadSummary(t *testing.T) {
	for _, row := range []string{"state=-255", "used=4", "max_attempts=1001", "state=2,used=1,reserved=0", "state=1,used=1,reserved=1"} {
		t.Run(row, func(t *testing.T) {
			s, _ := ledgerStore(t)
			bindForTest(t, s, "wf", nodeA)
			require.NoError(t, ledgerWrite(s, "wf", func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.Exec("UPDATE node_attempts SET " + row + " WHERE workflow_id='wf'")
				return err
			}))
			got, err := s.AttemptSummary(context.Background(), "wf", "a")
			require.ErrorIs(t, err, ErrCorruptData, "invalid summary accepted: %+v", got)
		})
	}
}

func TestReviewR4a_ReplaceRetired(t *testing.T) {
	s, _ := ledgerStore(t)
	bindForTest(t, s, "wf", nodeA)
	s.mu.Lock()
	err := s.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error { return retireAttemptRunTx(ctx, tx, "wf") })
	s.mu.Unlock()
	require.NoError(t, err)
	_, err = s.db.Exec("INSERT OR REPLACE INTO attempt_runs(workflow_id,generation,queued,digest,active,committed_rev,bound_at) SELECT workflow_id,2,queued,'different',1,committed_rev,1 FROM attempt_runs WHERE workflow_id='wf'")
	require.ErrorContains(t, err, sqlAttemptBoundMsg)
}

func TestReviewR4a_EnqueueOverBinding(t *testing.T) {
	q := newRDFix(t)
	bindForTest(t, q.a, "rw", nodeA)
	queued, err := q.a.Enqueue("rw", "job", nil)
	require.False(t, queued)
	require.ErrorIs(t, err, ErrAttemptRunBound)
}

func TestReviewR4a_BadEvent(t *testing.T) {
	for _, row := range []string{"0,1,1,0", "1,2,6,0", "1,1,1,1", "1,1001,1,0"} {
		t.Run(row, func(t *testing.T) {
			s, _ := ledgerStore(t)
			bindForTest(t, s, "wf", nodeA)
			require.NoError(t, ledgerWrite(s, "wf", func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.Exec("INSERT INTO attempt_events(workflow_id,node_name,attempt,remaining,kind,reason,at) VALUES ('wf','a'," + row + ",1)")
				return err
			}))
			got, err := s.AttemptEvents(context.Background(), "wf", "a", 0, 10)
			require.ErrorIs(t, err, ErrCorruptData, "invalid event accepted: %+v", got)
		})
	}
}

func TestReviewR4a_ExistingProgress(t *testing.T) {
	s, _ := ledgerStore(t)
	data := NewWorkflowData("wf")
	data.SetNodeStatus("a", Completed)
	require.NoError(t, s.Save(data))
	require.Error(t, reviewBind(s, "wf", nodeA), "Never cannot be created beside a completed journal")
}

func TestReviewR4a_BindingPrecedesAdmission(t *testing.T) {
	s, _ := ledgerStore(t)
	bindForTest(t, s, "wf", nodeA)
	b := NewWorkflowBuilder().WithWorkflowID("wf")
	b.AddNode("a").WithAction(readyNoop())
	d, err := b.Build()
	require.NoError(t, err)
	w := newWorkflowForTest(s)
	w.WorkflowID = "wf"
	w.dag = d
	err = w.DeliverAndResume(context.Background(), Signal{ID: "sig", Name: "go"})
	var n int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM signals WHERE workflow_id='wf'").Scan(&n))
	require.Zero(t, n, "combined delivery already mutated a bound run before reporting %v", err)
	require.ErrorIs(t, err, ErrAttemptRunBound)
}

// Compensation retries alone run from the queue with no attempt ledger (R4b-3a; R4a refused them).
func TestReviewR4a_QueuedCompensationOnlyBeforeBinding(t *testing.T) {
	q := newRDFix(t)
	q.reg = NewRegistry()
	require.NoError(t, q.reg.Register("job", func() (*DAG, error) {
		b := readyBuilder()
		b.AddNode("a").WithAction(readyNoop()).WithCompensation(readyNoop()).WithCompensationRetries(1)
		return b.Build()
	}))
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	res, err := q.run(q.a, "owner")
	require.NoError(t, err)
	require.Equal(t, DispositionDone, res.Disposition)
	var n int
	require.NoError(t, q.a.db.QueryRow("SELECT COUNT(*) FROM attempt_runs WHERE workflow_id='rw'").Scan(&n))
	require.Zero(t, n, "no attempt ledger")
}

// A failed restore after a committed ledger write reports the commit distinctly; the store stays usable.
func TestReviewR4a_RestoreFailureAfterCommit(t *testing.T) {
	s, _ := ledgerStore(t, WithSQLiteDurability(SQLiteBatched(3)))
	bindForTest(t, s, "wf", nodeA)
	fullTxRestoreHook = func(context.Context, *sql.Conn) error { return errors.New("restore refused") }
	err := ledgerWrite(s, "wf", func(ctx context.Context, tx *sql.Tx) error {
		return insertEvent(ctx, tx, "wf", "a", 1, AttemptStarted)
	})
	fullTxRestoreHook = nil
	require.ErrorIs(t, err, errFullTxCleanup)
	page, perr := s.AttemptEvents(context.Background(), "wf", "a", 0, 10)
	require.NoError(t, perr)
	require.Len(t, page.Events, 1, "the write committed")
	require.NoError(t, ledgerWrite(s, "wf", func(context.Context, *sql.Tx) error { return nil }), "the next ledger write sets FULL again")
	other := NewWorkflowData("other")
	other.Set("k", 1)
	require.NoError(t, s.Save(other), "an ordinary save still works")
	var mode int
	require.NoError(t, s.db.QueryRow(`PRAGMA synchronous`).Scan(&mode))
	require.Equal(t, 1, mode, "NORMAL again after the successful restore")
}

// A failed callback or commit rolls back and is not reported as a cleanup failure.
func TestReviewR4a_FailedCallbackIsNotACommit(t *testing.T) {
	s, _ := ledgerStore(t, WithSQLiteDurability(SQLiteBatched(3)))
	bindForTest(t, s, "wf", nodeA)
	fullTxRestoreHook = func(context.Context, *sql.Conn) error { return errors.New("restore refused") }
	defer func() { fullTxRestoreHook = nil }()
	boom := errors.New("boom")
	err := ledgerWrite(s, "wf", func(context.Context, *sql.Tx) error { return boom })
	require.ErrorIs(t, err, boom)
	require.NotErrorIs(t, err, errFullTxCleanup)
}

// A durable drive refusal precedes the signal delivery of DeliverAndResume and any timer read of Tick.
func TestReviewR4a_TickOfBoundID(t *testing.T) {
	s, _ := ledgerStore(t)
	bindForTest(t, s, "wf", nodeA)
	b := NewWorkflowBuilder().WithWorkflowID("wf")
	b.AddNode("a").WithAction(readyNoop())
	d, err := b.Build()
	require.NoError(t, err)
	w := newWorkflowForTest(s)
	w.WorkflowID = "wf"
	w.dag = d
	_, err = w.Tick(context.Background(), time.Now())
	require.ErrorIs(t, err, ErrAttemptRunBound)
	require.NoError(t, w.DeliverSignal(Signal{ID: "p", Name: "go"}), "the separate producer API still delivers")
}
