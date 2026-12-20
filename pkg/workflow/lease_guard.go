package workflow

// M26 R5a-1 — the lease guard: local assurance that a claimed drive still owns its lease.
//
// The lease row's expiry decides when a competitor may claim; the fencing token decides whose writes land. Neither
// tells the owner, locally, that it may have lost the lease while one long action ran without a checkpoint. A guard
// gives a claimed drive a monotonic deadline — a local cutoff independent of the SQL fence — and keeps it
// ahead by renewing on a cadence. Past the deadline the drive has lost assurance: it launches nothing more, commits
// no owner write and releases nothing; the claim is left to lapse.
//
//   - The deadline is anchor + TTL − every, the anchor being a monotonic sample taken BEFORE the transaction that
//     granted or confirmed the lease (the claim or a confirmed renewal). A slow transaction spends
//     its own budget; no reply can extend a deadline already past.
//   - The state (deadline, phase, cause) is one immutable value behind a CAS: an advance re-reads it and refuses at
//     or past the OLD deadline, an expiry compares against the state it expires, and loss is sticky — a late
//     successful renewal never revives a lost guard.
//   - A watchdog timer publishes expiry and cancels the drive without taking the store's or any authority's mutex,
//     so a renewal blocked on the single connection, s.mu or SQLite's writer lock cannot delay the cutoff.
//   - check() is synchronous and lock-free: owner writes call it at their fence check and again as the last step
//     before COMMIT; forward admissions (a level launch, a retry, an undo) call it too. An authorized COMMIT may
//     still land after the deadline passes — SQLite's writer lock orders it before any competitor's claim — but no
//     owner operation follows a loss.
//
// Dispatch hands the same grant to the queue drive after binding.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3lib "modernc.org/sqlite/lib"
)

var (
	// errLeaseAssuranceLost: a claimed drive can no longer show that it owns its lease. It matches ErrFencedOut (the
	// drive must stop writing) but does not by itself prove that another owner superseded it.
	errLeaseAssuranceLost = fmt.Errorf("%w: lease assurance lost", ErrFencedOut)
	// errLeaseUncertain: the deadline passed before a renewal was confirmed (or a renewal's outcome is unknown).
	errLeaseUncertain = fmt.Errorf("%w: the lease was not confirmed before its local cutoff", errLeaseAssuranceLost)
	// errLeaseSuperseded: the store refused this exact claim (released, or reclaimed by another owner).
	errLeaseSuperseded = fmt.Errorf("%w: the lease was superseded", errLeaseAssuranceLost)
	// errLeaseClosed: the guard's grant ended (released); nothing more may be written under it.
	errLeaseClosed = fmt.Errorf("%w: the lease grant ended", ErrFencedOut)
	// errRenewBusy: a renewal found the database busy before it changed anything (safe to retry within budget).
	errRenewBusy = errors.New("lease renewal: database busy before any write")
	// errRenewQuiesced: the queue drive's authority settled; its renewals end without a loss (M26 R5a-2).
	errRenewQuiesced = errors.New("lease renewal: the drive settled")
)

// leaseGuardBusyHookForTest observes a busy renewal attempt that is retried. Tests only.
var leaseGuardBusyHookForTest func()

// minLeaseGuardEvery is the smallest renewal interval a store accepts.
const minLeaseGuardEvery = 10 * time.Millisecond

