package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// driveFence is the claim one drive's writes are bound to (M26 R3).
//
// The fencing token a handle holds for a workflow is per HANDLE: after the same handle re-claims the workflow (a
// new token), a write by a drive that started under the OLD token would read the new one and pass the fence. A
// drive is therefore bound, when it starts, to the claim it was started under — the one dispatch claimed for it,
// the one its locker acquired, or else the one its handle holds — and every write it makes is checked against conds.
//
// conds are the lease conditions the drive's writes need, each checked inside the write transaction: its own (its
// claim at exactly its token, or, for a drive that holds no claim, the lease generation it saw unowned at entry) and
// those of the drives that started it in-process (an inline sub-workflow or a fan-out branch runs inside its parent's
// action, on the parent's store), so a superseded parent can neither publish child results nor enqueue child work.
// A separately dispatched child has its own claim and inherits nothing.
//
// An unbound fence (the public Save/SaveCheckpoint/SaveDeltaCheckpoint) uses the handle's current token, as before.
type driveFence struct {
	family  *familyPin
	token   FencingToken
	bound   bool
	conds   []fenceCond
	queue   *queueAuthority // M26 R3d-2: set only for the queue drive of a managed ready run (its exact claim)
	parents []*leaseGuard
	guard   *leaseGuard // M26 R5a-1: the lease guard of this claimed drive (nil: none); shared by copies
}

// fenceCond is one lease condition. Owned: workflow id is claimed, at exactly token. Unowned: id has no live owner
// and its lease generation is still token (0 = no lease row has ever been written), so a claim taken since — even
// one released again — fails it.
type fenceCond struct {
	id      string
	token   FencingToken
	unowned bool
}

