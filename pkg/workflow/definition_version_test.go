package workflow

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R8 — caller-supplied semantic definition version.

func dvNoop(context.Context, *WorkflowData) error { return nil }

// goldenLegacyDAGs builds the two graphs whose pre-M26 digests were recorded from the unmodified code at
// 15b89fe: one plain graph and one with an inline and a queued child.
func goldenLegacyDAGs(t *testing.T) (plain, children *DAG) {
	t.Helper()
	b := NewWorkflowBuilder().WithWorkflowID("g1")
	b.AddStartNode("a").WithActionFunc(dvNoop).WithRetries(2)
	b.AddNode("b").WithActionFunc(dvNoop).DependsOn("a").WithCompensationFunc(dvNoop)
	plain, err := b.Build()
	require.NoError(t, err)
	cb := NewWorkflowBuilder().WithWorkflowID("c")
	cb.AddStartNode("x").WithActionFunc(dvNoop)
	child, err := cb.Build()
	require.NoError(t, err)
	pb := NewWorkflowBuilder().WithWorkflowID("p")
	pb.AddSubWorkflow("inline", child)
	pb.AddSubWorkflowQueued("queued", "childType").DependsOn("inline")
	children, err = pb.Build()
	require.NoError(t, err)
	return plain, children
}

// An unversioned graph keeps its pre-M26 digest byte for byte, so every existing journal still resumes.
func TestDefinitionVersion_UnversionedDigestIsByteStable(t *testing.T) {
	plain, children := goldenLegacyDAGs(t)
	assert.Equal(t, "ad1068e63ff0e2d2bc6619ccf118d011bdd98fe016dc76637dca94d4a4ef13f0", plain.DefinitionDigest())
	assert.Equal(t, "fea0b25c956671b23553d26e267eaef968997c598ee20e0e6286df01a316ebcc", children.DefinitionDigest())
	assert.Equal(t, "", plain.DefinitionVersion())
}

func versionedPlain(t *testing.T, version string) *DAG {
	t.Helper()
	b := NewWorkflowBuilder().WithWorkflowID("g1").WithDefinitionVersion(version)
	b.AddStartNode("a").WithActionFunc(dvNoop).WithRetries(2)
	b.AddNode("b").WithActionFunc(dvNoop).DependsOn("a").WithCompensationFunc(dvNoop)
	d, err := b.Build()
	require.NoError(t, err)
	return d
}

func TestDefinitionVersion_JoinsTheDigest(t *testing.T) {
	plain, _ := goldenLegacyDAGs(t)
	v1, v1again, v2 := versionedPlain(t, "v1"), versionedPlain(t, "v1"), versionedPlain(t, "v2")
	assert.Equal(t, "v1", v1.DefinitionVersion())
	assert.Equal(t, v1.DefinitionDigest(), v1again.DefinitionDigest(), "deterministic across rebuilds")
	assert.NotEqual(t, plain.DefinitionDigest(), v1.DefinitionDigest(), "a version changes the identity")
	assert.NotEqual(t, v1.DefinitionDigest(), v2.DefinitionDigest(), "a version bump changes the identity")

	// The structure still counts under a version.
	b := NewWorkflowBuilder().WithWorkflowID("g1").WithDefinitionVersion("v1")
	b.AddStartNode("a").WithActionFunc(dvNoop).WithRetries(3)
	b.AddNode("b").WithActionFunc(dvNoop).DependsOn("a").WithCompensationFunc(dvNoop)
	other, err := b.Build()
	require.NoError(t, err)
	assert.NotEqual(t, v1.DefinitionDigest(), other.DefinitionDigest())
}

