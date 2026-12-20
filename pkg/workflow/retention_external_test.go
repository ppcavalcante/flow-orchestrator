//go:build unix

package workflow_test

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppcavalcante/flow-orchestrator/pkg/workflow"
	"github.com/stretchr/testify/require"
)

type retentionHost struct {
	path       string
	wall, mono *workflow.FakeClock
}

func retentionDatabase(t *testing.T, path string) retentionHost {
	t.Helper()
	require.NoError(t, workflow.EnableRetention(t.Context(), path, workflow.RetentionPolicy{}))
	return retentionHost{path, workflow.NewFakeClock(time.Date(2032, 1, 1, 0, 0, 0, 0, time.UTC)), workflow.NewFakeClock(time.Now())}
}

func (h retentionHost) open(t *testing.T) *workflow.SQLiteStore {
	t.Helper()
	s := driveStore(t, h.path, workflow.WithMultiProcess())
	workflow.SetRetentionFixture(s, h.wall, h.mono, nil)
	return s
}

func (h retentionHost) advance(d time.Duration) { h.wall.Advance(d); h.mono.Advance(d) }
func (h retentionHost) opts() workflow.PruneOptions {
	return workflow.PruneOptions{FinishedBefore: h.wall.Now().Add(48 * time.Hour), MaxFamilies: 10, MaxRows: 1000}
}

func pruningStore(t *testing.T) (retentionHost, *workflow.SQLiteStore) {
	t.Helper()
	h := retentionDatabase(t, filepath.Join(t.TempDir(), "jobs.db"))
	s := h.open(t)
	require.NoError(t, s.ConfirmClock(t.Context(), h.wall.Now()))
	return h, s
}

func retentionNoop(context.Context, *workflow.WorkflowData) error { return nil }

func pruneRoot(t *testing.T, s *workflow.SQLiteStore, id string) {
	t.Helper()
	b := workflow.NewWorkflowBuilder().WithStore(s).WithWorkflowID(id)
	b.AddNode("n").WithActionFunc(retentionNoop)
	require.NoError(t, buildDrive(t, b).Execute(t.Context()))
}

func TestRetentionAPI_Activation(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.db")
	legacy := driveStore(t, path)
	pruneRoot(t, legacy, "legacy")
	_, err := legacy.PruneTerminal(ctx, workflow.PruneOptions{})
	require.ErrorIs(t, err, workflow.ErrRetentionDisabled)
	require.ErrorIs(t, legacy.ConfirmClock(ctx, time.Now()), workflow.ErrRetentionDisabled)
	require.ErrorIs(t, workflow.EnableRetention(ctx, path, workflow.RetentionPolicy{}), workflow.ErrBusy)
	require.NoError(t, legacy.Close())
	require.ErrorIs(t, workflow.EnableRetention(ctx, path, workflow.RetentionPolicy{MinRetention: time.Hour}), workflow.ErrValidation)
	h := retentionDatabase(t, path)
	s := h.open(t)
	_, err = s.PruneTerminal(ctx, h.opts())
	require.ErrorIs(t, err, workflow.ErrRetentionClock)
	require.NoError(t, s.ConfirmClock(ctx, h.wall.Now()))
	for _, change := range []func(*workflow.PruneOptions){
		func(o *workflow.PruneOptions) { o.MaxRows = 0 }, func(o *workflow.PruneOptions) { o.MaxRows = 100001 },
		func(o *workflow.PruneOptions) { o.MaxFamilies = 0 }, func(o *workflow.PruneOptions) { o.MaxFamilies = 1001 },
		func(o *workflow.PruneOptions) { o.FinishedBefore = time.Time{} }, func(o *workflow.PruneOptions) { o.ReplayWindow = -1 },
	} {
		o := h.opts()
		change(&o)
		_, e := s.PruneTerminal(ctx, o)
		require.ErrorIs(t, e, workflow.ErrValidation)
	}
	h.advance(72 * time.Hour)
	p, err := s.PruneTerminal(ctx, h.opts())
	require.NoError(t, err)
	require.Zero(t, p.Families)
	_, err = s.Load("legacy")
	require.NoError(t, err)
	require.NoError(t, s.Delete("legacy"))
}

