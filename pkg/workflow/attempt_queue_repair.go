package workflow

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"sort"
	"strings"
	"time"
)

// M26 R4d-2b. Page by closed park, not by node or by suspect. A single park can
// have many deferrals, and even an uncontradicted clock can stop advancing.
const timedParkRepairBatch = 8

func (s *SQLiteStore) monoNow() time.Time {
	if f := s.monoForTest; f != nil {
		return f()
	}
	return SystemClock().Now()
}

type parkStamp struct {
	id                                               string
	retryRev, journalRev, token, receipt, generation int64
	columns                                          parkColumns
	cancel, pending                                  bool
}

type closedPark struct {
	parkStamp
	deferred map[string]attemptRow
}

// readClosedParkTx validates all wake sources before observing or changing a deadline.
// This same read fences a repair and revalidates the candidate selected for a claim.
func readClosedParkTx(ctx context.Context, tx *sql.Tx, id string) (closedPark, error) {
	p := closedPark{parkStamp: parkStamp{id: id}, deferred: make(map[string]attemptRow)}
	c := &p.columns

	bad := func() (closedPark, error) {
		return closedPark{}, fmt.Errorf("%w: inconsistent timed park of %q", ErrCorruptData, id)
	}
	err := tx.QueryRowContext(ctx, `SELECT retry_rev, wake_at, decided_max, poll_base, poll_at, park_reason,
        (SELECT fencing_token FROM leases WHERE workflow_id=?1),
        (SELECT MAX(claim_seq) FROM dispatch_receipts WHERE workflow_id=?1),
        (SELECT COALESCE(MAX(generation),0) FROM attempt_runs WHERE workflow_id=?1 AND queued=1 AND active=1 AND typeof(generation)='integer')
        FROM work_queue WHERE workflow_id=?1 AND typeof(retry_rev)='integer'
          AND typeof(wake_at) IN ('integer','null') AND typeof(decided_max) IN ('integer','null')
          AND typeof(poll_at) IN ('integer','null') AND typeof(poll_base) IN ('integer','null')
          AND wake_at IS (SELECT MIN(fire_at) FROM waits WHERE workflow_id=?1)
          AND decided_max IS (SELECT MAX(decided_at) FROM node_attempts WHERE workflow_id=?1 AND state=?2)
          AND `+timedParkClosed, id, int64(AttemptStateDeferred)).
		Scan(&p.retryRev, &c.wakeAt, &c.decidedMax, &c.pollBase, &c.pollAt, &c.reason, &p.token, &p.receipt, &p.generation)
	if errors.Is(err, sql.ErrNoRows) {
		return bad()
	}
	if err != nil {
		return closedPark{}, classifyTxErr("read closed park", err)
	}
	if p.generation <= 0 || p.retryRev <= 0 {
		return bad()
	}
	f, ok, err := readReadyFacts(ctx, tx, id)
	if err != nil {
		return closedPark{}, err
	}
	if !ok || !f.hasJournal || f.halted || f.rollingBack || f.trigger != TriggerNone {
		return bad()
	}
	p.journalRev, p.cancel = f.journalRev, f.cancelRequested
	o, err := collectObligationsTx(ctx, tx, id, p.deferred)
	if err != nil {
		return closedPark{}, err
	}
	if !o.bound || o.retired || o.open != 0 {
		return bad()
	}
	p.pending = o.pending != 0
	if c.reason == parkMixed {
		// Check the persisted interval before subtracting. A different handle may have a different TTL.
		if !c.pollBase.Valid || !c.pollAt.Valid || c.pollAt.Int64 <= c.pollBase.Int64 ||
			(c.pollBase.Int64 < 0 && c.pollAt.Int64 > math.MaxInt64+c.pollBase.Int64) {
			return bad()
		}
	} else if c.pollBase.Valid || c.pollAt.Valid || (c.reason == parkRetry) != c.wakeAt.Valid ||
		(c.reason == parkResolution && o.blocking == 0) {
		return bad()
	}
	return p, nil
}

func (p closedPark) key(node string, r attemptRow) deferKey {
	return deferKey{id: p.id, gen: uint64(p.generation), node: node, used: r.used} //nolint:gosec // positive generation checked above
}