func TestDefinitionVersion_Validation(t *testing.T) {
	for name, v := range map[string]string{
		"empty":         "",
		"too long":      strings.Repeat("x", MaxDefinitionVersionLen+1),
		"invalid utf-8": "v\xff",
		"control char":  "v1\n",
	} {
		t.Run(name, func(t *testing.T) {
			b := NewWorkflowBuilder().WithDefinitionVersion(v)
			b.AddStartNode("a").WithActionFunc(dvNoop)
			_, err := b.Build()
			require.ErrorIs(t, err, ErrValidation)
		})
	}
	b := NewWorkflowBuilder().WithDefinitionVersion(strings.Repeat("x", MaxDefinitionVersionLen))
	b.AddStartNode("a").WithActionFunc(dvNoop)
	_, err := b.Build()
	require.NoError(t, err, "exactly the limit is accepted")
}

func inlineParent(t *testing.T, child *DAG, expect string) (*DAG, error) {
	t.Helper()
	pb := NewWorkflowBuilder().WithWorkflowID("p")
	n := pb.AddSubWorkflow("inline", child)
	if expect != "" {
		n.WithExpectedChildVersion(expect)
	}
	return pb.Build()
}

func childAt(t *testing.T, version string) *DAG {
	t.Helper()
	cb := NewWorkflowBuilder().WithWorkflowID("c")
	if version != "" {
		cb.WithDefinitionVersion(version)
	}
	cb.AddStartNode("x").WithActionFunc(dvNoop)
	d, err := cb.Build()
	require.NoError(t, err)
	return d
}

// A versioned inline child joins its parent's identity, recursively; an unversioned one does not.
func TestDefinitionVersion_InlineChildIdentity(t *testing.T) {
	plainParent, err := inlineParent(t, childAt(t, ""), "")
	require.NoError(t, err)
	p1, err := inlineParent(t, childAt(t, "c1"), "")
	require.NoError(t, err)
	p2, err := inlineParent(t, childAt(t, "c2"), "")
	require.NoError(t, err)
	assert.Equal(t, plainParent.structuralDigest(), plainParent.DefinitionDigest(), "no version anywhere: structural digest")
	assert.NotEqual(t, plainParent.DefinitionDigest(), p1.DefinitionDigest())
	assert.NotEqual(t, p1.DefinitionDigest(), p2.DefinitionDigest(), "bumping only the inline child's version changes the parent")

	// Two levels: a grandchild's bump reaches the root.
	mid := func(gc *DAG) *DAG {
		d, err := inlineParent(t, gc, "")
		require.NoError(t, err)
		return d
	}
	r1, err := inlineParent(t, mid(childAt(t, "g1")), "")
	require.NoError(t, err)
	r2, err := inlineParent(t, mid(childAt(t, "g2")), "")
	require.NoError(t, err)
	assert.NotEqual(t, r1.DefinitionDigest(), r2.DefinitionDigest())

	_, err = inlineParent(t, childAt(t, "c1"), "c1")
	require.NoError(t, err)
	_, err = inlineParent(t, childAt(t, "c2"), "c1")
	require.ErrorIs(t, err, ErrDefinitionChanged, "an inline pin is checked at build")
	_, err = inlineParent(t, childAt(t, ""), "c1")
	require.ErrorIs(t, err, ErrDefinitionChanged)
}

func TestDefinitionVersion_ExpectedChildVersionOnlyOnSubWorkflows(t *testing.T) {
	b := NewWorkflowBuilder()
	b.AddStartNode("a").WithActionFunc(dvNoop).WithExpectedChildVersion("v1")
	_, err := b.Build()
	require.ErrorIs(t, err, ErrValidation)

	b = NewWorkflowBuilder()
	b.AddSubWorkflowQueued("q", "t").WithExpectedChildVersion("")
	_, err = b.Build()
	require.ErrorIs(t, err, ErrValidation, "an empty pin is refused")
}

