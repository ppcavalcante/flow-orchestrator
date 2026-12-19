package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4b-3a: WithCompensationRetries bounds one rollback pass's undo retries, on direct and queued ready runs, without
// an attempt ledger.

// crSaga builds a ready saga: "a" succeeds with an undo that fails its first failFirst calls, then "bad" fails hard.
func crSaga(undo *atomic.Int32, failFirst int32, opt func(*NodeBuilder)) *WorkflowBuilder {
	b := readyBuilder()
	a := b.AddNode("a").WithAction(readyNoop()).WithCompensationFunc(func(context.Context, *WorkflowData) error {
		if undo.Add(1) <= failFirst {
			return errors.New("undo failed")
		}
		return nil
	})
	opt(a)
	b.AddNode("bad").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("hard") }).DependsOn("a")
	return b
}

func crStatus(t *testing.T, s WorkflowStore, id, node string) NodeStatus {
	t.Helper()
	d, err := s.Load(id)
	require.NoError(t, err)
	st, _ := d.GetNodeStatus(node)
	return st
}

// A retrying undo after a forward success and a sibling's final hard failure: the second call succeeds.
func TestCompensationRetries_RetryingUndo(t *testing.T) {
	var undo atomic.Int32
	s := readySQLite(t)
	w := readyWF(t, crSaga(&undo, 1, func(n *NodeBuilder) { n.WithCompensationRetries(1) }), s)
	require.Error(t, w.Execute(context.Background()))
	assert.EqualValues(t, 2, undo.Load(), "one failed undo, one retry")
	assert.Equal(t, Compensated, crStatus(t, s, w.WorkflowID, "a"))
}

// An explicit 0 overrides WithRetries: one undo call, recorded CompensationFailed.
func TestCompensationRetries_ExplicitZeroOverridesWithRetries(t *testing.T) {
	var undo atomic.Int32
	s := readySQLite(t)
	w := readyWF(t, crSaga(&undo, 5, func(n *NodeBuilder) { n.WithRetries(3).WithCompensationRetries(0) }), s)
	require.Error(t, w.Execute(context.Background()))
	assert.EqualValues(t, 1, undo.Load())
	assert.Equal(t, CompensationFailed, crStatus(t, s, w.WorkflowID, "a"))
}

// Without the option a node's undo inherits WithRetries (unchanged), and a durable node's undo runs once.
func TestCompensationRetries_EffectiveCount(t *testing.T) {
	assert.Equal(t, 2, compensationRetries(&Node{retryCount: 2}))
	assert.Equal(t, 0, compensationRetries(&Node{retryCount: 2, compRetries: 0, compRetriesSet: true}))
	assert.Equal(t, 3, compensationRetries(&Node{compRetries: 3, compRetriesSet: true}))
	assert.Equal(t, 0, compensationRetries(&Node{durableRetry: &DurableRetryPolicy{}}))
	assert.Equal(t, 1, compensationRetries(&Node{durableRetry: &DurableRetryPolicy{}, compRetries: 1, compRetriesSet: true}))
}

// A durable node's undo is tried once by default, and its option applies through the durable coordinator.
func TestCompensationRetries_DurableNode(t *testing.T) {
	for name, tc := range map[string]struct {
		opt       func(*NodeBuilder)
		wantCalls int32
		want      NodeStatus
	}{
		"default once": {func(n *NodeBuilder) { n.WithDurableRetry(ddPolicy(2)) }, 1, CompensationFailed},
		"explicit":     {func(n *NodeBuilder) { n.WithDurableRetry(ddPolicy(2)).WithCompensationRetries(1) }, 2, Compensated},
	} {
		t.Run(name, func(t *testing.T) {
			var undo atomic.Int32
			s := readySQLite(t)
			w := readyWF(t, crSaga(&undo, 1, tc.opt), s)
			w.durableOptIn = true
			require.Error(t, w.Execute(context.Background()))
			assert.Equal(t, tc.wantCalls, undo.Load())
			assert.Equal(t, tc.want, crStatus(t, s, w.WorkflowID, "a"))
		})
	}
}

