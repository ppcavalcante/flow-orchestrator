package workflow

// M20 ph100 — the opt-in in-process schedule POLLER (SCHED-02). An embedder starts it (like the M17 Pool); it
// ticks on the store's injected Clock, scans due schedules, and runs the fenced single-txn fire for each. NO
// network / IPC surface (M20-INV-ZERO-ENTRY): it is a goroutine that calls store methods, nothing more. Many
// pollers across many processes race the same due slot safely — the per-schedule fence (fireDueLocked) lets
// exactly one win, so the poller CADENCE is pure liveness (miss a tick → the slot fires on the next tick),
// while the stored next_fire_time is the safety arbiter.

import (
	"context"
	"fmt"
	"time"
)

// defaultSchedulePollInterval bounds the schedule scan rate. Off the safety path (the fence + stored next_fire
// are the arbiters); a longer interval only delays a fire, never drops or doubles it.
const defaultSchedulePollInterval = 1 * time.Second

// SchedulePoller fires due schedules off a store. Constructed with NewSchedulePoller; started with Run (blocks
// until ctx is cancelled). Immutable after construction.
type SchedulePoller struct {
	store        *SQLiteStore
	ownerID      string                     // this poller's fencing owner id (distinct per process/poller)
	pollInterval time.Duration              // scan cadence (liveness only)
	onError      func(id string, err error) // M26 R2: optional; told every scan/fire error after locks are released
}

// SchedulePollerOption configures a SchedulePoller.
type SchedulePollerOption func(*SchedulePoller)

// WithSchedulePollInterval sets the scan cadence (liveness only; <= 0 → the default).
func WithSchedulePollInterval(d time.Duration) SchedulePollerOption {
	return func(p *SchedulePoller) { p.pollInterval = d }
}

// WithScheduleErrorHandler reports every error the poller otherwise retries silently (M26 R2): fn(id, err) for a
// schedule's fire (including a schedule it paused because the slot could not be decided), and fn("", err) for a
// failed scan or cutover. It runs after the fire's transaction and the store's lock are released, on the poller's
// goroutine; it cannot veto, undo or replay anything already committed, and the poller keeps going either way.
func WithScheduleErrorHandler(fn func(id string, err error)) SchedulePollerOption {
	return func(p *SchedulePoller) { p.onError = fn }
}

// NewSchedulePoller builds a poller firing `store`'s due schedules under `ownerID` (the fencing owner — distinct
// per OS process so the per-schedule fence arbitrates cross-process races). Requires an mp store.
func NewSchedulePoller(store *SQLiteStore, ownerID string, opts ...SchedulePollerOption) (*SchedulePoller, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: NewSchedulePoller requires a non-nil store", ErrValidation)
	}
	if !store.dur.mp {
		return nil, fmt.Errorf("%w: NewSchedulePoller requires a multi-process store", ErrValidation)
	}
	if ownerID == "" {
		return nil, fmt.Errorf("%w: NewSchedulePoller requires a non-empty ownerID", ErrValidation)
	}
	p := &SchedulePoller{store: store, ownerID: ownerID, pollInterval: defaultSchedulePollInterval}
	for _, opt := range opts {
		opt(p)
	}
	if p.pollInterval <= 0 {
		p.pollInterval = defaultSchedulePollInterval
	}
	return p, nil
}

// Run scans + fires due schedules every pollInterval until ctx is cancelled, then returns nil. Before its first scan
// it commits the schedule cutover (M26 R2: from then on only engines that record slot decisions fire schedules; it
// is retried each tick until it commits, and nothing is scanned before). Each tick: scan
// the due set (next_fire ≤ now, not paused), fire each via the fenced single-txn fire. A per-schedule error is
// swallowed + retried next tick (a transient ErrBusy / a lost claim is normal under contention) — the poller
// never dies on one bad schedule. The FIRST scan runs immediately (no initial pollInterval delay) so a due
// schedule fires promptly on start.
func (p *SchedulePoller) Run(ctx context.Context) error {
	ticker := time.NewTicker(p.pollInterval)
	defer ticker.Stop()
	cutover := false      // M26 R2: committed by this Run before its first scan
	p.tick(ctx, &cutover) // fire due schedules immediately on start
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			p.tick(ctx, &cutover)
		}
	}
}

// tick scans the due schedules and fires each. Bounded: it reads the due-id set into memory first (a short
// snapshot), then fires each id in its own txn — so a long fire never holds the scan's read open, and a
// schedule deleted/advanced between scan and fire is handled inside fireDueLocked (it re-reads under the txn).
func (p *SchedulePoller) tick(ctx context.Context, cutover *bool) {
	if ctx.Err() != nil {
		return
	}
	if !*cutover {
		if err := p.store.cutoverSchedules(ctx); err != nil {
			p.report("", err) // retried next tick; nothing is scanned before the cutover commits.
			return
		}
		*cutover = true
	}
	ids, err := p.store.dueScheduleIDs(ctx)
	if err != nil {
		p.report("", err) // transient scan error → retry next tick.
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if _, ferr := p.store.fireDueLocked(ctx, id, p.ownerID); ferr != nil {
			p.report(id, ferr) // per-schedule faults retry next tick
		}
	}
}

// report hands err to the error handler, if any (the fire's lock is already released).
func (p *SchedulePoller) report(id string, err error) {
	if p.onError != nil {
		p.onError(id, err)
	}
}

// dueScheduleIDs returns the ids of active (non-paused) schedules whose next_fire_time has passed, per the
// INJECTED clock (DEC-P100-CLOCK-SEAM — a FakeClock drives due-ness). Read-only; the fire re-validates each id
// under its own IMMEDIATE txn, so this scan is just a candidate list (a stale row is caught at fire time).
func (s *SQLiteStore) dueScheduleIDs(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowNanos()
	// Active = paused 0 (unkeyed) or 2 (keyed, hidden from pre-M26 pollers); each arm rides its own partial index.
	rows, err := s.db.QueryContext(ctx,
		`SELECT id FROM (
		   SELECT id, next_fire_time FROM schedules WHERE paused=0 AND next_fire_time <= ?
		   UNION ALL
		   SELECT id, next_fire_time FROM schedules WHERE paused=2 AND next_fire_time <= ?
		 ) ORDER BY next_fire_time`, now, now)
	if err != nil {
		return nil, classifyTxErr("scan due schedules", err)
	}
	defer rows.Close() //nolint:errcheck // read-only
	var ids []string
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			return nil, classifyTxErr("scan due schedule id", serr)
		}
		ids = append(ids, id)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, classifyTxErr("due schedule rows", rerr)
	}
	return ids, nil
}
