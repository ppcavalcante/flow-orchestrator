package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// B claims while the outer node is running. The heartbeat is still
// waiting for its first tick and the forward context is live.
func TestReviewR5a2_NestedDispatch(t *testing.T) {
	for _, name := range []string{"retry", "noDelay", "conditional", "composite", "validation"} {
		t.Run(name, func(t *testing.T) {
			a, b := lgStores(t, time.Minute, 20*time.Second)
			b.clock = NewFakeClock(time.Now().Add(time.Hour))
			_, err := a.Enqueue("wf", "job", nil)
			require.NoError(t, err)
			var calls atomic.Int32
			next := ActionFunc(func(context.Context, *WorkflowData) error {
				if calls.Add(1) == 1 {
					if err := lqgClaim(b); err != nil {
						return err
					}
					if name == "composite" || name == "validation" {
						return nil
					}
					return errors.New("retry")
				}
				return nil
			})
			var act Action
			switch name {
			case "retry":
				act = RetryMiddleware(1, time.Millisecond)(next)
			case "noDelay":
				act = NoDelayRetryMiddleware(1)(next)
			case "conditional":
				act = ConditionalRetryMiddleware(1, time.Millisecond, func(error) bool { return true })(next)
			case "composite":
				act = NewCompositeAction(next, next)
			case "validation":
				act = ValidationMiddleware(func(d *WorkflowData) error { return next(context.Background(), d) })(next)
			}
			res, err := RunNextResult(context.Background(), a, lqgRegistry(t, false, act.Execute), "A")
			require.Equal(t, DispositionSuperseded, res.Disposition, "%v", err)
			require.EqualValues(t, 1, calls.Load(), "nested call launched after takeover")
		})
	}
}