// Every direct drive entry runs a compensation-only graph (no durable forward node, so no ledger binding).
func TestCompensationRetries_CompensationOnlyRunsOnEveryEntry(t *testing.T) {
	drives := map[string]func(*Workflow) error{
		"Execute":          func(w *Workflow) error { return w.Execute(context.Background()) },
		"ExecuteResumable": func(w *Workflow) error { return w.ExecuteResumable(context.Background()) },
		"DeliverAndResume": func(w *Workflow) error {
			return w.DeliverAndResume(context.Background(), Signal{ID: "s1", Name: "go"})
		},
	}
	for name, drive := range drives {
		t.Run(name, func(t *testing.T) {
			s := readySQLite(t)
			b := readyBuilder()
			b.AddNode("a").WithAction(readyNoop()).WithCompensation(readyNoop()).WithCompensationRetries(1)
			w := readyWF(t, b, s)
			require.NoError(t, drive(w))
			assert.Equal(t, Completed, crStatus(t, s, w.WorkflowID, "a"))
			var bound int
			require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM attempt_runs`).Scan(&bound))
			assert.Zero(t, bound, "no attempt ledger for a compensation-only graph")
		})
	}
}

// A queued ready run honours the option: the undo retries within the pass and the run settles Failed.
func TestCompensationRetries_Queued(t *testing.T) {
	var undo atomic.Int32
	q := newRDFix(t)
	q.reg = NewRegistry()
	require.NoError(t, q.reg.Register("job", func() (*DAG, error) {
		return crSaga(&undo, 1, func(n *NodeBuilder) { n.WithCompensationRetries(1) }).Build()
	}))
	_, err := q.a.Enqueue("rw", "job", nil)
	require.NoError(t, err)
	res, err := q.run(q.a, "A")
	require.Error(t, err)
	assert.Equal(t, DispositionFailed, res.Disposition)
	assert.EqualValues(t, 2, undo.Load())
	assert.Equal(t, Compensated, crStatus(t, q.a, "rw", "a"))
}

// Take over halfway through A's retry backoff. B's first undo fails too, so B has to use its own retry.
func TestCompensationRetries_QueuedTakeoverDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var undo atomic.Int32
		q := newRDFix(t)
		q.reg = NewRegistry()
		require.NoError(t, q.reg.Register("job", func() (*DAG, error) {
			return crSaga(&undo, 2, func(n *NodeBuilder) { n.WithCompensationRetries(1) }).Build()
		}))
		_, err := q.a.Enqueue("rw", "job", nil)
		require.NoError(t, err)
		type result struct {
			res DispatchResult
			err error
		}
		done := make(chan result, 1)
		go func() {
			res, err := dispatch(context.Background(), q.a, q.reg, "A", "", "", defaultMaxAttempts)
			done <- result{res, err}
		}()
		synctest.Wait()
		require.EqualValues(t, 1, undo.Load())
		time.Sleep(compensationRetryBackoff / 2) // virtual time
		q.clk.Advance(10 * time.Second)
		item, err := claimForRun(q.b, "B", "", "rw", q.reg.Types())
		require.NoError(t, err)
		a := <-done
		require.ErrorIs(t, a.err, ErrFencedOut)
		require.Equal(t, DispositionSuperseded, a.res.Disposition)
		require.EqualValues(t, 1, undo.Load(), "A did not retry")
		require.Equal(t, Completed, crStatus(t, q.b, "rw", "a"))
		res := DispatchResult{WorkflowID: item.WorkflowID, Type: item.Type, Claimed: true, ClaimSequence: item.claimSeq}
		claim := claimRef{token: item.Token, seq: item.claimSeq}
		res, err = dispatchReady(context.Background(), q.b, q.reg, res, item, claim, defaultMaxAttempts)
		require.Error(t, err)
		require.Equal(t, DispositionFailed, res.Disposition)
		assert.EqualValues(t, 3, undo.Load(), "A ran once, B replayed and retried")
		assert.Equal(t, Compensated, crStatus(t, q.b, "rw", "a"))
	})
}
