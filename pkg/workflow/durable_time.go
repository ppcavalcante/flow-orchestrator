package workflow

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// M26 R4b-3c: time repair for durable deferrals (§5, A5).
//
// A deferral's persisted eligibility is wall time (next_eligible = decided_at + delay). While a handle observes it,
// eligibility is also bounded on that handle's monotonic clock: first observation (or the handle's own decision) plus
// the bounded remaining time, kept across drives, polls, sibling writes and a rebase, and never moved later. A
// wall-clock regression is repaired once per attempt (Rebased: decided_at = now, next_eligible = now + delay); a
// second regression for the same attempt writes nothing, and the handle's bound alone makes it due. Without an
// independent time source, repeated process loss under arbitrary reversal cannot bound real elapsed time.

// deferKey names one deferral: a run's binding, a node, and the attempts it had used when it was deferred.
type deferKey struct {
	id   string
	gen  uint64
	node string
	used uint32
}

// deferralBounds is a handle's monotonic deadlines of the deferrals it observed. Lazily allocated; its own mutex.
type deferralBounds struct {
	mu sync.Mutex
	m  map[deferKey]time.Time
}

// bound returns the deadline recorded for k.
func (b *deferralBounds) bound(k deferKey) (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.m[k]
	return t, ok
}

// note records t for k unless an earlier deadline is already recorded (a bound is never extended), and returns the
// deadline now in force.
func (b *deferralBounds) note(k deferKey, t time.Time) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	if cur, ok := b.m[k]; ok && !t.Before(cur) {
		return cur
	}
	if b.m == nil {
		b.m = make(map[deferKey]time.Time)
	}
	b.m[k] = t
	return t
}

// drop forgets k: its deferral ended (reserved, closed, or the run retired).
func (b *deferralBounds) drop(k deferKey) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.m, k)
}

// dropRun forgets every deferral of id (its retirement).
func (b *deferralBounds) dropRun(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.m {
		if k.id == id {
			delete(b.m, k)
		}
	}
}

func (l *durableLedger) deferKey(node string, used uint32) deferKey {
	return deferKey{id: l.auth.id, gen: l.auth.generation, node: node, used: used}
}

// observeDeferrals sets each loaded deferral's deadline at a drive's start and returns the nodes whose deferral the
// clock contradicts and which have not been rebased for their attempt (reconcile rebases them unless stopping). start
// is the drive clock's instant (Tick's) and decides initial wall eligibility; now is the live clock's, which decides
// a regression. In order: due at start, or a matured handle bound ⇒ due now (never rebased: a due Tick is not lost to a
// contradictory live clock); otherwise the bounded remaining time (at most the delay), never later than the handle's
// bound.
func (l *durableLedger) observeDeferrals(start, now int64, base time.Time) map[string]bool {
	rebase := make(map[string]bool)
	for name, row := range l.rows {
		if row.state != AttemptStateDeferred {
			continue
		}
		k := l.deferKey(name, row.used)
		cached, known := l.s.bounds.bound(k)
		if start >= row.nextEligible || (known && !cached.After(base)) {
			l.deadlines[name] = l.s.bounds.note(k, base)
			continue
		}
		remaining := row.delay // a regressed or implausibly distant deadline: at most its own delay from now
		if start > row.nextEligible-row.delay {
			remaining = row.nextEligible - start
		}
		l.deadlines[name] = l.s.bounds.note(k, base.Add(time.Duration(remaining)))
		if deferralSuspect(row, now) && row.rebasedFor != row.used {
			rebase[name] = true
		}
	}
	return rebase
}

// noteWritten keeps this handle's bounds in step with a write's operations: a new deferral starts at its decision
// plus its delay; a rebase keeps the bound it has (never later); any other transition out of a deferral ends it.
// Applied also when the commit is confirmed but its connection cleanup failed.
func (l *durableLedger) noteWritten(ops []ledgerOp, decided time.Time) {
	for _, op := range ops {
		if op.expect.state == AttemptStateDeferred && op.kind != opRebase {
			l.s.bounds.drop(l.deferKey(op.node, op.expect.used))
		}
		if op.kind == opClose && op.next == AttemptStateDeferred {
			l.s.bounds.note(l.deferKey(op.node, op.expect.used), decided.Add(time.Duration(op.delay)))
		}
	}
}

