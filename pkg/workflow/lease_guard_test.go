package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R5a-1: the lease guard of a claimed direct drive.

// lgStores opens a guarded store A (TTL ttl, renewal every `every`) and an unguarded store B on the same database.
func lgStores(t *testing.T, ttl, every time.Duration) (a, b *SQLiteStore) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lg.db")
	a, err := NewSQLiteStore(path, WithMultiProcess(), withSQLiteLeaseTTL(ttl), WithLeaseHeartbeat(every))
	require.NoError(t, err)
	t.Cleanup(func() { _ = a.Close() }) //nolint:errcheck // cleanup
	b, err = NewSQLiteStore(path, WithMultiProcess(), withSQLiteLeaseTTL(ttl))
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() }) //nolint:errcheck // cleanup
	return a, b
}

// lgWorkflow builds "wf" on s, claimed through WithMultiProcessLocker("A"), with node "a" running act and, when
// undo is set, compensating with it; node "b" (runs act2, when set) depends on "a".
func lgWorkflow(t *testing.T, s *SQLiteStore, act, act2, undo func(context.Context, *WorkflowData) error) *Workflow {
	t.Helper()
	return lgWorkflowMode(t, s, LevelExecution, act, act2, undo)
}

func lgWorkflowMode(t *testing.T, s *SQLiteStore, mode ExecutionMode, act, act2, undo func(context.Context, *WorkflowData) error) *Workflow {
	t.Helper()
	b := NewWorkflowBuilder().WithWorkflowID("wf").WithStore(s).WithExecutionMode(mode)
	nb := b.AddNode("a").WithAction(ActionFunc(act))
	if undo != nil {
		nb.WithCompensation(ActionFunc(undo))
	}
	if act2 != nil {
		b.AddNode("b").WithAction(ActionFunc(act2)).DependsOn("a")
	}
	w, err := FromBuilder(b)
	require.NoError(t, err)
	return w.WithMultiProcessLocker("A")
}

func lgLease(t *testing.T, s *SQLiteStore) (owner string, token, rev int64) {
	t.Helper()
	require.NoError(t, s.db.QueryRow(`SELECT owner_id, fencing_token, lease_rev FROM leases WHERE workflow_id = 'wf'`).
		Scan(&owner, &token, &rev))
	return owner, token, rev
}

// lgStatus is node's persisted status of "wf" ("" when none was saved).
func lgStatus(t *testing.T, s *SQLiteStore, node string) string {
	t.Helper()
	var st string
	err := s.db.QueryRow(`SELECT status FROM nodes WHERE workflow_id = 'wf' AND node_name = ?`, node).Scan(&st)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	require.NoError(t, err)
	return st
}

func TestLeaseGuard_OptionIsValidatedBeforeTheStoreIsCreated(t *testing.T) {
	dir := t.TempDir()
	for name, c := range map[string]struct {
		opts []SQLiteOption
		ok   bool
	}{
		"single-process":     {[]SQLiteOption{WithLeaseHeartbeat(0)}, false},
		"single-process 1s":  {[]SQLiteOption{WithLeaseHeartbeat(time.Second)}, false},
		"negative":           {[]SQLiteOption{WithMultiProcess(), WithLeaseHeartbeat(-time.Second)}, false},
		"below the floor":    {[]SQLiteOption{WithMultiProcess(), WithLeaseHeartbeat(time.Millisecond)}, false},
		"half the TTL":       {[]SQLiteOption{WithMultiProcess(), withSQLiteLeaseTTL(time.Second), WithLeaseHeartbeat(500 * time.Millisecond)}, false},
		"default TTL/3":      {[]SQLiteOption{WithMultiProcess(), WithLeaseHeartbeat(0)}, true},
		"below half the TTL": {[]SQLiteOption{WithMultiProcess(), withSQLiteLeaseTTL(time.Second), WithLeaseHeartbeat(400 * time.Millisecond)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			sub := filepath.Join(dir, name)
			s, err := NewSQLiteStore(filepath.Join(sub, "x.db"), c.opts...)
			if !c.ok {
				require.ErrorIs(t, err, ErrValidation)
				_, statErr := os.Stat(sub)
				assert.True(t, os.IsNotExist(statErr), "refused before anything is created on disk")
				return
			}
			require.NoError(t, err)
			defer s.Close() //nolint:errcheck // cleanup
			assert.Positive(t, s.guardEvery)
		})
	}
	s, err := NewSQLiteStore(filepath.Join(dir, "plain", "x.db"), WithMultiProcess())
	require.NoError(t, err)
	defer s.Close() //nolint:errcheck // cleanup
	assert.Zero(t, s.guardEvery, "no option: no guard")
	s2, err := NewSQLiteStore(filepath.Join(dir, "ttl3", "x.db"), WithMultiProcess(), WithLeaseHeartbeat(0))
	require.NoError(t, err)
	defer s2.Close() //nolint:errcheck // cleanup
	assert.Equal(t, defaultLeaseTTL/3, s2.guardEvery)
}

