package workflow

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R8 review regressions (live reviewer, round 1).

const (
	envR8Role = "FLOW_R8_CRASH_ROLE"
	envR8DB   = "FLOW_R8_CRASH_DB"
)

// TestR8CrashEntry is the subprocess half of the crash tests: it drives the run and exits inside the first
// action, before any checkpoint. It does nothing unless envR8Role is set.
func TestR8CrashEntry(t *testing.T) {
	role := os.Getenv(envR8Role)
	if role == "" {
		t.Skip("subprocess entry")
	}
	store, err := NewSQLiteStore(os.Getenv(envR8DB))
	require.NoError(t, err)
	f := &resumeFixture{store: store}
	f.onA = func(*WorkflowData) { os.Exit(3) } // the process dies with a's effect done, nothing checkpointed
	w := f.workflow(t, "v1")
	if role == "migrate" {
		w.WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { return nil })
	}
	_ = w.Execute(context.Background()) //nolint:errcheck // unreachable: the action exits
	t.Fatal("the action should have exited the process")
}

func crashSubprocess(t *testing.T, role, db string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run", "^TestR8CrashEntry$") //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), envR8Role+"="+role, envR8DB+"="+db)
	err := cmd.Run()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "the subprocess must die in the action")
	require.Equal(t, 3, exit.ExitCode())
}

// Blocker 1: a versioned first drive binds its identity before any action, so a crash before the first checkpoint
// does not let another version start the same run afresh.
func TestR8_FirstDriveBindsIdentityBeforeAnyAction(t *testing.T) {
	db := filepath.Join(t.TempDir(), "crash.db")
	crashSubprocess(t, "fresh", db)

	store, err := NewSQLiteStore(db)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() }) //nolint:errcheck // cleanup
	f := &resumeFixture{store: store}
	err = f.workflow(t, "v2").Execute(context.Background())
	require.ErrorIs(t, err, ErrDefinitionChanged)
	assert.Zero(t, f.aN.Load()+f.bN.Load(), "nothing ran under the other version")

	f1 := &resumeFixture{store: store}
	require.NoError(t, f1.workflow(t, "v1").Execute(context.Background()), "the bound version resumes")
}

// A crash right after an accepted migration leaves the migrated pair, which the new version then resumes.
func TestR8_CrashAfterAcceptedMigrationKeepsTheMigratedPair(t *testing.T) {
	db := filepath.Join(t.TempDir(), "crash.db")
	pre, err := NewSQLiteStore(db)
	require.NoError(t, err)
	legacyJournal(t, pre, "b")
	require.NoError(t, pre.Close())
	crashSubprocess(t, "migrate", db)

	store, err := NewSQLiteStore(db)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() }) //nolint:errcheck // cleanup
	f := &resumeFixture{store: store}
	require.NoError(t, f.workflow(t, "v1").Execute(context.Background()), "v1 resumes without a handler")
	assert.EqualValues(t, 1, f.aN.Load())
}

// Blocker 2: a worker whose claim was superseded while it built the graph is refused before any action.
func TestR8_StaleWorkerIsRefusedBeforeAnyAction(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	a, b := h[0], h[1]
	_, err := a.Enqueue("job-1", "job", nil)
	require.NoError(t, err)
	var ran atomic.Int32
	reg := NewRegistry()
	require.NoError(t, reg.Register("job", func() (*DAG, error) {
		// A is building the graph when its lease lapses and B reclaims the run.
		clk.Advance(6 * time.Second)
		_, cerr := b.ClaimNext("B", "job")
		require.NoError(t, cerr)
		nb := NewWorkflowBuilder()
		nb.AddStartNode("a").WithAction(countingAction(&ran))
		return nb.Build()
	}))
	_, err = RunNext(context.Background(), a, reg, "A")
	require.ErrorIs(t, err, ErrFencedOut)
	assert.Zero(t, ran.Load(), "the stale worker ran nothing")
}

// Blocker 3: a child row inserted concurrently, after the parent's read and before its insert, is validated
// rather than silently accepted.
func TestR8_ConcurrentUnpinnedChildInsertIsRefused(t *testing.T) {
	s := mkQueueStore(t)
	childID := SubWorkflowChildID("parent-wf", "sub")
	var raced atomic.Bool
	reg := NewRegistry()
	require.NoError(t, reg.Register("childType", func() (*DAG, error) {
		if raced.CompareAndSwap(false, true) { // another writer wins the insert while the parent builds the child
			_, err := s.EnqueueSubWorkflow(childID, "childType", nil, "parent-wf", completionSignalName("sub"), 1)
			require.NoError(t, err)
		}
		cb := NewWorkflowBuilder().WithDefinitionVersion("c1")
		cb.AddStartNode("produce").WithActionFunc(dvNoop)
		return cb.Build()
	}))
	err := pinnedParent(t, s, reg, "c1").Execute(context.Background())
	require.ErrorIs(t, err, ErrDefinitionChanged)
	assert.False(t, errors.Is(err, ErrSuspended), "the parent did not park on the unpinned child")
}

