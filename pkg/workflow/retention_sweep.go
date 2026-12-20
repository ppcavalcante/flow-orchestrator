package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"
)

// MaxFamilies counts candidate roots, including skips. MaxRows counts
// changed rows including trigger effects, barriers and maintenance.
type pruneOptions struct {
	FinishedBefore       time.Time
	ReplayWindow         time.Duration
	MaxFamilies, MaxRows int
	DryRun               bool
}

// This capability is issued and consumed in process. There is deliberately
// no public wire representation. Only an issued key may resume a scan.
type pruneCursor struct{ position func() pruneKey }

func (k pruneKey) cursor() *pruneCursor {
	return &pruneCursor{position: func() pruneKey { return k }}
}

type pruneKey struct {
	version                                     uint8
	options                                     pruneOptions
	expiry                                      bool
	instance                                    string
	policy, epoch, now, cutoff, watermark, last int64
	id                                          string
}
type prunePage struct {
	Examined, Retired, Expired, Rows int
	Oversized, Corrupt               []string
	Next                             *pruneCursor
}
type pruneStep struct {
	before, after          pruneKey
	rows, retired, expired int
	ids                    []string
	large                  string
	stop, empty, unsafe    bool
}

const maxSweepRows = 100000
const maxSweepCandidates = 1000

// Each pass has its own stream, watermark and page budgets. The receipt
// pass can make partial progress even for a single very large winner.
func (s *SQLiteStore) pruneFamilies(ctx context.Context, o pruneOptions, after *pruneCursor) (prunePage, error) {
	return s.sweep(ctx, o, after, false)
}
func (s *SQLiteStore) expireReceipts(ctx context.Context, o pruneOptions, after *pruneCursor) (prunePage, error) {
	return s.sweep(ctx, o, after, true)
}

func (s *SQLiteStore) sweep(ctx context.Context, o pruneOptions, after *pruneCursor, expiry bool) (prunePage, error) {
	var page prunePage
	_, valid := retentionUnix(o.FinishedBefore)
	if !s.retention {
		return page, ErrRetentionDisabled
	}
	if !valid || o.ReplayWindow < 0 || o.MaxRows < 6 || o.MaxRows > maxSweepRows || o.MaxFamilies < 1 || o.MaxFamilies > maxSweepCandidates {
		return page, ErrValidation
	}
	cur := pruneKey{version: 1, options: o, expiry: expiry}
	if after != nil {
		if after.position == nil {
			return page, ErrPruneCursor
		}
		cur = after.position()
		if cur.version != 1 || cur.options != o || cur.expiry != expiry || cur.instance == "" || cur.last < 0 || cur.last > cur.watermark || (cur.last == 0) != (cur.id == "") {
			return page, ErrPruneCursor
		}
	}
	for page.Examined < o.MaxFamilies && o.MaxRows-page.Rows >= 5 {
		if err := ctx.Err(); err != nil {
			return page, err
		}
		step := pruneStep{before: cur}
		var err error
		if o.DryRun {
			err = s.dryStep(ctx, &step, o.MaxRows-page.Rows, page.Rows == 0)
		} else {
			err = s.commitStep(ctx, &step, o.MaxRows-page.Rows)
		}
		if step.before.instance != "" {
			page.Next = step.before.cursor()
		}
		if errors.Is(err, errBadCandidate) {
			// The candidate transaction rolled back. Count the examination
			// and advance, without reporting any of its attempted changes.
			page.Corrupt = append(page.Corrupt, step.after.id)
			step = pruneStep{before: step.before, after: step.after}
		} else if err != nil {
			return page, err
		}
		page.Rows += step.rows
		if step.unsafe {
			return page, errRetentionClock
		}
		if step.empty {
			page.Next = nil
			break
		}
		page.Examined++
		if step.stop {
			break
		}
		page.Retired += step.retired
		page.Expired += step.expired
		if step.large != "" {
			page.Oversized = append(page.Oversized, step.large)
		}
		cur = step.after
		page.Next = cur.cursor()
		if cur.last == cur.watermark {
			page.Next = nil
			break
		}
	}
	return page, nil
}

// A dry page freezes its scan bounds but takes a fresh snapshot for each
// estimate. Release the handle between candidates just as a real sweep does.
func (s *SQLiteStore) dryStep(ctx context.Context, step *pruneStep, left int, first bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer snap.Rollback() //nolint:errcheck // read-only snapshot
	return s.planStep(ctx, snap, step, left, s.barrierOwed && first)
}