// A queued child's pin is part of the parent's identity.
func TestDefinitionVersion_QueuedPinJoinsParentIdentity(t *testing.T) {
	build := func(pin string) *DAG {
		pb := NewWorkflowBuilder().WithWorkflowID("p")
		n := pb.AddSubWorkflowQueued("queued", "childType")
		if pin != "" {
			n.WithExpectedChildVersion(pin)
		}
		d, err := pb.Build()
		require.NoError(t, err)
		return d
	}
	unpinned, v1, v2 := build(""), build("v1"), build("v2")
	assert.Equal(t, unpinned.structuralDigest(), unpinned.DefinitionDigest())
	assert.NotEqual(t, unpinned.DefinitionDigest(), v1.DefinitionDigest())
	assert.NotEqual(t, v1.DefinitionDigest(), v2.DefinitionDigest())
}

// A graph that contains itself through an inline child (only constructible by bypassing the builder) is refused
// by the identity computation rather than recursing forever.
func TestDefinitionVersion_SelfContainingGraphIsRefused(t *testing.T) {
	d := childAt(t, "v1")
	d.nodes["self"] = &Node{name: "self", action: &subWorkflowAction{nodeName: "self", child: d}}
	_, err := d.definitionIdentity(map[*DAG]identity{}, map[*DAG]bool{})
	require.ErrorIs(t, err, ErrValidation)
	assert.Contains(t, err.Error(), "contains itself", "refused as a cycle, not only by the depth cap")
	assert.True(t, strings.HasPrefix(d.DefinitionDigest(), errIdentityUnavailable.Error()))
	assert.True(t, d.usesDefinitionIdentity())
}

// resumeFixture drives a two-node run (a, then b) whose first drive fails at b, leaving a durable journal with
// a Completed. aN/bN/compN count action and compensation calls.
type resumeFixture struct {
	store          WorkflowStore
	aN, bN, compN  atomic.Int32
	failB          atomic.Bool
	onA, onB       func(*WorkflowData)
	compensatesOnA bool
}

func (f *resumeFixture) workflow(t *testing.T, version string) *Workflow {
	t.Helper()
	b := NewWorkflowBuilder().WithWorkflowID("dv-run").WithStore(f.store)
	if version != "" {
		b.WithDefinitionVersion(version)
	}
	a := b.AddStartNode("a").WithAction(ActionFunc(func(_ context.Context, d *WorkflowData) error {
		f.aN.Add(1)
		if f.onA != nil {
			f.onA(d)
		}
		return nil
	}))
	if f.compensatesOnA {
		a.WithCompensation(ActionFunc(func(context.Context, *WorkflowData) error {
			f.compN.Add(1)
			return nil
		}))
	}
	b.AddNode("b").DependsOn("a").WithAction(ActionFunc(func(_ context.Context, d *WorkflowData) error {
		f.bN.Add(1)
		if f.onB != nil {
			f.onB(d)
		}
		if f.failB.Load() {
			return errors.New("b fails")
		}
		return nil
	}))
	w, err := FromBuilder(b)
	require.NoError(t, err)
	return w
}

func newDVStore(t *testing.T) *SQLiteStore {
	t.Helper()
	s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "dv.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // cleanup
	return s
}

// A version bump refuses the resume before any action runs; the same version resumes.
func TestDefinitionVersion_BumpRefusesResumeBeforeAnyAction(t *testing.T) {
	for name, store := range map[string]func(*testing.T) WorkflowStore{
		"sqlite":   func(t *testing.T) WorkflowStore { return newDVStore(t) },
		"inmemory": func(*testing.T) WorkflowStore { return NewInMemoryStore() },
	} {
		t.Run(name, func(t *testing.T) {
			f := &resumeFixture{store: store(t)}
			f.failB.Store(true)
			require.Error(t, f.workflow(t, "v1").Execute(context.Background()))
			require.EqualValues(t, 1, f.aN.Load())
			require.EqualValues(t, 1, f.bN.Load())

			err := f.workflow(t, "v2").Execute(context.Background())
			var mm *DefinitionMismatchError
			require.ErrorAs(t, err, &mm)
			assert.Equal(t, "v2", mm.CurrentVersion)
			assert.NotEmpty(t, mm.PersistedDigest)
			assert.EqualValues(t, 1, f.aN.Load(), "nothing ran under the changed version")
			assert.EqualValues(t, 1, f.bN.Load(), "nothing ran under the changed version")

			// The same version passes the guard (a failed run is terminal, so nothing is re-driven either way).
			err = f.workflow(t, "v1").Execute(context.Background())
			require.False(t, errors.Is(err, ErrDefinitionChanged), "the same version is accepted: %v", err)
			assert.EqualValues(t, 1, f.aN.Load(), "a completed and is not re-run")
		})
	}
}

