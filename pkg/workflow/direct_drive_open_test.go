package workflow_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/ppcavalcante/flow-orchestrator/pkg/workflow"
	"github.com/stretchr/testify/require"
)

// A worker that opens its handle while the fleet is claiming must not queue
// for the write lock: once the schema is installed an open only reads. Before
// the deferred-first install, this open waited out busy_timeout and failed with
// SQLITE_BUSY, and examples/09's eight-worker fleet failed most runs.
func TestDirectSchema_OpenDoesNotQueueBehindAWriter(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		t.Run(fmt.Sprint("prepared=", prepared), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "open.db")
			s := driveStore(t, path, workflow.WithMultiProcess())
			if prepared { // the direct-drive guards are installed too
				_, err := s.PrepareDrive(ctx, driveID)
				require.NoError(t, err)
			}
			holder, err := sql.Open("sqlite", path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = holder.Close() }) //nolint:errcheck // cleanup
			c, err := holder.Conn(ctx)
			require.NoError(t, err)
			_, err = c.ExecContext(ctx, "BEGIN IMMEDIATE")
			require.NoError(t, err)
			t.Cleanup(func() {
				_, _ = c.ExecContext(context.Background(), "ROLLBACK") //nolint:errcheck // release the lock
				_ = c.Close()                                          //nolint:errcheck // cleanup
			})

			// NoError is what catches a regression: the holder never releases, so an
			// open that queued fails with SQLITE_BUSY. The bound only documents speed.
			start := time.Now()
			peer, err := workflow.NewSQLiteStore(path, workflow.WithMultiProcess())
			require.NoError(t, err, "an open of an installed schema must not need the write lock")
			require.Less(t, time.Since(start), 2*time.Second, "the open queued for the write lock")
			require.NoError(t, peer.Close())
		})
	}
}

// An open that must create something (here a dropped guard, as after an
// upgrade adds one) loses the DEFERRED lock upgrade to a held writer at once.
// It must retry under IMMEDIATE and wait for the writer, not fail fast.
func TestDirectSchema_OpenThatMustWriteWaitsForTheWriter(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "open.db")
	s := driveStore(t, path, workflow.WithMultiProcess())
	_, err := s.PrepareDrive(ctx, driveID)
	require.NoError(t, err)
	holder, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Close() }) //nolint:errcheck // cleanup
	_, err = holder.ExecContext(ctx, "DROP TRIGGER trg_direct_admission_receipts_workflow_id_DELETE")
	require.NoError(t, err)
	c, err := holder.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() }) //nolint:errcheck // cleanup
	_, err = c.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err)
	released := make(chan error, 1)
	go func() {
		time.Sleep(500 * time.Millisecond)
		_, e := c.ExecContext(context.Background(), "COMMIT")
		released <- e
	}()

	peer, err := workflow.NewSQLiteStore(path, workflow.WithMultiProcess())
	require.NoError(t, <-released)
	require.NoError(t, err, "an open that must write waits for the writer under IMMEDIATE")
	require.NoError(t, peer.Close())
	var n int
	require.NoError(t, holder.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema
 WHERE type='trigger' AND name='trg_direct_admission_receipts_workflow_id_DELETE'`).Scan(&n))
	require.Equal(t, 1, n, "the reopened store reinstalls the guard")
}
