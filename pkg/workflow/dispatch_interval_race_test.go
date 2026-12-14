package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRunNext_TestIntervalOverrideIsNotReadByDetachedGoroutines is the regression witness for the
// cross-test data race CI's -race job caught on 2026-11-17 (TestQueueSubWorkflow_CancelPropagation):
// runNext's cancelWatcher and leaseHeartbeat goroutines are not joined, so when they read the
// test-overridable interval package vars themselves, a test overriding those vars AFTER a RunNext had
// returned raced with the previous drive's goroutines. runNext now reads both vars on the caller's
// goroutine and passes them by value. Only meaningful under -race: it overrides both vars with NO
// synchronization against the detached goroutines, exactly as the failing test did.
func TestRunNext_TestIntervalOverrideIsNotReadByDetachedGoroutines(t *testing.T) {
	origPoll, origBeat := cancelPollIntervalForTest, leaseHeartbeatIntervalForTest
	t.Cleanup(func() { cancelPollIntervalForTest, leaseHeartbeatIntervalForTest = origPoll, origBeat })

	s := mkQueueStore(t)
	reg := NewRegistry()
	require.NoError(t, reg.Register("noop", func() (*DAG, error) {
		b := NewWorkflowBuilder()
		b.AddStartNode("n").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { return nil }))
		return b.Build()
	}))

	for i := range 20 {
		id := "interval-race-" + string(rune('a'+i))
		queued, err := s.Enqueue(id, "noop", nil)
		require.NoError(t, err)
		require.True(t, queued)
		ran, err := RunNext(context.Background(), s, reg, "worker")
		require.NoError(t, err)
		require.True(t, ran)
		// Override while the just-finished drive's goroutines may still be starting or exiting.
		cancelPollIntervalForTest = time.Duration(i+1) * time.Millisecond
		leaseHeartbeatIntervalForTest = time.Duration(i+1) * time.Millisecond
	}
}