// A run persisted mid-rollback is refused before any compensation runs.
func TestDefinitionVersion_BumpRefusesRollbackResumeBeforeCompensation(t *testing.T) {
	store := newDVStore(t)
	f := &resumeFixture{store: store, compensatesOnA: true}
	f.failB.Store(true)
	require.Error(t, f.workflow(t, "v1").Execute(context.Background()))
	require.EqualValues(t, 1, f.compN.Load(), "the first drive rolled a back")

	// Re-arm a mid-rollback journal: a Completed, rolling back.
	data, err := store.Load("dv-run")
	require.NoError(t, err)
	data.SetNodeStatus("a", Completed)
	data.SetRollingBack(true)
	require.NoError(t, store.Save(data))

	err = f.workflow(t, "v2").Execute(context.Background())
	require.ErrorIs(t, err, ErrDefinitionChanged)
	assert.EqualValues(t, 1, f.compN.Load(), "no compensation ran under the changed version")

	_ = f.workflow(t, "v1").Execute(context.Background()) //nolint:errcheck // the rollback's own verdict is not under test
	assert.EqualValues(t, 2, f.compN.Load(), "the same version resumes the rollback")
}

// legacyJournal saves a journal with progress (a Completed) and NO definition digest: a run recorded before the
// digest guard existed.
func legacyJournal(t *testing.T, store WorkflowStore, completed string) {
	t.Helper()
	d := NewWorkflowData("dv-run")
	d.SetNodeStatus(completed, Completed)
	require.NoError(t, store.Save(d))
	got, err := store.Load("dv-run")
	require.NoError(t, err)
	_, has := got.Get(defDigestKey)
	require.False(t, has, "fixture: the legacy journal carries no digest")
}

// A legacy journal with progress is not adopted by a versioned definition without an explicit decision; an
// unversioned definition keeps resuming it as before.
func TestDefinitionVersion_LegacyJournalNeedsExplicitAdoption(t *testing.T) {
	store := newDVStore(t)
	legacyJournal(t, store, "a")
	f := &resumeFixture{store: store}

	err := f.workflow(t, "v1").Execute(context.Background())
	var mm *DefinitionMismatchError
	require.ErrorAs(t, err, &mm)
	assert.Equal(t, "", mm.PersistedDigest)
	assert.Contains(t, mm.Error(), "before any definition digest was recorded")
	assert.EqualValues(t, 0, f.aN.Load()+f.bN.Load(), "nothing ran")

	f2 := &resumeFixture{store: store}
	require.NoError(t, f2.workflow(t, "").Execute(context.Background()), "an unversioned definition resumes the legacy journal")
	assert.EqualValues(t, 0, f2.aN.Load(), "a was already complete")
	assert.EqualValues(t, 1, f2.bN.Load())
}

// An accepted adoption is persisted with its new identity before any node runs.
func TestDefinitionVersion_AcceptedAdoptionIsPersistedBeforeAnyNode(t *testing.T) {
	store := newDVStore(t)
	// b made the progress, so a — the first node to run, before any level checkpoint — observes the store.
	legacyJournal(t, store, "b")
	f := &resumeFixture{store: store}
	var seen DefinitionMismatch
	var persistedAtA any
	f.onA = func(*WorkflowData) {
		d, err := store.Load("dv-run")
		require.NoError(t, err)
		persistedAtA, _ = d.Get(defDigestKey)
	}
	w := f.workflow(t, "v1").WithDefinitionMigration(func(mm DefinitionMismatch, _ *WorkflowData) error {
		seen = mm
		return nil
	})
	require.NoError(t, w.Execute(context.Background()))
	assert.Equal(t, "", seen.PersistedDigest)
	assert.Equal(t, "v1", seen.CurrentVersion)
	assert.Equal(t, w.dag.DefinitionDigest(), persistedAtA, "the adopted identity was durable before any node ran")
	assert.EqualValues(t, 0, f.bN.Load(), "b was already complete")

	// The adopted journal now resumes under v1 without the handler.
	f.failB.Store(false)
	require.NoError(t, f.workflow(t, "v1").Execute(context.Background()))
}

