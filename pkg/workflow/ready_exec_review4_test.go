package workflow

// Reproducers from the R3c review (round 4), kept as regression tests.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadyExecReview4_RawJSONMustBeValidUTF8(t *testing.T) {
	for _, backend := range []string{"json", "sqlite"} {
		for _, field := range []string{"data", "output"} {
			t.Run(backend+"/"+field, func(t *testing.T) {
				var s WorkflowStore
				if backend == "sqlite" {
					s = readySQLite(t)
				} else {
					js, e := NewJSONFileStore(t.TempDir())
					require.NoError(t, e)
					s = js
				}
				b := readyBuilder()
				raw := json.RawMessage{'"', 0xff, '"'}
				b.AddNode("a").WritesKeys("k").WithActionFunc(func(_ context.Context, d *WorkflowData) error {
					if field == "data" {
						d.Set("k", raw)
					} else {
						d.SetOutput("a", raw)
					}
					return nil
				})
				value := func(d *WorkflowData) any {
					if field == "data" {
						v, _ := d.Get("k")
						return v
					}
					v, _ := d.GetOutput("a")
					return v
				}
				var seen any
				b.AddNode("b").DependsOn("a").WithActionFunc(func(_ context.Context, d *WorkflowData) error { seen = value(d); return nil })
				w := readyWF(t, b, s)
				err := w.Execute(context.Background())
				if err == nil {
					persisted, e := s.Load("rw")
					require.NoError(t, e)
					t.Logf("successor saw %q, reloaded %q, next Execute returned %v", seen, value(persisted), w.Execute(context.Background()))
				}
				assert.ErrorIs(t, err, ErrValidation)
				assert.Nil(t, seen)
			})
		}
	}
}