// Even a not-due candidate can extend a durable promise and advance
// the clock high water. Pay one FULL commit per candidate.
func (s *SQLiteStore) commitStep(ctx context.Context, step *pruneStep, left int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.directImmediateLocked(ctx, "", nil, func(q directDB) error {
		var before, after int64
		if e := q.QueryRowContext(ctx, "SELECT total_changes()").Scan(&before); e != nil {
			return e
		}
		if e := s.planStep(ctx, q, step, left, s.barrierOwed); e != nil {
			return e
		}
		if step.stop {
			return errPageFull
		}
		var gap bool
		if e := q.QueryRowContext(ctx, `SELECT total_changes(),EXISTS(SELECT 1 FROM retention_scope)
 OR EXISTS(SELECT 1 FROM retention_expiry WHERE gc_open=1)`).Scan(&after, &gap); e != nil {
			return e
		}
		// directImmediateLocked pays the owed barrier after this callback.
		if gap {
			return fmt.Errorf("%w: retention writer left open", ErrCorruptData)
		}
		if after-before+int64(boolToInt(s.barrierOwed)) != int64(step.rows) || step.rows > left {
			return step.candidateError(fmt.Errorf("%w: retention row budget mismatch (%d vs %d)", ErrCorruptData, after-before, step.rows))
		}
		if step.retired > 0 && s.pruneHook != nil {
			s.pruneHook(false)
		}
		return nil
	}, false)
	if errors.Is(err, errPageFull) {
		step.rows = 0
		return nil
	}
	if err == nil || errors.Is(err, errFullTxCleanup) || errors.Is(err, errDirectCommit) {
		for _, id := range step.ids {
			s.forgetRetiredLocked(id)
		}
		if step.retired > 0 && s.pruneHook != nil {
			s.pruneHook(true)
		}
	}
	if errors.Is(err, errFullTxCleanup) {
		return nil
	}
	return err
}

var errPageFull = errors.New("resume before this family")

var errBadCandidate = errors.New("invalid retention candidate")

// Only classify failures after a candidate has been identified and before
// COMMIT. Shared metadata failures and ambiguous commits must stop the page.
func (step *pruneStep) candidateError(err error) error {
	if step.after.last > step.before.last && step.after.id != "" &&
		errors.Is(err, ErrCorruptData) {
		return fmt.Errorf("%w: %w", errBadCandidate, err)
	}
	return err
}

// A nominally empty page can still persist one high-water observation.
// Dry runs estimate these rows without taking a writer or paying a barrier.
func (s *SQLiteStore) planStep(ctx context.Context, q directSQL, step *pruneStep, left int, owed bool) error {
	c := &step.before
	o := c.options
	step.rows = 1 + int(boolToInt(owed))
	clock, err := s.retentionTime(ctx, q)
	if errors.Is(err, errRetentionClock) {
		step.unsafe = true
		if o.DryRun || clock.foreign {
			return err
		}
		return clock.persist(ctx, q, true)
	}
	if err != nil {
		return err
	}
	if c.instance == "" {
		c.now = clock.now
		c.cutoff = sweepCutoff(c.now, o.FinishedBefore)
		c.instance, c.policy, c.epoch = clock.instance, clock.policy, clock.epoch
		query := "SELECT coalesce(max(seq),0) FROM family_terminals"
		if c.expiry {
			query = "SELECT coalesce(max(seq),0) FROM retention_expiry"
		}
		if err = q.QueryRowContext(ctx, query).Scan(&c.watermark); err != nil {
			return err
		}
	}
	if c.instance != clock.instance || c.policy != clock.policy || c.epoch != clock.epoch || c.now > clock.now || c.now <= 0 || c.cutoff <= 0 ||
		c.cutoff != sweepCutoff(c.now, o.FinishedBefore) {
		return ErrPruneCursor
	}
	step.after = *c
	if !o.DryRun {
		if err = clock.persist(ctx, q, false); err != nil {
			return err
		}
	}
	var t, until, window, stamp, sighted int64
	var gen []byte
	// seq is a unique, never-reused integer primary key. ID is its
	// unambiguous tiebreaker. Rows disappearing between pages are benign.
	// Check the published promise before taking the stronger current
	// one. A valid family row must not hide a damaged stream entry.
	query := `SELECT f.seq,f.root,f.generation,f.terminal_at,coalesce(a.retain_until,0),
 CASE WHEN f.promised_ns BETWEEN ?4 AND a.promised_ns AND f.retain_until BETWEEN 0 AND coalesce(a.retain_until,0)
 THEN a.promised_ns ELSE 0 END,f.clock_epoch,f.sighted_at
 FROM family_terminals f LEFT JOIN retention_families a ON a.root=f.root AND a.generation=f.generation
 WHERE (f.seq,f.root)>(?1,?2) AND f.seq<=?3 ORDER BY f.seq,f.root LIMIT 1`
	args := []any{c.last, c.id, c.watermark, int64(retentionFloor)}
	if c.expiry {
		query = `SELECT seq,id,generation,terminal_at,retain_until,promised_ns,1,0
 FROM retention_expiry WHERE (seq,id)>(?,?) AND seq<=? ORDER BY seq,id LIMIT 1`
		args = args[:3]
	}
	err = q.QueryRowContext(ctx, query, args...).Scan(&step.after.last, &step.after.id, &gen, &t, &until, &window, &stamp, &sighted)
	if errors.Is(err, sql.ErrNoRows) {
		step.empty = true
		return nil
	}
	if err != nil {
		return err
	}
	return step.candidateError(planCandidate(ctx, q, step, left, clock, t, until, window, stamp, sighted, gen))
}