func TestRetentionAPI_Cursor(t *testing.T) {
	ctx := t.Context()
	h, s := pruningStore(t)
	for _, id := range []string{"a", "b", "c"} {
		pruneRoot(t, s, id)
	}
	h.advance(25 * time.Hour)
	o := h.opts()
	o.MaxFamilies = 1
	first, err := s.PruneTerminal(ctx, o)
	require.NoError(t, err)
	require.Equal(t, 1, first.Families)
	require.True(t, first.More)
	require.NotEmpty(t, first.NextCursor)
	o.Cursor = first.NextCursor
	require.LessOrEqual(t, len(o.Cursor), 1024)
	for _, change := range []func(*workflow.PruneOptions){
		func(x *workflow.PruneOptions) { x.DryRun = true }, func(x *workflow.PruneOptions) { x.MaxRows-- },
		func(x *workflow.PruneOptions) { x.MaxFamilies++ }, func(x *workflow.PruneOptions) { x.ReplayWindow = time.Hour },
		func(x *workflow.PruneOptions) { x.FinishedBefore = x.FinishedBefore.Add(time.Nanosecond) },
		func(x *workflow.PruneOptions) { x.Cursor = "!" }, func(x *workflow.PruneOptions) { x.Cursor = strings.Repeat("x", 1025) },
		func(x *workflow.PruneOptions) {
			raw, e := base64.RawURLEncoding.DecodeString(x.Cursor)
			require.NoError(t, e)
			raw[len(raw)-1] ^= 1
			x.Cursor = base64.RawURLEncoding.EncodeToString(raw)
		},
		func(x *workflow.PruneOptions) {
			x.Cursor = x.Cursor[:4] + "A" + x.Cursor[5:]
			if x.Cursor == first.NextCursor {
				x.Cursor = x.Cursor[:4] + "B" + x.Cursor[5:]
			}
		},
	} {
		bad := o
		change(&bad)
		_, e := s.PruneTerminal(ctx, bad)
		require.ErrorIs(t, e, workflow.ErrPruneCursor)
	}
	_, err = s.ExpireReceipts(ctx, o)
	require.ErrorIs(t, err, workflow.ErrPruneCursor)
	_, other := pruningStore(t)
	_, err = other.PruneTerminal(ctx, o)
	require.ErrorIs(t, err, workflow.ErrPruneCursor)
	peer := h.open(t)
	pruneRoot(t, s, "later")
	h.advance(26 * time.Hour)
	// Interrupt after deleting the payload but before commit, then reuse
	// the exact prior cursor on a second handle in this process.
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	workflow.SetRetentionFixture(s, h.wall, h.mono, func(after bool) {
		if !after {
			cancel()
		}
	})
	failed, err := s.PruneTerminal(interrupted, o)
	require.Error(t, err)
	require.ErrorIs(t, interrupted.Err(), context.Canceled)
	require.Zero(t, failed.Families)
	require.True(t, failed.More)
	_, err = s.Load("b")
	require.NoError(t, err)
	workflow.SetRetentionFixture(s, h.wall, h.mono, nil)
	second, err := peer.PruneTerminal(ctx, o)
	require.NoError(t, err)
	require.Equal(t, 1, second.Families)
	require.True(t, second.More)
	o.Cursor = second.NextCursor
	last, err := s.PruneTerminal(ctx, o)
	require.NoError(t, err)
	require.False(t, last.More)
	require.Equal(t, 1, last.Families)
	_, err = s.Load("later")
	require.NoError(t, err)
	require.NoError(t, peer.ConfirmClock(ctx, h.wall.Now()))
	_, err = s.PruneTerminal(ctx, o)
	require.ErrorIs(t, err, workflow.ErrPruneCursor)
}

