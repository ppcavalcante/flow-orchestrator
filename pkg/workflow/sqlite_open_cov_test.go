package workflow

// Coverage round (pkg/workflow 90% floor): the SQLite open path's schema/migration refusal branches.
// Every DDL step of openRetentionStore returns ErrIO (wrapping the driver error) and closes the handle
// when it fails. The fault driver (faultdriver_test.go) fails exactly ONE step per subtest, matched by
// a substring of that step's SQL, and each subtest asserts:
//   - the open returns NO store and an ErrIO naming that step (so the substring hit the intended step,
//     not an earlier statement that happens to contain it), wrapping the injected driver error;
//   - the half-migrated file is NOT wedged: a clean reopen of the same path succeeds (every step is
//     idempotent — CREATE ... IF NOT EXISTS / tolerated "duplicate column name") and the store works.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCov_SQLiteOpen_SchemaStepFailureIsErrIOAndRecoverable(t *testing.T) {
	drv := registerFaultDriver()
	steps := []struct {
		name, sqlSubstr, label string
	}{
		{"journal_mode pragma", "PRAGMA journal_mode", `pragma "PRAGMA journal_mode=WAL"`},
		{"engine features", "CREATE TABLE IF NOT EXISTS engine_features", "engine features schema"},
		{"base schema", "CREATE TABLE IF NOT EXISTS workflows", "schema"},
		{"reserved lease id", "trg_wq_reserved_lease_prefix", "reserved lease id schema"},
		{"cancel_requested", "ADD COLUMN cancel_requested", "cancel_requested migration"},
		{"saga_debt", "ADD COLUMN saga_debt", "saga_debt migration"},
		{"parent_id", "ADD COLUMN parent_id", "parent_id TEXT migration"},
		{"depth", "ADD COLUMN depth", "depth migration"},
		{"parked", "ADD COLUMN parked", "parked migration"},
		{"schedules input", "schedules ADD COLUMN input", "schedules input migration"},
		{"owner_host", "ADD COLUMN owner_host", "owner_host migration"},
		{"business_key", "work_queue ADD COLUMN business_key", "business_key BLOB migration"},
		{"ready_rev", "work_queue ADD COLUMN ready_rev", "ready_rev INTEGER NOT NULL DEFAULT 0 migration"},
		{"attempt_rev", "ADD COLUMN attempt_rev", "attempt_rev INTEGER NOT NULL DEFAULT 0 migration"},
		{"schedule generation", "schedules ADD COLUMN generation", "generation INTEGER NOT NULL DEFAULT 0 migration"},
		{"admission", "CREATE TABLE IF NOT EXISTS type_policies", "admission schema"},
		{"lease fence", "trg_leases_delete_expires", "lease fence schema"},
		{"journal revision", "CREATE TABLE IF NOT EXISTS journal_revs", "journal revision schema"},
		{"dispatch receipt", "CREATE TABLE IF NOT EXISTS dispatch_receipts", "dispatch receipt schema"},
		{"schedule decision", "CREATE TABLE IF NOT EXISTS schedule_registry", "schedule decision schema"},
		{"child version", "CREATE TRIGGER IF NOT EXISTS trg_wq_pinned_claim", "child version schema"},
		{"rollback guard", "trg_wq_pending_rollback_not_cancelled", "rollback guard schema"},
		{"ready run", "CREATE TABLE IF NOT EXISTS ready_runs", "ready run schema"},
		{"attempt ledger", "CREATE TABLE IF NOT EXISTS attempt_runs", "attempt ledger schema"},
		{"retry_rev", "ADD COLUMN retry_rev", "retry_rev INTEGER NOT NULL DEFAULT 0 migration"},
		{"attempt queue", "CREATE TRIGGER IF NOT EXISTS trg_wq_retry_writer_v1", "attempt queue schema"},
		{"direct drive", "BEGIN DEFERRED", "direct drive schema"},
	}
	for _, st := range steps {
		t.Run(st.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "open.db")
			disarm := armFaultFor(t, &faultPlan{kind: "exec", sqlSubstr: st.sqlSubstr, err: errFaultInjected})
			s, err := NewSQLiteStore(path, withSQLiteDriverName(drv), WithMultiProcess())
			disarm()
			if s != nil {
				_ = s.Close() //nolint:errcheck // defensive; the assertion below fails first
			}
			require.Nil(t, s, "a failed schema step must not return a store")
			require.ErrorIs(t, err, ErrIO, "a schema step failure is an IO error")
			require.ErrorIs(t, err, errFaultInjected, "the driver error is wrapped, not replaced")
			require.Contains(t, err.Error(), st.label+":", "the failure names the step that failed")

			// Not wedged: the same file reopens cleanly and is usable.
			re, err := NewSQLiteStore(path, withSQLiteDriverName(drv), WithMultiProcess())
			require.NoError(t, err, "a partially-migrated store reopens (every step is idempotent)")
			t.Cleanup(func() { _ = re.Close() }) //nolint:errcheck // cleanup
			d := NewWorkflowData("after")
			d.SetNodeStatus("n", Completed)
			require.NoError(t, re.Save(d))
			got, err := re.Load(d.GetWorkflowID())
			require.NoError(t, err)
			status, _ := got.GetNodeStatus("n")
			require.Equal(t, Completed, status)
		})
	}
}

// The store's directory cannot be created (its parent is a regular file): the open fails before any
// database file exists.
func TestCov_SQLiteOpen_UncreatableDirectoryFails(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
	path := filepath.Join(blocker, "sub", "wf.db")
	s, err := NewSQLiteStore(path)
	require.Nil(t, s)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to create directory")
	_, statErr := os.Stat(path)
	require.Error(t, statErr, "no database file was created")
}