// WithLeaseHeartbeat enables periodic lease renewal and a local cutoff for
// dispatchers and for direct drives using [Workflow.WithMultiProcessLocker].
// Use the same concrete *SQLiteStore to claim and drive. An unclaimed drive
// gets no heartbeat. Calling Claim manually and then relying on the cached
// token in Execute returns [ErrValidation]. Omit this option to preserve
// existing dispatch heartbeats and direct drive behavior.
//
// Use [WithMultiProcess]. A zero interval selects one third of the [WithLeaseTTL]
// duration (10s with the default 30s lease). The resolved interval must be at
// least 10ms and strictly less than half the lease duration. The lease duration
// may be at most 1<<62 nanoseconds. [NewSQLiteStore] returns [ErrValidation]
// for an invalid configuration before creating files or directories.
//
// The cutoff is one lease duration minus one interval from the monotonic
// start of the claim or last confirmed heartbeat. Missing that cutoff or
// losing the claim cancels the drive context and stops new admissions and
// owner writes. An already admitted call or authorized commit can finish.
// Actions should honor cancellation and make external effects idempotent.
//
// A direct drive reports loss through [ErrFencedOut]. For dispatch, inspect
// [RunNextResult] and the claim's receipt. A local timeout alone cannot
// establish that another worker took over.
func WithLeaseHeartbeat(every time.Duration) SQLiteOption {
	return func(d *sqliteDurability) {
		d.guardSet = true
		d.guardEvery = every
	}
}

// resolveLeaseGuard validates a store's guard configuration before anything is created on disk: the guard needs a
// multi-process store, and its interval must leave a renewal in every half lease. It returns the resolved interval
// (0 = no guard).
func resolveLeaseGuard(d sqliteDurability) (time.Duration, error) {
	if !d.guardSet {
		return 0, nil
	}
	if !d.mp {
		return 0, fmt.Errorf("%w: a lease heartbeat requires a multi-process store (WithMultiProcess)", ErrValidation)
	}
	ttl := d.leaseTTL
	if ttl <= 0 {
		ttl = defaultLeaseTTL
	}
	every := d.guardEvery
	if every == 0 {
		every = ttl / 3
	}
	switch {
	case every < 0:
		return 0, fmt.Errorf("%w: lease heartbeat interval %v is negative", ErrValidation, d.guardEvery)
	case every < minLeaseGuardEvery:
		return 0, fmt.Errorf("%w: lease heartbeat interval %v is below %v", ErrValidation, every, minLeaseGuardEvery)
	case every >= ttl-every: // also refuses every >= ttl/2
		return 0, fmt.Errorf("%w: lease heartbeat interval %v must be below half the lease TTL %v", ErrValidation, every, ttl)
	case ttl > time.Duration(1<<62): // expiry is checked separately against the live clock
		return 0, fmt.Errorf("%w: lease TTL %v is too large", ErrValidation, ttl)
	}
	return every, nil
}

type guardPhase uint8

const (
	guardLive guardPhase = iota
	guardLost
	guardClosed
)

// guardState is one immutable state of a guard. A transition replaces it whole (CAS).
type guardState struct {
	ver    uint64
	anchor time.Time // monotonic origin of the current assurance window
	phase  guardPhase
	cause  error // guardLost: why (sticky)
}

// leaseGuard is the assurance of one claimed drive (its exact store, workflow, owner and token). Copies of the
// drive's fence share it by pointer.
type leaseGuard struct {
	s     *SQLiteStore
	id    string
	owner string
	token FencingToken
	ttl   time.Duration
	every time.Duration

	st     atomic.Pointer[guardState]
	cancel context.CancelCauseFunc // the drive's context; called once, on loss
	renew  func(ctx context.Context, g *leaseGuard, budget time.Duration) error

	// M26 R5a-2: a dispatch's grant renews by mode. renewMu serializes each renewal attempt with a handoff (a first
	// bind turning the run managed, the queue drive attaching its authority); the mode fields are read under it.
	seq     uint64 // the claim's receipt (a dispatch's grant; 0 otherwise)
	renewMu sync.Mutex
	managed bool
	qa      *queueAuthority
	qf      driveFence

	wake     chan struct{} // re-arm the watchdog (deadline advanced)
	lostCh   chan struct{} // closed once, when the guard is lost
	stop     chan struct{}
	stopOnce sync.Once
	// Only the dispatch/drive goroutine starts and joins renewal workers.
	// Each worker owns a fresh stop channel. The watchdog spans redirects.
	renewStop chan struct{}
	renewDone chan struct{}
	wg        sync.WaitGroup
}