func TestRetentionAPI_Mixed(t *testing.T) {
	ctx := t.Context()
	h, s := pruningStore(t)
	pruneRoot(t, s, "done")
	pruneRoot(t, s, "expired")
	token, err := s.Claim(ctx, "expired", "owner")
	require.NoError(t, err)
	require.NoError(t, s.DeliverSignal("early", workflow.Signal{ID: "first", Name: "notice"}))
	_, err = s.Enqueue("delayed", "retry", nil)
	require.NoError(t, err)
	reg := workflow.NewRegistry()
	require.NoError(t, reg.Register("retry", func() (*workflow.DAG, error) {
		b := workflow.NewWorkflowBuilder().WithExecutionMode(workflow.DurableReadyNodes)
		b.AddNode("a").WithActionFunc(func(context.Context, *workflow.WorkflowData) error { return errors.New("retry") }).WithDurableRetry(workflow.DurableRetryPolicy{
			PolicyVersion: "one", MaxAttempts: 2, Factor: 1, InitialDelay: 48 * time.Hour, MaxDelay: 48 * time.Hour})
		return b.Build()
	}))
	r, err := workflow.RunNextResult(ctx, s, reg, "dispatch")
	require.NoError(t, err)
	require.Equal(t, workflow.DispositionParked, r.Disposition)
	undo, release := make(chan struct{}), make(chan struct{})
	b := workflow.NewWorkflowBuilder().WithWorkflowID("undo").WithStore(s)
	b.AddNode("a").WithActionFunc(retentionNoop).WithCompensationFunc(func(context.Context, *workflow.WorkflowData) error {
		close(undo)
		<-release
		return nil
	})
	b.AddNode("b").DependsOn("a").WithActionFunc(func(context.Context, *workflow.WorkflowData) error { return errors.New("stop") })
	w := buildDrive(t, b)
	done := make(chan error, 1)
	go func() { done <- w.Execute(ctx) }()
	defer func() { close(release); require.Error(t, <-done) }()
	select {
	case <-undo:
	case <-time.After(15 * time.Second):
		t.Fatal("undo not entered")
	}
	h.advance(25 * time.Hour)
	p, err := s.PruneTerminal(ctx, h.opts())
	require.NoError(t, err)
	require.Equal(t, 1, p.Families)
	_, err = s.Load("done")
	require.ErrorIs(t, err, workflow.ErrRetiredID)
	data, err := s.Load("undo")
	require.NoError(t, err)
	require.True(t, data.IsRollingBack())
	a, err := s.AttemptSummary(ctx, "delayed", "a")
	require.NoError(t, err)
	require.Equal(t, workflow.AttemptStateDeferred, a.State)
	require.True(t, a.NextEligible.After(h.wall.Now()))
	require.NoError(t, s.Renew("expired", token))
	mail, err := s.TakeSignals("early")
	require.NoError(t, err)
	require.Len(t, mail, 1)
	require.Equal(t, "first", mail[0].ID)
}

func TestRetentionAPI_Family(t *testing.T) {
	ctx := t.Context()
	h, s := pruningStore(t)
	b := workflow.NewWorkflowBuilder().WithStore(s).WithWorkflowID(workflow.SubWorkflowChildID("parent", "sub"))
	b.AddNode("produce").WithActionFunc(func(_ context.Context, d *workflow.WorkflowData) error { d.Set("value", "ok"); return nil })
	child := buildDrive(t, b)
	pb := workflow.NewWorkflowBuilder().WithStore(s).WithWorkflowID("parent")
	pb.AddSubWorkflowParked("sub", child.DAG()).WithResult("value", "value")
	parent := buildDrive(t, pb)
	require.ErrorIs(t, parent.Execute(ctx), workflow.ErrSuspended)
	require.NoError(t, child.Execute(ctx))
	h.advance(72 * time.Hour)
	p, err := s.PruneTerminal(ctx, h.opts())
	require.NoError(t, err)
	require.Zero(t, p.Families)
	_, err = s.Load(child.WorkflowID)
	require.NoError(t, err)
	require.NoError(t, parent.DeliverAndResume(ctx, workflow.SubWorkflowCompletionSignal("sub", "complete")))
	pruneRoot(t, s, "small")
	h.advance(25 * time.Hour)
	o := h.opts()
	o.MaxRows = 20
	o.DryRun = true
	dry, err := s.PruneTerminal(ctx, o)
	require.NoError(t, err)
	require.Equal(t, 1, dry.Skipped)
	require.Equal(t, 1, dry.Families)
	require.LessOrEqual(t, dry.Rows, o.MaxRows)
	_, err = s.Load("small")
	require.NoError(t, err)
	o.DryRun = false
	p, err = s.PruneTerminal(ctx, o)
	require.NoError(t, err)
	require.Equal(t, dry, p)
	p, err = s.PruneTerminal(ctx, h.opts())
	require.NoError(t, err)
	require.Equal(t, 1, p.Families)
	for _, id := range []string{"parent", child.WorkflowID, "small"} {
		_, err = s.Load(id)
		require.ErrorIs(t, err, workflow.ErrRetiredID)
	}
}

