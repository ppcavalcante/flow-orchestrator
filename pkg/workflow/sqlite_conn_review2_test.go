package workflow

import (
	"database/sql"
	"errors"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReviewConn2_QualifiedSetting(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, c := range []struct {
		name, option, query string
		want                int
	}{
		{"whitespace", "main. fullfsync(0)", "PRAGMA fullfsync", 1},
		{"quoted", "main.[busy_timeout] = 50", "PRAGMA busy_timeout", 5000},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := NewSQLiteStore(c.name + ".db?_pragma=" + url.QueryEscape(c.option))
			if errors.Is(err, ErrValidation) {
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() { s.Close() }) //nolint:errcheck,gosec // test cleanup
			s.db.SetMaxIdleConns(0)
			s.db.SetMaxIdleConns(1)
			var got int
			require.NoError(t, s.db.QueryRow(c.query).Scan(&got))
			require.Equal(t, c.want, got, "accepted %s on replacement", c.option)
		})
	}
}

func TestReviewConn2_FeatureCheckBeforeWAL(t *testing.T) {
	t.Chdir(t.TempDir())
	const path = "gate.db"
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.Exec("CREATE TABLE engine_features(name TEXT PRIMARY KEY,enabled_at INTEGER NOT NULL); INSERT INTO engine_features VALUES ('from.the.future',1)")
	require.NoError(t, err)
	var mode string
	require.NoError(t, db.QueryRow("PRAGMA journal_mode=DELETE").Scan(&mode))
	require.Equal(t, "delete", mode)
	require.NoError(t, db.Close())
	s, err := NewSQLiteStore(path + "?_pragma=" + url.QueryEscape("main. journal_mode(WAL)"))
	if s != nil {
		s.Close() //nolint:errcheck,gosec // test cleanup
	}
	require.Error(t, err)
	db, e := sql.Open("sqlite", path)
	require.NoError(t, e)
	t.Cleanup(func() { db.Close() }) //nolint:errcheck,gosec // test cleanup
	require.NoError(t, db.QueryRow("PRAGMA journal_mode").Scan(&mode))
	require.Equal(t, "delete", mode, "a refused open changed the file: %v", err)
	require.ErrorIs(t, err, ErrValidation)
}
