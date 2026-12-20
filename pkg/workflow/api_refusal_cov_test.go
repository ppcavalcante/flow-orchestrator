package workflow

// Coverage round (pkg/workflow 90% floor): argument and configuration refusals of the public API.
// Each refusal is asserted by its sentinel (errors.Is), and where the call could have written
// something, by re-reading that nothing was written.

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCov_Dispatch_NilStoreOrRegistryIsRefused(t *testing.T) {
	ctx := context.Background()
	s := mkSQLiteCovStore(t, WithMultiProcess())
	reg := NewRegistry()
	queued, err := s.EnqueueForHost("wf", "typ", nil, "h")
	require.NoError(t, err)
	require.True(t, queued)

	for name, call := range map[string]func() (bool, error){
		"RunNextForHost nil store":     func() (bool, error) { return RunNextForHost(ctx, nil, reg, "o", "h") },
		"RunNextForHost nil registry":  func() (bool, error) { return RunNextForHost(ctx, s, nil, "o", "h") },
		"RunSpecificForHost nil store": func() (bool, error) { return RunSpecificForHost(ctx, nil, reg, "o", "h", "wf") },
		"RunSpecificForHost nil reg":   func() (bool, error) { return RunSpecificForHost(ctx, s, nil, "o", "h", "wf") },
		"RunSpecific nil registry":     func() (bool, error) { return RunSpecific(ctx, s, nil, "o", "wf") },
		"RunNextResult nil registry": func() (bool, error) {
			r, e := RunNextResult(ctx, s, nil, "o")
			return r.Claimed, e
		},
	} {
		ran, err := call()
		require.ErrorIs(t, err, ErrValidation, name)
		require.False(t, ran, name)
	}
	sub, err := s.InspectSubmission("wf")
	require.NoError(t, err)
	require.Equal(t, "pending", sub.State, "no refused dispatch claimed the run")
	require.Equal(t, 0, sub.Attempts)
}

func TestCov_Registry_NilInputFactoryIsNotRegistered(t *testing.T) {
	reg := NewRegistry()
	require.ErrorIs(t, reg.RegisterWithInput("typ", nil), ErrValidation)
	// The refused registration did not take the type: a valid one still can.
	require.NoError(t, reg.RegisterWithInput("typ", func([]byte) (*DAG, error) { return nil, nil }))
}

func TestCov_Stores_NilOrAnonymousDataIsRefused(t *testing.T) {
	mem := NewInMemoryStore()
	require.ErrorIs(t, mem.Save(nil), ErrValidation)
	require.ErrorIs(t, mem.Save(NewWorkflowData("")), ErrValidation)
	ids, err := mem.ListWorkflows()
	require.NoError(t, err)
	require.Empty(t, ids)

	fb, err := NewFlatBuffersStore(t.TempDir())
	require.NoError(t, err)
	require.ErrorIs(t, fb.SaveCheckpoint(nil), ErrValidation)
	require.ErrorIs(t, fb.SaveCheckpoint(NewWorkflowData("../escape")), ErrValidation)
	require.ErrorIs(t, fb.Sync("../escape"), ErrValidation)
	ids, err = fb.ListWorkflows()
	require.NoError(t, err)
	require.Empty(t, ids)

	sq := mkSQLiteCovStore(t)
	require.ErrorIs(t, sq.Save(nil), ErrValidation)
	require.ErrorIs(t, sq.SaveCheckpoint(nil), ErrValidation)
	require.ErrorIs(t, sq.SaveDeltaCheckpoint(ChangeSet{Nodes: []string{"n"}}, nil), ErrValidation)
	ids, err = sq.ListWorkflows()
	require.NoError(t, err)
	require.Empty(t, ids)
}

func TestCov_SQLite_MultiProcessOnlySurfaceRefusesAPlainStore(t *testing.T) {
	s := mkSQLiteCovStore(t)
	ctx := context.Background()
	_, err := s.InspectSubmission("wf")
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.ListSubmissions(nil, 10, nil)
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.ScheduleState(ctx, "sch")
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.SlotDecisions(ctx, "sch", 0, 10)
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.Claim(ctx, "wf", "owner")
	require.ErrorIs(t, err, ErrValidation)
	require.ErrorIs(t, s.Renew("wf", 1), ErrValidation)
	require.ErrorIs(t, s.Release("wf", 1), ErrValidation)
}

