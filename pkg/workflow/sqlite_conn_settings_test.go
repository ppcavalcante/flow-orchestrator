package workflow

import (
	"fmt"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every connection the pool opens carries the connection-local settings, not only the first one: a replaced
// connection keeps busy_timeout, the mode's synchronous level and fullfsync=1, and the database stays in WAL.
func TestSQLiteStore_ReplacedConnectionKeepsItsSettings(t *testing.T) {
	for _, c := range []struct {
		name     string
		opts     []SQLiteOption
		wantSync int
	}{
		{"strict", nil, 2},
		{"batched", []SQLiteOption{WithSQLiteDurability(SQLiteBatched(3))}, 1},
		{"strict multi-process", []SQLiteOption{WithMultiProcess()}, 2},
		{"batched multi-process", []SQLiteOption{WithMultiProcess(), WithSQLiteDurability(SQLiteBatched(3))}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := ledgerStore(t, c.opts...)
			for round := range 2 {
				var busy, syncMode, fullfsync int
				var journal string
				require.NoError(t, s.db.QueryRow("PRAGMA busy_timeout").Scan(&busy))
				require.NoError(t, s.db.QueryRow("PRAGMA synchronous").Scan(&syncMode))
				require.NoError(t, s.db.QueryRow("PRAGMA fullfsync").Scan(&fullfsync))
				require.NoError(t, s.db.QueryRow("PRAGMA journal_mode").Scan(&journal))
				where := fmt.Sprintf("round %d", round)
				assert.Equal(t, 5000, busy, where)
				assert.Equal(t, c.wantSync, syncMode, where)
				assert.Equal(t, 1, fullfsync, where)
				assert.Equal(t, "wal", journal, where)
				// Close the idle connection so the next query opens a new one.
				s.db.SetMaxIdleConns(0)
				s.db.SetMaxIdleConns(1)
			}
			require.NoError(t, s.Save(NewWorkflowData("after-replacement")), "the replaced connection writes")
		})
	}
}

// A caller's path may carry query options, but no _pragma: the store owns its connection settings.
func TestSQLiteStore_DSNPragmas(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, pr := range []string{"synchronous(NORMAL)", "busy_timeout=1", "cache_size(-4000)", "main. fullfsync(0)"} {
		_, err := NewSQLiteStore("p.db?_pragma=" + url.QueryEscape(pr))
		require.ErrorIs(t, err, ErrValidation, pr)
	}
	_, err := NewSQLiteStore("mp.db?_txlock=deferred", WithMultiProcess())
	require.ErrorIs(t, err, ErrValidation)
	s, err := NewSQLiteStore("own.db?cache=private")
	require.NoError(t, err, "other query options are kept")
	require.NoError(t, s.Close())
}