// A data-only seed (no node progress) is a fresh run, not a legacy journal.
func TestDefinitionVersion_DataOnlySeedIsFresh(t *testing.T) {
	store := newDVStore(t)
	seed := NewWorkflowData("dv-run")
	seed.Set("input", "x")
	seed.SetNodeStatus("a", Pending) // a Pending status is not progress
	require.NoError(t, store.Save(seed))
	f := &resumeFixture{store: store}
	require.NoError(t, f.workflow(t, "v1").Execute(context.Background()))
	assert.EqualValues(t, 1, f.aN.Load())
}

// --- queued children -------------------------------------------------------------------------------------

func versionedChildRegistry(t *testing.T, version string, ran *atomic.Int32) *Registry {
	t.Helper()
	reg := NewRegistry()
	require.NoError(t, reg.Register("childType", func() (*DAG, error) {
		cb := NewWorkflowBuilder()
		if version != "" {
			cb.WithDefinitionVersion(version)
		}
		cb.AddStartNode("produce").WithAction(ActionFunc(func(_ context.Context, d *WorkflowData) error {
			ran.Add(1)
			d.Set("result", "ok")
			return nil
		}))
		return cb.Build()
	}))
	return reg
}

func pinnedParent(t *testing.T, s *SQLiteStore, reg *Registry, pin string) *Workflow {
	t.Helper()
	pb := NewWorkflowBuilder().WithWorkflowID("parent-wf")
	pb.AddSubWorkflowQueued("sub", "childType").WithResult("result", "result").WithExpectedChildVersion(pin)
	pdag, err := pb.Build()
	require.NoError(t, err)
	pw := newWorkflowForTest(s)
	pw.WorkflowID = "parent-wf"
	pw.dag = pdag
	pw.registry = reg
	return pw
}

func childPin(t *testing.T, s *SQLiteStore, id string) (string, bool) {
	t.Helper()
	var pin *string
	err := s.db.QueryRow(`SELECT child_version FROM work_queue WHERE workflow_id=?`, id).Scan(&pin)
	require.NoError(t, err)
	if pin == nil {
		return "", false
	}
	return *pin, true
}