func newLeaseGuard(s *SQLiteStore, id, owner string, token FencingToken, anchor time.Time,
	cancel context.CancelCauseFunc, renew func(context.Context, *leaseGuard, time.Duration) error) *leaseGuard {
	g := &leaseGuard{s: s, id: id, owner: owner, token: token, ttl: s.leaseTTL, every: s.guardEvery,
		cancel: cancel, renew: renew, wake: make(chan struct{}, 1), lostCh: make(chan struct{}), stop: make(chan struct{})}
	g.st.Store(&guardState{anchor: anchor})
	return g
}

func (g *leaseGuard) now() time.Time { return g.s.monoNow() }

// Keep the anchor itself. Adding a very large duration to time.Time can silently
// strip its monotonic component. Sub uses elapsed time for real clock samples.
func (g *leaseGuard) remaining(st *guardState) time.Duration {
	elapsed := g.now().Sub(st.anchor)
	if elapsed < 0 {
		return 0
	}
	return g.ttl - g.every - elapsed
}

// start runs the watchdog and the renewer from the anchor.
func (g *leaseGuard) start(anchor time.Time) {
	g.wg.Add(1)
	go g.watchdog()
	g.startRenewal(anchor)
}

func (g *leaseGuard) startRenewal(anchor time.Time) {
	g.renewStop, g.renewDone = make(chan struct{}), make(chan struct{})
	go g.renewer(anchor, g.renewStop, g.renewDone)
}

// pauseRenewal joins the whole attempt, including publication of its result.
// Called outside both the store and authority locks.
func (g *leaseGuard) pauseRenewal() {
	if g == nil || g.renewStop == nil {
		return
	}
	close(g.renewStop)
	<-g.renewDone
	g.renewStop, g.renewDone = nil, nil
}

func (g *leaseGuard) resumeRenewal() error {
	if g == nil {
		return nil
	}
	if err := g.check(); err != nil {
		return err
	}
	// The redirect itself bought no time. A missed tick runs immediately.
	g.startRenewal(g.st.Load().anchor)
	return nil
}

// check reports whether the drive may still act as the owner. Past the deadline it latches the loss itself (an
// action may be running while the watchdog is not scheduled). Nil-safe: no guard, no check.
func (g *leaseGuard) check() error {
	if g == nil {
		return nil
	}
	for {
		cur := g.st.Load()
		switch cur.phase {
		case guardLost:
			return cur.cause
		case guardClosed:
			return errLeaseClosed
		}
		if g.remaining(cur) > 0 {
			if g.st.Load() != cur {
				continue
			}
			return nil
		}
		if err, done := g.expire(cur); done {
			return err
		}
	}
}

// expire latches the loss of exactly state cur (its deadline passed). done=false: the state changed meanwhile
// (re-evaluate it).
func (g *leaseGuard) expire(cur *guardState) (error, bool) { //nolint:revive // (err, done) reads naturally here
	next := &guardState{ver: cur.ver + 1, anchor: cur.anchor, phase: guardLost, cause: errLeaseUncertain}
	if !g.st.CompareAndSwap(cur, next) {
		return nil, false
	}
	close(g.lostCh)
	g.cancel(errLeaseUncertain)
	return errLeaseUncertain, true
}

// lose latches a loss with cause (sticky: an earlier cause is kept) and cancels the drive.
func (g *leaseGuard) lose(cause error) error {
	for {
		cur := g.st.Load()
		switch cur.phase {
		case guardLost:
			return cur.cause
		case guardClosed:
			return errLeaseClosed
		}
		next := &guardState{ver: cur.ver + 1, anchor: cur.anchor, phase: guardLost, cause: cause}
		if g.st.CompareAndSwap(cur, next) {
			close(g.lostCh)
			g.cancel(cause)
			return cause
		}
	}
}

