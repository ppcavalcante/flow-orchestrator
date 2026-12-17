package workflow

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
)

// M26 R4b-2: rollback, cancellation and telemetry of the durable drive.

const ddSecret = "SECRET-6f1c"

// No error text of a durable attempt reaches its span: kind, code and numbers only, with a static status.
func TestDurableDrive_TelemetryCarriesNoErrorText(t *testing.T) {
	s := readySQLite(t)
	tp := newRecordingProvider()
	b := readyBuilder().WithTracerProvider(tp)
	p := ddPolicy(2)
	p.Classify = func(error) RetryDecision { return RetryDecision{Retry: true, Code: 42} }
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
		return errors.New(ddSecret)
	}).WithDurableRetry(p)
	w := readyWF(t, b, s)
	w.durableOptIn = true
	err := ddDrive(t, w)
	require.Error(t, err)
	var spans []*recordedSpan
	for _, sp := range tp.finishedSpans() {
		if sp.name == "a" {
			spans = append(spans, sp)
		}
	}
	require.Len(t, spans, 2)
	for i, sp := range spans {
		assert.True(t, sp.ended)
		assert.Empty(t, sp.errs, "no RecordError")
		assert.NotContains(t, sp.statusDesc, ddSecret)
		assert.Equal(t, codes.Error, sp.statusCode)
		n, _ := sp.attrInt("attempt")
		assert.Equal(t, int64(i+1), n)
		code, _ := sp.attrInt("code")
		assert.Equal(t, int64(42), code)
		for k, v := range sp.attrs {
			assert.NotContains(t, v.String(), ddSecret, k)
		}
	}
	kind, _ := spans[0].attrInt("kind")
	assert.Equal(t, int64(AttemptRetrying), kind)
	kind, _ = spans[1].attrInt("kind")
	assert.Equal(t, int64(AttemptExhausted), kind)
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptRetrying, AttemptStarted, AttemptExhausted}, ddEvents(t, s, "a"))
}

// A hard failure rolls back a durable node's recorded success: Compensated keeps its Succeeded summary, and the
// rolled-back run re-drives as its outcome, compensating nothing twice.
func TestDurableDrive_SagaRollbackOverADurableSuccess(t *testing.T) {
	s := readySQLite(t)
	var undone atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error { return nil }).
		WithDurableRetry(ddPolicy(2)).WithCompensation(ActionFunc(func(context.Context, *WorkflowData) error {
		undone.Add(1)
		return nil
	}))
	b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("hard") }).DependsOn("a")
	w := readyWF(t, b, s)
	w.durableOptIn = true
	require.Error(t, w.Execute(context.Background()))
	assert.Equal(t, int32(1), undone.Load())
	assert.Equal(t, Compensated, statusNow(s, "a"))
	assert.Equal(t, AttemptStateSucceeded, ddSummary(t, s, "a").State)
	require.Error(t, w.Execute(context.Background()))
	assert.Equal(t, int32(1), undone.Load(), "nothing compensated twice")
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptSucceeded}, ddEvents(t, s, "a"))
}

// A caller's cancellation of a saga run closes a pending retry in the marker's own write, then rolls back.
func TestDurableDrive_SagaCancelClosesAPendingRetry(t *testing.T) {
	s := readySQLite(t)
	p := ddPolicy(3)
	p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
	deferred := make(chan struct{})
	var undone atomic.Int32
	b := readyBuilder()
	b.AddNode("a").WithActionFunc(func(context.Context, *WorkflowData) error {
		defer close(deferred)
		return errors.New("transient")
	}).WithDurableRetry(p)
	b.AddNode("c").WithAction(readyNoop()).WithCompensation(ActionFunc(func(context.Context, *WorkflowData) error {
		undone.Add(1)
		return nil
	}))
	b.AddNode("slow").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
		<-ctx.Done()
		return ctx.Err()
	}).DependsOn("c")
	w := readyWF(t, b, s)
	w.durableOptIn = true
	ctx, cancel := context.WithCancel(context.Background())
	sawDeferred := make(chan bool, 1)
	go func() {
		defer cancel() // always: Execute waits on slow until the cancellation
		<-deferred
		ok := false
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if ddSummaryNow(s) == AttemptStateDeferred {
				ok = true
				break
			}
		}
		sawDeferred <- ok
	}()
	require.Error(t, w.Execute(ctx))
	require.True(t, <-sawDeferred, "the retry was deferred before the cancellation")
	assert.Equal(t, AttemptStateClosed, ddSummary(t, s, "a").State)
	assert.Equal(t, Skipped, statusNow(s, "a"))
	assert.Equal(t, int32(1), undone.Load())
	d, err := s.Load("rw")
	require.NoError(t, err)
	_, armed := d.GetWait("a")
	assert.False(t, armed, "no timer of a rolled-back run stays armed")
	assert.True(t, d.IsRollingBack())
}

func ddSummaryNow(s *SQLiteStore) AttemptState {
	sum, err := s.AttemptSummary(context.Background(), "rw", "a")
	if err != nil {
		return 0
	}
	return sum.State
}

// A durable graph is refused on every store but the single-process *SQLiteStore, and with compensation retries.
func TestDurableDrive_StoreAndOptionRefusals(t *testing.T) {
	mp, err := NewSQLiteStore(t.TempDir()+"/mp.db", WithMultiProcess())
	require.NoError(t, err)
	t.Cleanup(func() { mp.Close() }) //nolint:errcheck,gosec // test cleanup
	w := ddWorkflow(t, readySQLite(t), ddPolicy(2), func(context.Context, *WorkflowData) error { return nil }, nil)
	w.Store = mp
	require.ErrorIs(t, w.Execute(context.Background()), ErrValidation)

	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithDurableRetry(ddPolicy(2)).
		WithCompensation(readyNoop()).WithCompensationRetries(1)
	w = readyWF(t, b, readySQLite(t))
	w.durableOptIn = true
	err = w.Execute(context.Background())
	require.ErrorIs(t, err, errDurableRetryUnavailable)
	assert.True(t, strings.Contains(err.Error(), "not executed"))
}