func TestRetentionAPI_Competition(t *testing.T) {
	ctx := t.Context()
	h, a := pruningStore(t)
	b, claim, delivery, replay := h.open(t), h.open(t), h.open(t), h.open(t)
	for _, id := range []string{"claim", "mail", "free"} {
		pruneRoot(t, a, id)
	}
	req := workflow.Admission{RequestID: "request", Type: "job", WorkflowID: "winner", BusinessKey: "key"}
	_, err := a.EnqueueOrJoin(ctx, req)
	require.NoError(t, err)
	done, err := a.CancelPending("winner")
	require.NoError(t, err)
	require.True(t, done)
	h.advance(25 * time.Hour)
	start := make(chan struct{})
	type result struct {
		n int
		e error
	}
	results := make(chan result, 5)
	for _, s := range []*workflow.SQLiteStore{a, b} {
		go func() { <-start; p, e := s.PruneTerminal(ctx, h.opts()); results <- result{p.Families, e} }()
	}
	// Count each of the two competing operations only if it preserves
	// the live root. A losing writer has to see the permanent marker.
	writer := func(e error) result {
		if errors.Is(e, workflow.ErrRetiredID) {
			return result{}
		}
		return result{1, e}
	}
	go func() { <-start; _, e := claim.Claim(ctx, "claim", "new-owner"); results <- writer(e) }()
	go func() {
		<-start
		results <- writer(delivery.DeliverSignal("mail", workflow.Signal{ID: "first", Name: "notice"}))
	}()
	go func() {
		<-start
		r, e := replay.EnqueueOrJoin(ctx, req)
		if e == nil && (!r.Replayed || r.WorkflowID != "winner") {
			e = errors.New("admission created new work")
		}
		results <- result{0, e}
	}()
	close(start)
	count := 0
	for range 5 {
		r := <-results
		require.NoError(t, r.e)
		count += r.n
	}
	require.Equal(t, 4, count)
	for _, id := range []string{"winner", "free"} {
		_, err = a.Load(id)
		require.ErrorIs(t, err, workflow.ErrRetiredID)
	}
	_, err = a.Load("mail")
	if err == nil {
		signals, e := a.TakeSignals("mail")
		require.NoError(t, e)
		require.Len(t, signals, 1)
	} else {
		require.ErrorIs(t, err, workflow.ErrRetiredID)
	}
}

func TestRetentionAPI_ReplayWindow(t *testing.T) {
	ctx := t.Context()
	h, s := pruningStore(t)
	req := workflow.Admission{RequestID: "start", Type: "job", WorkflowID: "job-1", BusinessKey: "key"}
	_, err := s.EnqueueOrJoin(ctx, req)
	require.NoError(t, err)
	item, err := s.ClaimNext("worker")
	require.NoError(t, err)
	require.Equal(t, "job-1", item.WorkflowID)
	_, err = s.MarkDone("job-1")
	require.NoError(t, err)
	o := h.opts()
	o.ReplayWindow = 48 * time.Hour
	p, err := s.PruneTerminal(ctx, o)
	require.NoError(t, err)
	require.Zero(t, p.Families)
	h.advance(47 * time.Hour)
	p, err = s.PruneTerminal(ctx, h.opts())
	require.NoError(t, err)
	require.Zero(t, p.Families)
	r, err := s.EnqueueOrJoin(ctx, req)
	require.NoError(t, err)
	require.True(t, r.Replayed)
	h.advance(time.Hour)
	p, err = s.PruneTerminal(ctx, h.opts())
	require.NoError(t, err)
	require.Equal(t, 1, p.Families)
	r, err = s.EnqueueOrJoin(ctx, req)
	require.NoError(t, err)
	require.True(t, r.Replayed)
	o = h.opts()
	o.DryRun = true
	dry, err := s.ExpireReceipts(ctx, o)
	require.NoError(t, err)
	require.Equal(t, 2, dry.Receipts)
	r, err = s.EnqueueOrJoin(ctx, req)
	require.NoError(t, err)
	require.True(t, r.Replayed)
	o.DryRun = false
	gc, err := s.ExpireReceipts(ctx, o)
	require.NoError(t, err)
	require.Equal(t, dry, gc)
	_, err = s.EnqueueOrJoin(ctx, req)
	require.ErrorIs(t, err, workflow.ErrRetiredID)
	req.WorkflowID = "job-2"
	r, err = s.EnqueueOrJoin(ctx, req)
	require.NoError(t, err)
	require.True(t, r.Created)
	require.False(t, r.Replayed)
}