// Blocker 4: a host that claims with ClaimNext and drives the child itself is held to the pin too.
func TestR8_ManualDriveOfAPinnedChildChecksThePin(t *testing.T) {
	s := mkQueueStore(t)
	_, err := s.enqueueSubWorkflow("child-1", "childType", nil, "parent-wf", "sig", 1, "c1", nil, false, nil)
	require.NoError(t, err)
	_, err = s.ClaimNext("host", "childType")
	require.NoError(t, err)

	drive := func(version string, ran *atomic.Int32) error {
		b := NewWorkflowBuilder().WithWorkflowID("child-1").WithStore(s)
		if version != "" {
			b.WithDefinitionVersion(version)
		}
		b.AddStartNode("produce").WithAction(countingAction(ran))
		w, err := FromBuilder(b)
		require.NoError(t, err)
		return w.Execute(context.Background())
	}
	var wrong, unversioned, right atomic.Int32
	var mm *ChildVersionMismatchError
	require.ErrorAs(t, drive("c2", &wrong), &mm)
	require.ErrorAs(t, drive("", &unversioned), &mm)
	assert.Zero(t, wrong.Load()+unversioned.Load())
	require.NoError(t, drive("c1", &right), "the refused drives left no identity behind")
	assert.EqualValues(t, 1, right.Load())
}

// Should-fix: a NodeBuilder retained after Build cannot change the built graph.
func TestR8_RetainedNodeBuilderCannotChangeABuiltGraph(t *testing.T) {
	pb := NewWorkflowBuilder().WithWorkflowID("p")
	n := pb.AddSubWorkflowQueued("queued", "childType").WithExpectedChildVersion("v1")
	built, err := pb.Build()
	require.NoError(t, err)
	before := built.DefinitionDigest()
	n.WithExpectedChildVersion("v2")
	assert.Equal(t, before, built.DefinitionDigest())
}

// Should-fix: a progressed journal with a malformed digest is not adopted silently by a versioned definition.
func TestR8_MalformedDigestNeedsAdoption(t *testing.T) {
	for name, bad := range map[string]any{"empty": "", "integer": int64(7)} {
		t.Run(name, func(t *testing.T) {
			store := newDVStore(t)
			d := NewWorkflowData("dv-run")
			d.SetNodeStatus("a", Completed)
			d.Set(defDigestKey, bad)
			require.NoError(t, store.Save(d))
			f := &resumeFixture{store: store}
			require.ErrorIs(t, f.workflow(t, "v1").Execute(context.Background()), ErrDefinitionChanged)
			assert.Zero(t, f.bN.Load())
		})
	}
}

// Evidence: a refused resume does not acknowledge a delivered signal; the same version later consumes it.
func TestR8_RefusedResumeLeavesTheSignalUnacknowledged(t *testing.T) {
	store := newDVStore(t)
	build := func(version string, ran *atomic.Int32) *Workflow {
		b := NewWorkflowBuilder().WithWorkflowID("sig-run").WithStore(store).WithDefinitionVersion(version)
		b.AddWaitForSignal("wait", "go")
		b.AddNode("after").DependsOn("wait").WithAction(countingAction(ran))
		w, err := FromBuilder(b)
		require.NoError(t, err)
		return w
	}
	var ran atomic.Int32
	require.ErrorIs(t, build("v1", &ran).Execute(context.Background()), ErrSuspended)
	require.NoError(t, store.DeliverSignal("sig-run", Signal{ID: "s1", Name: "go"}))

	require.ErrorIs(t, build("v2", &ran).Execute(context.Background()), ErrDefinitionChanged)
	box, err := store.TakeSignals("sig-run")
	require.NoError(t, err)
	assert.Len(t, box, 1, "the signal is still pending")
	assert.Zero(t, ran.Load())

	require.NoError(t, build("v1", &ran).Execute(context.Background()))
	assert.EqualValues(t, 1, ran.Load())
	box, err = store.TakeSignals("sig-run")
	require.NoError(t, err)
	assert.Empty(t, box, "the same version consumed it")
}