// advance moves the deadline to anchor + TTL − every after a confirmed refresh of this exact grant, the anchor being
// sampled before that refresh's transaction. Refused (and the loss latched) at or past the current deadline, so a
// reply that arrives after the cutoff never revives the drive.
func (g *leaseGuard) advance(anchor time.Time) error {
	for {
		cur := g.st.Load()
		switch cur.phase {
		case guardLost:
			return cur.cause
		case guardClosed:
			return errLeaseClosed
		}
		if g.remaining(cur) <= 0 {
			if err, done := g.expire(cur); done {
				return err
			}
			continue
		}
		if !anchor.After(cur.anchor) {
			return nil
		}
		if g.st.CompareAndSwap(cur, &guardState{ver: cur.ver + 1, anchor: anchor}) {
			select {
			case g.wake <- struct{}{}:
			default:
			}
			return nil
		}
	}
}

// close ends a live grant (its release was authorized): later checks fail with errLeaseClosed and no timer can turn
// it live again. A lost guard stays lost.
func (g *leaseGuard) close() {
	if g == nil {
		return
	}
	for {
		cur := g.st.Load()
		if cur.phase != guardLive {
			return
		}
		if g.st.CompareAndSwap(cur, &guardState{ver: cur.ver + 1, anchor: cur.anchor, phase: guardClosed}) {
			return
		}
	}
}

// stopAndJoin stops the watchdog and the renewer and waits for both: after it returns, no renewal of this guard can
// commit. Never call it while holding s.mu (a renewal may be waiting for it).
func (g *leaseGuard) stopAndJoin() {
	g.stopOnce.Do(func() {
		close(g.stop)
		g.pauseRenewal()
	})
	g.wg.Wait()
}

// watchdog publishes the expiry of the current deadline. It takes no lock.
func (g *leaseGuard) watchdog() {
	defer g.wg.Done()
	t := time.NewTimer(time.Hour)
	defer t.Stop()
	for {
		cur := g.st.Load()
		if cur.phase != guardLive {
			return
		}
		d := g.remaining(cur)
		if d <= 0 {
			_, _ = g.expire(cur) //nolint:errcheck // published by expire itself; a changed state is re-read next pass
			continue
		}
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		t.Reset(d)
		select {
		case <-g.stop:
			return
		case <-g.wake:
		case <-t.C:
		}
	}
}

// renewer renews every `every` from the anchor (a missed tick runs at once) until stopped or lost.
func (g *leaseGuard) renewer(anchor time.Time, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	t := time.NewTimer(time.Hour)
	defer t.Stop()
	next := anchor
	for {
		if d := g.every - g.now().Sub(next); d > 0 {
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
			t.Reset(d)
			select {
			case <-stop:
				return
			case <-t.C:
			}
		} else {
			select {
			case <-stop:
				return
			default:
			}
		}
		if g.check() != nil {
			return
		}
		t0 := g.now()
		if err := g.renewWithin(stop); err != nil {
			if errors.Is(err, errRenewBusy) {
				continue // the window is spent; check() latches the expiry on the next pass
			}
			if errors.Is(err, errRenewQuiesced) {
				return // the drive's authority settled: an orderly end, not a loss
			}
			_ = g.lose(err) //nolint:errcheck // the loss is published (and the drive cancelled); the renewer ends
			return
		}
		if g.advance(t0) != nil {
			return
		}
		next = t0
	}
}

// renewBudget bounds one renewal attempt: half an interval, and never past the deadline.
func (g *leaseGuard) renewBudget() time.Duration {
	left := g.remaining(g.st.Load())
	if half := g.every / 2; half < left {
		return half
	}
	return left
}

// renewWithin renews once, retrying a positively side-effect-free busy start while the window allows it.
func (g *leaseGuard) renewWithin(stop <-chan struct{}) error {
	for {
		budget := g.renewBudget()
		if budget <= 0 {
			return errRenewBusy
		}
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		select {
		case <-stop:
			cancel()
			return errRenewBusy
		default:
		}
		// Drain this bounded attempt. Stop must never hide an actual uncertain commit.
		err := g.renew(ctx, g, budget)
		cancel()
		if err == nil || !errors.Is(err, errRenewBusy) {
			return err
		}
		if h := leaseGuardBusyHookForTest; h != nil {
			h()
		}
		pause := g.every / 10
		if b := g.renewBudget() / 2; b < pause {
			pause = b
		}
		if pause <= 0 {
			return errRenewBusy
		}
		select {
		case <-stop:
			return errRenewBusy
		case <-time.After(pause):
		}
	}
}