// The guard's state is one value: a renewal confirmed after the cutoff never revives it, and an expiry computed
// against a state that has since advanced does not latch.
func TestLeaseGuard_ALateRenewalNeverRevivesAndAnObsoleteExpiryDoesNotLatch(t *testing.T) {
	a, _ := lgStores(t, time.Second, 300*time.Millisecond)
	var mono atomic.Int64
	base := time.Unix(5000, 0)
	a.monoForTest = func() time.Time { return base.Add(time.Duration(mono.Load())) }
	var cause atomic.Pointer[error]
	cancel := func(err error) { cause.Store(&err) }
	g := newLeaseGuard(a, "wf", "A", 1, base, cancel, nil) // deadline = base + 700ms

	// An advance before the deadline moves it; an expiry of the state it replaced does not latch.
	old := g.st.Load()
	mono.Store(int64(500 * time.Millisecond))
	require.NoError(t, g.advance(base.Add(400*time.Millisecond)))
	err, done := g.expire(old)
	assert.False(t, done, "an obsolete expiry does not latch")
	require.NoError(t, err)
	require.NoError(t, g.check())
	assert.Nil(t, cause.Load())

	// Past the (new) deadline, a renewal anchored inside the old window still fails and latches the loss.
	mono.Store(int64(1100 * time.Millisecond))
	require.ErrorIs(t, g.advance(base.Add(1000*time.Millisecond)), errLeaseUncertain)
	require.ErrorIs(t, g.check(), errLeaseUncertain)
	require.NotNil(t, cause.Load())
	assert.ErrorIs(t, *cause.Load(), errLeaseUncertain, "the drive was cancelled with the loss")
	// Sticky: nothing clears it.
	mono.Store(int64(1200 * time.Millisecond))
	require.ErrorIs(t, g.advance(base.Add(1150*time.Millisecond)), errLeaseUncertain)
	g.close()
	require.ErrorIs(t, g.check(), errLeaseUncertain, "a lost guard stays lost")
}

// A synchronous check past the deadline latches the loss without the watchdog.
func TestLeaseGuard_ACheckPastTheDeadlineLatchesWithoutTheWatchdog(t *testing.T) {
	a, _ := lgStores(t, time.Second, 300*time.Millisecond)
	var mono atomic.Int64
	base := time.Unix(5000, 0)
	a.monoForTest = func() time.Time { return base.Add(time.Duration(mono.Load())) }
	var cancelled atomic.Bool
	g := newLeaseGuard(a, "wf", "A", 1, base, func(error) { cancelled.Store(true) }, nil)
	mono.Store(int64(699 * time.Millisecond))
	require.NoError(t, g.check())
	mono.Store(int64(700 * time.Millisecond))
	require.ErrorIs(t, g.check(), errLeaseUncertain, "at the deadline exactly, assurance is gone")
	assert.True(t, cancelled.Load())
	select {
	case <-g.lostCh:
	default:
		t.Fatal("the loss is published")
	}
}