// Evidence: a changed retry-wrapper parameter is invisible to the structural digest; a version bump is not.
func TestR8_WrapperParameterChangeNeedsAVersion(t *testing.T) {
	build := func(retries int, version string) *DAG {
		b := NewWorkflowBuilder().WithWorkflowID("w")
		if version != "" {
			b.WithDefinitionVersion(version)
		}
		b.AddStartNode("a").WithAction(NewRetryableAction(ActionFunc(dvNoop), retries, time.Millisecond))
		d, err := b.Build()
		require.NoError(t, err)
		return d
	}
	assert.Equal(t, build(1, "").DefinitionDigest(), build(5, "").DefinitionDigest(), "the structural blind spot")
	assert.NotEqual(t, build(1, "v1").DefinitionDigest(), build(5, "v2").DefinitionDigest())
}

// An accepted migration between two versions (the journal already carries v1's digest) is persisted with v2's
// identity before any node runs.
func TestR8_AcceptedVersionMigrationIsPersistedBeforeAnyNode(t *testing.T) {
	store := newDVStore(t)
	f := &resumeFixture{store: store}
	d := NewWorkflowData("dv-run")
	d.SetNodeStatus("b", Completed) // a still pending: it runs first and observes the store
	d.Set(defDigestKey, f.workflow(t, "v1").dag.DefinitionDigest())
	require.NoError(t, store.Save(d))

	var atA any
	f.onA = func(*WorkflowData) {
		got, err := store.Load("dv-run")
		require.NoError(t, err)
		atA, _ = got.Get(defDigestKey)
	}
	w := f.workflow(t, "v2").WithDefinitionMigration(func(mm DefinitionMismatch, _ *WorkflowData) error {
		require.NotEmpty(t, mm.PersistedDigest)
		return nil
	})
	require.NoError(t, w.Execute(context.Background()))
	assert.Equal(t, w.dag.DefinitionDigest(), atA)
}

// --- review round 2 (fresh reviewer) ---

// A pinned child is still pinned when its store is reopened single-process.
func TestR8_PinHoldsOnASingleProcessReopen(t *testing.T) {
	s := mkQueueStore(t)
	_, err := s.enqueueSubWorkflow("dv-run", "childType", nil, "parent", "sig", 1, "c1", nil, false, nil)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	single, err := NewSQLiteStore(s.path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = single.Close() }) //nolint:errcheck // cleanup
	f := &resumeFixture{store: single}
	require.ErrorIs(t, f.workflow(t, "c2").Execute(context.Background()), ErrDefinitionChanged)
	assert.Zero(t, f.aN.Load())
}

// A handle holding no claim cannot drive (or migrate) a run another owner holds.
func TestR8_UnclaimedDriveAroundAnotherOwnerIsRefused(t *testing.T) {
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	a, b := h[0], h[1]
	_, err := a.Claim(context.Background(), "dv-run", "A")
	require.NoError(t, err)
	legacyJournal(t, a, "b")
	f := &resumeFixture{store: b}
	w := f.workflow(t, "v2").WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error {
		d.Set("migrated", true)
		return nil
	})
	require.ErrorIs(t, w.Execute(context.Background()), ErrFencedOut)
	assert.Zero(t, f.aN.Load())
	got, err := a.Load("dv-run")
	require.NoError(t, err)
	_, migrated := got.Get("migrated")
	assert.False(t, migrated, "the migration was not written around the owner")
}

// A versioned identity bounds inline nesting (§8: cycle and depth checks).
func TestR8_VersionedIdentityBoundsInlineDepth(t *testing.T) {
	d := childAt(t, "v1")
	var err error
	for i := 0; i <= maxSubWorkflowDepthCap; i++ {
		if d, err = inlineParent(t, d, ""); err != nil {
			break
		}
	}
	require.ErrorIs(t, err, ErrValidation)
	assert.Contains(t, err.Error(), "levels deep")
}

// A journal that is rolling back is progress, even without node statuses: no silent adoption.
func TestR8_RollingBackJournalNeedsAdoption(t *testing.T) {
	s := newDVStore(t)
	d := NewWorkflowData("dv-run")
	d.SetRollingBack(true)
	d.SetTriggerCause(TriggerCanceled)
	require.NoError(t, s.Save(d))
	f := &resumeFixture{store: s, compensatesOnA: true}
	require.ErrorIs(t, f.workflow(t, "v1").Execute(context.Background()), ErrDefinitionChanged)
	assert.Zero(t, f.compN.Load())
}

// --- review round 3 ---

func refusedIdentityWrite(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrDefinitionChanged) || errors.Is(err, ErrFencedOut), "refused, got %v", err)
}

