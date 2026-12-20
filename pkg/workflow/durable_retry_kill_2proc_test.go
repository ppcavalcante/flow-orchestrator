package workflow

// M26 R4e — durable node retries across REAL process deaths. Each test re-execs this test binary as a child
// (TestDurableKillEntry, gated by DKILL_CFG). The child drives the run and, at one exact boundary, writes a marker
// file and blocks forever. The parent waits for the marker (a missing boundary fails by timeout), verifies the
// persisted precondition in SQLite, SIGKILLs the child, then recovers with a FRESH store in a FRESH child process
// and checks the outcome.
//
// Scope: these show RESTART behaviour after a process death. The OS page cache survives a SIGKILL, so they say
// nothing about power-loss durability (that is the FULL-commit and Batched-barrier tests' job).
//
// Oracles live OUTSIDE the workflow transaction, in a separate SQLite file (side.db): dk_calls counts charge invocations (with its attempt number and effect key), dk_effects holds the external effect under its stable
// key (IdempotencyKey), dk_comp counts compensations. The engine's summary, event order and journal are checked
// together with them. Queued cases also check the claim receipts, fencing tokens, lease, running slot, queue attempt
// count and business key.
//
// Each queued process gets an explicit wall instant. The handle still has its own live monotonic clock.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

const (
	dkEnv      = "DKILL_CFG"
	dkID       = "dk"
	dkType     = "dk"
	dkBizKey   = "order-42"
	dkTTL      = time.Minute                  // queued lease TTL in every process
	dkLapsed   = 3 * time.Minute              // a recovery offset past any lease the killed child held
	dkParkWait = 10 * time.Second             // the retry delay of the park cases (long enough that the drive parks)
	dkDueSoon  = dkParkWait                   // exactly due, inside the original lease
	dkBoundary = 60 * time.Second             // a boundary that never arrives fails after this
	dkChildMax = 90 * time.Second             // a recovery child that does not finish fails after this
	dkShortDel = time.Millisecond             // the retry delay of the non-park cases
	dkHardMsg  = "SENTINEL-dk-hard-7f3a"      // a non-retryable failure's text
	dkSoftMsg  = "SENTINEL-dk-transient-7f3a" // a retryable failure's text
	dkBoomMsg  = "SENTINEL-dk-boom-7f3a"      // the halting sibling's failure text
	dkPanicMsg = "SENTINEL-dk-panic-7f3a"     // an action's panic value
)

// errDKHard is the non-retryable failure; the classifier recognises it through any wrapping.
var errDKHard = errors.New(dkHardMsg)

// dkCfg configures one child process.
type dkCfg struct {
	Role       string // drive | probe | request
	DB, Side   string
	Mark, Out  string
	Mode       string // direct | queued
	Dur        string // strict | batched3
	Graph      string // one | saga | halt | chain
	Boundary   string // a b c d e f g h lostack, or "" (no boundary: recover)
	Max        uint32
	Delay      time.Duration
	FailFirst  bool          // "charge" fails (retryably) on attempt 1
	FailCharge bool          // "charge" fails non-retryably (saga)
	PanicFirst bool          // "charge" panics on attempt 1 (the process dies)
	Offset     time.Duration // queued: the store wall clock's offset
	Key, Key2  string        // request: the resolution key, and a conflicting one
}

// dkOut is what a child that finished reports.
type dkOut struct {
	Exec   []string // direct: each Execute's error ("" = nil)
	Disp   []dkDisp // queued: each RunNextResult
	ReqSt  int      // request: the returned ResolutionState
	ReqSeq uint64   // request: AppliedSequence
	ReqAt  int64    // request: RequestedAt
	ReqErr string
	Conf   string // request: the conflicting key's error
}

type dkDisp struct {
	Claimed bool
	Disp    Disposition
	Seq     uint64
	Err     string
}

// ---- child ----

var (
	dkStartedOnce sync.Once
	dkStarted     = make(chan struct{})
)