// One action outlives several TTLs without a checkpoint: the guard keeps the claim, so a second claimant never gets
// it, and the drive releases it at the end.
func TestLeaseGuard_ALongActionKeepsItsClaimAcrossSeveralTTLs(t *testing.T) {
	a, b := lgStores(t, 400*time.Millisecond, 100*time.Millisecond)
	var stolen, tries atomic.Int32
	long := func(ctx context.Context, _ *WorkflowData) error {
		end := time.Now().Add(1500 * time.Millisecond) // ~4 TTLs
		for time.Now().Before(end) {
			if _, err := b.Claim(context.Background(), "wf", "B"); err == nil {
				stolen.Add(1)
			} else if !errors.Is(err, ErrClaimLost) {
				return err
			}
			tries.Add(1)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		return nil
	}
	require.NoError(t, lgWorkflow(t, a, long, nil, nil).Execute(context.Background()))
	assert.Zero(t, stolen.Load(), "the claim was never lapsed while the action ran")
	assert.Greater(t, tries.Load(), int32(10))
	owner, _, _ := lgLease(t, b)
	assert.Empty(t, owner, "released at the end")
}

// A renewal blocked behind the store's mutex cannot delay the cutoff: the watchdog cancels the drive at its deadline,
// the drive writes nothing more (no failed state, no rollback marker, no compensation) and releases nothing.
func TestLeaseGuard_ABlockedRenewalCutsOffAndALossNeverRollsBack(t *testing.T) {
	for _, mode := range []ExecutionMode{LevelExecution, DurableReadyNodes} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) { lgBlocked(t, mode) })
	}
}

func lgBlocked(t *testing.T, mode ExecutionMode) {
	a, b := lgStores(t, 400*time.Millisecond, 100*time.Millisecond)
	var undo atomic.Int32
	started := make(chan struct{})
	var cause atomic.Pointer[error]
	var cutoff atomic.Int64
	second := func(ctx context.Context, _ *WorkflowData) error {
		close(started)
		<-ctx.Done()
		c := context.Cause(ctx)
		cause.Store(&c)
		cutoff.Store(time.Now().UnixNano())
		return ctx.Err()
	}
	w := lgWorkflowMode(t, a, mode, func(context.Context, *WorkflowData) error { return nil }, second,
		func(context.Context, *WorkflowData) error { undo.Add(1); return nil })

	done := make(chan error, 1)
	go func() { done <- w.Execute(context.Background()) }()
	<-started
	blocked := time.Now()
	a.mu.Lock() // every renewal (and every write) of A now waits
	time.Sleep(800 * time.Millisecond)
	a.mu.Unlock()
	err := <-done

	require.ErrorIs(t, err, errLeaseUncertain)
	require.ErrorIs(t, err, ErrFencedOut)
	require.NotNil(t, cause.Load())
	assert.ErrorIs(t, *cause.Load(), errLeaseUncertain, "the drive's context carries the loss")
	assert.Less(t, time.Duration(cutoff.Load()-blocked.UnixNano()), 600*time.Millisecond,
		"the cutoff did not wait for the blocked renewal")
	assert.Zero(t, undo.Load(), "a loss never compensates")
	var rolling int
	require.NoError(t, b.db.QueryRow(`SELECT COALESCE(MAX(rolling_back), 0) FROM workflows WHERE id = 'wf'`).Scan(&rolling))
	assert.Zero(t, rolling, "no rollback marker")
	bStatus := lgStatus(t, b, "b")
	assert.NotEqual(t, string(Failed), bStatus, "no failed state was saved after the loss")
	assert.NotEqual(t, string(Completed), bStatus)
	assert.Equal(t, string(Completed), lgStatus(t, b, "a"), "the checkpoint before the loss stands")
	owner, token, _ := lgLease(t, b)
	assert.Equal(t, "A", owner, "nothing released: the claim is left to lapse")

	time.Sleep(450 * time.Millisecond) // past the lease's expiry
	tok, err := b.Claim(context.Background(), "wf", "B")
	require.NoError(t, err, "a successor claims the lapsed lease")
	assert.Greater(t, int64(tok), token)
}