// An unclaimed drive whose migration hook runs while another owner claims and migrates the journal does not
// overwrite that owner's identity or run anything.
func TestR8_MigrationRacingAClaimedOwnerIsRefused(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	a, b := h[0], h[1]
	legacyJournal(t, a, "b")
	f := &resumeFixture{store: a}
	w := f.workflow(t, "v2").WithDefinitionMigration(func(_ DefinitionMismatch, d *WorkflowData) error {
		_, err := b.Claim(ctx, "dv-run", "B")
		require.NoError(t, err)
		other, err := b.Load("dv-run")
		require.NoError(t, err)
		other.Set("winner", "B")
		other.Set(defDigestKey, f.workflow(t, "v3").dag.DefinitionDigest())
		require.NoError(t, b.Save(other))
		d.Set("winner", "A")
		return nil
	})
	refusedIdentityWrite(t, w.Execute(ctx))
	assert.Zero(t, f.aN.Load())
	got, err := b.Load("dv-run")
	require.NoError(t, err)
	winner, _ := got.Get("winner")
	assert.Equal(t, "B", winner)
}

// Two migrations of the same legacy journal (the second completes and releases inside the first's hook): only one
// is accepted, so node a runs once.
func TestR8_CompetingMigrationsRunTheNodeOnce(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	legacyJournal(t, h[0], "b")
	a, b := &resumeFixture{store: h[0]}, &resumeFixture{store: h[1]}
	other := b.workflow(t, "v3").WithLocker(newMultiProcessLocker(h[1], "B")) // its own process-local lock + a real claim
	other.WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { return nil })
	w := a.workflow(t, "v2").WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error {
		return other.Execute(ctx)
	})
	refusedIdentityWrite(t, w.Execute(ctx))
	assert.EqualValues(t, 1, a.aN.Load()+b.aN.Load(), "node a ran once")
}

// A durable timer deadline is progress: a legacy timer is not fired by a versioned definition without adoption.
func TestR8_PersistedWaitIsProgress(t *testing.T) {
	s := newDVStore(t)
	d := NewWorkflowData("dv-run")
	d.SetNodeStatus("a", Pending)
	d.SetWait("a", time.Now().Add(-time.Hour).UnixNano())
	require.NoError(t, s.Save(d))
	b := NewWorkflowBuilder().WithStore(s).WithWorkflowID("dv-run").WithDefinitionVersion("v2")
	b.AddTimer("a", time.Hour)
	w, err := FromBuilder(b)
	require.NoError(t, err)
	require.ErrorIs(t, w.Execute(context.Background()), ErrDefinitionChanged)
}

// Each kind of engine state counts as progress; consumer keys and Pending statuses do not.
func TestR8_ProgressCoversEveryEngineField(t *testing.T) {
	seed := func() *WorkflowData {
		d := NewWorkflowData("p")
		d.Set("input", 1)
		d.SetNodeStatus("a", Pending)
		return d
	}
	assert.False(t, hasNodeProgress(seed()))
	for name, mark := range map[string]func(*WorkflowData){
		"status":   func(d *WorkflowData) { d.SetNodeStatus("a", Running) },
		"output":   func(d *WorkflowData) { d.SetOutput("a", "x") },
		"wait":     func(d *WorkflowData) { d.SetWait("a", 1) },
		"rollback": func(d *WorkflowData) { d.SetRollingBack(true) },
		"cause":    func(d *WorkflowData) { d.SetTriggerCause(TriggerCanceled) },
	} {
		d := seed()
		mark(d)
		assert.True(t, hasNodeProgress(d), name)
	}
}

// --- review round 4 ---

// A migration whose hook races a drive that completes the run under the SAME digest (and releases) is refused:
// the journal revision moved, so the stale snapshot is not written back and node a runs once.
func TestR8_StaleMigrationAfterSameDigestProgressIsRefused(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	a, b := &resumeFixture{store: h[0]}, &resumeFixture{store: h[1]}
	old := b.workflow(t, "v1").WithLocker(newMultiProcessLocker(h[1], "B"))
	d := NewWorkflowData("dv-run")
	d.Set(defDigestKey, old.dag.DefinitionDigest()) // v1 bound; its process died before the first action
	require.NoError(t, h[0].Save(d))
	w := a.workflow(t, "v2").WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error {
		return old.Execute(ctx) // B claims, completes both nodes under v1, releases
	})
	// M26 R3: B's claim during the hook moved the lease generation this unclaimed drive started under, so its identity
	// write is fenced out (checked before the identity's own revision condition, which would refuse it too).
	require.ErrorIs(t, w.Execute(ctx), ErrFencedOut)
	assert.EqualValues(t, 1, a.aN.Load()+b.aN.Load(), "node a ran once")
	got, err := h[0].Load("dv-run")
	require.NoError(t, err)
	digest, _ := got.Get(defDigestKey)
	assert.Equal(t, old.dag.DefinitionDigest(), digest, "the stale migration wrote no identity")
}

