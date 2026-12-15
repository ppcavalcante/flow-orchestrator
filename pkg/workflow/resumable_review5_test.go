package workflow

// Reproducers from the R3d-1 review (post-approval delta), kept as regression tests.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The host classifies timeout errors by their text, including opaque provider errors.
type reviewHostTimeout struct{}

func (reviewHostTimeout) Error() string { return "host shutdown timeout" }
func (reviewHostTimeout) Is(target error) bool {
	return target != nil && strings.Contains(target.Error(), "timeout")
}

func TestResumableReview5_HostTimeoutMatchingLocalCause(t *testing.T) {
	for _, retry := range []bool{false, true} {
		name := "action"
		if retry {
			name = "retry"
		}
		t.Run(name, func(t *testing.T) {
			host, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			s := NewInMemoryStore()
			b := readyBuilder()
			comp := 0
			b.AddNode("step").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error { comp++; return nil })
			n := b.AddNode("a").DependsOn("step").WithTimeout(time.Hour)
			if retry {
				n.WithRetries(1)
			}
			n.WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
				cancel(reviewHostTimeout{})
				if retry {
					return errors.New("transient")
				}
				return ctx.Err()
			})
			err := readyWF(t, b, s).ExecuteResumable(host)
			assert.ErrorIs(t, err, ErrInterrupted)
			assert.NotErrorIs(t, err, ErrRolledBack)
			assert.Zero(t, comp)
			d, e := s.Load("rw")
			require.NoError(t, e)
			st, _ := d.GetNodeStatus("a")
			assert.Equal(t, Pending, st)
		})
	}
}