// After the drive returns nothing renews: the lease row stays as the release left it.
func TestLeaseGuard_NothingRenewsAfterTheDriveReturns(t *testing.T) {
	a, b := lgStores(t, 300*time.Millisecond, 60*time.Millisecond)
	require.NoError(t, lgWorkflow(t, a, func(context.Context, *WorkflowData) error {
		time.Sleep(200 * time.Millisecond)
		return nil
	}, nil, nil).Execute(context.Background()))
	owner, _, rev := lgLease(t, b)
	require.Empty(t, owner)
	time.Sleep(300 * time.Millisecond)
	_, _, rev2 := lgLease(t, b)
	assert.Equal(t, rev, rev2, "no renewal after the join")
}

// A renewal of a claim another owner took since is refused and changes nothing.
func TestLeaseGuard_AStaleRenewalAfterAReclaimIsRefused(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	path := filepath.Join(t.TempDir(), "lg.db")
	a, err := NewSQLiteStore(path, WithMultiProcess(), withSQLiteClock(clk), withSQLiteLeaseTTL(5*time.Second),
		WithLeaseHeartbeat(time.Second))
	require.NoError(t, err)
	defer a.Close() //nolint:errcheck // cleanup
	b, err := NewSQLiteStore(path, WithMultiProcess(), withSQLiteClock(clk), withSQLiteLeaseTTL(5*time.Second))
	require.NoError(t, err)
	defer b.Close() //nolint:errcheck // cleanup
	tokA, err := a.Claim(context.Background(), "wf", "A")
	require.NoError(t, err)
	g := newLeaseGuard(a, "wf", "A", tokA, a.monoNow(), func(error) {}, nil)
	clk.Advance(6 * time.Second)
	tokB, err := b.Claim(context.Background(), "wf", "B")
	require.NoError(t, err)
	_, _, rev := lgLease(t, b)

	require.ErrorIs(t, a.renewDirectGuarded(context.Background(), g, 100*time.Millisecond), errLeaseSuperseded)
	owner, token, rev2 := lgLease(t, b)
	assert.Equal(t, "B", owner)
	assert.Equal(t, int64(tokB), token)
	assert.Equal(t, rev, rev2, "the refused renewal changed nothing")
}

// A claim held from an explicit Claim carries no guard: on a guarded store such a drive is refused before it runs.
func TestLeaseGuard_AnExplicitClaimIsRefusedOnAGuardedStore(t *testing.T) {
	a, _ := lgStores(t, time.Second, 300*time.Millisecond)
	_, err := a.Claim(context.Background(), "wf", "A")
	require.NoError(t, err)
	var ran atomic.Int32
	b := NewWorkflowBuilder().WithWorkflowID("wf").WithStore(a)
	b.AddNode("a").WithAction(ActionFunc(func(context.Context, *WorkflowData) error { ran.Add(1); return nil }))
	w, err := FromBuilder(b)
	require.NoError(t, err)
	require.ErrorIs(t, w.Execute(context.Background()), ErrValidation)
	assert.Zero(t, ran.Load())
}