// pollKey uses the parked lease token as the interval identity. No Deferred
// node can have an empty name or attempt zero. A new park has a new token.
func pollKey(id string, token int64) deferKey {
	return deferKey{id: id, gen: uint64(token)} //nolint:gosec // timedParkClosed requires a positive token
}

// observePark keeps the shortest remaining interval ever observed on this handle.
// Compute it without subtracting from a wall instant earlier than the decision.
func (s *SQLiteStore) observePark(p closedPark, wall int64, base time.Time) bool {
	due := p.cancel || p.pending || (p.columns.wakeAt.Valid && wall >= p.columns.wakeAt.Int64)
	note := func(k deferKey, start, end int64) {
		left := int64(0)
		if wall < end {
			left = end - max(start, wall)
		}
		if !s.bounds.note(k, base.Add(time.Duration(left))).After(base) {
			due = true
		}
	}
	for node, r := range p.deferred {
		note(p.key(node, r), r.decidedAt, r.nextEligible)
	}
	if p.columns.pollAt.Valid {
		note(pollKey(p.id, p.token), p.columns.pollBase.Int64, p.columns.pollAt.Int64)
	}
	return due
}

// repairPageLocked observes a bounded page in one snapshot. Advance on each ID
// before decoding its ledger so an invalid prefix cannot trap the cursor.
func (s *SQLiteStore) repairPageLocked(ctx context.Context) ([]closedPark, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, classifyTxErr("timed park page", err)
	}
	defer tx.Rollback() //nolint:errcheck,gosec // read only
	var ids []string
	for {
		rows, err := tx.QueryContext(ctx, `SELECT workflow_id FROM work_queue
            WHERE workflow_id>? AND `+timedParkClosed+` ORDER BY workflow_id LIMIT ?`, s.repairCursor, timedParkRepairBatch)
		if err != nil {
			return nil, classifyTxErr("timed park maintenance", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close() //nolint:errcheck,gosec // returning scan failure
				return nil, classifyTxErr("timed park page", err)
			}
			ids = append(ids, id)
		}
		if err := wrapRowsErr(rows.Err(), "timed park maintenance rows"); err != nil {
			return nil, err
		}
		if len(ids) > 0 || s.repairCursor == "" {
			break
		}
		s.repairCursor = ""
	}
	var plans []closedPark
	for _, id := range ids {
		s.repairCursor = id
		p, err := readClosedParkTx(ctx, tx, id)
		if errors.Is(err, ErrCorruptData) {
			continue
		}
		if err != nil {
			return nil, err
		}
		now := s.nowNanos()
		s.observePark(p, now, s.monoNow())
		if !p.cancel && p.columns.decidedMax.Valid && p.columns.decidedMax.Int64 > now {
			for _, r := range p.deferred {
				if r.rebasedFor != r.used && deferralSuspect(r, now) {
					plans = append(plans, p)
					break
				}
			}
		}
	}
	return plans, nil
}

var errRepairSkip = errors.New("timed park maintenance: candidate skipped")

func (s *SQLiteStore) repairTimedParksLocked(ctx context.Context) error {
	plans, err := s.repairPageLocked(ctx)
	if err != nil {
		return err
	}
	for _, p := range plans {
		err := s.fullTxLocked(ctx, func(ctx context.Context, tx *sql.Tx) error { return s.repairTimedParkTx(ctx, tx, p) })
		switch {
		case err == nil, errors.Is(err, errFullTxCleanup):
			delete(s.shadow, p.id)
			delete(s.shadowRev, p.id)
		case errors.Is(err, errRepairSkip), errors.Is(err, ErrCorruptData):
		default:
			return err
		}
	}
	return nil
}