func TestRetentionAPI_Crash(t *testing.T) {
	ctx := t.Context()
	if dir := os.Getenv("FLOW_RETENTION_CRASH_DIR"); dir != "" {
		h := retentionDatabase(t, filepath.Join(dir, "jobs.db"))
		s := h.open(t)
		require.NoError(t, s.ConfirmClock(ctx, h.wall.Now()))
		pruneRoot(t, s, "first")
		pruneRoot(t, s, "second")
		h.advance(25 * time.Hour)
		o := h.opts()
		o.MaxFamilies = 1
		p, err := s.PruneTerminal(ctx, o)
		require.NoError(t, err)
		require.True(t, p.More)
		o.Cursor = p.NextCursor
		require.NoError(t, os.WriteFile(filepath.Join(dir, "cursor"), []byte(o.Cursor), 0600))
		workflow.SetRetentionFixture(s, h.wall, h.mono, func(after bool) {
			if !after {
				require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGKILL))
				// Self-delivery can lag under load: never let this goroutine reach
				// the COMMIT the hook is meant to precede.
				time.Sleep(time.Hour)
			}
		})
		_, err = s.PruneTerminal(ctx, o)
		t.Fatalf("did not stop inside transaction %v", err)
	}
	dir := t.TempDir()
	child, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(child, os.Args[0], "-test.run=^TestRetentionAPI_Crash$")
	cmd.Env = append(os.Environ(), "FLOW_RETENTION_CRASH_DIR="+dir)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, string(out))
	require.NoError(t, child.Err())
	st, ok := exit.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	require.Equal(t, syscall.SIGKILL, st.Signal(), string(out))
	old, err := os.ReadFile(filepath.Join(dir, "cursor"))
	require.NoError(t, err)
	h := retentionHost{filepath.Join(dir, "jobs.db"), workflow.NewFakeClock(time.Date(2032, 1, 2, 1, 0, 0, 0, time.UTC)), workflow.NewFakeClock(time.Now())}
	s := h.open(t)
	_, err = s.Load("first")
	require.ErrorIs(t, err, workflow.ErrRetiredID)
	_, err = s.Load("second")
	require.NoError(t, err)
	o := h.opts()
	o.MaxFamilies = 1
	o.Cursor = string(old)
	_, err = s.PruneTerminal(ctx, o)
	require.ErrorIs(t, err, workflow.ErrPruneCursor)
	o.Cursor = ""
	_, err = s.PruneTerminal(ctx, o)
	require.ErrorIs(t, err, workflow.ErrRetentionClock)
	require.NoError(t, s.ConfirmClock(ctx, h.wall.Now()))
	// The verified 25-hour-old terminal date survives a process restart.
	p, err := s.PruneTerminal(ctx, o)
	require.NoError(t, err)
	require.Equal(t, 1, p.Families)
	require.False(t, p.More)
}

func TestRetentionAPI_ExpiryCursor(t *testing.T) {
	ctx := t.Context()
	h, s := pruningStore(t)
	for _, key := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		r, e := s.EnqueueOrJoin(ctx, workflow.Admission{RequestID: key, WorkflowID: key, Type: "job", BusinessKey: "key"})
		require.NoError(t, e)
		require.Equal(t, "a", r.WorkflowID)
	}
	done, err := s.CancelPending("a")
	require.NoError(t, err)
	require.True(t, done)
	h.advance(24 * time.Hour)
	p, err := s.PruneTerminal(ctx, h.opts())
	require.NoError(t, err)
	require.Equal(t, 1, p.Families)
	o := h.opts()
	o.MaxRows = 6
	o.DryRun = true
	dry, err := s.ExpireReceipts(ctx, o)
	require.NoError(t, err)
	require.Equal(t, 3, dry.Receipts)
	require.True(t, dry.More)
	o.DryRun = false
	o.Cursor = dry.NextCursor
	_, err = s.ExpireReceipts(ctx, o)
	require.ErrorIs(t, err, workflow.ErrPruneCursor)
	o.Cursor = ""
	for i, expected := range []int{3, 3, 1} {
		r, e := s.ExpireReceipts(ctx, o)
		require.NoError(t, e)
		require.Equal(t, expected, r.Receipts)
		require.LessOrEqual(t, r.Rows, o.MaxRows)
		require.Equal(t, i < 2, r.More)
		o.Cursor = r.NextCursor
	}
	require.Empty(t, o.Cursor)
}