// bindDrive returns the fence of a drive of workflowID starting now on this handle, under the inherited conditions.
func (s *SQLiteStore) bindDrive(workflowID string, inherited []fenceCond) (driveFence, error) {
	if !s.dur.mp {
		return driveFence{}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.liveLocked(context.Background(), s.db, workflowID, false); err != nil {
		return driveFence{}, err
	}
	f := driveFence{token: s.heldTokenLocked(workflowID), bound: true}
	self := fenceCond{id: workflowID, token: f.token}
	if f.token == 0 {
		var owner string
		err := s.db.QueryRowContext(context.Background(),
			`SELECT fencing_token, owner_id FROM leases WHERE workflow_id = ?`, workflowID).Scan(&self.token, &owner)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			self.token = 0
		case err != nil:
			return driveFence{}, classifyTxErr("bind drive", err)
		}
		self.unowned = true // an owner present now fails the condition at the first check (verifyOwnership)
	}
	f.conds = append(slices.Clip(inherited), self)
	return f, nil
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// checkCondsLocked refuses (ErrFencedOut) unless every condition still holds.
func checkCondsLocked(ctx context.Context, q rowQuerier, conds []fenceCond) error {
	for _, c := range conds {
		var (
			current FencingToken
			owner   string
		)
		err := q.QueryRowContext(ctx, `SELECT fencing_token, owner_id FROM leases WHERE workflow_id = ?`, c.id).Scan(&current, &owner)
		var holds bool
		switch {
		case errors.Is(err, sql.ErrNoRows):
			holds = c.unowned && c.token == 0
		case err != nil:
			return classifyTxErr("check drive claim", err)
		case c.unowned:
			holds = owner == "" && current == c.token
		default:
			holds = owner != "" && current == c.token
		}
		if !holds {
			if c.unowned {
				return fmt.Errorf("%w: %q was claimed since this unclaimed drive started", ErrFencedOut, c.id)
			}
			return fmt.Errorf("%w: the claim of %q this drive runs under was superseded", ErrFencedOut, c.id)
		}
	}
	return nil
}

type driveFenceOfferKey struct{}

// driveFenceOffer is a claim acquired for ONE drive (by dispatch or by the drive's locker), offered to that
// *Workflow's executeLocked so it binds that exact claim instead of whatever its handle holds when it starts.
type driveFenceOffer struct {
	w *Workflow
	f driveFence
}

// queueOffered reports whether ctx offers w a queue drive's fence (its queue authority).
func queueOffered(ctx context.Context, w *Workflow) bool {
	offer, _ := ctx.Value(driveFenceOfferKey{}).(*driveFenceOffer) //nolint:errcheck // absent = no offer
	return offer != nil && offer.w == w && offer.f.queue != nil
}

// fenceOffered reports whether ctx offers w any drive fence (a dispatcher's or a queue drive's).
func fenceOffered(ctx context.Context, w *Workflow) bool {
	offer, _ := ctx.Value(driveFenceOfferKey{}).(*driveFenceOffer) //nolint:errcheck // absent = no offer
	return offer != nil && offer.w == w
}

func offerDriveFence(ctx context.Context, w *Workflow, f driveFence) context.Context {
	return context.WithValue(ctx, driveFenceOfferKey{}, &driveFenceOffer{w: w, f: f})
}

// driveScope is the running drive's store and conditions.
type driveScope struct {
	store *SQLiteStore
	conds []fenceCond
	// guards: the lease guards of this drive and of the engine drives it runs inside (M26 R5a-1), read-only here —
	// a child checks its ancestors' assurance, it never renews their leases.
	guards []*leaseGuard
}

type (
	driveScopeKey   struct{}
	inheritScopeKey struct{}
)

// driveCondsFor returns the running drive's conditions when it runs on store (the queued-child enqueue checks them).
func driveCondsFor(ctx context.Context, store *SQLiteStore) []fenceCond {
	if sc, _ := ctx.Value(driveScopeKey{}).(*driveScope); sc != nil && sc.store == store { //nolint:errcheck // absent = none
		return sc.conds
	}
	return nil
}

// asEngineChild marks ctx as starting a child drive the engine runs inside the current drive (an inline sub-workflow
// or a fan-out branch): that drive inherits the current drive's conditions if it runs on the same store. A context
// passed to an unrelated drive by a host action is not marked and inherits nothing.
func asEngineChild(ctx context.Context) context.Context {
	sc, _ := ctx.Value(driveScopeKey{}).(*driveScope) //nolint:errcheck // absent = nothing to inherit
	return context.WithValue(ctx, inheritScopeKey{}, sc)
}

// scopeGuards is the lease guards a drive with fence f checks: those of the engine drives it runs inside (whatever
// their store), then its own.
func scopeGuards(ctx context.Context, f driveFence) []*leaseGuard {
	var out []*leaseGuard
	if sc, _ := ctx.Value(inheritScopeKey{}).(*driveScope); sc != nil { //nolint:errcheck // absent = none
		out = append(out, sc.guards...)
	}
	if f.guard != nil {
		out = append(out, f.guard)
	}
	return out
}

func inheritedConds(ctx context.Context, store *SQLiteStore) []fenceCond {
	if sc, _ := ctx.Value(inheritScopeKey{}).(*driveScope); sc != nil && sc.store == store { //nolint:errcheck // absent = none
		return sc.conds
	}
	return nil
}

// resolveDriveFence binds the drive of w starting with ctx. Only a multi-process *SQLiteStore (the concrete type: a
// decorator embedding one keeps its own public Save/checkpoint overrides, unbound) binds; ok=false means "write
// through the public methods". The returned ctx carries this drive's scope and no offer or inheritance mark (a
// nested drive binds its own).
func resolveDriveFence(ctx context.Context, w *Workflow) (context.Context, *SQLiteStore, driveFence, bool, error) {
	s, ok := w.Store.(*SQLiteStore)
	if !ok || s == nil {
		// A store that embeds a *SQLiteStore writes through its public methods, unbound — and never with queue
		// authority, which only the concrete store is offered (M26 R3d-2a).
		if err := refuseManagedDrive(w); err != nil {
			return ctx, nil, driveFence{}, false, err
		}
		return ctx, nil, driveFence{}, false, nil
	}
	var (
		f       driveFence
		offered bool
	)
	if offer, _ := ctx.Value(driveFenceOfferKey{}).(*driveFenceOffer); offer != nil && offer.w == w && s.dur.mp { //nolint:errcheck // absent = no offer
		f, offered = offer.f, true
	}
	// M26 R4a: an id bound to an attempt ledger is driven only by its durable drive (none in R4a), whatever the
	// authority: refused before anything runs. Binding is sticky, and the post-load recheck (verifyOwnershipBound) and
	// every journal write check it again.
	// M26 R4b-2: the durable drive itself is the exception; it validates the binding before anything runs.
	// M26 R4d-3: so is a queued durable drive, offered its queue claim; its open validates the binding under it.
	if !w.durableDrive() || (s.dur.mp && f.queue == nil) {
		if err := s.refuseAttemptBoundNow("drive", w.WorkflowID); err != nil {
			return ctx, nil, driveFence{}, false, err
		}
	}
	if f.queue == nil {
		// M26 R3d-2a: a queued ready run is driven only by its queue drive, which offers its queue authority; any other
		// drive of it (Execute, ExecuteResumable, Tick, a signal or approval resume, a single-process handle) is
		// refused here, before it can run anything. Every journal write re-checks this in its own transaction.
		if err := s.refuseReadyManagedNow("drive", w.WorkflowID); err != nil {
			return ctx, nil, driveFence{}, false, err
		}
	}
	if !s.dur.mp {
		return ctx, nil, driveFence{}, false, nil
	}
	if !offered {
		var err error
		if f, err = s.bindDrive(w.WorkflowID, inheritedConds(ctx, s)); err != nil {
			return ctx, nil, driveFence{}, false, err
		}
		if s.guardEvery > 0 && f.token != 0 {
			// M26 R5a-1: a claim this handle holds from an explicit Claim carries no lease guard; on a guarded store
			// a claimed drive acquires its claim through WithMultiProcessLocker (whose guard covers it from the claim).
			return ctx, nil, driveFence{}, false, fmt.Errorf("%w: a claimed drive on a store with a lease heartbeat "+
				"must take its claim through WithMultiProcessLocker", ErrValidation)
		}
	}
	guards := scopeGuards(ctx, f)
	f.parents = guards
	if f.guard != nil {
		f.parents = guards[:len(guards)-1]
	}
	ctx = context.WithValue(ctx, driveFenceOfferKey{}, (*driveFenceOffer)(nil))
	ctx = context.WithValue(ctx, inheritScopeKey{}, (*driveScope)(nil))
	return context.WithValue(ctx, driveScopeKey{}, &driveScope{store: s, conds: f.conds, guards: guards}), s, f, true, nil
}

// refuseManagedDrive refuses a drive of a queued ready run that does not come from its queue drive (M26 R3d-2a): any
// drive of w on a SQLite store — or a store embedding one — before it delivers, reads timers, claims or runs anything.
// The queue drive offers its authority to the concrete store, where resolveDriveFence admits it.
func refuseManagedDrive(w *Workflow) error {
	s := backingSQLite(w.Store)
	if s == nil {
		return nil
	}
	if err := s.liveEntry(context.Background(), w.WorkflowID, false); err != nil {
		return err
	}

	// M26 R4a; R4b-2: the durable drive of the concrete single-process store is the exception (it validates the
	// binding itself before anything runs).
	if direct, _ := w.Store.(*SQLiteStore); direct == nil || direct.dur.mp || !w.durableDrive() { //nolint:errcheck // a type assertion: absent = not the concrete store
		if err := s.refuseAttemptBoundNow("drive", w.WorkflowID); err != nil {
			return err
		}
	}
	return s.refuseReadyManagedNow("drive", w.WorkflowID)
}

// claimedFence is the fence of a drive started under the claim (id, token) its caller just acquired.
func claimedFence(id string, token FencingToken, inherited []fenceCond) driveFence {
	return driveFence{token: token, bound: true, conds: append(slices.Clip(inherited), fenceCond{id: id, token: token})}
}

// backingSQLite is the *SQLiteStore a value is, or embeds (its promoted backingStore method), or nil.
func backingSQLite(v any) *SQLiteStore {
	if b, ok := v.(interface{ backingStore() *SQLiteStore }); ok {
		return b.backingStore()
	}
	return nil
}

func (s *SQLiteStore) backingStore() *SQLiteStore { return s }

// tokenAcquirer is a Locker that can report the claim it acquired (the multi-process claim locker) and the SQLite
// store that issued it (nil when its ClaimStore is not one).
type tokenAcquirer interface {
	acquireToken(ctx context.Context, workflowID string) (tokenGrant, error)
}

// tokenGrant is one acquisition by a claim locker (M26 R5a-1 splits its two halves): the durable claim (token, the
// store that issued it, the owner it was claimed for, and its best-effort release) and the process-local lock, which
// is always unlocked — after the durable half, which a guarded drive may instead leave to lapse.
type tokenGrant struct {
	anchor  time.Time
	token   FencingToken
	issuer  *SQLiteStore
	owner   string
	release func() // durable release of exactly this claim (nil: none)
	unlock  func() // process-local unlock (nil: none)
}

// releaseAll is the unguarded end of a grant: release the claim, then unlock locally.
func (t tokenGrant) releaseAll() {
	if t.release != nil {
		t.release()
	}
	if t.unlock != nil {
		t.unlock()
	}
}

func (l *claimLocker) acquireToken(ctx context.Context, workflowID string) (tokenGrant, error) {
	var anchor time.Time
	if s := backingSQLite(l.store); s != nil && s.guardEvery > 0 {
		if _, ok := l.store.(*SQLiteStore); !ok {
			return tokenGrant{}, fmt.Errorf("%w: lease heartbeat requires the claiming SQLiteStore itself", ErrValidation)
		}
		anchor = s.monoNow() // after the process-local lock wait
	}
	token, err := l.store.Claim(ctx, workflowID, l.ownerID)
	if err != nil {
		return tokenGrant{}, err
	}
	return tokenGrant{anchor: anchor, token: token, issuer: backingSQLite(l.store), owner: l.ownerID, release: func() {
		_ = l.store.Release(workflowID, token) //nolint:errcheck // best-effort clean handoff
	}}, nil
}

func (c *compositeLocker) acquireToken(ctx context.Context, workflowID string) (tokenGrant, error) {
	ta, ok := c.outer.(tokenAcquirer)
	if !ok {
		release, err := c.Acquire(ctx, workflowID)
		return tokenGrant{unlock: release}, err
	}
	releaseLocal, err := c.local.Acquire(ctx, workflowID)
	if err != nil {
		return tokenGrant{}, err
	}
	g, err := ta.acquireToken(ctx, workflowID)
	if err != nil {
		releaseLocal()
		return tokenGrant{}, err
	}
	inner := g.unlock
	g.unlock = func() {
		if inner != nil {
			inner()
		}
		releaseLocal()
	}
	return g, nil
}

// acquireDrive takes w's per-workflow lock for one drive (Execute, Tick, DeliverAndResume) and, when the locker
// acquired a durable claim, offers exactly that claim to the drive. A claim issued by another SQLite store than the
// one w writes to (Workflow.Store reassigned after WithMultiProcessLocker, or a locker shared across workflows) does
// not cover w's writes: the drive is refused before anything runs.
func (w *Workflow) acquireDrive(ctx context.Context) (context.Context, func(), error) {
	caller := ctx // releasing a heartbeat grant cancels the offered context
	offered := fenceOffered(ctx, w)
	ctx, release, err := w.acquireDriveGrant(ctx)
	if err != nil || offered {
		return ctx, release, err
	}
	s, ok := w.Store.(*SQLiteStore)
	if !ok || s == nil || !s.retention {
		return ctx, release, nil
	}
	var token FencingToken
	if offer, _ := ctx.Value(driveFenceOfferKey{}).(*driveFenceOffer); offer != nil && offer.w == w { //nolint:errcheck // absent without a claiming locker
		token = offer.f.token
	}
	p, err := s.pinFamily(ctx, w.WorkflowID, token)
	if err != nil {
		release()
		return ctx, nil, err
	}
	if p == nil {
		return ctx, release, nil
	}
	ctx = context.WithValue(ctx, familyPinKey{}, p)
	return ctx, func() { p.finishErr = p.finish(caller, release) }, nil
}

func (w *Workflow) acquireDriveGrant(ctx context.Context) (context.Context, func(), error) {
	ctx = clearPreparedGate(ctx)
	if w.Store != nil && interfaceHoldsNil(w.Store) {
		return ctx, nil, fmt.Errorf("%w: Workflow.Store holds a typed-nil store value", ErrValidation)
	}
	if b := backingSQLite(w.Store); b != nil && (b.guardEvery > 0 || b.retention) {
		if _, ok := w.Store.(*SQLiteStore); !ok {
			if b.retention {
				return ctx, nil, fmt.Errorf("%w: retention requires the SQLiteStore itself", ErrValidation)
			}
			return ctx, nil, fmt.Errorf("%w: lease heartbeat requires the SQLiteStore itself", ErrValidation)
		}
	}
	ta, ok := w.locker().(tokenAcquirer)
	if !ok {
		release, err := w.locker().Acquire(ctx, w.WorkflowID)
		return ctx, release, err
	}
	s, _ := w.Store.(*SQLiteStore) //nolint:errcheck // not SQLite: no fence, no guard
	// M26 R5a-1: a store with a lease guard runs the claimed drive under one, its budget anchored before the claim's
	// transaction. A drive offered a dispatcher's fence never starts its own: its dispatcher owns that grant.
	guarded := s != nil && s.guardEvery > 0
	if guarded && fenceOffered(ctx, w) {
		return ctx, nil, fmt.Errorf("%w: a dispatch offer cannot be replaced by a claim locker", ErrValidation)
	}
	g, err := ta.acquireToken(ctx, w.WorkflowID)
	if err != nil {
		return ctx, nil, err
	}
	// The claim must positively come from the SQLite store w writes to (any claim when w writes to SQLite).
	if backing := backingSQLite(w.Store); (g.issuer != nil || (g.token != 0 && backing != nil)) && g.issuer != backing {
		g.releaseAll()
		return ctx, nil, fmt.Errorf("%w: the workflow's multi-process locker claims on a different store than "+
			"Workflow.Store", ErrValidation)
	}
	if s == nil || g.token == 0 {
		return ctx, g.releaseAll, nil
	}
	f := claimedFence(w.WorkflowID, g.token, inheritedConds(ctx, s))
	if !guarded {
		return offerDriveFence(ctx, w, f), g.releaseAll, nil
	}
	anchor := g.anchor
	dctx, cancel := context.WithCancelCause(ctx)
	lg := newLeaseGuard(s, w.WorkflowID, g.owner, g.token, anchor, cancel,
		func(c context.Context, lg *leaseGuard, budget time.Duration) error {
			return s.renewDirectGuarded(c, lg, budget)
		})
	unlock := func() {
		if g.unlock != nil {
			g.unlock()
		}
	}
	if err := lg.check(); err != nil { // the claim spent the whole budget: it grants nothing; left to lapse
		s.forgetToken(w.WorkflowID, g.token)
		cancel(err)
		unlock()
		return ctx, nil, err
	}
	lg.start(anchor)
	f.guard = lg
	return offerDriveFence(dctx, w, f), func() {
		lg.stopAndJoin()     // no renewal can commit after this
		s.releaseGuarded(lg) // only while still assured; otherwise left to lapse
		cancel(nil)
		unlock()
	}, nil
}

// fenceTokenLocked is the token a write under f is made with. Caller holds mu.
func (s *SQLiteStore) fenceTokenLocked(workflowID string, f driveFence) FencingToken {
	if f.bound {
		return f.token
	}
	return s.heldTokenLocked(workflowID)
}

// recheckFenceAfter turns a failed write of a bound drive into ErrFencedOut when the drive's claim was lost meanwhile:
// a takeover during the failed operation (a barrier that could not be paid, a busy transaction) must stop the drive
// — a rollback must not compensate one more level — rather than read as a transient failure.
func (s *SQLiteStore) recheckFenceAfter(err error, f driveFence) error {
	if err == nil || !f.bound || errors.Is(err, ErrFencedOut) {
		return err
	}
	s.mu.Lock()
	cerr := s.checkLiveCondsLocked(context.Background(), s.db, f.conds)
	if cerr != nil && f.guard != nil {
		loss := f.latchOnFail(cerr)
		s.mu.Unlock()
		return loss
	}
	if cerr != nil && f.queue != nil {
		f.queue.lost.Store(true) // M26 R3d-2b: published before the store is released, as on every verification path
	}
	s.mu.Unlock()
	switch {
	case errors.Is(cerr, ErrFencedOut):
		return fmt.Errorf("%w (the write had failed: %v)", cerr, err) //nolint:errorlint // the secondary error is diagnostic text only: it must not change how the result is classified
	case cerr != nil:
		return fmt.Errorf("%w: %w (and the claim could not be checked: %v)", errClaimUnverified, err, cerr) //nolint:errorlint // the secondary error is diagnostic text only: it must not change how the result is classified
	}
	return err
}

// errClaimUnverified marks a failed write of a bound drive whose claim could not be checked afterwards: the drive may
// have been superseded, so it must not advance as if it still owned the workflow (a rollback stops there). The
// write's own error stays wrapped, so its class (ErrIO, ErrBusy) still decides a retry.
var errClaimUnverified = errors.New("the drive's claim could not be verified after a failed write")
