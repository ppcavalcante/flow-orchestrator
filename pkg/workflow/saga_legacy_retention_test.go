//go:build unix

package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// M26 R5 × R7a: a run that owes saga debt is not final, so no terminal proof is published for it.

// SQL guard: recordMember refuses a candidate whose journal carries debt, whatever the Go outcome says.
func TestRetention_SagaDebtBlocksProofSQL(t *testing.T) {
	ctx := t.Context()
	s, prefix := retainedTestStore(t, WithMultiProcess())
	id := prefix + "owed"
	w := retentionWorkflow(t, s, id).WithMultiProcessLocker("worker")
	require.NoError(t, w.Execute(ctx))
	require.Positive(t, retainedSequence(t, s, id))
	// Set the debt first: the write invalidates the old proof and moves the journal revision the pin then reads, so
	// only the saga_debt predicate stands between this candidate and publication.
	_, err := s.db.Exec("UPDATE workflows SET saga_debt=? WHERE id=?", sagaDebtChild, id)
	require.NoError(t, err)
	require.Zero(t, retainedSequence(t, s, id))
	pin, err := s.pinFamily(ctx, id, 0)
	require.NoError(t, err)
	pin.outcome = "success"
	require.NoError(t, pin.finish(ctx, func() {}))
	require.Zero(t, retainedSequence(t, s, id), "a journal with saga debt is not final")
}

// Go guard + end to end: a parent whose own rollback completed while its inline child still owes one publishes no
// proof (the "rollback" outcome is withheld), and keeps the child's debt.
func TestRetention_SagaDebtBlocksProof(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "retained.db")
	_, err := enableRetention(t.Context(), path, retentionPolicy{})
	require.NoError(t, err)
	drv := new(beginFailDriver)
	name := fmt.Sprintf("legacyret%p", drv)
	sql.Register(name, drv)
	s := directTestStore(t, path, withSQLiteDriverName(name))

	compRan := make(chan struct{})
	child, undos, _ := legacySagaReg(t, false, nil, func() { drv.failBegins.Store(2); close(compRan) })
	entry, ok := child.lookup("saga")
	require.True(t, ok)
	sub, err := entry.build(nil)
	require.NoError(t, err)
	id := "test-parent"
	b := NewWorkflowBuilder().WithStore(s).WithWorkflowID(id)
	b.AddNode("a").WithAction(benchNoopAction()).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
	b.AddSubWorkflow("sub", sub).DependsOn("a")
	b.AddNode("c").WithActionFunc(func(context.Context, *WorkflowData) error {
		<-compRan
		return errors.New("halt")
	}).DependsOn("a")
	w, err := FromBuilder(b)
	require.NoError(t, err)

	err = w.Execute(ctx)
	require.Error(t, err)
	require.True(t, rollbackUnsettled(err), "%v", err)
	require.EqualValues(t, 1, undos.Load())
	d, err := s.Load(id)
	require.NoError(t, err)
	st, _ := d.GetNodeStatus("a")
	require.Equal(t, Compensated, st, "the parent's own rollback finished")
	requireDebt(t, s, id, true)
	require.Zero(t, retainedSequence(t, s, id), "owed: no proof")
	var n int
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM member_terminals WHERE id=?", id).Scan(&n))
	require.Zero(t, n)

	require.Error(t, w.Execute(ctx), "the next drive discharges the child and settles the rollback")
	require.EqualValues(t, 2, undos.Load())
	requireDebt(t, s, id, false)
	require.Positive(t, retainedSequence(t, s, id), "a discharged rollback is final")
}
