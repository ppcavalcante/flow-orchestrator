//go:build unix

package workflow

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func retainedTestStore(t *testing.T, opts ...SQLiteOption) (*SQLiteStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "retained.db")
	_, err := enableRetention(t.Context(), path, retentionPolicy{})
	require.NoError(t, err)
	return directTestStore(t, path, opts...), "test-"
}

func TestRetention_Cutover(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.db")
	s := directTestStore(t, path)
	var n int
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name LIKE 'trg_retention_%'").Scan(&n))
	require.Zero(t, n)
	_, err := enableRetention(ctx, path, retentionPolicy{})
	require.ErrorIs(t, err, ErrBusy)
	_, err = s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	_, err = s.db.Exec("INSERT INTO direct_pin_receipts VALUES('orphan',1,randomblob(16))")
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, err = enableRetention(ctx, path, retentionPolicy{MinRetention: time.Hour})
	require.ErrorIs(t, err, ErrValidation)
	high, err := enableRetention(ctx, path, retentionPolicy{})
	require.NoError(t, err)
	p2, err := enableRetention(ctx, path, retentionPolicy{MinRetention: 48 * time.Hour})
	require.NoError(t, err)
	require.Equal(t, high, p2)
	_, err = enableRetention(ctx, path, retentionPolicy{})
	require.ErrorIs(t, err, ErrValidation)
	a := directTestStore(t, path)
	require.True(t, a.retention)
	require.NoError(t, a.db.QueryRow("SELECT count(*) FROM retention_legacy WHERE id IN (?, 'orphan')", preparedID).Scan(&n))
	require.Equal(t, 2, n)
	_, err = a.prepareDirectDrive(ctx, directPrefix+"first")
	require.NoError(t, err)
	require.NoError(t, a.Close())
	b := directTestStore(t, path)
	require.NoError(t, b.db.QueryRow("SELECT count(*) FROM family_members WHERE kind='prepared'").Scan(&n))
	require.Equal(t, 1, n)
}

func TestRetention_Topology(t *testing.T) {
	ctx := context.Background()
	s, prefix := retainedTestStore(t, WithMultiProcess())
	id := prefix + "job"
	ok, err := s.Enqueue(id, "job", nil)
	require.NoError(t, err)
	require.True(t, ok)
	child := SubWorkflowChildID(id, "ship")
	ok, err = s.EnqueueSubWorkflow(child, "ship", nil, id, completionSignalName("ship"), 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, retainChild(ctx, s, id, child, "manual", "ship", -1))
	_, err = s.EnqueueSubWorkflow(child, "ship", nil, id, "wrong", 1)
	require.ErrorIs(t, err, ErrValidation)
	for _, kind := range []string{"manual", "inline", "fan"} {
		sub := SubWorkflowChildID(child, kind)
		for range 2 {
			require.NoError(t, retainChild(ctx, s, child, sub, kind, kind, -1))
		}
		require.Error(t, retainChild(ctx, s, id, sub, kind, kind, -1))
	}
	var count, rev, manifest int
	require.NoError(t, s.db.QueryRow(`SELECT member_count,family_rev,(SELECT count(*) FROM family_manifest WHERE root=?1) FROM retention_families WHERE root=?1`, id).Scan(&count, &rev, &manifest))
	require.Equal(t, 5, count)
	require.Equal(t, count, manifest)
	require.Equal(t, count, rev)
}

func TestRetention_RawPin(t *testing.T) {
	for _, opts := range [][]SQLiteOption{nil, {WithMultiProcess()}} {
		s, prefix := retainedTestStore(t, opts...)
		other := directTestStore(t, s.path, opts...)
		id := prefix + "raw"
		b := NewWorkflowBuilder().WithStore(s).WithWorkflowID(id)
		b.AddNode("a").WithAction(ActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			_, err := other.pinFamily(ctx, id, 0)
			if !errors.Is(err, errFamilyPinned) {
				return fmt.Errorf("second pin: %v", err)
			}
			return nil
		}))
		w, err := FromBuilder(b)
		require.NoError(t, err)
		require.NoError(t, w.Execute(t.Context()))
		p, err := other.pinFamily(t.Context(), id, 0)
		require.NoError(t, err)
		require.EqualValues(t, 2, p.epoch)
		require.NoError(t, p.finish(t.Context(), func() {}))
		require.ErrorIs(t, p.check(t.Context(), s.db, id), ErrFencedOut)
	}
}

