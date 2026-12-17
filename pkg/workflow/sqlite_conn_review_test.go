package workflow

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReviewConn_LeadingQuestion(t *testing.T) {
	t.Chdir(t.TempDir())
	const name = "?existing.db"
	raw, err := sql.Open("sqlite", name)
	require.NoError(t, err)
	_, err = raw.Exec("CREATE TABLE old_db(id INTEGER)")
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	s, err := NewSQLiteStore(name)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() }) //nolint:errcheck,gosec // test cleanup
	var n int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE name='old_db'").Scan(&n))
	require.Equal(t, 1, n, "opened another file")
}

func TestReviewConn_Temp(t *testing.T) {
	t.Chdir(t.TempDir())
	s, err := NewSQLiteStore("")
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() }) //nolint:errcheck,gosec // test cleanup
	var path string
	require.NoError(t, s.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path))
	require.Empty(t, path, "empty filename should still give a temporary database")
}

func TestReviewConn_ExistingURI(t *testing.T) {
	t.Chdir(t.TempDir())
	s, err := NewSQLiteStore("file:existing.db?mode=rwc")
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() }) //nolint:errcheck,gosec // test cleanup
}

func TestReviewConn_ExistingParams(t *testing.T) {
	t.Chdir(t.TempDir())
	s, err := NewSQLiteStore("existing.db?cache=private")
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() }) //nolint:errcheck,gosec // test cleanup
	s.db.SetMaxIdleConns(0)
	s.db.SetMaxIdleConns(1)
	var busy int
	require.NoError(t, s.db.QueryRow("PRAGMA busy_timeout").Scan(&busy))
	require.Equal(t, 5000, busy, "settings must hold after replacement")
}

func TestReviewConn_Immediate(t *testing.T) {
	s, path := ledgerStore(t, WithMultiProcess())
	s.db.SetMaxIdleConns(0)
	s.db.SetMaxIdleConns(1)
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { raw.Close() }) //nolint:errcheck,gosec // test cleanup
	_, err = raw.Exec("PRAGMA busy_timeout=1")
	require.NoError(t, err)
	tx, err := s.db.Begin()
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck // cleanup
	_, err = raw.Exec("BEGIN IMMEDIATE")
	require.True(t, isBusy(err), "replacement writer should already own the write lock, got %v", err)
}