func featureEnabled(t *testing.T, s *SQLiteStore, name string) bool {
	t.Helper()
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM engine_features WHERE name=?`, name).Scan(&n))
	return n == 1
}

// The parent pins the child's version on its queue row; a worker that builds the pinned version runs it.
func TestQueuedChildPin_PersistedAndHonoured(t *testing.T) {
	s := mkQueueStore(t)
	var ran atomic.Int32
	reg := versionedChildRegistry(t, "c1", &ran)
	pw := pinnedParent(t, s, reg, "c1")
	require.ErrorIs(t, pw.Execute(context.Background()), ErrSuspended)

	childID := SubWorkflowChildID("parent-wf", "sub")
	pin, ok := childPin(t, s, childID)
	require.True(t, ok)
	assert.Equal(t, "c1", pin)
	assert.True(t, featureEnabled(t, s, featureChildVersion), "a pinned child enables the feature")

	_, err := RunNext(context.Background(), s, reg, "worker")
	require.NoError(t, err)
	assert.EqualValues(t, 1, ran.Load())
	require.NoError(t, pw.Execute(context.Background()))
}

// A worker whose registry builds another version fails the pinned child before any of its actions run.
func TestQueuedChildPin_IncompatibleWorkerFailsTheChildBeforeAnyAction(t *testing.T) {
	s := mkQueueStore(t)
	var parentRan, workerRan atomic.Int32
	pw := pinnedParent(t, s, versionedChildRegistry(t, "c1", &parentRan), "c1")
	require.ErrorIs(t, pw.Execute(context.Background()), ErrSuspended)

	ran, err := RunNext(context.Background(), s, versionedChildRegistry(t, "c2", &workerRan), "worker")
	require.True(t, ran)
	var mm *ChildVersionMismatchError
	require.ErrorAs(t, err, &mm)
	assert.Equal(t, "c1", mm.Expected)
	assert.Equal(t, "c2", mm.Actual)
	assert.ErrorIs(t, err, ErrDefinitionChanged)
	assert.EqualValues(t, 0, workerRan.Load(), "no child action ran")

	st, err := s.WorkflowStatus(SubWorkflowChildID("parent-wf", "sub"))
	require.NoError(t, err)
	assert.Equal(t, "failed", st.State)
}

// The parent refuses to spawn a child its own registry builds at another version: nothing is enqueued.
func TestQueuedChildPin_ParentRefusesAMismatchedRegistryBeforeEnqueue(t *testing.T) {
	s := mkQueueStore(t)
	var ran atomic.Int32
	pw := pinnedParent(t, s, versionedChildRegistry(t, "c2", &ran), "c1")
	err := pw.Execute(context.Background())
	var mm *ChildVersionMismatchError
	require.ErrorAs(t, err, &mm, "got %v", err)

	var n int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM work_queue`).Scan(&n))
	assert.Zero(t, n, "nothing was enqueued")
	assert.False(t, featureEnabled(t, s, featureChildVersion))
}

// The durable pin is authoritative: a re-drive whose definition pins another version is refused.
func TestQueuedChildPin_DurablePinIsAuthoritative(t *testing.T) {
	s := mkQueueStore(t)
	var ran atomic.Int32
	reg := versionedChildRegistry(t, "c1", &ran)
	_, err := s.EnqueueSubWorkflow(SubWorkflowChildID("parent-wf", "sub"), "childType", nil, "parent-wf", completionSignalName("sub"), 1)
	require.NoError(t, err)
	err = pinnedParent(t, s, reg, "c1").Execute(context.Background())
	require.ErrorIs(t, err, ErrDefinitionChanged, "an unpinned durable child is not reinterpreted as pinned")
	assert.Contains(t, err.Error(), "durable pin is authoritative")
}

// Unpinned children and duplicate enqueues leave the feature off; the store keeps opening for M26 R1 binaries.
func TestQueuedChildPin_OnlyAnInsertedPinEnablesTheFeature(t *testing.T) {
	s := mkQueueStore(t)
	_, err := s.EnqueueSubWorkflow("child-a", "childType", nil, "parent-wf", "sig", 1)
	require.NoError(t, err)
	assert.False(t, featureEnabled(t, s, featureChildVersion))
	_, ok := childPin(t, s, "child-a")
	assert.False(t, ok)

	queued, err := s.enqueueSubWorkflow("child-a", "childType", nil, "parent-wf", "sig", 1, "v1", nil, false, nil)
	require.NoError(t, err)
	assert.False(t, queued)
	assert.False(t, featureEnabled(t, s, featureChildVersion), "a no-op duplicate does not enable the feature")

	queued, err = s.enqueueSubWorkflow("child-b", "childType", nil, "parent-wf", "sig", 1, "v1", nil, false, nil)
	require.NoError(t, err)
	assert.True(t, queued)
	assert.True(t, featureEnabled(t, s, featureChildVersion))
}