// renewDirectGuarded holds the store mutex through loss publication. Retry only
// typed BEGIN contention or a spent local attempt budget before publication.
func (s *SQLiteStore) renewDirectGuarded(ctx context.Context, g *leaseGuard, budget time.Duration) error {
	return s.renewGuardedTx(ctx, g, budget, func(ctx context.Context, tx *sql.Tx) error {
		expiry, err := s.checkedExpiry(s.clock.Now())
		if err != nil {
			return fmt.Errorf("%w: %w", errLeaseUncertain, err)
		}
		res, err := tx.ExecContext(ctx, `UPDATE leases SET expiry = ?, lease_rev = lease_rev + 1
  WHERE workflow_id = ? AND fencing_token = ? AND owner_id = ?`, expiry, g.id, int64(g.token), g.owner)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return errRenewBusy
			}
			return fmt.Errorf("%w: guarded renew: %w", errLeaseUncertain, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("%w: guarded renew count: %w", errLeaseUncertain, err)
		}
		if n != 1 {
			return g.refusedGrant(tx)
		}
		return nil
	})
}

// renewManagedGuarded renews the lease of a managed (queued ready) run under g's exact claim, before its queue drive
// has an authority (M26 R5a-2): the claim must be the run's latest open receipt, under a lease at exactly g's token and
// owner, and the renewal bumps the ready revision as every authorized change of a managed run must.
func (s *SQLiteStore) renewManagedGuarded(ctx context.Context, g *leaseGuard, budget time.Duration) error {
	return s.renewGuardedTx(ctx, g, budget, func(ctx context.Context, tx *sql.Tx) error {
		if err := checkExactClaimLocked(ctx, tx, g.id, claimRef{token: g.token, seq: g.seq, guard: g}); err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == context.DeadlineExceeded {
				return errRenewBusy
			}
			if errors.Is(err, ErrFencedOut) {
				return g.refusedGrant(tx)
			}
			return fmt.Errorf("%w: managed renew: %w", errLeaseUncertain, err)
		}
		expiry, err := s.checkedExpiry(s.clock.Now())
		if err != nil {
			return fmt.Errorf("%w: %w", errLeaseUncertain, err)
		}
		res, err := tx.ExecContext(ctx, `UPDATE leases SET expiry = ?, lease_rev = lease_rev + 1, ready_rev = ready_rev + 1
  WHERE workflow_id = ? AND fencing_token = ? AND owner_id = ?`, expiry, g.id, int64(g.token), g.owner)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return errRenewBusy
			}
			return fmt.Errorf("%w: managed renew: %w", errLeaseUncertain, err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return g.refusedGrant(tx)
		}
		return nil
	})
}

// renewQueuedGuarded renews a queue drive's claim under its authority (M26 R5a-2): serialized with the settlement by
// the authority's mutex (a final settlement closes it: the renewal then stops without a loss), through the queue
// drive's own fence check (exact claim, managed predicate, owner), authorized by g last. A renewal that fails latches
// the authority's loss too.
func (s *SQLiteStore) renewQueuedGuarded(ctx context.Context, a *queueAuthority, f driveFence, g *leaseGuard, budget time.Duration) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return errRenewQuiesced
	}
	if a.lost.Load() {
		return g.lose(fmt.Errorf("%w: the queue claim was lost", errLeaseUncertain))
	}
	id := f.conds[len(f.conds)-1].id
	err := s.renewGuardedTx(ctx, g, budget, func(ctx context.Context, tx *sql.Tx) error {
		err := s.checkFencingLocked(ctx, tx, id, f)
		switch {
		case err == nil, errors.Is(err, errRenewBusy), errors.Is(err, errLeaseAssuranceLost):
			return err
		case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == context.DeadlineExceeded:
			return errRenewBusy
		case errors.Is(err, ErrFencedOut):
			return g.refusedGrant(tx)
		}
		return fmt.Errorf("%w: queue renew: %w", errLeaseUncertain, err)
	})
	if err != nil && !errors.Is(err, errRenewBusy) {
		a.lost.Store(true)
	}
	return err
}

