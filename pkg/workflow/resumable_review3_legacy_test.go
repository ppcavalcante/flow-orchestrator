package workflow

// Reproducer from the R3d-1 review (round 3): legacy Execute keeps e7ba9cb replay behaviour.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResumableReview3_LegacyInheritedDeadline(t *testing.T) {
	s := NewInMemoryStore()
	ib := readyBuilder().WithWorkflowID("inner")
	ran := 0
	ib.AddNode("step").WithTimeout(5 * time.Second).WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		ran++
		if ran == 1 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	inner := readyWF(t, ib, s)
	var innerErr error
	b := readyBuilder()
	b.AddNode("caller").WithTimeout(200 * time.Millisecond).WithActionFunc(func(ctx context.Context, _ *WorkflowData) error { innerErr = inner.Execute(ctx); return ctx.Err() })
	err := readyWF(t, b, s).Execute(context.Background())
	require.Error(t, err)
	d, e := s.Load("inner")
	require.NoError(t, e)
	st, _ := d.GetNodeStatus("step")
	var ee *ExecutionError
	assert.ErrorAs(t, innerErr, &ee)
	assert.Equal(t, Failed, st)
	again := inner.Execute(context.Background())
	assert.ErrorAs(t, again, &ee)
	assert.Equal(t, 1, ran)
}
