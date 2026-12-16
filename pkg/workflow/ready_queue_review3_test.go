package workflow

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReview2bR3_MigratedInvalidIDIsPoison(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, b, q.a), func(*WorkflowData) {})
	rev := q.snap().JournalRev
	nb := readyBuilder()
	nb.AddNode("a").WithAction(readyNoop())
	nb.AddNode("new").WithAction(readyNoop())
	w := readyWF(t, nb, q.a).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error { d.ID = ""; return nil })
	r, e := w.driveQueued(context.Background(), q.a, q.c, 3)
	t.Logf("result %+v, settlement %v", r, e)
	require.NoError(t, e)
	require.ErrorIs(t, r.Err, ErrValidation)
	require.Equal(t, DispositionFailed, r.Disposition)
	require.False(t, r.Executed)
	require.Equal(t, rev, q.snap().JournalRev)
}

func TestReview2bR3_MigrationPreservesJSONNull(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, b, q.a), func(*WorkflowData) {})
	nb := readyBuilder()
	nb.AddNode("a").WithAction(readyNoop())
	nb.AddNode("new").WithAction(readyNoop())
	w := readyWF(t, nb, q.a).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error {
		d.Set("value", map[string]any{"m": map[string]any(nil), "s": []any(nil), "emptyM": map[string]any{}, "emptyS": []any{}})
		return nil
	})
	r := q.drive(w)
	require.NoError(t, r.Err)
	require.Equal(t, DispositionDone, r.Disposition)
	d, err := q.b.Load("rw")
	require.NoError(t, err)
	v, ok := d.Get("value")
	require.True(t, ok)
	require.JSONEq(t, `{"m":null,"s":null,"emptyM":{},"emptyS":[]}`, v.(string)) //nolint:errcheck,forcetypeassert // a nested value is stored as its JSON text
}