// Recheck the observed park under the FULL writer lock. Another owner may
// already have reclaimed and parked this ID again, even with identical waits.
func (s *SQLiteStore) repairTimedParkTx(ctx context.Context, tx *sql.Tx, plan closedPark) error {
	id := plan.id
	p, err := readClosedParkTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if p.cancel || p.parkStamp != plan.parkStamp || !maps.Equal(p.deferred, plan.deferred) {
		return errRepairSkip
	}
	now, base := s.nowNanos(), s.monoNow()
	s.observePark(p, now, base)
	var ops []ledgerOp
	for node, r := range p.deferred {
		deadline, _ := s.bounds.bound(p.key(node, r))
		if r.rebasedFor != r.used && deferralSuspect(r, now) && deadline.After(base) {
			ops = append(ops, ledgerOp{kind: opRebase, node: node, expect: r, at: now})
		}
	}
	if len(ops) == 0 {
		return errRepairSkip
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].node < ops[j].node })
	if err := openAttemptGap(ctx, tx, id); err != nil {
		return err
	}
	for _, op := range ops {
		if err := applyLedgerOpTx(ctx, tx, id, op); err != nil {
			return err
		}
		if err := execOneRow(ctx, tx, "rebase the journal wait", `UPDATE waits SET fire_at=?
          WHERE workflow_id=? AND node_name=? AND fire_at=?`, now+op.expect.delay, id, op.node, op.expect.nextEligible); err != nil {
			return err
		}
	}
	if err := closeAttemptGap(ctx, tx, id); err != nil {
		return err
	}
	return execOneRow(ctx, tx, "rebase the park's wake", `UPDATE work_queue SET `+retryRevBump+`,
        wake_at=(SELECT MIN(fire_at) FROM waits WHERE workflow_id=?1),
        decided_max=(SELECT MAX(decided_at) FROM node_attempts WHERE workflow_id=?1 AND state=?2)
        WHERE workflow_id=?1 AND retry_rev=?3 AND cancel_requested IS NULL
          AND (SELECT rev FROM journal_revs WHERE workflow_id=?1)=?4+1
          AND (SELECT fencing_token FROM leases WHERE workflow_id=?1)=?5
          AND (SELECT MAX(claim_seq) FROM dispatch_receipts WHERE workflow_id=?1)=?6
          AND EXISTS (SELECT 1 FROM ready_runs WHERE workflow_id=?1 AND halted=0)
          AND EXISTS (SELECT 1 FROM workflows WHERE id=?1 AND rolling_back=0)
          AND `+timedParkClosed, id, int64(AttemptStateDeferred), p.retryRev, p.journalRev, p.token, p.receipt)
}

// Matured keys are hints. Recheck the entire current park in the claim
// transaction. Discard stale hints even when a different handle retired the run.
func (s *SQLiteStore) maturedParksLocked(ctx context.Context, tx *sql.Tx) (string, []any, error) {
	keys := s.bounds.matured(s.monoNow())
	if len(keys) == 0 {
		return "", nil, nil
	}
	ids := make(map[string]bool)
	for i, k := range keys {
		// Bound housekeeping separately from offers. A stale key outside this
		// sample is harmless because observePark uses the current token or attempt.
		if i < timedParkRepairBatch {
			var valid bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM attempt_runs r
              WHERE r.workflow_id=?1 AND r.active=1 AND r.queued=1 AND
              ((?2=0 AND EXISTS (SELECT 1 FROM leases WHERE workflow_id=?1 AND fencing_token=?3)) OR
               (?2>0 AND r.generation=?3 AND EXISTS (SELECT 1 FROM node_attempts
                  WHERE workflow_id=?1 AND node_name=?4 AND used=?2 AND state=?5))))`,
				k.id, int64(k.used), int64(k.gen), k.node, int64(AttemptStateDeferred)).Scan(&valid); err != nil { //nolint:gosec // generation and token fit int64
				return "", nil, classifyTxErr("matured park", err)
			}
			if !valid {
				s.bounds.drop(k)
				continue
			}
		}
		ids[k.id] = true
	}
	if len(ids) == 0 {
		return "", nil, nil
	}
	if len(ids) <= 128 {
		args := make([]any, 0, len(ids))
		for id := range ids {
			args = append(args, id)
		}
		return " OR work_queue.workflow_id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ")", args, nil
	}
	// A long-lived handle may know more runs than SQLite permits bind
	// variables. Bind one array and preserve arbitrary workflow ID bytes.
	// Hex digits need no JSON escaping: the array is written directly (no recursing encoder).
	words := make([]string, 0, len(ids))
	for id := range ids {
		words = append(words, `"`+hex.EncodeToString([]byte(id))+`"`)
	}
	encoded := "[" + strings.Join(words, ",") + "]"
	return " OR hex(work_queue.workflow_id) IN (SELECT upper(value) FROM json_each(?))", []any{encoded}, nil
}
