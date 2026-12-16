package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReview2cR2_ProbeFault(t *testing.T) {
	for _, name := range []string{"bind", "legacy"} {
		t.Run(name, func(t *testing.T) {
			m := NewDispatchMetrics()
			q := newRDFix(t, WithDispatchMetrics(m))
			ctx := context.Background()
			_, err := q.a.Enqueue("rw", "job", nil)
			require.NoError(t, err)
			reg := NewRegistry()
			var after queueSnapshot
			buildErr := errors.New("old factory failed")
			wantErr := ErrFencedOut
			failAt := 1
			if name == "legacy" {
				failAt = 2
				wantErr = buildErr
			}
			starts := 0
			require.NoError(t, reg.Register("job", func() (*DAG, error) {
				q.clk.Advance(10 * time.Second)
				res, err := RunNextResult(ctx, q.b, q.reg, "B")
				require.NoError(t, err)
				require.Equal(t, DispositionParked, res.Disposition)
				after = snapshotQueue(t, q.b, "rw")
				q.a.settleFaultForTest = func(stage string) error {
					if stage == "begin" {
						starts++
						if starts == failAt {
							return ErrIO
						}
					}
					return nil
				}
				if name == "legacy" {
					return nil, buildErr
				}
				b := readyBuilder()
				b.AddNode("a").WithAction(readyNoop())
				return b.Build()
			}))
			res, err := RunNextResult(ctx, q.a, reg, "A")
			q.a.settleFaultForTest = nil
			require.Equal(t, failAt, starts)
			var unknown *DispositionUnknownError
			require.ErrorAs(t, err, &unknown)
			require.ErrorIs(t, unknown.Cause, ErrIO)
			require.ErrorIs(t, unknown.ExecErr, wantErr)
			require.Equal(t, DispositionUnknown, res.Disposition)
			require.Zero(t, m.SupersededAborts())
			got, err := q.b.DispatchOutcome(ctx, "rw", res.ClaimSequence)
			require.NoError(t, err)
			require.Equal(t, DispositionSuperseded, got.Disposition)
			_, err = q.a.MarkDone("rw")
			require.ErrorIs(t, err, ErrReadyRunManaged)
			_, err = q.a.MarkForRetry("rw", 5)
			require.ErrorIs(t, err, ErrReadyRunManaged)
			require.Equal(t, after, snapshotQueue(t, q.a, "rw"))
		})
	}
}

func TestReview2cR2_StillCurrent(t *testing.T) {
	a, _, c := readyRunFixture(t, NewFakeClock(time.Unix(1000, 0)), readyCapQueue)
	before := snapshotQueue(t, a, "rw")
	d, err := a.settleClaim("rw", c, DispositionDone, 0, true)
	require.ErrorIs(t, err, ErrReadyRunManaged)
	require.Equal(t, DispositionUnknown, d)
	require.Equal(t, before, snapshotQueue(t, a, "rw"))
}

func TestReview2cR2_Nested(t *testing.T) {
	require.NoError(t, seedInput(NewWorkflowData("x"), []byte("null")))
	q := newRDFix(t)
	_, err := q.a.Enqueue("rw", "job", []byte(`{"ordinary":null,"nested":{"__reserved":null}}`))
	require.NoError(t, err)
	res, err := q.run(q.a, "A")
	require.NoError(t, err)
	require.Equal(t, DispositionParked, res.Disposition)
	require.EqualValues(t, 1, q.ran.Load())
}

func TestReview2cR2_OldExecutedMarkOnly(t *testing.T) {
	q := newRDFix(t)
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	_, err = q.a.ClaimSpecific("A", "rw")
	require.NoError(t, err)
	old := q.a.handleClaim("rw")
	q.clk.Advance(10 * time.Second)
	_, err = q.b.ClaimSpecific("B", "rw")
	require.NoError(t, err)
	require.NoError(t, bindReady(q.b, "rw", q.b.handleClaim("rw"), readyCapQueue))
	before := snapshotQueue(t, q.b, "rw")
	require.Zero(t, before.Executed)
	d, err := q.a.settleClaim("rw", old, DispositionDone, 0, true)
	require.NoError(t, err)
	require.Equal(t, DispositionSuperseded, d)
	before.Executed++
	require.Equal(t, before, snapshotQueue(t, q.b, "rw"))
	got, err := q.a.DispatchOutcome(context.Background(), "rw", old.seq)
	require.NoError(t, err)
	require.True(t, got.Executed)
	require.Equal(t, DispositionSuperseded, got.Disposition)
}