// renewGuardedTx is one guarded renewal: under the store mutex, on a pinned connection whose busy budget is the
// attempt's, body runs in a writer transaction authorized by g immediately before COMMIT. Only a typed busy BEGIN or the
// attempt's own budget spent before COMMIT is retryable (errRenewBusy); every other failure latches the loss.
func (s *SQLiteStore) renewGuardedTx(ctx context.Context, g *leaseGuard, budget time.Duration,
	body func(context.Context, *sql.Tx) error) (ret error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		if ret != nil && !errors.Is(ret, errRenewBusy) {
			ret = g.lose(ret)
		}
	}()
	if err := g.check(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return errRenewBusy
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return errRenewBusy
		}
		return fmt.Errorf("%w: renewal connection: %w", errLeaseUncertain, err)
	}
	defer conn.Close() //nolint:errcheck // return the pin
	if d, ok := ctx.Deadline(); ok {
		if remaining := time.Until(d); remaining < budget {
			budget = remaining
		}
	}
	if budget <= 0 {
		return errRenewBusy
	}
	ms := budget.Milliseconds()
	if ms > 5000 {
		ms = 5000
	}
	// Install the restore even if setting the pragma itself reports an error.
	defer func() {
		if _, rerr := conn.ExecContext(context.Background(), "PRAGMA busy_timeout = 5000"); rerr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn }) //nolint:errcheck // discard
			ret = fmt.Errorf("%w: restore busy timeout: %w", errLeaseUncertain, rerr)
		}
	}()
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", ms)); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return errRenewBusy
		}
		return fmt.Errorf("%w: set busy timeout: %w", errLeaseUncertain, err)
	}
	if ctx.Err() != nil {
		return errRenewBusy
	}
	if err := g.check(); err != nil {
		return err
	}
	// SQLite's busy handler bounds BEGIN. Own rollback explicitly so a context
	// cancellation cannot race the driver commit or the restoration of the pin.
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		var se *sqlite.Error
		if errors.As(err, &se) && se.Code()&255 == sqlite3lib.SQLITE_BUSY {
			return errRenewBusy
		}
		return fmt.Errorf("%w: guarded renew begin: %w", errLeaseUncertain, err)
	}
	ended := false
	defer func() {
		if !ended {
			if rerr := tx.Rollback(); rerr != nil {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn }) //nolint:errcheck // discard
				ret = fmt.Errorf("%w: rollback: %w", errLeaseUncertain, rerr)
			}
		}
	}()
	if err := g.check(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return errRenewBusy
	}
	if err := body(ctx, tx); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return errRenewBusy
	}
	if err := g.check(); err != nil {
		return err
	}
	ended = true // Commit ends this sql.Tx even if the outcome is uncertain.
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%w: guarded renew commit: %w", errLeaseUncertain, err)
	}
	return nil
}

// releaseGuarded releases exactly g's claim while the guard still authorizes it, then closes the grant. A guard that
// lost assurance releases nothing: the claim is left to lapse, and this handle forgets the token.
func (s *SQLiteStore) releaseGuarded(g *leaseGuard) {
	defer s.forgetToken(g.id, g.token)
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		if g.st.Load().phase == guardLive {
			_ = g.lose(errLeaseUncertain) //nolint:errcheck // recorded on the guard
		}
	}()
	if g.check() != nil {
		return
	}
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit
	res, err := tx.ExecContext(ctx, `UPDATE leases SET owner_id = '', expiry = 0, lease_rev = lease_rev + 1
  WHERE workflow_id = ? AND fencing_token = ? AND owner_id = ?`, g.id, int64(g.token), g.owner)
	if err != nil {
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		return
	}
	if n != 1 {
		_ = g.lose(g.refusedGrant(tx)) //nolint:errcheck // recorded on the guard
		return
	}
	if g.check() != nil {
		return
	}
	if tx.Commit() == nil {
		g.close()
	}
}