// TestDurableKillEntry is the child process. Not a test on its own: it skips unless DKILL_CFG is set.
func TestDurableKillEntry(t *testing.T) {
	raw := os.Getenv(dkEnv)
	if raw == "" {
		t.Skip("child of the durable-retry kill tests (set " + dkEnv + ")")
	}
	var c dkCfg
	require.NoError(t, json.Unmarshal([]byte(raw), &c))
	s, err := NewSQLiteStore(c.DB, dkStoreOpts(c)...)
	require.NoError(t, err)
	side, err := sql.Open("sqlite", c.Side+"?_pragma=busy_timeout(10000)")
	require.NoError(t, err)
	storeDB, err := sql.Open("sqlite", c.DB+"?_pragma=busy_timeout(10000)")
	require.NoError(t, err)
	rt := &dkRuntime{c: c, s: s, side: side, storeDB: storeDB}

	// Queued boundaries hook the engine's own test seams; each marks and blocks forever.
	switch c.Boundary {
	case "a":
		if c.Mode == "queued" {
			queuedReserveHookForTest = func() { rt.block("a") } // bound, the reservation not yet committed
		}
	case "b":
		if c.Mode == "queued" {
			queuedAdmitHookForTest = func() { rt.block("b") } // Started committed, admission not yet checked
		}
	case "h":
		n := 0
		queuedReserveHookForTest = func() {
			n++
			if n == 2 {
				rt.block("h")
			}
		}
	case "d":
		s.settleFaultForTest = func(stage string) error { // Deferred committed, the Parked settlement not begun
			if stage == "begin" {
				rt.block("d")
			}
			return nil
		}
	case "e":
		s.settleFaultForTest = func(stage string) error { // the Parked settlement committed (lease released)
			if stage == "ack" {
				rt.block("e")
			}
			return nil
		}
	case "g":
		queueFinalSaveFaultForTest = func() error { rt.block("g"); return nil } // final rollback save committed
	}

	var out dkOut
	ctx := context.Background()
	switch c.Role {
	case "drive":
		if c.Mode == "direct" {
			w := rt.workflow(t)
			for i := 0; i < 2000; i++ {
				err := w.Execute(ctx)
				if errors.Is(err, ErrSuspended) { // only a deferred retry remains: the host calls again
					time.Sleep(2 * time.Millisecond)
					continue
				}
				out.Exec = append(out.Exec, errString(err))
				break
			}
		} else {
			reg := rt.registry(t)
			owner := fmt.Sprintf("w-%d", os.Getpid())
			deadline := time.Now().Add(dkChildMax - 10*time.Second)
			for time.Now().Before(deadline) {
				res, err := RunNextResult(ctx, s, reg, owner)
				if res.Claimed || err != nil {
					out.Disp = append(out.Disp, dkDisp{res.Claimed, res.Disposition, res.ClaimSequence, errString(err)})
				}
				if res.Claimed && (res.Disposition == DispositionDone || res.Disposition == DispositionFailed ||
					res.Disposition == DispositionCancelled) {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
		}
	case "probe": // one dispatch attempt
		res, err := RunNextResult(ctx, s, rt.registry(t), fmt.Sprintf("p-%d", os.Getpid()))
		out.Disp = append(out.Disp, dkDisp{res.Claimed, res.Disposition, res.ClaimSequence, errString(err)})
	case "request":
		rec, err := s.RequestAttemptResolution(ctx, dkID, "charge", 1, ResolveFailed, c.Key)
		require.NoError(t, err)
		if c.Boundary == "lostack" {
			rt.block("lostack") // committed; the reply never reaches anyone
		}
		out.ReqSt, out.ReqSeq, out.ReqAt, out.ReqErr = int(rec.State), rec.AppliedSequence, rec.RequestedAt.UnixNano(), errString(err)
		if c.Key2 != "" {
			_, err := s.RequestAttemptResolution(ctx, dkID, "charge", 1, ResolveFailed, c.Key2)
			out.Conf = errString(err)
			require.NotContains(t, out.Conf, c.Key)
			require.NotContains(t, out.Conf, c.Key2)
			if errors.Is(err, ErrConflict) {
				out.Conf = "ErrConflict"
			}
		}
	}
	b, err := json.Marshal(out)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(c.Out, b, 0o600))
	require.NoError(t, s.Close())
}

type dkRuntime struct {
	c       dkCfg
	s       *SQLiteStore
	side    *sql.DB // the oracle, outside the workflow transaction
	storeDB *sql.DB // a plain reader of the store's file
}

// block marks the boundary and never returns: the parent kills this process here.
func (rt *dkRuntime) block(name string) {
	_ = os.WriteFile(rt.c.Mark, []byte(name), 0o600) //nolint:errcheck,gosec // the parent times out without it
	for {
		time.Sleep(time.Hour)
	}
}

func dkStoreOpts(c dkCfg) []SQLiteOption {
	opts := []SQLiteOption{WithSQLiteDurability(SQLiteStrict())}
	if c.Dur == "batched3" {
		opts = []SQLiteOption{WithSQLiteDurability(SQLiteBatched(3))}
	}
	if c.Mode == "queued" {
		opts = append(opts, WithMultiProcess(), WithLeaseTTL(dkTTL), withSQLiteClock(fixedClock(dkWall(c.Offset))))
	}
	return opts
}

func dkWall(offset time.Duration) time.Time { return time.Unix(1700000000, 0).UTC().Add(offset) }

// dkBindClock blocks the direct drive's first clock read that sees "charge" bound and still unreserved.
type dkBindClock struct{ rt *dkRuntime }

func (c dkBindClock) Now() time.Time {
	var st int
	err := c.rt.storeDB.QueryRow(`SELECT state FROM node_attempts WHERE workflow_id = ? AND node_name = 'charge'`, dkID).Scan(&st)
	if err == nil && AttemptState(st) == AttemptStateNever {
		c.rt.block("a")
	}
	return time.Now()
}

func (rt *dkRuntime) policy() DurableRetryPolicy {
	return DurableRetryPolicy{MaxAttempts: rt.c.Max, InitialDelay: rt.c.Delay, MaxDelay: rt.c.Delay, Factor: 1,
		PolicyVersion: "dk-v1", Classify: func(err error) RetryDecision {
			if errors.Is(err, errDKHard) {
				return RetryDecision{Retry: false, Code: 7}
			}
			return RetryDecision{Retry: true, Code: 3}
		}}
}

// charge is the durable action: it counts its invocation, may block at a boundary, records its effect under the
// stable key, and may block again after the effect.
func (rt *dkRuntime) charge(ctx context.Context, d *WorkflowData) error {
	n, _, _ := CurrentAttempt(ctx)
	key := IdempotencyKey(d, "charge")
	if _, err := rt.side.Exec(`INSERT INTO dk_calls(node, attempt, key) VALUES ('charge', ?, ?)`, n, key); err != nil {
		return err
	}
	dkStartedOnce.Do(func() { close(dkStarted) })
	if rt.c.PanicFirst && n == 1 {
		panic(dkPanicMsg) // the executor goroutine has no recover: the process dies here
	}
	if rt.c.Mode == "direct" && rt.c.Boundary == "b" {
		rt.block("b") // invoked, Started committed, nothing done yet
	}
	if rt.c.Graph == "halt" && rt.c.Boundary == "f" {
		<-ctx.Done() // the sibling's hard failure halts the run
		for {        // wait for the halt's commit itself
			var st string
			err := rt.storeDB.QueryRow(`SELECT status FROM nodes WHERE workflow_id = ? AND node_name = 'boom'`, dkID).Scan(&st)
			if err == nil && NodeStatus(st) == Failed {
				rt.block("f") // the halt is committed; this sibling has not been drained
			}
			time.Sleep(time.Millisecond)
		}
	}
	if rt.c.FailCharge {
		return errDKHard
	}
	if rt.c.FailFirst && n == 1 {
		return errors.New(dkSoftMsg)
	}
	if _, err := rt.side.Exec(`INSERT INTO dk_effects(key, hits) VALUES (?, 1)
		ON CONFLICT(key) DO UPDATE SET hits = hits + 1`, key); err != nil {
		return err
	}
	if rt.c.Boundary == "c" {
		rt.block("c") // the effect is recorded externally; the outcome is not
	}
	return nil
}

func (rt *dkRuntime) build(b *WorkflowBuilder) {
	switch rt.c.Graph {
	case "saga":
		b.AddNode("prep").WithActionFunc(func(context.Context, *WorkflowData) error { return nil }).
			WithCompensation(ActionFunc(func(_ context.Context, d *WorkflowData) error {
				_, err := rt.side.Exec(`INSERT INTO dk_comp(node, key) VALUES ('prep', ?)`, IdempotencyKey(d, "prep"))
				return err
			}))
		b.AddNode("charge").WithAction(ActionFunc(rt.charge)).WithDurableRetry(rt.policy()).DependsOn("prep")
	case "chain":
		b.AddNode("charge").WithAction(ActionFunc(rt.charge)).WithDurableRetry(rt.policy())
		b.AddNode("ship").WithActionFunc(func(ctx context.Context, d *WorkflowData) error {
			n, _, _ := CurrentAttempt(ctx)
			_, err := rt.side.Exec("INSERT INTO dk_calls(node, attempt, key) VALUES ('ship', ?, ?)", n, IdempotencyKey(d, "ship"))
			return err
		}).WithDurableRetry(rt.policy()).DependsOn("charge")
	case "halt":
		b.AddNode("charge").WithAction(ActionFunc(rt.charge)).WithDurableRetry(rt.policy())
		b.AddNode("boom").WithActionFunc(func(ctx context.Context, _ *WorkflowData) error {
			if _, err := rt.side.Exec(`INSERT INTO dk_calls(node, attempt, key) VALUES ('boom', 0, '')`); err != nil {
				return err
			}
			<-dkStarted // fail only once charge's attempt is reserved and running
			return errors.New(dkBoomMsg)
		})
	default: // one
		b.AddNode("charge").WithAction(ActionFunc(rt.charge)).WithDurableRetry(rt.policy())
		b.AddNode("ship").WithActionFunc(func(context.Context, *WorkflowData) error { return nil }).DependsOn("charge")
	}
}

func (rt *dkRuntime) workflow(t *testing.T) *Workflow {
	b := NewWorkflowBuilder().WithWorkflowID(dkID).WithStore(rt.s).WithExecutionMode(DurableReadyNodes)
	if rt.c.Boundary == "a" {
		b.WithClock(dkBindClock{rt})
	}
	rt.build(b)
	w, err := FromBuilder(b)
	require.NoError(t, err)
	return w
}

func (rt *dkRuntime) registry(t *testing.T) *Registry {
	reg := NewRegistry()
	require.NoError(t, reg.Register(dkType, func() (*DAG, error) {
		b := NewWorkflowBuilder().WithExecutionMode(DurableReadyNodes)
		rt.build(b)
		return b.Build()
	}))
	return reg
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ---- parent ----

type dkHarness struct {
	t            *testing.T
	base         dkCfg
	dir          string
	raw          *sql.DB // the store's file, read with plain SQL
	side         *sql.DB
	n            int
	skippedFirst bool // died after Started, before invocation
}

func newDK(t *testing.T, base dkCfg) *dkHarness {
	t.Helper()
	if testing.Short() {
		t.Skip("spawns and SIGKILLs OS subprocesses; skipped under -short")
	}
	dir := t.TempDir()
	base.DB, base.Side = filepath.Join(dir, "dk.db"), filepath.Join(dir, "side.db")
	s, err := NewSQLiteStore(base.DB, dkStoreOpts(base)...)
	require.NoError(t, err)
	if base.Mode == "queued" {
		res, err := s.EnqueueOrJoin(context.Background(), Admission{RequestID: "req-1", WorkflowID: dkID, Type: dkType,
			BusinessKey: dkBizKey})
		require.NoError(t, err)
		require.True(t, res.Created)
	}
	require.NoError(t, s.Close())
	side, err := sql.Open("sqlite", base.Side+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)")
	require.NoError(t, err)
	_, err = side.Exec(`CREATE TABLE dk_calls(seq INTEGER PRIMARY KEY AUTOINCREMENT, node TEXT NOT NULL, attempt INTEGER NOT NULL, key TEXT NOT NULL);
		CREATE TABLE dk_effects(key TEXT PRIMARY KEY, hits INTEGER NOT NULL);
		CREATE TABLE dk_comp(seq INTEGER PRIMARY KEY AUTOINCREMENT, node TEXT NOT NULL, key TEXT NOT NULL);`)
	require.NoError(t, err)
	raw, err := sql.Open("sqlite", base.DB+"?_pragma=busy_timeout(10000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close(); _ = side.Close() }) //nolint:errcheck // test cleanup
	return &dkHarness{t: t, base: base, dir: dir, raw: raw, side: side}
}

func (h *dkHarness) cmd(c dkCfg) (*exec.Cmd, *bytes.Buffer) {
	h.n++
	c.DB, c.Side = h.base.DB, h.base.Side
	c.Mark = filepath.Join(h.dir, fmt.Sprintf("mark-%d", h.n))
	c.Out = filepath.Join(h.dir, fmt.Sprintf("out-%d.json", h.n))
	b, err := json.Marshal(c)
	require.NoError(h.t, err)
	cmd := exec.Command(os.Args[0], "-test.run", "^TestDurableKillEntry$", "-test.count=1", "-test.timeout=5m")
	cmd.Env = append(os.Environ(), dkEnv+"="+string(b))
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	return cmd, &buf
}

// crash runs a child to boundary c.Boundary and SIGKILLs it there, after check (the persisted precondition, read
// while the child is blocked at the boundary).
func (h *dkHarness) crash(c dkCfg, check func()) {
	h.t.Helper()
	cmd, buf := h.cmd(c)
	mark := filepath.Join(h.dir, fmt.Sprintf("mark-%d", h.n))
	require.NoError(h.t, cmd.Start())
	exited := make(chan error, 1)
	go func() {
		exited <- cmd.Wait()
		close(exited)
	}()
	// A fatal assertion in check must not strand the blocked child.
	defer func() {
		select {
		case <-exited:
		default:
			_ = cmd.Process.Kill() //nolint:errcheck // may already have exited
			<-exited
		}
	}()
	deadline := time.After(dkBoundary)
	for {
		if b, err := os.ReadFile(mark); err == nil && string(b) == c.Boundary {
			break
		}
		select {
		case err := <-exited:
			h.t.Fatalf("child exited before boundary %q (%v):\n%s", c.Boundary, err, buf.String())
		case <-deadline:
			_ = cmd.Process.Kill() //nolint:errcheck // teardown
			<-exited               // Wait joins the stdout/stderr copiers before buf.String
			h.t.Fatalf("boundary %q never reached within %v:\n%s", c.Boundary, dkBoundary, buf.String())
		case <-time.After(2 * time.Millisecond):
		}
	}
	if check != nil {
		check()
		h.noSentinels()
	}
	require.NoError(h.t, cmd.Process.Signal(syscall.SIGKILL))
	err := <-exited
	var ee *exec.ExitError
	require.ErrorAs(h.t, err, &ee, "killed, not exited")
	ws, ok := ee.Sys().(syscall.WaitStatus)
	require.True(h.t, ok, "a unix wait status")
	require.Equal(h.t, syscall.SIGKILL, ws.Signal())
}

// die runs a child that must die on its own (an action panic), and returns its output.
func (h *dkHarness) die(c dkCfg) string {
	h.t.Helper()
	cmd, buf := h.cmd(c)
	done := make(chan error, 1)
	require.NoError(h.t, cmd.Start())
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var ee *exec.ExitError
		require.ErrorAs(h.t, err, &ee, "the child must die:\n%s", buf.String())
	case <-time.After(dkChildMax):
		_ = cmd.Process.Kill() //nolint:errcheck // teardown
		<-done
		h.t.Fatalf("child did not die within %v:\n%s", dkChildMax, buf.String())
	}
	return buf.String()
}

// run runs a child (no boundary) to completion in a fresh process and returns its report.
func (h *dkHarness) run(c dkCfg) dkOut {
	h.t.Helper()
	cmd, buf := h.cmd(c)
	out := filepath.Join(h.dir, fmt.Sprintf("out-%d.json", h.n))
	done := make(chan error, 1)
	require.NoError(h.t, cmd.Start())
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		require.NoError(h.t, err, "child failed:\n%s", buf.String())
	case <-time.After(dkChildMax):
		_ = cmd.Process.Kill() //nolint:errcheck // teardown
		<-done
		h.t.Fatalf("child did not finish within %v:\n%s", dkChildMax, buf.String())
	}
	b, err := os.ReadFile(out)
	require.NoError(h.t, err, "child wrote no report:\n%s", buf.String())
	var o dkOut
	require.NoError(h.t, json.Unmarshal(b, &o))
	return o
}

func (h *dkHarness) cfg(mod func(*dkCfg)) dkCfg {
	c := h.base
	if mod != nil {
		mod(&c)
	}
	return c
}

// ---- reads (plain SQL, safe while a child is alive) ----

type dkRow struct {
	State          AttemptState
	Used, Reserved int
	NextEligible   int64
}

func (h *dkHarness) row(node string) dkRow {
	h.t.Helper()
	var r dkRow
	var st int
	require.NoError(h.t, h.raw.QueryRow(`SELECT state, used, reserved, next_eligible FROM node_attempts
		WHERE workflow_id = ? AND node_name = ?`, dkID, node).Scan(&st, &r.Used, &r.Reserved, &r.NextEligible))
	r.State = AttemptState(st)
	return r
}

type dkEv struct {
	Attempt int
	Kind    AttemptKind
	Reason  InterruptReason
}

func (h *dkHarness) events(node string) []dkEv {
	h.t.Helper()
	rows, err := h.raw.Query(`SELECT attempt, kind, reason FROM attempt_events WHERE workflow_id = ? AND node_name = ?
		ORDER BY seq`, dkID, node)
	require.NoError(h.t, err)
	defer rows.Close() //nolint:errcheck // read-only
	var evs []dkEv
	for rows.Next() {
		var e dkEv
		require.NoError(h.t, rows.Scan(&e.Attempt, &e.Kind, &e.Reason))
		evs = append(evs, e)
	}
	require.NoError(h.t, rows.Err())
	return evs
}

func (h *dkHarness) intQ(db *sql.DB, q string, args ...any) int64 {
	h.t.Helper()
	var n sql.NullInt64
	require.NoError(h.t, db.QueryRow(q, args...).Scan(&n))
	if !n.Valid {
		return -1
	}
	return n.Int64
}

func (h *dkHarness) calls(node string) int64 {
	return h.intQ(h.side, `SELECT count(*) FROM dk_calls WHERE node = ?`, node)
}

// effects returns the number of distinct effect keys and the total hits.
func (h *dkHarness) effects() (keys, hits int64) {
	return h.intQ(h.side, `SELECT count(*) FROM dk_effects`), h.intQ(h.side, `SELECT COALESCE(SUM(hits), 0) FROM dk_effects`)
}

// callKeys is the distinct effect keys the charge invocations used.
func (h *dkHarness) callKeys() int64 {
	return h.intQ(h.side, `SELECT count(DISTINCT key) FROM dk_calls WHERE node = 'charge'`)
}

func (h *dkHarness) status(node string) NodeStatus {
	h.t.Helper()
	var st string
	err := h.raw.QueryRow(`SELECT status FROM nodes WHERE workflow_id = ? AND node_name = ?`, dkID, node).Scan(&st)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	require.NoError(h.t, err)
	return NodeStatus(st)
}

func (h *dkHarness) active() int64 {
	return h.intQ(h.raw, `SELECT (SELECT active FROM attempt_runs WHERE workflow_id = ?)`, dkID)
}

type dkQueue struct {
	State      string
	Attempts   int64
	Parked     sql.NullInt64
	ParkReason sql.NullInt64
	WakeAt     sql.NullInt64
	Key        []byte
	LeaseOwner sql.NullString
	Token      sql.NullInt64
	Expiry     sql.NullInt64
}

func (h *dkHarness) queue() dkQueue {
	h.t.Helper()
	var q dkQueue
	require.NoError(h.t, h.raw.QueryRow(`SELECT q.state, q.attempts, q.parked, q.park_reason, q.wake_at, q.business_key,
		l.owner_id, l.fencing_token, l.expiry
		FROM work_queue q LEFT JOIN leases l ON l.workflow_id = q.workflow_id WHERE q.workflow_id = ?`, dkID).
		Scan(&q.State, &q.Attempts, &q.Parked, &q.ParkReason, &q.WakeAt, &q.Key, &q.LeaseOwner, &q.Token, &q.Expiry))
	return q
}

// slotTaken reports whether the run occupies a running slot (claimed and not parked, the caps referent).
func (q dkQueue) slotTaken() bool { return q.State == "claimed" && !q.Parked.Valid }

type dkReceipt struct {
	Seq   uint64
	Token int64
	Disp  Disposition
}

func (h *dkHarness) receipts() []dkReceipt {
	h.t.Helper()
	rows, err := h.raw.Query(`SELECT claim_seq, token, disposition FROM dispatch_receipts WHERE workflow_id = ? ORDER BY claim_seq`, dkID)
	require.NoError(h.t, err)
	defer rows.Close() //nolint:errcheck // read-only
	var rs []dkReceipt
	for rows.Next() {
		var r dkReceipt
		var d int
		require.NoError(h.t, rows.Scan(&r.Seq, &r.Token, &d))
		r.Disp = Disposition(d)
		rs = append(rs, r)
	}
	require.NoError(h.t, rows.Err())
	return rs
}

// store opens a fresh handle once no child is alive (public readers).
func (h *dkHarness) store() *SQLiteStore {
	h.t.Helper()
	s, err := NewSQLiteStore(h.base.DB, dkStoreOpts(h.base)...)
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // test cleanup
	return s
}

// joinKey shows the business key is still held by dk: a keyed admission joins it instead of creating a run.
func (h *dkHarness) joinKey(req string) {
	h.t.Helper()
	s, err := NewSQLiteStore(h.base.DB, dkStoreOpts(h.base)...)
	require.NoError(h.t, err)
	defer s.Close() //nolint:errcheck // read path
	res, err := s.EnqueueOrJoin(context.Background(), Admission{RequestID: req, WorkflowID: "dk-other", Type: dkType,
		BusinessKey: dkBizKey})
	require.NoError(h.t, err)
	assert.False(h.t, res.Created, "the key is still held")
	assert.Equal(h.t, dkID, res.WorkflowID)
}

func dkKinds(evs []dkEv) []AttemptKind {
	ks := make([]AttemptKind, len(evs))
	for i, e := range evs {
		ks[i] = e.Kind
	}
	return ks
}

func (h *dkHarness) assertCalls(node string, want []int) {
	h.t.Helper()
	rows, err := h.side.Query("SELECT attempt, key FROM dk_calls WHERE node = ? ORDER BY seq", node)
	require.NoError(h.t, err)
	defer rows.Close() //nolint:errcheck // read-only
	var actual []int
	for rows.Next() {
		var n int
		var key string
		require.NoError(h.t, rows.Scan(&n, &key))
		require.Equal(h.t, IdempotencyKey(NewWorkflowData(dkID), node), key)
		actual = append(actual, n)
	}
	require.NoError(h.t, rows.Err())
	require.Equal(h.t, want, actual)
}

// finalPublic checks the public readers agree with the plain reads: summary, event order and journal together.
func (h *dkHarness) finalPublic(node string, want AttemptState, used int, kinds []AttemptKind) {
	h.t.Helper()
	s := h.store()
	sum, err := s.AttemptSummary(context.Background(), dkID, node)
	require.NoError(h.t, err)
	assert.Equal(h.t, want, sum.State, "summary state")
	assert.EqualValues(h.t, used, sum.Used, "summary used")
	page, err := s.AttemptEvents(context.Background(), dkID, node, 0, 100)
	require.NoError(h.t, err)
	require.False(h.t, page.Truncated)
	require.Zero(h.t, sum.Reserved)
	require.Zero(h.t, h.active(), "terminal settlement retires the binding")
	status := map[AttemptState]NodeStatus{
		AttemptStateSucceeded: Completed, AttemptStateFailed: Failed,
		AttemptStateResolvedFailed: Failed, AttemptStateIndeterminateRetained: Pending,
	}
	require.Equal(h.t, status[want], h.status(node))
	calls := []int{1}
	if used == 2 {
		calls = []int{1, 2}
		if h.skippedFirst {
			calls = []int{2}
		}
	}
	h.assertCalls(node, calls)
	number := 0
	got := make([]AttemptKind, len(page.Events))
	for i, e := range page.Events {
		got[i] = e.Kind
		if e.Kind == AttemptStarted {
			number++
		}
		assert.EqualValues(h.t, number, e.Attempt)
		assert.EqualValues(h.t, int(h.base.Max)-number, e.Remaining)
		if i > 0 {
			assert.Greater(h.t, e.Sequence, page.Events[i-1].Sequence, "events page by committed sequence")
		}
	}
	assert.Equal(h.t, used, number)
	assert.Equal(h.t, kinds, got, "event order")
	if len(page.Events) > 0 {
		assert.Equal(h.t, page.Events[len(page.Events)-1].Sequence, sum.LastSequence, "summary agrees with the events")
	}
	h.noSentinels()
}

// noSentinels checks that no action error text reached the store's files (database and WAL): error strings are
// never copied into the attempt history or any other row.
func (h *dkHarness) noSentinels() {
	h.t.Helper()
	for _, f := range []string{h.base.DB, h.base.DB + "-wal"} {
		b, err := os.ReadFile(f)
		if f != h.base.DB && errors.Is(err, os.ErrNotExist) {
			continue
		}
		require.NoError(h.t, err)
		for _, s := range []string{dkHardMsg, dkSoftMsg, dkBoomMsg, dkPanicMsg} {
			assert.False(h.t, bytes.Contains(b, []byte(s)), "%s holds the action error text %q", filepath.Base(f), s)
		}
	}
}

var dkDurabilities = []string{"strict", "batched3"}

// ---- the boundaries ----

var (
	dkS1Succ  = []AttemptKind{AttemptStarted, AttemptSucceeded}
	dkCrashed = []AttemptKind{AttemptStarted, AttemptInterrupted, AttemptStarted, AttemptSucceeded}
	dkRetried = []AttemptKind{AttemptStarted, AttemptRetrying, AttemptStarted, AttemptSucceeded}
)

// assertCrashInterrupted checks the recovered Interrupted event is attempt 1, reason crash.
func (h *dkHarness) assertCrashInterrupted(node string) {
	h.t.Helper()
	evs := h.events(node)
	require.GreaterOrEqual(h.t, len(evs), 2)
	assert.Equal(h.t, dkEv{1, AttemptInterrupted, InterruptCrash}, evs[1], "the open reservation closes once, Interrupted{crash}")
}

// recoverQueued is the queued recovery after a crash that left a LIVE claim: a fresh process inside the lease
// claims nothing (the dead child's lease is live), one past the lease reclaims under a fresh token and finishes.
func (h *dkHarness) recoverQueued(probeAt time.Duration, want Disposition) {
	h.t.Helper()
	before := h.queue()
	probe := h.run(h.cfg(func(c *dkCfg) { c.Role, c.Offset = "probe", probeAt }))
	require.Len(h.t, probe.Disp, 1)
	require.Equal(h.t, dkDisp{Disp: DispositionNoWork}, probe.Disp[0])
	require.Greater(h.t, before.Expiry.Int64, dkWall(probeAt).UnixNano())
	if probeAt == dkDueSoon {
		require.Equal(h.t, h.row("charge").NextEligible, dkWall(probeAt).UnixNano())
	}
	after := h.queue()
	require.Equal(h.t, before, after, "a refused probe changes neither the queue nor the lease")
	out := h.run(h.cfg(func(c *dkCfg) { c.Offset = dkLapsed }))
	require.NotEmpty(h.t, out.Disp)
	last := out.Disp[len(out.Disp)-1]
	require.Equal(h.t, want, last.Disp, "recovery: %+v", out.Disp)
	if want == DispositionDone {
		require.Empty(h.t, last.Err)
	}
	for _, step := range out.Disp[:len(out.Disp)-1] {
		require.True(h.t, step.Claimed)
		require.Equal(h.t, DispositionParked, step.Disp)
	}
	q := h.queue()
	assert.Equal(h.t, map[Disposition]string{DispositionDone: "done", DispositionFailed: "failed"}[want], q.State)
	assert.Equal(h.t, []byte(dkBizKey), q.Key, "the business key is kept")
	assert.False(h.t, q.slotTaken(), "no running slot after settlement")
	rs := h.receipts()
	require.Len(h.t, rs, len(out.Disp)+1)
	require.Equal(h.t, before.Token.Int64, rs[0].Token)
	require.Equal(h.t, sql.NullString{Valid: true}, q.LeaseOwner)
	require.Equal(h.t, sql.NullInt64{Valid: true}, q.Expiry)
	require.Equal(h.t, sql.NullInt64{Valid: true, Int64: rs[len(rs)-1].Token}, q.Token)
	for i, step := range out.Disp {
		require.Equal(h.t, step.Seq, rs[i+1].Seq)
		require.Equal(h.t, step.Disp, rs[i+1].Disp)
		require.Greater(h.t, rs[i+1].Token, rs[i].Token)
	}
	assert.Greater(h.t, rs[len(rs)-1].Token, rs[0].Token, "the reclaim runs under a fresh token")
	s := h.store()
	crashed, err := s.DispatchOutcome(context.Background(), dkID, rs[0].Seq)
	require.NoError(h.t, err)
	assert.Equal(h.t, DispositionSuperseded, crashed.Disposition, "the crashed claim's receipt")
	final, err := s.DispatchOutcome(context.Background(), dkID, rs[len(rs)-1].Seq)
	require.NoError(h.t, err)
	assert.Equal(h.t, want, final.Disposition, "the final claim's receipt")
	sub, err := s.InspectSubmission(dkID)
	require.NoError(h.t, err)
	assert.Equal(h.t, dkBizKey, sub.BusinessKey)
}

// checkLiveClaim is the queue precondition of a crash inside a claimed drive: claimed, a running slot, a live lease
// held by the child, one open receipt.
func (h *dkHarness) checkLiveClaim() {
	h.t.Helper()
	q := h.queue()
	assert.Equal(h.t, "claimed", q.State)
	assert.True(h.t, q.slotTaken(), "the crashed drive still occupies its running slot")
	assert.EqualValues(h.t, 1, q.Attempts)
	require.NotEmpty(h.t, q.LeaseOwner.String, "the child holds the lease")
	assert.Greater(h.t, q.Expiry.Int64, dkWall(h.base.Offset).UnixNano(), "the lease is live")
	rs := h.receipts()
	require.Len(h.t, rs, 1)
	assert.Equal(h.t, DispositionUnknown, rs[0].Disp, "the claim is open")
	assert.Equal(h.t, q.Token.Int64, rs[0].Token)
	assert.EqualValues(h.t, 1, h.active())
}

// (a) Bound, before the first reservation commits. Recovery reserves attempt 1: nothing was spent.
func TestDurableKill2Proc_A_BindBeforeReserve(t *testing.T) {
	for _, mode := range []string{"direct", "queued"} {
		t.Run(mode, func(t *testing.T) {
			h := newDK(t, dkCfg{Role: "drive", Mode: mode, Dur: "strict", Graph: "one", Max: 3, Delay: dkShortDel})
			h.crash(h.cfg(func(c *dkCfg) { c.Boundary = "a" }), func() {
				assert.EqualValues(t, 1, h.active(), "bound")
				assert.Equal(t, dkRow{State: AttemptStateNever}, h.row("charge"), "not reserved")
				assert.Empty(t, h.events("charge"))
				assert.Zero(t, h.calls("charge"))
				if mode == "queued" {
					h.checkLiveClaim()
				}
			})
			if mode == "queued" {
				h.joinKey("join-a")
				h.recoverQueued(0, DispositionDone)
			} else {
				out := h.run(h.base)
				assert.Equal(t, []string{""}, out.Exec)
			}
			assert.EqualValues(t, 1, h.calls("charge"), "one invocation")
			keys, hits := h.effects()
			assert.Equal(t, [2]int64{1, 1}, [2]int64{keys, hits})
			assert.Equal(t, dkRow{State: AttemptStateSucceeded, Used: 1}, h.row("charge"))
			assert.Equal(t, dkS1Succ, dkKinds(h.events("charge")), "attempt 1 was not spent by the crash")
			assert.Equal(t, Completed, h.status("ship"))
			assert.EqualValues(t, 0, h.active(), "retired")
			h.finalPublic("charge", AttemptStateSucceeded, 1, dkS1Succ)
		})
	}
}

// (b) Started committed, before admission (queued: the admission gate; nothing invoked) — recovery closes the
// reservation once as Interrupted{crash}, spending attempt 1, and attempt 2 does the work.
func TestDurableKill2Proc_B_StartedBeforeAdmission(t *testing.T) {
	h := newDK(t, dkCfg{Role: "drive", Mode: "queued", Dur: "strict", Graph: "one", Max: 3, Delay: dkShortDel})
	h.crash(h.cfg(func(c *dkCfg) { c.Boundary = "b" }), func() {
		assert.Equal(t, dkRow{State: AttemptStateOpen, Used: 1, Reserved: 1}, h.row("charge"))
		assert.Equal(t, []AttemptKind{AttemptStarted}, dkKinds(h.events("charge")))
		assert.Zero(t, h.calls("charge"), "never invoked")
		h.checkLiveClaim()
	})
	h.skippedFirst = true
	h.joinKey("join-b")
	h.recoverQueued(0, DispositionDone)
	assert.EqualValues(t, 1, h.calls("charge"), "only attempt 2 ran")
	assert.EqualValues(t, 2, h.intQ(h.side, `SELECT attempt FROM dk_calls WHERE node = 'charge'`))
	keys, hits := h.effects()
	assert.Equal(t, [2]int64{1, 1}, [2]int64{keys, hits})
	assert.Equal(t, dkCrashed, dkKinds(h.events("charge")))
	h.assertCrashInterrupted("charge")
	h.finalPublic("charge", AttemptStateSucceeded, 2, dkCrashed)
}

// (b, direct, last attempt) Started committed and the action entered, with prior compensable work, on the LAST
// attempt: the outcome is unknown. Recovery neither retries nor fails it, and compensates nothing. A resolution whose
// acknowledgement is lost (its process dies after the commit) replays by key, applies once, and rolls back once.
func TestDurableKill2Proc_B_LastAttemptUnknownThenLostResolutionAck(t *testing.T) {
	h := newDK(t, dkCfg{Role: "drive", Mode: "direct", Dur: "strict", Graph: "saga", Max: 1, Delay: dkShortDel})
	h.crash(h.cfg(func(c *dkCfg) { c.Boundary = "b" }), func() {
		assert.Equal(t, dkRow{State: AttemptStateOpen, Used: 1, Reserved: 1}, h.row("charge"))
		assert.Equal(t, []AttemptKind{AttemptStarted}, dkKinds(h.events("charge")))
		assert.EqualValues(t, 1, h.calls("charge"))
		assert.Equal(t, Completed, h.status("prep"), "prior compensable work is committed")
	})
	out := h.run(h.base)
	require.Len(t, out.Exec, 1)
	assert.Contains(t, out.Exec[0], "unknown", "the drive reports the unknown outcome")
	assert.Equal(t, AttemptStateIndeterminateBlocking, h.row("charge").State)
	assert.Equal(t, []AttemptKind{AttemptStarted, AttemptInterrupted}, dkKinds(h.events("charge")))
	h.assertCrashInterrupted("charge")
	assert.EqualValues(t, 1, h.calls("charge"), "never re-invoked")
	assert.Zero(t, h.intQ(h.side, `SELECT count(*) FROM dk_comp`), "an unknown outcome is not a failure")
	assert.Equal(t, Completed, h.status("prep"))
	assert.EqualValues(t, 1, h.active())

	// The request commits; its process dies before anyone sees the reply.
	h.crash(h.cfg(func(c *dkCfg) { c.Role, c.Boundary, c.Key = "request", "lostack", "tkt-1" }), func() {
		assert.EqualValues(t, 1, h.intQ(h.raw, `SELECT count(*) FROM attempt_resolutions WHERE workflow_id = ? AND state = 1`, dkID))
	})
	replay := h.run(h.cfg(func(c *dkCfg) { c.Role, c.Key, c.Key2 = "request", "tkt-1", "tkt-2" }))
	assert.Empty(t, replay.ReqErr)
	assert.Equal(t, int(ResolutionPending), replay.ReqSt, "the replay returns the recorded request")
	assert.Equal(t, "ErrConflict", replay.Conf, "another key for the same attempt conflicts")
	assert.EqualValues(t, 1, h.intQ(h.raw, `SELECT count(*) FROM attempt_resolutions WHERE workflow_id = ?`, dkID))

	out = h.run(h.base)
	require.Len(t, out.Exec, 1)
	assert.NotEmpty(t, out.Exec[0], "a hard resolution fails the run")
	assert.Equal(t, AttemptStateResolvedFailed, h.row("charge").State)
	resolved := []AttemptKind{AttemptStarted, AttemptInterrupted, AttemptResolved}
	assert.Equal(t, resolved, dkKinds(h.events("charge")))
	assert.EqualValues(t, 1, h.intQ(h.side, `SELECT count(*) FROM dk_comp`), "compensated exactly once")
	assert.Equal(t, Compensated, h.status("prep"))
	assert.EqualValues(t, 1, h.calls("charge"))
	assert.EqualValues(t, 0, h.active(), "retired")

	again := h.run(h.cfg(func(c *dkCfg) { c.Role, c.Key = "request", "tkt-1" }))
	assert.Empty(t, again.ReqErr)
	assert.Equal(t, int(ResolutionApplied), again.ReqSt, "a replay after retirement reports the application")
	assert.Equal(t, replay.ReqAt, again.ReqAt, "the same recorded request")
	assert.EqualValues(t, h.intQ(h.raw, `SELECT seq FROM attempt_events WHERE workflow_id = ? AND kind = ?`, dkID,
		int(AttemptResolved)), again.ReqSeq, "AppliedSequence is the Resolved event")
	h.finalPublic("charge", AttemptStateResolvedFailed, 1, resolved)
}

// (c) The effect is recorded outside the engine, the outcome is not. Recovery spends attempt 1 (Interrupted{crash})
// and runs attempt 2 with the SAME effect key: two invocations, one effect.
func TestDurableKill2Proc_C_EffectBeforeOutcome(t *testing.T) {
	for _, mode := range []string{"direct", "queued"} {
		for _, dur := range dkDurabilities {
			t.Run(mode+"/"+dur, func(t *testing.T) {
				h := newDK(t, dkCfg{Role: "drive", Mode: mode, Dur: dur, Graph: "one", Max: 3, Delay: dkShortDel})
				h.crash(h.cfg(func(c *dkCfg) { c.Boundary = "c" }), func() {
					assert.Equal(t, dkRow{State: AttemptStateOpen, Used: 1, Reserved: 1}, h.row("charge"))
					assert.Equal(t, []AttemptKind{AttemptStarted}, dkKinds(h.events("charge")))
					assert.EqualValues(t, 1, h.calls("charge"))
					keys, hits := h.effects()
					assert.Equal(t, [2]int64{1, 1}, [2]int64{keys, hits}, "the effect happened")
					if mode == "queued" {
						h.checkLiveClaim()
					}
				})
				if mode == "queued" {
					h.recoverQueued(0, DispositionDone)
				} else {
					out := h.run(h.base)
					assert.Equal(t, []string{""}, out.Exec)
					assert.EqualValues(t, 0, h.active(), "retired")
				}
				assert.EqualValues(t, 2, h.calls("charge"), "attempt 2 ran: the engine cannot know the effect happened")
				assert.EqualValues(t, 1, h.callKeys(), "both attempts used the same effect key")
				keys, hits := h.effects()
				assert.Equal(t, [2]int64{1, 2}, [2]int64{keys, hits}, "one logical effect, deduplicated by its key")
				assert.Equal(t, dkCrashed, dkKinds(h.events("charge")))
				h.assertCrashInterrupted("charge")
				assert.Equal(t, Completed, h.status("ship"))
				h.finalPublic("charge", AttemptStateSucceeded, 2, dkCrashed)
			})
		}
	}
}

// parkedPrecondition: attempt 1 failed retryably and its deferral is committed.
func (h *dkHarness) deferredPrecondition() dkRow {
	h.t.Helper()
	r := h.row("charge")
	assert.Equal(h.t, AttemptStateDeferred, r.State)
	assert.Equal(h.t, 1, r.Used)
	assert.Equal(h.t, []AttemptKind{AttemptStarted, AttemptRetrying}, dkKinds(h.events("charge")))
	assert.EqualValues(h.t, 1, h.calls("charge"))
	return r
}

// (d) Deferred committed, the Parked settlement never written: the row stays CLAIMED with a live lease. Even once
// the retry is due, it waits for the lease to lapse; then a fresh token reclaims it without spending an attempt.
func TestDurableKill2Proc_D_DeferredBeforePark(t *testing.T) {
	for _, dur := range dkDurabilities {
		t.Run(dur, func(t *testing.T) {
			h := newDK(t, dkCfg{Role: "drive", Mode: "queued", Dur: dur, Graph: "one", Max: 3, Delay: dkParkWait,
				FailFirst: true})
			h.crash(h.cfg(func(c *dkCfg) { c.Boundary = "d" }), func() {
				h.deferredPrecondition()
				h.checkLiveClaim()
				assert.False(t, h.queue().Parked.Valid, "not parked")
			})
			h.joinKey("join-d")
			// dkDueSoon: the retry is due, the dead child's lease is not lapsed.
			h.recoverQueued(dkDueSoon, DispositionDone)
			assert.EqualValues(t, 2, h.calls("charge"))
			keys, hits := h.effects()
			assert.Equal(t, [2]int64{1, 1}, [2]int64{keys, hits})
			assert.Equal(t, dkRetried, dkKinds(h.events("charge")), "the reclaim spent no attempt")
			h.finalPublic("charge", AttemptStateSucceeded, 2, dkRetried)
		})
	}
}

// (e) The Parked settlement committed (lease and slot released), then the process died. The released park is NOT
// reclaimable before its wake, and IS reclaimable at its wake with no lease to wait for (contrast with (d)).
func TestDurableKill2Proc_E_ReleasedParkBeforeReclaim(t *testing.T) {
	h := newDK(t, dkCfg{Role: "drive", Mode: "queued", Dur: "strict", Graph: "one", Max: 3, Delay: dkParkWait,
		FailFirst: true})
	var t1 int64
	var released dkQueue
	h.crash(h.cfg(func(c *dkCfg) { c.Boundary = "e" }), func() {
		r := h.deferredPrecondition()
		q := h.queue()
		assert.Equal(t, "claimed", q.State)
		released = q
		assert.True(t, q.Parked.Valid, "parked")
		assert.False(t, q.slotTaken(), "the running slot is released")
		assert.EqualValues(t, parkRetry, q.ParkReason.Int64)
		assert.Equal(t, r.NextEligible, q.WakeAt.Int64, "the park wakes at the retry's eligibility")
		assert.Equal(t, sql.NullString{Valid: true}, q.LeaseOwner)
		assert.Equal(t, sql.NullInt64{Valid: true}, q.Expiry)
		assert.Zero(t, q.Attempts)
		rs := h.receipts()
		require.Len(t, rs, 1)
		assert.Equal(t, DispositionParked, rs[0].Disp)
		t1 = rs[0].Token
		require.Positive(t, t1)
		require.Equal(t, sql.NullInt64{Int64: t1, Valid: true}, q.Token)
	})
	h.joinKey("join-e")
	early := h.run(h.cfg(func(c *dkCfg) { c.Role = "probe" }))
	t.Logf("early probe: %+v", early.Disp)
	require.Len(t, early.Disp, 1)
	require.Equal(t, dkDisp{Disp: DispositionNoWork}, early.Disp[0])
	require.Equal(t, released, h.queue())
	// dkDueSoon < dkTTL: a crash-left lease would still be live here; a released park needs none to lapse.
	out := h.run(h.cfg(func(c *dkCfg) { c.Offset = dkDueSoon }))
	require.Len(t, out.Disp, 1)
	require.Empty(t, out.Disp[0].Err)
	assert.Equal(t, DispositionDone, out.Disp[0].Disp, "the first claim at the wake finishes it: %+v", out.Disp)
	q := h.queue()
	assert.Equal(t, "done", q.State)
	assert.EqualValues(t, 1, q.Attempts, "a normal park resets the queue attempt count")
	assert.Equal(t, []byte(dkBizKey), q.Key)
	rs := h.receipts()
	require.Len(t, rs, 2)
	assert.Greater(t, rs[1].Token, t1, "a fresh token")
	require.Equal(t, DispositionDone, rs[1].Disp)
	require.Equal(t, out.Disp[0].Seq, rs[1].Seq)
	s := h.store()
	first, err := s.DispatchOutcome(context.Background(), dkID, rs[0].Seq)
	require.NoError(t, err)
	assert.Equal(t, DispositionParked, first.Disposition, "the parked claim's receipt survives")
	assert.EqualValues(t, 2, h.calls("charge"))
	keys, hits := h.effects()
	assert.Equal(t, [2]int64{1, 1}, [2]int64{keys, hits})
	h.finalPublic("charge", AttemptStateSucceeded, 2, dkRetried)
}

// (f) A sibling's hard failure is committed (the halt) while charge's attempt is in flight, and the process dies
// before that attempt drains. Recovery retains the unknown attempt and never runs it again.
func TestDurableKill2Proc_F_HaltBeforeDrain(t *testing.T) {
	for _, mode := range []string{"direct", "queued"} {
		t.Run(mode, func(t *testing.T) {
			h := newDK(t, dkCfg{Role: "drive", Mode: mode, Dur: "strict", Graph: "halt", Max: 3, Delay: dkShortDel})
			h.crash(h.cfg(func(c *dkCfg) { c.Boundary = "f" }), func() {
				assert.Equal(t, Failed, h.status("boom"), "the halt is committed")
				assert.Equal(t, dkRow{State: AttemptStateOpen, Used: 1, Reserved: 1}, h.row("charge"), "charge in flight")
				assert.Equal(t, []AttemptKind{AttemptStarted}, dkKinds(h.events("charge")))
				if mode == "queued" {
					assert.EqualValues(t, 1, h.intQ(h.raw, `SELECT halted FROM ready_runs WHERE workflow_id = ?`, dkID))
					h.checkLiveClaim()
				}
			})
			if mode == "queued" {
				h.recoverQueued(0, DispositionFailed)
			} else {
				out := h.run(h.base)
				require.Len(t, out.Exec, 1)
				assert.Contains(t, out.Exec[0], "boom")
				assert.NotContains(t, out.Exec[0], dkBoomMsg, "recovered from the journal, which holds no error text")
			}
			assert.EqualValues(t, 1, h.calls("charge"), "never re-invoked after the halt")
			assert.EqualValues(t, 1, h.calls("boom"))
			retained := []AttemptKind{AttemptStarted, AttemptInterrupted}
			assert.Equal(t, retained, dkKinds(h.events("charge")))
			h.assertCrashInterrupted("charge")
			assert.Equal(t, Failed, h.status("boom"))
			assert.EqualValues(t, 0, h.active(), "retired")
			h.finalPublic("charge", AttemptStateIndeterminateRetained, 1, retained)
		})
	}
}

// (g) A queued rollback's final save committed (prep compensated), the process died before it was synced, proven
// and settled. A fresh token finishes the settlement without compensating again.
func TestDurableKill2Proc_G_FinalRollbackSaveBeforeProof(t *testing.T) {
	for _, dur := range dkDurabilities {
		t.Run(dur, func(t *testing.T) {
			h := newDK(t, dkCfg{Role: "drive", Mode: "queued", Dur: dur, Graph: "saga", Max: 3, Delay: dkShortDel,
				FailCharge: true})
			failed := []AttemptKind{AttemptStarted, AttemptFailed}
			h.crash(h.cfg(func(c *dkCfg) { c.Boundary = "g" }), func() {
				assert.EqualValues(t, 1, h.intQ(h.raw, `SELECT rolling_back FROM workflows WHERE id = ?`, dkID))
				assert.Equal(t, Compensated, h.status("prep"))
				assert.EqualValues(t, 1, h.intQ(h.side, `SELECT count(*) FROM dk_comp`))
				assert.Equal(t, AttemptStateFailed, h.row("charge").State)
				assert.Equal(t, failed, dkKinds(h.events("charge")))
				h.checkLiveClaim()
			})
			h.joinKey("join-g")
			h.recoverQueued(0, DispositionFailed)
			assert.EqualValues(t, 1, h.intQ(h.side, `SELECT count(*) FROM dk_comp`), "compensated exactly once")
			assert.EqualValues(t, 1, h.calls("charge"))
			assert.Equal(t, Compensated, h.status("prep"))
			assert.EqualValues(t, 0, h.active(), "retired in the terminal settlement")
			h.finalPublic("charge", AttemptStateFailed, 1, failed)
		})
	}
}

// An action that panics takes its process down (the executor has no recover): a real crash mid-attempt. Recovery
// spends that attempt as Interrupted{crash} and retries; the panic value reaches no stored row.
func TestDurableKill2Proc_ActionPanicIsACrash(t *testing.T) {
	for _, mode := range []string{"direct", "queued"} {
		t.Run(mode, func(t *testing.T) {
			h := newDK(t, dkCfg{Role: "drive", Mode: mode, Dur: "strict", Graph: "one", Max: 3, Delay: dkShortDel})
			out := h.die(h.cfg(func(c *dkCfg) { c.PanicFirst = true }))
			h.noSentinels()
			assert.Contains(t, out, dkPanicMsg, "the Go runtime reports the panic on the dying process's stderr")
			assert.Equal(t, dkRow{State: AttemptStateOpen, Used: 1, Reserved: 1}, h.row("charge"))
			assert.Equal(t, []AttemptKind{AttemptStarted}, dkKinds(h.events("charge")))
			assert.EqualValues(t, 1, h.calls("charge"))
			if mode == "queued" {
				h.checkLiveClaim()
				h.recoverQueued(0, DispositionDone)
			} else {
				assert.Equal(t, []string{""}, h.run(h.base).Exec)
				assert.EqualValues(t, 0, h.active(), "retired")
			}
			assert.EqualValues(t, 2, h.calls("charge"))
			keys, hits := h.effects()
			assert.Equal(t, [2]int64{1, 1}, [2]int64{keys, hits})
			assert.Equal(t, dkCrashed, dkKinds(h.events("charge")))
			h.assertCrashInterrupted("charge")
			h.finalPublic("charge", AttemptStateSucceeded, 2, dkCrashed) // includes the no-sentinel scan
		})
	}
}

// A committed durable success next to an untouched durable dependent.
func TestDurableKill2Proc_H_SucceededNever(t *testing.T) {
	h := newDK(t, dkCfg{Role: "drive", Mode: "queued", Dur: "batched3", Graph: "chain", Max: 3, Delay: dkShortDel})
	h.crash(h.cfg(func(c *dkCfg) { c.Boundary = "h" }), func() {
		h.checkLiveClaim()
		h.assertCalls("charge", []int{1})
		require.Equal(t, Completed, h.status("charge"))
		require.Equal(t, dkRow{State: AttemptStateSucceeded, Used: 1}, h.row("charge"))
		require.Equal(t, dkS1Succ, dkKinds(h.events("charge")))
		require.Equal(t, dkRow{State: AttemptStateNever}, h.row("ship"))
		require.Empty(t, h.events("ship"))
		require.Zero(t, h.calls("ship"))
	})
	h.recoverQueued(0, DispositionDone)
	h.finalPublic("charge", AttemptStateSucceeded, 1, dkS1Succ)
	h.finalPublic("ship", AttemptStateSucceeded, 1, dkS1Succ)
}