func TestRetentionAPI_PolicyAndClock(t *testing.T) {
	ctx := t.Context()
	h, s := pruningStore(t)
	pruneRoot(t, s, "a")
	pruneRoot(t, s, "b")
	h.advance(25 * time.Hour)
	o := h.opts()
	o.MaxFamilies = 1
	first, err := s.PruneTerminal(ctx, o)
	require.NoError(t, err)
	require.True(t, first.More)
	require.NoError(t, s.Close())
	require.NoError(t, workflow.EnableRetention(ctx, h.path, workflow.RetentionPolicy{MinRetention: 48 * time.Hour}))
	peer := h.open(t)
	o.Cursor = first.NextCursor
	_, err = peer.PruneTerminal(ctx, o)
	require.ErrorIs(t, err, workflow.ErrPruneCursor)
	o.Cursor = ""
	p, err := peer.PruneTerminal(ctx, o)
	require.NoError(t, err)
	require.Zero(t, p.Families)
	h.wall.Advance(2 * time.Hour)
	_, err = peer.ExpireReceipts(ctx, o)
	require.ErrorIs(t, err, workflow.ErrRetentionClock)
	h.wall.Advance(-2 * time.Hour)
	_, err = peer.PruneTerminal(ctx, o)
	require.ErrorIs(t, err, workflow.ErrRetentionClock)
	require.NoError(t, peer.ConfirmClock(ctx, h.wall.Now()))
	h.advance(23 * time.Hour) // 48 hours since publication, 23 since confirmation
	p, err = peer.PruneTerminal(ctx, h.opts())
	require.NoError(t, err)
	require.Equal(t, 1, p.Families)
}

func TestRetentionAPI_Skipped(t *testing.T) {
	ctx := t.Context()
	h, s := pruningStore(t)
	pruneRoot(t, s, "broken")
	for _, id := range []string{"winner1", "winner2"} {
		_, err := s.EnqueueOrJoin(ctx, workflow.Admission{RequestID: id, WorkflowID: id, Type: "job", BusinessKey: id})
		require.NoError(t, err)
		done, err := s.CancelPending(id)
		require.NoError(t, err)
		require.True(t, done)
	}
	h.advance(25 * time.Hour)
	// Damage one stream entry in each phase from an independent connection.
	fault, err := sql.Open("sqlite", h.path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fault.Close()) })
	_, err = fault.ExecContext(ctx, "UPDATE family_terminals SET clock_epoch=100 WHERE root='broken'")
	require.NoError(t, err)
	o := h.opts()
	o.MaxFamilies = 1
	first, err := s.PruneTerminal(ctx, o)
	require.NoError(t, err)
	require.Equal(t, 1, first.Skipped)
	require.Zero(t, first.Rows)
	require.True(t, first.More)
	for first.More {
		o.Cursor = first.NextCursor
		first, err = s.PruneTerminal(ctx, o)
		require.NoError(t, err)
		require.Equal(t, 1, first.Families)
		require.Zero(t, first.Skipped)
	}
	_, err = fault.ExecContext(ctx, "UPDATE retention_expiry SET generation=randomblob(16) WHERE id='winner1'")
	require.NoError(t, err)
	p, err := s.ExpireReceipts(ctx, h.opts())
	require.NoError(t, err)
	require.Equal(t, 2, p.Examined)
	require.Equal(t, 1, p.Skipped)
	require.Equal(t, 1, p.Receipts)
	require.False(t, p.More)
}

func TestRetentionAPI_ClockBounds(t *testing.T) {
	ctx := t.Context()
	for _, step := range []time.Duration{time.Nanosecond, time.Second - time.Nanosecond, 24*time.Hour + time.Nanosecond, 1000 * 24 * time.Hour} {
		require.ErrorIs(t, workflow.EnableRetention(ctx, filepath.Join(t.TempDir(), "jobs.db"), workflow.RetentionPolicy{MaxClockStep: step}), workflow.ErrValidation)
	}
	for _, step := range []time.Duration{time.Second, 24 * time.Hour} {
		require.NoError(t, workflow.EnableRetention(ctx, filepath.Join(t.TempDir(), "jobs.db"), workflow.RetentionPolicy{MaxClockStep: step}))
	}
	h, s := pruningStore(t)
	pruneRoot(t, s, "verified")
	h.advance(25 * time.Hour)
	for _, off := range []time.Duration{time.Hour + 1, -time.Hour - 1, 30 * 24 * time.Hour} {
		require.ErrorIs(t, s.ConfirmClock(ctx, h.wall.Now().Add(off)), workflow.ErrValidation)
	}
	// A refused attestation must leave the previous anchor usable.
	p, err := s.PruneTerminal(ctx, h.opts())
	require.NoError(t, err)
	require.Equal(t, 1, p.Families)
	for _, off := range []time.Duration{-time.Hour, time.Hour} {
		require.NoError(t, s.ConfirmClock(ctx, h.wall.Now().Add(off)))
		_, err = s.PruneTerminal(ctx, h.opts())
		require.NoError(t, err)
	}
}