// startClaimGuard starts the lease guard of a claim this handle was just granted by a dispatch (M26 R5a-2), its budget
// anchored before the claim's transaction. The returned context is cancelled, with the cause, on loss. A claim that
// spent its whole budget grants nothing: it is forgotten and left to lapse.
func (s *SQLiteStore) startClaimGuard(ctx context.Context, id, owner string, c claimRef, managed bool, anchor time.Time) (context.Context, *leaseGuard, error) {
	token := c.token
	gctx, cancel := context.WithCancelCause(ctx)
	g := newLeaseGuard(s, id, owner, token, anchor, cancel, func(ctx context.Context, lg *leaseGuard, budget time.Duration) error {
		lg.renewMu.Lock()
		defer lg.renewMu.Unlock()
		switch {
		case lg.qa != nil:
			return s.renewQueuedGuarded(ctx, lg.qa, lg.qf, lg, budget)
		case lg.managed:
			return s.renewManagedGuarded(ctx, lg, budget)
		}
		return s.renewDirectGuarded(ctx, lg, budget)
	})
	g.seq, g.managed = c.seq, managed
	if err := g.check(); err != nil {
		s.forgetToken(id, token)
		cancel(err)
		return ctx, nil, err
	}
	g.start(anchor)
	return gctx, g, nil
}

// handoff runs fn (a first bind) with no renewal in flight; once fn's commit is confirmed the grant renews as a managed
// run's. Nil-safe: without a guard it only runs fn.
func (g *leaseGuard) handoff(fn func() error) error {
	if g == nil {
		return fn()
	}
	g.renewMu.Lock()
	defer g.renewMu.Unlock()
	err := fn()
	if err == nil {
		g.managed = true
	}
	return err
}

// attachQueue hands the grant's renewal to the queue drive's authority a, under fence f (M26 R5a-2).
func (g *leaseGuard) attachQueue(a *queueAuthority, f driveFence) {
	g.renewMu.Lock()
	defer g.renewMu.Unlock()
	g.qa, g.qf, g.managed = a, f, true
}

// endClaimGuard ends a dispatch's grant on every return: no renewal commits after it, a grant still live is closed
// (its settlement released it, or it is left to lapse: a park), and a lost one is forgotten by this handle.
func (s *SQLiteStore) endClaimGuard(g *leaseGuard) {
	g.stopAndJoin()
	if g.st.Load().phase == guardLost {
		s.forgetToken(g.id, g.token)
	}
	g.close()
	g.cancel(nil)
}

// ownershipGate reports whether every claimed drive running in ctx (this one and the engine drives it runs inside)
// still has assurance of its lease. Forward launches, retries and undo invocations check it.
func ownershipGate(ctx context.Context) error {
	sc, _ := ctx.Value(driveScopeKey{}).(*driveScope) //nolint:errcheck // absent = no claimed drive
	if sc == nil {
		return nil
	}
	for _, g := range sc.guards {
		if err := g.check(); err != nil {
			return err
		}
	}
	return nil
}

// leaseLoss is the lease loss of the drive running in ctx, if any (a loss never triggers a rollback).
func leaseLoss(ctx context.Context) error {
	if err := ownershipGate(ctx); errors.Is(err, errLeaseAssuranceLost) {
		return err
	}
	return nil
}

// forgetToken drops this handle's cached claim of id when it is token (a grant left to lapse).
func (s *SQLiteStore) forgetToken(id string, token FencingToken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokenState[id] == token {
		delete(s.tokenState, id)
		delete(s.claimSeqs, id)
	}
}

// leaseOwnership is the lease assurance of the claimed drives running in a context, for work that runs on a context
// of its own (the rollback pass): check gates each invocation, and lost is closed once any of them is lost.
type leaseOwnership struct {
	scope *driveScope
	admit func() error
	check func() error
	lost  <-chan struct{}
}