// A Tick supplies initial eligibility for its own drive only. A nested drive or
// maintenance call must not inherit another workflow's admission instant.
type durableTickClock struct {
	fixedClock
	w *Workflow
}

// durableTickDue validates the binding before an early return. Even the first
// poll on a new handle starts a monotonic bound. No journal mutation here.
func (w *Workflow) durableTickDue(s *SQLiteStore, now time.Time) (bool, error) {
	bound, err := isAttemptBound(context.Background(), s.db, w.WorkflowID)
	if err != nil {
		return false, err
	}
	if !bound {
		due, err := w.DueTimers(now)
		return len(due) != 0, err
	}
	policies, _ := durablePolicies(w.dag)
	snap, err := s.readLedgerSnapshot(w.WorkflowID, w.dag.DefinitionDigest(), policies)
	if err != nil {
		return false, err
	}
	l := durableLedger{s: s, auth: snap.auth, rows: snap.attempts, deadlines: make(map[string]time.Time)}
	base := SystemClock().Now()
	l.observeDeferrals(now.UnixNano(), now.UnixNano(), base)
	if len(snap.requests) != 0 {
		return true, nil // a pending resolution request is the run's durable wake (M26 R4b-3d)
	}
	for _, deadline := range l.deadlines {
		if !deadline.After(base) {
			return true, nil
		}
	}
	return len(w.dueTimersFrom(snap.data, now)) > 0, nil
}

// RepairDeferred is the maintenance entry of a raw durable run (M26 R4b-3c): under the drive's lease it reopens the
// run's existing binding and commits only its reconciliation — reservations a crash left open, a committed stop's
// cleanup, the once-per-attempt rebase of a deferral the wall clock contradicts, and the host's pending resolution
// requests (M26 R4b-3d). It invokes no action or compensation, reserves no attempt and never binds: an id with no
// binding is ErrNotFound, a retired one ErrAttemptRunBound. repaired reports whether a write committed.
//
// Prepared runs use ExecuteDrive for repair and refuse RepairDeferred.
// DueTimers stays read-only and due-only, so a host services repair independently of it: page AttemptRuns (with
// wraparound) and call RepairDeferred and Tick for each run periodically, call Execute at startup to recover every
// run, and call Execute after requesting a resolution, after a repair that reports repaired, or when new work may be
// runnable. A repair can consume a pending request — the only wake Tick sees for it — and leave released dependents,
// a rollback or the run's retirement for the next Execute.
func (w *Workflow) RepairDeferred(ctx context.Context) (repaired bool, err error) {
	if err := w.preflightReady(); err != nil {
		return false, err
	}
	if !w.durableDrive() {
		return false, fmt.Errorf("%w: RepairDeferred needs a graph with a durable node", ErrValidation)
	}
	if err := w.reserveRawStart(ctx); err != nil {
		return false, err
	}
	ctx, release, err := w.acquireDrive(ctx)
	if err != nil {
		return false, err
	}
	defer finishDriveGrant(ctx, w, release, &err)
	s, ok := w.Store.(*SQLiteStore)
	if !ok || s == nil {
		return false, fmt.Errorf("%w: durable node retries need a single-process *SQLiteStore", ErrValidation)
	}
	bound, err := isAttemptBound(ctx, s.db, w.WorkflowID)
	if err != nil {
		return false, err
	}
	if !bound {
		return false, fmt.Errorf("%w: workflow %q has no durable attempt ledger to repair", ErrNotFound, w.WorkflowID)
	}
	o, err := w.openDurable(nil)
	if err != nil {
		return false, err
	}
	defer o.data.endDeltaCapture()
	o.l.fence.family = activeFamily(ctx, w)
	before := o.l.rev
	err = w.reconcileDurable(o.data, o.l, o.rebase)
	if err != nil && !errors.Is(err, errFullTxCleanup) {
		return false, fmt.Errorf("reconcile the attempts of %q: %w", w.WorkflowID, err)
	}
	return o.l.rev != before || errors.Is(err, errFullTxCleanup), nil
}

// matured returns the keys whose deadline has passed at base (M26 R4d-2b: a queued park's handle maturity).
func (b *deferralBounds) matured(base time.Time) []deferKey {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []deferKey
	for k, t := range b.m {
		if !t.After(base) {
			out = append(out, k)
		}
	}
	return out
}
