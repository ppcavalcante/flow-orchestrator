package workflow

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Invoked as an output encoder after readyNormalizeBase has finished the data keys.
type review4Output struct{ emit func() }

func (o review4Output) MarshalJSON() ([]byte, error) {
	o.emit()
	return []byte("1"), nil
}

func TestReview2bR4_ReentrantMigrationNull(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, b, q.a), func(*WorkflowData) {})
	rev := q.snap().JournalRev
	nb := readyBuilder()
	nb.AddNode("a").WithAction(readyNoop())
	nb.AddNode("new").WithAction(readyNoop())
	w := readyWF(t, nb, q.a).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error {
		value := map[string]any{"m": map[string]any(nil), "s": []any(nil)}
		d.Set("value", value)
		d.SetOutput("a", review4Output{func() { d.Set("value", value) }}) // reassign the same value
		return nil
	})
	r := q.drive(w)
	if r.Err != nil {
		require.ErrorIs(t, r.Err, ErrValidation)
		require.Equal(t, rev, q.snap().JournalRev)
		return
	}
	require.Equal(t, DispositionDone, r.Disposition)
	d, err := q.b.Load("rw")
	require.NoError(t, err)
	v, ok := d.Get("value")
	require.True(t, ok)
	require.Equal(t, `{"m":null,"s":null}`, v)
}

func TestReview2bR4_EncoderCannotCompleteNewNode(t *testing.T) {
	q := newQueueFix(t)
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	q.seed(readyWF(t, b, q.a), func(*WorkflowData) {})
	rev := q.snap().JournalRev
	nb := readyBuilder()
	var calls atomic.Int32
	nb.AddNode("a").WithAction(readyNoop())
	nb.AddNode("new").WithActionFunc(counting(&calls, nil)).DependsOn("a")
	w := readyWF(t, nb, q.a).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error {
		d.SetOutput("a", review4Output{func() { d.SetNodeStatus("new", Completed) }})
		return nil
	})
	r := q.drive(w)
	if r.Err != nil {
		require.ErrorIs(t, r.Err, ErrValidation)
		require.Equal(t, rev, q.snap().JournalRev)
		return
	}
	require.Equal(t, DispositionDone, r.Disposition)
	require.Equal(t, Completed, statusNow(q.b, "new"))
	require.EqualValues(t, 1, calls.Load())
}