func TestCov_SQLite_QueueArgumentRefusals(t *testing.T) {
	s := mkSQLiteCovStore(t, WithMultiProcess())
	ctx := context.Background()

	_, err := s.InspectSubmission("../bad")
	require.ErrorIs(t, err, ErrValidation)
	require.ErrorIs(t, s.RequireBusinessKey(ctx, ""), ErrValidation)
	_, err = s.EnqueueSubWorkflow("child", "", nil, "parent", "done", 0)
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.EnqueueSubWorkflow("child", "typ", nil, "parent", "done", -1)
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.EnqueueForHost("wf", "", nil, "host")
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.ClaimNext("")
	require.ErrorIs(t, err, ErrValidation)
	page, err := s.ListSubmissions(nil, 0, nil)
	require.NoError(t, err)
	require.Empty(t, page.Items, "no refused call queued anything")

	// An over-large page limit is clamped to the maximum, not refused: with MaxSubmissionPageLimit+1
	// submissions, a request for that many returns exactly the maximum and a cursor to the rest.
	_, err = s.Enqueue("wf-seed", "typ", nil)
	require.NoError(t, err)
	_, err = s.db.ExecContext(context.Background(), `
		WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < ?)
		INSERT INTO work_queue(workflow_id, type, input, enqueued_at, state, attempts, updated_at)
		SELECT printf('wf-%05d', x), type, input, enqueued_at, state, attempts, updated_at
		FROM work_queue, c WHERE workflow_id = 'wf-seed'`, MaxSubmissionPageLimit)
	require.NoError(t, err)
	page, err = s.ListSubmissions(nil, MaxSubmissionPageLimit+1, nil)
	require.NoError(t, err)
	require.Len(t, page.Items, MaxSubmissionPageLimit, "the limit is clamped to the maximum")
	require.NotNil(t, page.Next, "the clamped page points at the remaining submission")
}

// A lease TTL so large that its expiry arithmetic could overflow is refused before the store
// creates anything on disk.
func TestCov_SQLite_LeaseTTLTooLargeIsRefusedBeforeCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ttl", "wf.db")
	s, err := NewSQLiteStore(path, WithMultiProcess(), WithLeaseHeartbeat(0), WithLeaseTTL(time.Duration(1<<62)+time.Hour))
	require.Nil(t, s)
	require.ErrorIs(t, err, ErrValidation)
	require.Contains(t, err.Error(), "too large")
	_, statErr := os.Stat(filepath.Dir(path))
	require.True(t, os.IsNotExist(statErr), "nothing was created on disk")
}

func TestCov_Builder_MisplacedNodeOptionsFailBuild(t *testing.T) {
	noop := ActionFunc(func(context.Context, *WorkflowData) error { return nil })
	build := func(configure func(b *WorkflowBuilder)) error {
		b := NewWorkflowBuilder().WithWorkflowID("p")
		configure(b)
		_, err := b.Build()
		return err
	}

	require.ErrorIs(t, build(func(b *WorkflowBuilder) {
		b.AddStartNode("n").WithAction(noop).WithInput(map[string]any{"k": 1})
	}), ErrValidation, "WithInput on a plain node")
	require.ErrorIs(t, build(func(b *WorkflowBuilder) {
		b.AddStartNode("n").WithAction(noop).WithResult("pk", "ck")
	}), ErrValidation, "WithResult on a plain node")
	require.ErrorIs(t, build(func(b *WorkflowBuilder) {
		b.AddStartNode("n").WithAction(noop).WithBranchRetries(2, time.Millisecond)
	}), ErrValidation, "WithBranchRetries on a plain node")

	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	require.ErrorIs(t, build(func(b *WorkflowBuilder) {
		b.AddSubWorkflowQueued("q", "child").WithInput(cyclic)
	}), ErrValidation, "a cyclic queued input")
	err := build(func(b *WorkflowBuilder) {
		b.AddSubWorkflowQueued("q", "child").WithInput(map[string]any{"x": math.Inf(1)})
	})
	require.ErrorIs(t, err, ErrValidation, "an unencodable queued input")
	require.Contains(t, err.Error(), "cannot encode sub-workflow input")

	// An empty input map is no input: the build succeeds and the node carries none.
	b := NewWorkflowBuilder().WithWorkflowID("p")
	b.AddSubWorkflowQueued("q", "child").WithInput(map[string]any{})
	dag, err := b.Build()
	require.NoError(t, err)
	node, ok := dag.GetNode("q")
	require.True(t, ok)
	q, isQueued := node.action.(*queueSubWorkflowAction)
	require.True(t, isQueued)
	require.Nil(t, q.input, "an empty input map seeds no input")

	// A ready-mode child cannot run as an inline sub-workflow.
	cb := NewWorkflowBuilder().WithWorkflowID("c").WithExecutionMode(DurableReadyNodes)
	cb.AddStartNode("x").WithAction(noop)
	child, err := cb.Build()
	require.NoError(t, err)
	err = build(func(b *WorkflowBuilder) { b.AddSubWorkflow("sub", child) })
	require.ErrorIs(t, err, ErrValidation)
	require.True(t, strings.Contains(err.Error(), "DurableReadyNodes"), err.Error())
}

func TestCov_SlotReason_String(t *testing.T) {
	for r, want := range map[SlotReason]string{
		SlotCreated:       "created",
		SlotJoined:        "joined",
		SlotSkippedByCap:  "skipped-by-cap",
		SlotHeldByCap:     "held-by-cap",
		SlotDuplicate:     "duplicate",
		SlotPausedInvalid: "paused-invalid",
		SlotReason(0):     "SlotReason(0)",
		SlotReason(200):   "SlotReason(200)",
	} {
		require.Equal(t, want, r.String())
	}
}
