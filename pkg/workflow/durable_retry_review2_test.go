package workflow

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReviewR4aR2_LostRevision(t *testing.T) {
	for _, op := range []string{"write", "retire"} {
		t.Run(op, func(t *testing.T) {
			s, _ := ledgerStore(t)
			bindForTest(t, s, "wf", nodeA)
			_, err := s.db.Exec("DELETE FROM journal_revs WHERE workflow_id='wf'")
			require.NoError(t, err)
			if op == "write" {
				err = ledgerWrite(s, "wf", func(ctx context.Context, tx *sql.Tx) error { return insertEvent(ctx, tx, "wf", "a", 1, AttemptStarted) })
			} else {
				s.mu.Lock()
				err = s.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error { return retireAttemptRunTx(ctx, tx, "wf") })
				s.mu.Unlock()
			}
			require.ErrorIs(t, err, ErrCorruptData, "an active anchor must have a positive ordinary revision")
		})
	}
}

func TestReviewR4aR2_OwedBarrierWithoutWrites(t *testing.T) {
	s, path := ledgerStore(t, WithSQLiteDurability(SQLiteBatched(3)))
	_, err := s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	_, err = s.db.Exec("INSERT INTO durability_barrier(id,n) VALUES (1,1) ON CONFLICT(id) DO UPDATE SET n=n+1")
	require.NoError(t, err)
	before, err := os.Stat(path + "-wal")
	require.NoError(t, err)
	require.Positive(t, before.Size())
	s.mu.Lock()
	s.barrierOwed = true
	err = s.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		var n int
		return tx.QueryRow("SELECT n FROM durability_barrier WHERE id=1").Scan(&n)
	})
	owed := s.barrierOwed
	s.mu.Unlock()
	require.NoError(t, err)
	after, err := os.Stat(path + "-wal")
	require.NoError(t, err)
	require.True(t, owed || after.Size() != before.Size(), "read-only commit cleared debt with WAL size unchanged at %d", before.Size())
}

func TestReviewR4aR2_LeaseRefusal(t *testing.T) {
	s, _ := ledgerStore(t, WithMultiProcess())
	ctx := context.Background()
	_, err := s.Claim(ctx, "wf", "same")
	require.NoError(t, err)
	bindForTest(t, s, "wf", nodeA)
	b := NewWorkflowBuilder().WithWorkflowID("wf")
	b.AddNode("a").WithAction(readyNoop())
	d, err := b.Build()
	require.NoError(t, err)
	w := newWorkflowForTest(s)
	w.WorkflowID = "wf"
	w.dag = d
	err = w.WithMultiProcessLocker("same").Execute(ctx)
	require.ErrorIs(t, err, ErrAttemptRunBound)
	var owner string
	require.NoError(t, s.db.QueryRow("SELECT owner_id FROM leases WHERE workflow_id='wf'").Scan(&owner))
	require.Equal(t, "same", owner, "an incompatible drive released the existing claim")
}

func TestReviewR4aR2_EmptyWorkflow(t *testing.T) {
	s, _ := ledgerStore(t)
	require.ErrorIs(t, reviewBind(s, "", nodeA), ErrValidation, "an empty id cannot be discovered by AttemptRuns")
}

func TestReviewR4aR2_EmptyNode(t *testing.T) {
	b := readyBuilder()
	b.AddNode("").WithAction(readyNoop()).WithDurableRetry(goodRetryPolicy())
	_, err := b.Build()
	require.ErrorIs(t, err, ErrValidation, "an empty name is rejected by binding and cannot be queried by AttemptSummary")
}
