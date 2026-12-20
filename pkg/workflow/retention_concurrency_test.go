//go:build unix

package workflow

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRetention_PathLookupFailure(t *testing.T) {
	s := directTestStore(t, filepath.Join(t.TempDir(), "path.db"))
	require.NoError(t, s.Close())
	unlock, err := lockRetentionDirectory(t.Context(), s.db, false, retentionFlock)
	require.NoError(t, err)
	require.Nil(t, unlock)
	_, err = lockRetentionDirectory(t.Context(), s.db, true, retentionFlock)
	require.ErrorIs(t, err, ErrIO)
}

// Contention on the handle mutex or SQLite writer can outlast the old
// retry loop and its 500ms attempt deadline. Neither is a failed drive.
func TestRetention_ContendedFinish(t *testing.T) {
	s, _ := retainedTestStore(t, WithMultiProcess())
	peer := directTestStore(t, s.path, WithMultiProcess())
	ctx := t.Context()
	for _, local := range []bool{true, false} {
		p, err := s.pinFamily(ctx, "busy", 0)
		require.NoError(t, err)
		_, err = s.pinFamily(ctx, p.id, 0)
		require.ErrorIs(t, err, errFamilyPinned)
		done := make(chan error, 1)
		if local {
			s.mu.Lock()
			time.AfterFunc(600*time.Millisecond, func() {
				s.mu.Unlock()
				done <- nil
			})
		} else {
			tx, e := peer.db.Begin()
			require.NoError(t, e)
			time.AfterFunc(600*time.Millisecond, func() { done <- tx.Rollback() })
		}
		err = p.finish(ctx, func() {})
		require.NoError(t, <-done)
		require.NoError(t, err)
		require.NoError(t, retentionWorkflow(t, s, p.id).Execute(ctx))
		require.Positive(t, retainedSequence(t, s, p.id))
	}
}

// Exercise the original 16-way contention and 48 IDs with a same-handle
// replay per worker. No scheduling assumptions or timing assertions.
func TestRetention_ConcurrentSharedHandle(t *testing.T) {
	for _, mode := range []string{"sp-plain", "sp-retained", "mp-retained", "mp-retained-locker"} {
		t.Run(mode, func(t *testing.T) {
			var s *SQLiteStore
			switch mode {
			case "sp-plain":
				s = directTestStore(t, filepath.Join(t.TempDir(), "p.db"))
			case "sp-retained":
				s, _ = retainedTestStore(t)
			default:
				s, _ = retainedTestStore(t, WithMultiProcess())
			}
			ctx := t.Context()
			var wg sync.WaitGroup
			start := make(chan struct{})
			for g := range 16 {
				var workflows []*Workflow
				for i := range 4 {
					w := retentionWorkflow(t, s, fmt.Sprintf("c%d-%d", g, i%3))
					if mode == "mp-retained-locker" {
						w = w.WithMultiProcessLocker(fmt.Sprintf("h%d", g))
					}
					workflows = append(workflows, w)
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for _, w := range workflows {
						if err := w.Execute(ctx); err != nil {
							t.Errorf("%s: %v", w.WorkflowID, err)
						}
					}
				}()
			}
			close(start)
			wg.Wait()
			if s.retention {
				var active int
				require.NoError(t, s.db.QueryRow("SELECT count(*) FROM family_members WHERE active=1").Scan(&active))
				require.Zero(t, active)
				require.Empty(t, s.familyPins)
			}
		})
	}
}

func TestRetention_FanOutWide(t *testing.T) {
	for _, opt := range []bool{false, true} {
		var s *SQLiteStore
		if opt {
			s, _ = retainedTestStore(t)
		} else {
			s = directTestStore(t, filepath.Join(t.TempDir(), "plain.db"))
		}
		b := NewWorkflowBuilder().WithStore(s).WithWorkflowID("fanroot")
		b.AddFanOut("fan", intItemsExpander(32), doubleItemAction()).WithResults("results", "out")
		w, err := FromBuilder(b)
		require.NoError(t, err)
		require.NoError(t, w.Execute(t.Context()))
		if opt {
			require.Empty(t, s.familyPins)
			require.Positive(t, retainedSequence(t, s, "fanroot"))
		}
	}
}