// leaseOwnershipOf returns ctx's lease ownership, or nil when no claimed drive with a guard runs in it.
func leaseOwnershipOf(ctx context.Context) *leaseOwnership {
	sc, _ := ctx.Value(driveScopeKey{}).(*driveScope) //nolint:errcheck // absent = no claimed drive
	if sc == nil || len(sc.guards) == 0 {
		return nil
	}
	guards := sc.guards
	lost := guards[0].lostCh
	if len(guards) > 1 {
		merged := make(chan struct{})
		var once sync.Once
		for _, g := range guards {
			go func() {
				select {
				case <-g.lostCh:
					once.Do(func() { close(merged) })
				case <-g.stop: // the guard's drive ended
				}
			}()
		}
		lost = merged
	}
	return &leaseOwnership{scope: sc, admit: func() error { return admitGuards(context.WithoutCancel(ctx)) }, lost: lost, check: func() error {
		for _, g := range guards {
			if err := g.check(); err != nil {
				return err
			}
		}
		return nil
	}}
}

// finishDriveGrant reports a loss that overtook the final operation or was learned during join.
// The dispatcher owns the end of its offered grant.
func finishDriveGrant(ctx context.Context, w *Workflow, release func(), result *error) {
	release()
	if p := activeFamily(ctx, w); p != nil && p.finishErr != nil {
		*result = errors.Join(*result, p.finishErr)
	}
	offer, _ := ctx.Value(driveFenceOfferKey{}).(*driveFenceOffer) //nolint:errcheck // no offered claim
	if offer != nil && offer.w == w && offer.f.guard != nil {
		if st := offer.f.guard.st.Load(); st.phase == guardLost {
			*result = st.cause
		}
	}
}

func (f driveFence) checkGuards() error {
	for _, p := range f.parents {
		if err := p.check(); err != nil {
			return err
		}
	}
	return f.guard.check()
}

// admitGuards observes the actual grants immediately before invocation. A wall jump can
// allow takeover long before the timer. Never run this read from inside a write transaction.
func admitGuards(ctx context.Context) error {
	if err := admitPrepared(ctx); err != nil {
		return err
	}
	sc, _ := ctx.Value(driveScopeKey{}).(*driveScope) //nolint:errcheck // no inherited guards
	if sc == nil || len(sc.guards) == 0 {
		return nil
	}
	for _, g := range sc.guards {
		if err := g.check(); err != nil {
			return err
		}
		if err := g.verifyGrant(); err != nil {
			return err
		}
	}
	if err := ownershipGate(ctx); err != nil {
		return err
	}
	return ctx.Err()
}

// A zero-row write is not proof of takeover if a trigger suppressed it.
func (g *leaseGuard) refusedGrant(q rowQuerier) error {
	var current bool
	if err := q.QueryRowContext(context.Background(), `SELECT EXISTS(SELECT 1 FROM leases WHERE workflow_id=? AND fencing_token=? AND owner_id=?)`,
		g.id, int64(g.token), g.owner).Scan(&current); err != nil || current {
		return errLeaseUncertain
	}
	return errLeaseSuperseded
}

func (g *leaseGuard) verifyGrant() error {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	if err := g.check(); err != nil {
		return err
	}
	if g.seq != 0 {
		c := claimRef{token: g.token, seq: g.seq, guard: g}
		if err := checkExactClaimLocked(context.Background(), g.s.db, g.id, c); err != nil {
			if errors.Is(err, ErrFencedOut) {
				return g.lose(g.refusedGrant(g.s.db))
			}
			return g.lose(fmt.Errorf("%w: verify dispatch claim: %w", errLeaseUncertain, err))
		}
		return g.check()
	}
	var current bool
	if err := g.s.db.QueryRowContext(context.Background(),
		`SELECT EXISTS(SELECT 1 FROM leases WHERE workflow_id=? AND fencing_token=? AND owner_id=?)`,
		g.id, int64(g.token), g.owner).Scan(&current); err != nil {
		return g.lose(fmt.Errorf("%w: verify lease: %w", errLeaseUncertain, err))
	}
	if !current {
		return g.lose(errLeaseSuperseded)
	}
	return g.check()
}
