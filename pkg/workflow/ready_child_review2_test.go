package workflow

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// A managed winner can appear while the factory is building. The parent
// checks that winner by its own durable identity and does not rebind it.
func TestReview2dR2_ManagedWinner(t *testing.T) {
	for _, kind := range []string{"match", "signal", "input", "pin"} {
		t.Run(kind, func(t *testing.T) {
			q := newRCFix(t)
			reg := NewRegistry()
			q.pin = "v1"
			require.NoError(t, reg.Register("child", func() (*DAG, error) {
				sig, pin := completionSignalName("sub"), "v1"
				var in []byte
				switch kind {
				case "signal":
					sig = completionSignalName("different")
				case "input":
					in = []byte(`{"other":1}`)
				case "pin":
					pin = "v2"
				}
				if _, err := q.b.enqueueSubWorkflow(q.childID, "child", in, q.parent, sig, 1, pin, nil, true, nil); err != nil {
					return nil, err
				}
				b := readyBuilder().WithDefinitionVersion("v1")
				b.AddNode("n").WithAction(readyNoop())
				return b.Build()
			}))
			err := q.parentRun(reg)
			require.True(t, q.managed())
			switch kind {
			case "match":
				require.ErrorIs(t, err, ErrSuspended)
			case "pin":
				require.ErrorIs(t, err, ErrDefinitionChanged)
			default:
				require.ErrorIs(t, err, ErrValidation)
			}
		})
	}
}

// A matching unmarked child finished under a level definition remains
// readable when the current parent registry builds a ready graph.
func TestReview2dR2_LegacyDone(t *testing.T) {
	q := newRCFix(t)
	q.input = map[string]any{"k": "v"}
	ok, err := q.b.EnqueueSubWorkflow(q.childID, "child", []byte(`{"k":"v"}`), q.parent, completionSignalName("sub"), 1)
	require.NoError(t, err)
	require.True(t, ok)
	legacy := NewRegistry()
	require.NoError(t, legacy.Register("child", func() (*DAG, error) {
		b := NewWorkflowBuilder()
		b.AddNode("n").WithActionFunc(func(_ context.Context, d *WorkflowData) error { v, _ := d.Get("k"); d.Set("out", v); return nil })
		return b.Build()
	}))
	r, err := RunNextResult(context.Background(), q.b, legacy, "B")
	require.NoError(t, err)
	require.Equal(t, DispositionDone, r.Disposition)
	before := snapshotQueue(t, q.b, q.childID)
	require.NoError(t, q.parentRun(q.reg))
	require.False(t, q.managed())
	parent, err := q.a.Load(q.parent)
	require.NoError(t, err)
	v, _ := parent.Get("res")
	require.Equal(t, "v", v)
	after := snapshotQueue(t, q.b, q.childID)
	require.Equal(t, before.Token, after.Token)
	require.Equal(t, before.Receipts, after.Receipts)
	require.Equal(t, before.JournalRev, after.JournalRev)
}
