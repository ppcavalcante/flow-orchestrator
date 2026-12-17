package workflow

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReviewConn_ConflictingOptions(t *testing.T) {
	t.Chdir(t.TempDir())
	s, err := NewSQLiteStore("existing.db?_pragma=synchronous(NORMAL)&cache=private")
	if err != nil {
		require.ErrorIs(t, err, ErrValidation)
		return
	}
	t.Cleanup(func() { s.Close() }) //nolint:errcheck,gosec // test cleanup
	for round := range 2 {
		var syncMode int
		require.NoError(t, s.db.QueryRow("PRAGMA synchronous").Scan(&syncMode))
		require.Equal(t, 2, syncMode, "Strict synchronous level in round %d", round)
		s.db.SetMaxIdleConns(0)
		s.db.SetMaxIdleConns(1)
	}
}