// A renewal that finds the database busy retries within its window and keeps the claim.
func TestLeaseGuard_ABusyRenewalRetriesWithinItsWindow(t *testing.T) {
	a, b := lgStores(t, 600*time.Millisecond, 100*time.Millisecond)
	var stolen atomic.Int32
	var once sync.Once
	act := func(ctx context.Context, _ *WorkflowData) error {
		once.Do(func() {
			// Hold SQLite's writer lock from B for 250ms: A's renewals in that window start busy.
			tx, err := b.db.BeginTx(context.Background(), nil)
			if err != nil {
				return
			}
			if _, err := tx.Exec(`UPDATE leases SET lease_rev = lease_rev WHERE workflow_id = 'none'`); err != nil {
				_ = tx.Rollback() //nolint:errcheck // cleanup
				return
			}
			time.Sleep(250 * time.Millisecond) // spans at least two renewal ticks
			_ = tx.Rollback()                  //nolint:errcheck // releases the lock
		})
		end := time.Now().Add(900 * time.Millisecond)
		for time.Now().Before(end) {
			if _, err := b.Claim(context.Background(), "wf", "B"); err == nil {
				stolen.Add(1)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		return nil
	}
	var busy atomic.Int32
	leaseGuardBusyHookForTest = func() { busy.Add(1) }
	t.Cleanup(func() { leaseGuardBusyHookForTest = nil })
	require.NoError(t, lgWorkflow(t, a, act, nil, nil).Execute(context.Background()))
	assert.Zero(t, stolen.Load())
	assert.Positive(t, busy.Load(), "a renewal met the held writer lock and was retried")
}

// lgJump makes a's monotonic clock jumpable: jump moves it past any deadline at once, while the guard's real timers
// (the watchdog's, the renewer's) are still armed for their old waits — only a synchronous gate sees the loss.
func lgJump(a *SQLiteStore) (jump func()) {
	var off atomic.Int64
	a.monoForTest = func() time.Time { return time.Now().Add(time.Duration(off.Load())) }
	return func() { off.Store(int64(time.Hour)) }
}

// A level launch after the slot checks the guard: a node launched after the loss never runs.
func TestLeaseGuard_ALaunchAfterALossIsNotInvoked(t *testing.T) {
	a, _ := lgStores(t, time.Second, 300*time.Millisecond)
	jump := lgJump(a)
	var calls atomic.Int32
	act := func(context.Context, *WorkflowData) error {
		if calls.Add(1) == 1 {
			jump()
		}
		return nil
	}
	b := NewWorkflowBuilder().WithWorkflowID("wf").WithStore(a).WithExecutionConfig(ExecutionConfig{MaxConcurrency: 1})
	b.AddNode("x").WithAction(ActionFunc(act))
	b.AddNode("y").WithAction(ActionFunc(act))
	w, err := FromBuilder(b)
	require.NoError(t, err)
	err = w.WithMultiProcessLocker("A").Execute(context.Background())
	require.ErrorIs(t, err, errLeaseAssuranceLost)
	assert.EqualValues(t, 1, calls.Load(), "the second launch was refused at its admission")
	assert.NotEqual(t, string(Completed), lgStatus(t, a, "x"), "the completion after the loss was not committed")
	assert.NotEqual(t, string(Completed), lgStatus(t, a, "y"))
}

// A retry inside a claimed drive checks the guard: a retry after the loss is not invoked.
func TestLeaseGuard_ARetryAfterALossIsNotInvoked(t *testing.T) {
	// The renewer ticks after the retry's 1s delay, and the watchdog's real timer is armed for 7s: only the retry's
	// own gate can see the loss.
	a, _ := lgStores(t, 10*time.Second, 3*time.Second)
	jump := lgJump(a)
	var calls atomic.Int32
	b := NewWorkflowBuilder().WithWorkflowID("wf").WithStore(a)
	b.AddNode("x").WithAction(ActionFunc(func(context.Context, *WorkflowData) error {
		if calls.Add(1) == 1 {
			jump()
		}
		return errors.New("transient")
	})).WithRetries(2)
	w, err := FromBuilder(b)
	require.NoError(t, err)
	err = w.WithMultiProcessLocker("A").Execute(context.Background())
	require.ErrorIs(t, err, errLeaseAssuranceLost)
	assert.EqualValues(t, 1, calls.Load(), "no retry after the loss")
}

// A checkpoint after the loss is refused: the level that completed after it is not committed.
func TestLeaseGuard_ACheckpointAfterALossIsNotCommitted(t *testing.T) {
	a, b := lgStores(t, time.Second, 300*time.Millisecond)
	jump := lgJump(a)
	var later atomic.Int32
	w := lgWorkflow(t, a, func(context.Context, *WorkflowData) error {
		jump()
		return nil
	}, func(context.Context, *WorkflowData) error {
		later.Add(1)
		return nil
	}, nil)
	require.ErrorIs(t, w.Execute(context.Background()), errLeaseAssuranceLost)
	assert.NotEqual(t, string(Completed), lgStatus(t, b, "a"), "the checkpoint after the loss was not committed")
	assert.Zero(t, later.Load())
}