// A claim taken by another owner during the migration hook (after the entry check) refuses the identity write.
func TestR8_OwnerClaimingDuringTheHookIsNotBypassed(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	legacyJournal(t, h[0], "b")
	a := &resumeFixture{store: h[0]}
	w := a.workflow(t, "v2").WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error {
		_, err := h[1].Claim(ctx, "dv-run", "B")
		return err
	})
	require.ErrorIs(t, w.Execute(ctx), ErrFencedOut)
	assert.Zero(t, a.aN.Load(), "A ran nothing under B's claim")
}

// The journal revision bumps on every write, including Delete, so a recreated journal never reuses a revision.
func TestR8_JournalRevisionIsNeverReused(t *testing.T) {
	s := newDVStore(t)
	rev := func() int64 {
		r, err := s.journalRevision("j")
		require.NoError(t, err)
		return r
	}
	assert.Zero(t, rev())
	d := NewWorkflowData("j")
	require.NoError(t, s.Save(d))
	r0 := rev()
	assert.Positive(t, r0)
	d.Set("k", 1)
	require.NoError(t, s.SaveCheckpoint(d)) // an incremental checkpoint upserts the workflows row
	r1 := rev()
	assert.Greater(t, r1, r0, "a checkpoint moves the revision")
	require.NoError(t, s.Delete("j"))
	r2 := rev()
	assert.Greater(t, r2, r1, "a delete moves the revision")
	require.NoError(t, s.Save(NewWorkflowData("j")))
	assert.Greater(t, rev(), r2, "the recreated journal does not reuse a revision")
}

// --- review round 5 ---

// pauseAfterLoad runs resume once, right after the underlying SQLite load (before the drive's entry checks).
type pauseAfterLoad struct {
	*SQLiteStore
	resume func()
}

func (s *pauseAfterLoad) Load(id string) (*WorkflowData, error) {
	d, err := s.SQLiteStore.Load(id)
	if fn := s.resume; fn != nil {
		s.resume = nil
		fn()
	}
	return d, err
}

// A matching-version resume whose snapshot went stale (another drive migrated, completed and released after the
// load) runs nothing and does not revert the migration.
func TestR8_StaleSnapshotOnAMatchingResumeRunsNothing(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	store := &pauseAfterLoad{SQLiteStore: h[0]}
	a, b := &resumeFixture{store: store}, &resumeFixture{store: h[1]}
	old := a.workflow(t, "v1")
	d := NewWorkflowData("dv-run")
	d.Set(defDigestKey, old.dag.DefinitionDigest())
	require.NoError(t, h[0].Save(d))
	current := b.workflow(t, "v2").WithLocker(newMultiProcessLocker(h[1], "B"))
	current.WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { return nil })
	store.resume = func() { require.NoError(t, current.Execute(ctx)) }

	err := old.Execute(ctx)
	require.ErrorIs(t, err, ErrJournalChanged)
	assert.ErrorIs(t, err, ErrBusy, "transient: dispatch retries it")
	assert.Zero(t, a.aN.Load(), "the stale drive ran nothing")
	got, err := h[1].Load("dv-run")
	require.NoError(t, err)
	digest, _ := got.Get(defDigestKey)
	assert.Equal(t, current.dag.DefinitionDigest(), digest, "the migration stands")
}

// The same race with an unversioned reader: still refused.
func TestR8_StaleSnapshotOnAnUnversionedResumeRunsNothing(t *testing.T) {
	ctx := context.Background()
	h := openSharedLeaseStores(t, 2, NewFakeClock(time.Unix(1000, 0)))
	store := &pauseAfterLoad{SQLiteStore: h[0]}
	a, b := &resumeFixture{store: store}, &resumeFixture{store: h[1]}
	legacyJournal(t, h[0], "b")
	adopter := b.workflow(t, "v2").WithLocker(newMultiProcessLocker(h[1], "B"))
	adopter.WithDefinitionMigration(func(DefinitionMismatch, *WorkflowData) error { return nil })
	store.resume = func() { require.NoError(t, adopter.Execute(ctx)) }
	require.ErrorIs(t, a.workflow(t, "").Execute(ctx), ErrJournalChanged)
	assert.Zero(t, a.aN.Load())
}
