package workflow

// Reproducers from the R3c review (round 3), kept as regression tests.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type c3OneShot struct{ calls int }

func (m *c3OneShot) MarshalJSON() ([]byte, error) {
	m.calls++
	if m.calls > 1 {
		return nil, errors.New("consumed")
	}
	return []byte(`{"ok":true}`), nil
}
func TestReadyExecReview3_SingleEncoding(t *testing.T) {
	for _, out := range []bool{false, true} {
		s := NewInMemoryStore()
		b := readyBuilder()
		v := &c3OneShot{}
		b.AddNode("a").WritesKeys("k").WithActionFunc(func(_ context.Context, d *WorkflowData) error {
			if out {
				d.SetOutput("a", v)
			} else {
				d.Set("k", v)
			}
			return nil
		})
		require.NoError(t, readyWF(t, b, s).Execute(context.Background()))
		d, e := s.Load("rw")
		require.NoError(t, e)
		var got any
		if out {
			got, _ = d.GetOutput("a")
		} else {
			got, _ = d.Get("k")
		}
		assert.Equal(t, 1, v.calls)
		assert.Equal(t, `{"ok":true}`, got)
	}
}

type c3HaltStore struct {
	*InMemoryStore
	reading chan struct{}
	halted  chan struct{}
}

func (s *c3HaltStore) TakeSignals(string) ([]Signal, error) {
	close(s.reading)
	<-s.halted
	return nil, nil
}
func (s *c3HaltStore) SaveCheckpoint(d *WorkflowData) error {
	err := s.InMemoryStore.SaveCheckpoint(d)
	if d.IsRollingBack() {
		select {
		case <-s.halted:
		default:
			close(s.halted)
		}
	}
	return err
}
func TestReadyExecReview3_LateWait(t *testing.T) {
	s := &c3HaltStore{NewInMemoryStore(), make(chan struct{}), make(chan struct{})}
	b := readyBuilder().WithExecutionConfig(ExecutionConfig{MaxConcurrency: 2})
	b.AddWaitForSignalTimeout("s", "go", time.Hour)
	b.AddNode("x").WithActionFunc(func(context.Context, *WorkflowData) error { <-s.reading; return errors.New("stop") }).WithCompensationFunc(func(context.Context, *WorkflowData) error { return nil })
	require.ErrorIs(t, readyWF(t, b, s).Execute(context.Background()), ErrRolledBack)
	d, e := s.Load("rw")
	require.NoError(t, e)
	require.True(t, d.IsRollingBack())
	_, ok := d.GetWait("s")
	assert.False(t, ok)
}
func TestReadyExecReview3_MigrationOutputName(t *testing.T) {
	s, e := NewJSONFileStore(t.TempDir())
	require.NoError(t, e)
	d := NewWorkflowData("rw")
	d.setReserved(defDigestKey, "old")
	require.NoError(t, s.Save(d))
	b := readyBuilder()
	b.AddNode("n\ufffd").WithAction(readyNoop())
	w := readyWF(t, b, s).WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error { d.SetOutput("n\xff", "other"); return nil })
	assert.ErrorIs(t, w.Execute(context.Background()), ErrValidation)
	persisted, e := s.Load("rw")
	require.NoError(t, e)
	v, ok := persisted.GetOutput("n\ufffd")
	assert.False(t, ok, "stored as real node output %v", v)
}