// A pre-M26 binary's claim (attempts bumped, claim_rev not) of a pinned child aborts; of an unpinned row it
// still succeeds. An R8 claim of the pinned child succeeds.
func TestQueuedChildPin_PreM26ClaimOfAPinnedChildIsRefused(t *testing.T) {
	s := mkQueueStore(t)
	_, err := s.enqueueSubWorkflow("pinned", "childType", nil, "parent-wf", "sig", 1, "v1", nil, false, nil)
	require.NoError(t, err)
	_, err = s.EnqueueSubWorkflow("unpinned", "childType", nil, "parent-wf", "sig2", 1)
	require.NoError(t, err)

	const preM26Claim = `UPDATE work_queue SET state='claimed', attempts=attempts+1, parked=NULL, updated_at=1 WHERE workflow_id=? AND state='pending'`
	_, err = s.db.Exec(preM26Claim, "pinned")
	require.Error(t, err)
	assert.Contains(t, err.Error(), sqlPinnedClaimMsg)
	_, err = s.db.Exec(preM26Claim, "unpinned")
	require.NoError(t, err)

	const preM26Reclaim = `UPDATE work_queue SET attempts=attempts+1 WHERE workflow_id=?`
	_, err = s.db.Exec(preM26Reclaim, "pinned")
	require.Error(t, err, "a reclaim-shaped bump is refused too")

	item, err := s.ClaimNext("worker", "childType")
	require.NoError(t, err)
	assert.Equal(t, "pinned", item.WorkflowID)
	assert.Equal(t, "v1", item.childVersion)
}

// An M26 binary that predates R8 refuses to open a store with a pinned child.
func TestQueuedChildPin_PreR8BinaryRefusesTheStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	s, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err)
	_, err = s.enqueueSubWorkflow("pinned", "childType", nil, "parent-wf", "sig", 1, "v1", nil, false, nil)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	again, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err, "an R8 binary reopens it")
	require.NoError(t, again.Close())

	delete(knownEngineFeatures, featureChildVersion)
	t.Cleanup(func() { knownEngineFeatures[featureChildVersion] = true })
	_, err = NewSQLiteStore(path, WithMultiProcess())
	require.ErrorIs(t, err, ErrStoreFeatureUnsupported)
}

// A pinned child whose owner died is reclaimed by another R8 worker: the reclaim bumps claim_rev too.
func TestQueuedChildPin_ReclaimAfterLapse(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	_, err := h[0].enqueueSubWorkflow("pinned", "childType", nil, "parent-wf", "sig", 1, "v1", nil, false, nil)
	require.NoError(t, err)
	first, err := h[0].ClaimNext("A", "childType")
	require.NoError(t, err)
	clk.Advance(6 * time.Second) // A dies past its TTL
	again, err := h[1].ClaimNext("B", "childType")
	require.NoError(t, err)
	assert.Equal(t, "pinned", again.WorkflowID)
	assert.Equal(t, "v1", again.childVersion)
	assert.Greater(t, again.Token, first.Token)
}

// Deep inline nesting still builds (no depth limit was added for unversioned graphs), and a versioned leaf shared
// at several depths reaches the root's identity.
func TestDefinitionVersion_DeepAndSharedInlineChildren(t *testing.T) {
	wrap := func(children ...*DAG) *DAG {
		pb := NewWorkflowBuilder()
		for i, c := range children {
			pb.AddSubWorkflow("inline"+strings.Repeat("x", i), c)
		}
		d, err := pb.Build()
		require.NoError(t, err)
		return d
	}
	d := childAt(t, "")
	for i := 0; i < maxSubWorkflowDepthCap+100; i++ {
		d = wrap(d)
	}
	assert.Equal(t, d.structuralDigest(), d.DefinitionDigest(), "an unversioned deep graph keeps its structural digest")

	rootFor := func(leafVersion string) string {
		leaf := childAt(t, leafVersion)
		deep := leaf
		for i := 0; i < 50; i++ {
			deep = wrap(deep)
		}
		return wrap(leaf, deep).DefinitionDigest() // the same leaf at depth 1 and depth 51
	}
	assert.NotEqual(t, rootFor("l1"), rootFor("l2"))
}