func TestRetention_Legacy(t *testing.T) {
	s, prefix := retainedTestStore(t, WithMultiProcess())
	id := prefix + "orphan"
	_, err := s.db.Exec("INSERT INTO direct_pin_receipts VALUES(?,1,randomblob(16))", id)
	require.NoError(t, err)
	_, err = s.db.Exec("DELETE FROM direct_pin_receipts WHERE workflow_id=?", id)
	require.NoError(t, err)
	for _, legacy := range []string{id, "sub:orphan", "fan:orphan"} {
		pin, e := s.pinFamily(t.Context(), legacy, 0)
		require.NoError(t, e)
		require.Nil(t, pin)
	}
	root := prefix + "parent"
	_, err = s.Enqueue(root, "p", nil)
	require.NoError(t, err)
	_, err = s.EnqueueSubWorkflow(id, "sub", nil, root, "signal", 1)
	require.NoError(t, err)
	var blocked bool
	require.NoError(t, s.db.QueryRow("SELECT blocked FROM retention_families WHERE root=?", root).Scan(&blocked))
	require.True(t, blocked)
	var n int
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM family_members").Scan(&n))
	require.Equal(t, 1, n)
}

func TestRetention_Schema(t *testing.T) {
	s, prefix := retainedTestStore(t)
	_, err := s.prepareDirectDrive(t.Context(), directPrefix+prefix+"prepared")
	require.NoError(t, err)
	require.NoError(t, s.Close())
	a := directTestStore(t, s.path)
	_, err = a.db.Exec("DROP TRIGGER trg_retention_enqueue")
	require.NoError(t, err)
	require.NoError(t, a.Close())
	_, err = NewSQLiteStore(s.path)
	require.ErrorIs(t, err, ErrCorruptData)
}

func TestRetention_Atomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "retention.db")
	s := directTestStore(t, path)
	_, err := s.db.Exec(`CREATE TRIGGER reject_opt_in BEFORE INSERT ON engine_features WHEN NEW.name='retention.v1'
 BEGIN SELECT RAISE(ABORT,'cutover fault'); END`)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, err = enableRetention(t.Context(), path, retentionPolicy{})
	require.Error(t, err)
	b := directTestStore(t, path)
	require.False(t, b.retention)
	var n int
	require.NoError(t, b.db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name LIKE 'trg_retention_%' OR name='retention_policy'").Scan(&n))
	require.Zero(t, n)
	_, err = b.db.Exec("DROP TRIGGER reject_opt_in")
	require.NoError(t, err)
	require.NoError(t, b.Close())
	_, err = enableRetention(t.Context(), path, retentionPolicy{})
	require.NoError(t, err)
}

func TestRetention_Disabled(t *testing.T) {
	s := directTestStore(t, filepath.Join(t.TempDir(), "ordinary.db"), WithMultiProcess())
	w := retentionWorkflow(t, s, "external")
	require.NoError(t, w.Execute(t.Context()))
	w.Store = (*directWrapped)(nil)
	require.ErrorIs(t, w.Execute(t.Context()), ErrValidation)
	var n int
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name LIKE '%retention%' OR name LIKE 'family_%' OR name='member_terminals'").Scan(&n))
	require.Zero(t, n)
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name LIKE 'trg_retired_%' OR name='retired_ids'").Scan(&n))
	require.Zero(t, n)
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM pragma_table_info('admission_receipts') WHERE name='proposed_id'").Scan(&n))
	require.Zero(t, n)
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM engine_features WHERE name='retention.v1'").Scan(&n))
	require.Zero(t, n)
}
