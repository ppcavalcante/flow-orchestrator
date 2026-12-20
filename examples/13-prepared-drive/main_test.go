package main

import (
	"path/filepath"
	"testing"

	"github.com/ppcavalcante/flow-orchestrator/pkg/workflow"
	"github.com/stretchr/testify/require"
)

func TestParkedOrderDrains(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "orders.db")
	s, err := workflow.NewSQLiteStore(path)
	require.NoError(t, err)
	done, err := cancelOrder(ctx, s)
	require.NoError(t, s.Close())
	require.NoError(t, err)

	reopened, err := workflow.NewSQLiteStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	ref, err := reopened.PrepareDrive(ctx, orderID)
	require.NoError(t, err)
	got, err := reopened.DriveStatus(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, done, got)
	require.Equal(t, workflow.DriveStatus{Ref: ref, Epoch: 2, DrainedEpoch: 2, Reason: 42,
		CancelRequested: true, Drained: true, Terminal: true, Outcome: workflow.DriveCancelled}, got)
}