func planCandidate(ctx context.Context, q directSQL, step *pruneStep, left int, clock retentionTime, t, until, window, stamp, sighted int64, gen []byte) error {
	c := &step.before
	o := c.options
	if stamp > clock.epoch || stamp < -clock.epoch || t <= 0 || window < int64(retentionFloor) || until < 0 || (stamp > 0 && until < t) || len(gen) != 16 || step.after.id == "" {
		return ErrCorruptData
	}
	// Keep the member dates and their original stamp intact for inspect.
	// sighted_at belongs to this publication and vanishes on invalidation.
	if sighted != 0 && (stamp > 0 || sighted < t || until < sighted) {
		return ErrCorruptData
	}
	first := stamp <= 0 && sighted == 0
	effective := max(t, sighted)
	if first {
		// The writer already held IMMEDIATE when sampling this upper bound.
		// The proof therefore committed no later than our observation, even
		// when its publisher could not share our monotonic origin.
		effective = max(t, clock.confirmed, clock.upper)
	}
	if window > math.MaxInt64-effective {
		return ErrCorruptData
	}
	window = max(window, clock.minimum, int64(o.ReplayWindow))
	if window > math.MaxInt64-effective {
		return fmt.Errorf("%w: retention horizon overflow", ErrValidation)
	}
	until = max(until, effective+window)
	due := effective < c.cutoff && c.now >= until
	if c.expiry {
		return expireStep(ctx, q, step, left, gen, window, until, due)
	}
	id := step.after.id
	// The first trusted sighting starts an entire window. A dry run
	// charges the same row but cannot start the clock for a later writer.
	if first {
		step.rows++
		if !o.DryRun {
			if err := execOneRow(ctx, q, "date terminal proof", `UPDATE family_terminals
 SET sighted_at=?,retain_until=? WHERE seq=? AND root=? AND generation=? AND sighted_at=0 AND clock_epoch<=0`,
				effective, until, step.after.last, id, gen); err != nil {
				return err
			}
		}
	}
	// An explicit longer promise survives a skip, invalidation and republish.
	step.rows++
	if !o.DryRun {
		if err := execOneRow(ctx, q, "extend retention promise", `UPDATE retention_families
 SET promised_ns=max(promised_ns,?1),retain_until=max(coalesce(retain_until,0),?2)
 WHERE root=?3 AND generation=?4`, window, until, id, gen); err != nil {
			return err
		}
	}
	if !due {
		return nil
	}
	f := familyPlan{root: id, gen: gen, seq: step.after.last, terminal: t, window: window, until: until}
	err := f.inspect(ctx, q, o.MaxRows)
	if errors.Is(err, errIneligible) {
		return nil
	}
	if errors.Is(err, errLargeFamily) || (err == nil && f.cost+step.rows > o.MaxRows) {
		step.large = id
		return nil
	}
	if err != nil {
		return err
	}
	if f.window > math.MaxInt64-effective || c.now < f.until || c.now < effective+f.window {
		return nil
	}
	if f.cost+step.rows > left {
		step.stop = true
		step.rows = 0
		return nil
	}
	step.rows += f.cost
	step.retired = 1
	if o.DryRun {
		return nil
	}
	for _, m := range f.members {
		step.ids = append(step.ids, m.id)
	}
	// Receipt expiry must use the same verified origin as retirement.
	f.terminal = effective
	return f.retire(ctx, q)
}

func sweepCutoff(n int64, before time.Time) int64 {
	if v := before.UnixNano(); v < n {
		return v
	}
	return n
}
