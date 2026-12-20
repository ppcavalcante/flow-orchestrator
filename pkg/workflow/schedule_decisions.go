package workflow

// M26 R2 — engine-owned schedule state and durable slot decisions. Every slot an engine poller decides is recorded
// in schedule_decisions in the fire's own transaction (under the schedule lease fence), with one increasing
// sequence per schedule id across generations; schedule_registry keeps each id's last generation and sequence
// beyond deletion. A scheduled run carries its Created decision's identity on its queue row (sched_id, sched_seq),
// so every drive of it — first claim or reclaim — receives that decision through ScheduledSlot.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
)

// SlotReason is what the engine decided for one schedule slot. The values are persisted: never renumber.
type SlotReason uint8

const (
	// SlotCreated means the slot enqueued a new scheduled run (SlotDecision.WorkflowID). Consumes the slot.
	SlotCreated SlotReason = iota + 1
	// SlotJoined means the schedule's business key already had an active run (SlotDecision.WorkflowID), which the
	// slot joined: nothing was enqueued and that run is unchanged. Consumes the slot.
	SlotJoined
	// SlotSkippedByCap means a recurring slot was skipped because a concurrency cap was full. Consumes the slot.
	SlotSkippedByCap
	// SlotHeldByCap means a one-shot slot was held because a concurrency cap was full; it stays due and fires when
	// the cap drains. Does not consume the slot; repeated observations of the same slot are recorded once.
	SlotHeldByCap
	// SlotDuplicate means the slot's run id (SlotDecision.WorkflowID) was already used by another workflow: the
	// schedule was paused instead of firing. Does not consume the slot.
	SlotDuplicate
	// SlotPausedInvalid means the stored schedule could not be planned (a corrupt spec, an overflow): the schedule
	// was paused. Does not consume the slot.
	SlotPausedInvalid
)

func (r SlotReason) String() string {
	switch r {
	case SlotCreated:
		return "created"
	case SlotJoined:
		return "joined"
	case SlotSkippedByCap:
		return "skipped-by-cap"
	case SlotHeldByCap:
		return "held-by-cap"
	case SlotDuplicate:
		return "duplicate"
	case SlotPausedInvalid:
		return "paused-invalid"
	default:
		return "SlotReason(" + strconv.Itoa(int(r)) + ")"
	}
}

// consumes reports whether a decision of this reason consumes its slot.
func (r SlotReason) consumes() bool {
	return r == SlotCreated || r == SlotJoined || r == SlotSkippedByCap
}

// SlotDecision is one durable decision about one slot of one schedule registration.
type SlotDecision struct {
	ScheduleID string
	WorkflowID string // created: the new run; joined: the active run joined; duplicate: the run id already used
	Reason     SlotReason
	Generation uint64    // the schedule registration the slot belongs to
	Sequence   uint64    // increasing per schedule id, across generations
	Slot       time.Time // the slot decided
	ObservedAt time.Time // the engine clock at the decision
	Next       time.Time // the schedule's next slot after this decision; zero when it was exhausted
}

// MaxSlotDecisions bounds one SlotDecisions page.
const MaxSlotDecisions = 1000

// featureScheduleDecisions is enabled by this version's first poller scan or first created schedule (cutover):
// from then on only engines that record decisions may fire or change schedules, and every active schedule is
// hidden from older pollers.
const featureScheduleDecisions = "schedule_decisions.v1"

const (
	sqlPreM26ScheduleWriterMsg = "flow-orchestrator: this store records schedule decisions; pre-M26 engine binaries may not create, change or fire schedules"
	sqlScheduledClaimMsg       = "flow-orchestrator: this run was fired by a schedule; only an engine that delivers its slot may claim it"
	sqlScheduledOriginMsg      = "flow-orchestrator: the origin of a scheduled run is immutable"
	sqlScheduledSettleMsg      = "flow-orchestrator: this run was fired by a schedule; only a fenced settlement may end its claim"
	sqlScheduleRevisionMsg     = "flow-orchestrator: a schedule revision is at its maximum"
)

// scheduleDecisionSchema runs after the additive ALTERs (generation, revision, spec_digest, first_fire on schedules;
// sched_id, sched_seq on work_queue). Every statement is IF NOT EXISTS.
//
// Fences (pre-M26 binaries cannot be changed, only refused):
//   - trg_sched_fence_insert/_update (after cutover): every schedules write of this engine sets a generation and
//     bumps revision; a write that does not is an older binary's create, pause, resume or fire, and is refused.
//     A DELETE is allowed and is only a deletion (the registry keeps the id's counters).
//   - trg_leases_sched_fence_insert/_update (after cutover): a schedule lease write that does not bump lease_rev is
//     an older poller claiming a fire, and is refused whenever that schedule exists — also when a legacy workflow
//     shares the lease's name (that workflow's own lease deletion stays protected by trg_leases_delete_keeps_legacy).
//     The schedule id is the lease name's suffix taken as BYTES: a text substr stops at an embedded NUL, which an
//     accepted id may contain.
//   - trg_wq_scheduled_claim (always): a claim or reclaim of a scheduled run that does not bump claim_rev is an
//     older worker that cannot deliver the slot, and is refused.
//   - trg_wq_scheduled_settle (always): a scheduled run leaving claimed without a wq_rev bump is an older binary's
//     unfenced settlement (which could end another worker's live claim), and is refused.
//   - trg_sched_legacy_revision (before cutover): an older binary's pause, resume or advance of a backfilled row
//     does not bump revision; this bumps it, so a ScheduleState read before the cutover sees every change.
const scheduleDecisionSchema = `
CREATE TABLE IF NOT EXISTS schedule_registry (
    schedule_id     TEXT PRIMARY KEY,
    last_generation INTEGER NOT NULL,
    last_sequence   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS schedule_decisions (
    schedule_id TEXT    NOT NULL,
    sequence    INTEGER NOT NULL,
    generation  INTEGER NOT NULL,
    slot        INTEGER NOT NULL,
    reason      INTEGER NOT NULL,
    consumes    INTEGER NOT NULL,
    workflow_id TEXT    NOT NULL,
    observed_at INTEGER NOT NULL,
    next        INTEGER,            -- NULL = exhausted
    PRIMARY KEY (schedule_id, sequence)
);
CREATE UNIQUE INDEX IF NOT EXISTS ux_sched_decision_consumed ON schedule_decisions(schedule_id, generation, slot)
    WHERE consumes = 1;
CREATE UNIQUE INDEX IF NOT EXISTS ux_sched_decision_blocked ON schedule_decisions(schedule_id, generation, slot, reason)
    WHERE consumes = 0;
CREATE TRIGGER IF NOT EXISTS trg_sched_decision_immutable BEFORE UPDATE ON schedule_decisions
BEGIN SELECT RAISE(ABORT, 'flow-orchestrator: a schedule decision is immutable'); END;
CREATE TRIGGER IF NOT EXISTS trg_sched_fence_insert BEFORE INSERT ON schedules
    WHEN NEW.generation = 0 AND EXISTS (SELECT 1 FROM engine_features WHERE name = '` + featureScheduleDecisions + `')
BEGIN SELECT RAISE(ABORT, '` + sqlPreM26ScheduleWriterMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_sched_fence_update BEFORE UPDATE ON schedules
    WHEN NEW.revision = OLD.revision AND EXISTS (SELECT 1 FROM engine_features WHERE name = '` + featureScheduleDecisions + `')
BEGIN SELECT RAISE(ABORT, '` + sqlPreM26ScheduleWriterMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_leases_sched_fence_insert BEFORE INSERT ON leases
    WHEN NEW.lease_rev = 0 AND substr(NEW.workflow_id, 1, 9) = 'schedule:'
     AND (EXISTS (SELECT 1 FROM schedules WHERE id = CAST(substr(CAST(NEW.workflow_id AS BLOB), 10) AS TEXT))
          OR (NOT EXISTS (SELECT 1 FROM work_queue WHERE workflow_id = NEW.workflow_id)
              AND NOT EXISTS (SELECT 1 FROM workflows WHERE id = NEW.workflow_id)))
     AND EXISTS (SELECT 1 FROM engine_features WHERE name = '` + featureScheduleDecisions + `')
BEGIN SELECT RAISE(ABORT, '` + sqlPreM26ScheduleWriterMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_leases_sched_fence_update BEFORE UPDATE ON leases
    WHEN NEW.lease_rev = OLD.lease_rev AND substr(NEW.workflow_id, 1, 9) = 'schedule:'
     AND (EXISTS (SELECT 1 FROM schedules WHERE id = CAST(substr(CAST(NEW.workflow_id AS BLOB), 10) AS TEXT))
          OR (NOT EXISTS (SELECT 1 FROM work_queue WHERE workflow_id = NEW.workflow_id)
              AND NOT EXISTS (SELECT 1 FROM workflows WHERE id = NEW.workflow_id)))
     AND EXISTS (SELECT 1 FROM engine_features WHERE name = '` + featureScheduleDecisions + `')
BEGIN SELECT RAISE(ABORT, '` + sqlPreM26ScheduleWriterMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_wq_scheduled_claim BEFORE UPDATE OF attempts ON work_queue
    WHEN NEW.attempts > OLD.attempts AND OLD.sched_seq IS NOT NULL AND NEW.claim_rev = OLD.claim_rev
BEGIN SELECT RAISE(ABORT, '` + sqlScheduledClaimMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_wq_scheduled_settle BEFORE UPDATE OF state ON work_queue
    WHEN OLD.state = 'claimed' AND NEW.state <> OLD.state AND OLD.sched_seq IS NOT NULL AND NEW.wq_rev = OLD.wq_rev
BEGIN SELECT RAISE(ABORT, '` + sqlScheduledSettleMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_sched_legacy_revision AFTER UPDATE ON schedules
    WHEN NEW.revision = OLD.revision AND NEW.generation > 0
     AND NOT EXISTS (SELECT 1 FROM engine_features WHERE name = '` + featureScheduleDecisions + `')
BEGIN
    SELECT RAISE(ABORT, '` + sqlScheduleRevisionMsg + `') WHERE OLD.revision >= 9223372036854775807;
    UPDATE schedules SET revision = OLD.revision + 1 WHERE id = NEW.id;
END;
CREATE TRIGGER IF NOT EXISTS trg_wq_scheduled_origin BEFORE UPDATE OF sched_id, sched_seq ON work_queue
    WHEN OLD.sched_seq IS NOT NULL AND (NEW.sched_seq IS NOT OLD.sched_seq OR NEW.sched_id IS NOT OLD.sched_id)
BEGIN SELECT RAISE(ABORT, '` + sqlScheduledOriginMsg + `'); END;`

// scheduleDecisionMigrations are the idempotent ADD COLUMNs scheduleDecisionSchema needs. generation 0 marks a row
// written by an older binary (not yet backfilled).
var scheduleDecisionMigrations = []string{
	"schedules ADD COLUMN generation INTEGER NOT NULL DEFAULT 0",
	"schedules ADD COLUMN revision INTEGER NOT NULL DEFAULT 0",
	"schedules ADD COLUMN spec_digest TEXT",
	"schedules ADD COLUMN first_fire INTEGER",
	"work_queue ADD COLUMN sched_id TEXT",
	"work_queue ADD COLUMN sched_seq INTEGER",
}

// scheduleDecisionsEnabled reports whether the cutover happened.
func scheduleDecisionsEnabled(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}) (bool, error) {
	var n int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM engine_features WHERE name=?`, featureScheduleDecisions).Scan(&n); err != nil {
		return false, classifyTxErr("read schedule cutover", err)
	}
	return n > 0, nil
}

// cutoverSchedulesTx performs, once, the switch to recorded decisions inside tx: every schedule row an older binary
// wrote gets a generation, digest and registry entry; every active row is hidden from older pollers; then the
// feature (and with it every fence) is enabled. A no-op once enabled.
func cutoverSchedulesTx(ctx context.Context, tx *sql.Tx) error {
	on, err := scheduleDecisionsEnabled(ctx, tx)
	if err != nil || on {
		return err
	}
	if err := backfillSchedulesTx(ctx, tx, ""); err != nil {
		return err
	}
	var full int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schedules WHERE paused=? AND revision >= ?`,
		schedActive, int64(math.MaxInt64)).Scan(&full); err != nil {
		return classifyTxErr("schedule cutover revisions", err)
	}
	if full > 0 {
		return fmt.Errorf("%w: %d schedule(s) at the maximum revision", ErrCorruptData, full)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE schedules SET paused=?, revision=revision+1 WHERE paused=?`,
		schedPausedKeyedActive, schedActive); err != nil {
		return classifyTxErr("schedule cutover hide", err)
	}
	if err := enableEngineFeature(ctx, tx, featureScheduleDecisions); err != nil {
		return err
	}
	// The fences key on the feature row; a cutover whose row did not land would hide every schedule from older
	// pollers without fencing them, so verify it before the transaction can commit.
	if on, err := scheduleDecisionsEnabled(ctx, tx); err != nil || !on {
		return errors.Join(err, fmt.Errorf("%w: the schedule cutover did not record its feature", ErrCorruptData))
	}
	return nil
}

// cutoverSchedules commits the cutover on its own (the poller runs it before its first scan, independently of any
// fire).
func (s *SQLiteStore) cutoverSchedules(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return classifyTxErr("schedule cutover begin", err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	if err := cutoverSchedulesTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return classifyTxErr("schedule cutover commit", err)
	}
	return nil
}

// backfillSchedulesTx gives every schedule row an older binary wrote (generation 0) — or only row `id`, when id is
// non-empty — the id's next generation from the registry and a digest of its stored configuration. Its original
// first fire is not recorded, so the digest uses the row's current next slot as a synthetic first fire: it can
// differ from the digest of the spec that originally created it.
func backfillSchedulesTx(ctx context.Context, tx *sql.Tx, id string) error {
	q := `SELECT id, kind, spec, target_type, next_fire_time, input, business_key FROM schedules WHERE generation=0`
	args := []any{}
	if id != "" {
		q += ` AND id=?`
		args = append(args, id)
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return classifyTxErr("schedule backfill read", err)
	}
	type legacy struct {
		spec ScheduleSpec
		next int64
	}
	var todo []legacy
	for rows.Next() {
		var l legacy
		if err := rows.Scan(&l.spec.ID, &l.spec.kind, &l.spec.spec, &l.spec.targetType, &l.next, &l.spec.input, &l.spec.businessKey); err != nil {
			rows.Close() //nolint:errcheck,gosec // the scan error is returned
			return classifyTxErr("schedule backfill scan", err)
		}
		l.spec.firstFire = time.Unix(0, l.next).UTC()
		todo = append(todo, l)
	}
	if err := rows.Err(); err != nil {
		rows.Close() //nolint:errcheck,gosec // the iteration error is returned
		return classifyTxErr("schedule backfill rows", err)
	}
	rows.Close() //nolint:errcheck,gosec // read-only cursor
	for _, l := range todo {
		gen, err := nextScheduleGenerationTx(ctx, tx, l.spec.ID)
		if err != nil {
			return err
		}
		if err := execOneRow(ctx, tx, "schedule backfill",
			`UPDATE schedules SET generation=?, revision=revision+1, spec_digest=?, first_fire=? WHERE id=? AND generation=0 AND revision < ?`,
			int64(gen), l.spec.Digest(), l.next, l.spec.ID, int64(math.MaxInt64)); err != nil { //nolint:gosec // a generation fits int64
			return err
		}
	}
	return nil
}

// nextScheduleGenerationTx allocates id's next generation (never reused, even after deletion).
func nextScheduleGenerationTx(ctx context.Context, tx *sql.Tx, id string) (uint64, error) {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schedule_registry(schedule_id, last_generation, last_sequence) VALUES (?, 0, 0) ON CONFLICT(schedule_id) DO NOTHING`,
		id); err != nil {
		return 0, classifyTxErr("schedule registry", err)
	}
	if err := execOneRow(ctx, tx, "schedule generation",
		`UPDATE schedule_registry SET last_generation = last_generation + 1 WHERE schedule_id=? AND last_generation < ?`,
		id, int64(math.MaxInt64)); err != nil {
		return 0, err
	}
	var gen int64
	if err := tx.QueryRowContext(ctx, `SELECT last_generation FROM schedule_registry WHERE schedule_id=?`, id).Scan(&gen); err != nil {
		return 0, classifyTxErr("schedule generation read", err)
	}
	return uint64(gen), nil //nolint:gosec // positive
}

// recordSlotDecisionTx appends d (its Sequence is allocated here) in tx. A non-consuming observation of a slot that
// already has one of the same reason is coalesced: nothing is written and recorded=false.
func recordSlotDecisionTx(ctx context.Context, tx *sql.Tx, d *SlotDecision) (recorded bool, err error) {
	if !d.Reason.consumes() {
		var n int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM schedule_decisions WHERE schedule_id=? AND generation=? AND slot=? AND reason=? AND consumes=0`,
			d.ScheduleID, int64(d.Generation), d.Slot.UnixNano(), int(d.Reason)).Scan(&n); err != nil { //nolint:gosec // a generation fits int64
			return false, classifyTxErr("schedule decision coalesce", err)
		}
		if n > 0 {
			return false, nil
		}
	}
	if err := execOneRow(ctx, tx, "schedule sequence",
		`UPDATE schedule_registry SET last_sequence = last_sequence + 1 WHERE schedule_id=? AND last_sequence < ?`,
		d.ScheduleID, int64(math.MaxInt64)); err != nil {
		return false, err
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, `SELECT last_sequence FROM schedule_registry WHERE schedule_id=?`, d.ScheduleID).Scan(&seq); err != nil {
		return false, classifyTxErr("schedule sequence read", err)
	}
	d.Sequence = uint64(seq) //nolint:gosec // positive
	var next any
	if !d.Next.IsZero() {
		next = d.Next.UnixNano()
	}
	consumes := 0
	if d.Reason.consumes() {
		consumes = 1
	}
	if err := execOneRow(ctx, tx, "schedule decision",
		`INSERT INTO schedule_decisions(schedule_id, sequence, generation, slot, reason, consumes, workflow_id, observed_at, next)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		d.ScheduleID, seq, int64(d.Generation), d.Slot.UnixNano(), int(d.Reason), consumes, d.WorkflowID, //nolint:gosec // a generation fits int64
		d.ObservedAt.UnixNano(), next); err != nil {
		return false, err
	}
	return true, nil
}

// execOneRow runs a write that must change exactly one row; any other count means a write was skipped or the row
// moved, and the caller's transaction must not commit.
func execOneRow(ctx context.Context, tx sqlExecer, what, query string, args ...any) error {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return classifyTxErr(what, err)
	}
	if n, _ := res.RowsAffected(); n != 1 { //nolint:errcheck // modernc always returns it
		return fmt.Errorf("%w: %s changed %d rows, want 1", ErrCorruptData, what, n)
	}
	return nil
}

// ScheduleState returns the planning state of engine-owned schedule id (M26 R2). ErrNotFound if no schedule has
// that id (a fired one-shot is deleted; its decisions remain in SlotDecisions). Requires a multi-process store.
func (s *SQLiteStore) ScheduleState(ctx context.Context, id string) (ScheduleState, error) {
	if !s.dur.mp {
		return ScheduleState{}, fmt.Errorf("%w: ScheduleState requires a multi-process store", ErrValidation)
	}
	if err := validateWorkflowID(id); err != nil {
		return ScheduleState{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ScheduleState{}, classifyTxErr("schedule state begin", err)
	}
	defer tx.Rollback()                                      //nolint:errcheck // a no-op after Commit
	if err := backfillSchedulesTx(ctx, tx, id); err != nil { // a row an older binary wrote before the cutover
		return ScheduleState{}, err
	}
	var (
		st       ScheduleState
		digest   sql.NullString
		gen, rev int64
		next     int64
		paused   int
	)
	err = tx.QueryRowContext(ctx, `SELECT spec_digest, generation, revision, next_fire_time, paused FROM schedules WHERE id=?`, id).
		Scan(&digest, &gen, &rev, &next, &paused)
	if errors.Is(err, sql.ErrNoRows) {
		return ScheduleState{}, fmt.Errorf("%w: no schedule %q", ErrNotFound, id)
	}
	if err != nil {
		return ScheduleState{}, classifyTxErr("schedule state", err)
	}
	if err := tx.Commit(); err != nil {
		return ScheduleState{}, classifyTxErr("schedule state commit", err)
	}
	st.ID, st.SpecDigest, st.Generation, st.Revision = id, digest.String, uint64(gen), uint64(rev) //nolint:gosec // non-negative counters
	st.Next, st.Paused = time.Unix(0, next).UTC(), paused == schedPaused
	return st, nil
}

// SlotDecisions lists schedule id's decisions with a sequence after `after`, oldest first, at most limit (1 to
// MaxSlotDecisions) — across generations, including those of deleted registrations (M26 R2).
func (s *SQLiteStore) SlotDecisions(ctx context.Context, id string, after uint64, limit int) ([]SlotDecision, error) {
	if !s.dur.mp {
		return nil, fmt.Errorf("%w: SlotDecisions requires a multi-process store", ErrValidation)
	}
	if err := validateWorkflowID(id); err != nil {
		return nil, err
	}
	if limit < 1 || limit > MaxSlotDecisions {
		return nil, fmt.Errorf("%w: SlotDecisions limit %d is outside 1..%d", ErrValidation, limit, MaxSlotDecisions)
	}
	if after >= math.MaxInt64 {
		return nil, nil // no sequence is issued past int64
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT `+slotDecisionColumns+` FROM schedule_decisions
		 WHERE schedule_id=? AND sequence>? ORDER BY sequence LIMIT ?`, id, int64(after), limit) //nolint:gosec // checked above
	if err != nil {
		return nil, classifyTxErr("slot decisions", err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	var out []SlotDecision
	for rows.Next() {
		d, err := scanSlotDecision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, classifyTxErr("slot decision rows", err)
	}
	return out, nil
}

const slotDecisionColumns = `schedule_id, workflow_id, reason, generation, sequence, slot, observed_at, next`

func scanSlotDecision(row interface{ Scan(dest ...any) error }) (SlotDecision, error) {
	var (
		d                   SlotDecision
		reason              int64
		gen, seq, slot, obs int64
		next                sql.NullInt64
	)
	if err := row.Scan(&d.ScheduleID, &d.WorkflowID, &reason, &gen, &seq, &slot, &obs, &next); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SlotDecision{}, err
		}
		return SlotDecision{}, fmt.Errorf("%w: scan slot decision: %w", ErrCorruptData, err)
	}
	if reason < int64(SlotCreated) || reason > int64(SlotPausedInvalid) || gen < 1 || seq < 1 {
		return SlotDecision{}, fmt.Errorf("%w: slot decision %s #%d: reason %d, generation %d", ErrCorruptData, d.ScheduleID, seq, reason, gen)
	}
	d.Reason, d.Generation, d.Sequence = SlotReason(reason), uint64(gen), uint64(seq) //nolint:gosec // range-checked above
	d.Slot, d.ObservedAt = time.Unix(0, slot).UTC(), time.Unix(0, obs).UTC()
	if next.Valid {
		d.Next = time.Unix(0, next.Int64).UTC()
	}
	return d, nil
}

// scheduledOriginTx resolves, inside a claim's transaction, the Created decision a scheduled run was enqueued
// with. ok=false for a run no schedule fired. A scheduled run whose decision is missing or does not name it is
// refused (the claim must not commit).
func scheduledOriginTx(ctx context.Context, tx *sql.Tx, workflowID string) (d SlotDecision, ok bool, err error) {
	var (
		schedID sql.NullString
		seq     sql.NullInt64
	)
	if err := tx.QueryRowContext(ctx, `SELECT sched_id, sched_seq FROM work_queue WHERE workflow_id=?`, workflowID).Scan(&schedID, &seq); err != nil {
		return SlotDecision{}, false, classifyTxErr("scheduled origin", err)
	}
	if !seq.Valid && !schedID.Valid {
		return SlotDecision{}, false, nil
	}
	if !seq.Valid || !schedID.Valid {
		return SlotDecision{}, false, fmt.Errorf("%w: scheduled run %q has a partial origin", ErrCorruptData, workflowID)
	}
	d, err = scanSlotDecision(tx.QueryRowContext(ctx, `SELECT `+slotDecisionColumns+` FROM schedule_decisions
		 WHERE schedule_id=? AND sequence=?`, schedID.String, seq.Int64))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (d.Reason != SlotCreated || d.WorkflowID != workflowID)) {
		return SlotDecision{}, false, fmt.Errorf("%w: scheduled run %q has no matching created decision (%s #%d)",
			ErrCorruptData, workflowID, schedID.String, seq.Int64)
	}
	if err != nil {
		return SlotDecision{}, false, err
	}
	return d, true, nil
}

type scheduledSlotKey struct{}

// ScheduledSlot returns the slot decision of the scheduled run this context drives: set by RunNext, RunNextResult
// and Pool for every drive of a run an engine schedule created — the first claim and every reclaim — and absent
// for any other drive (including a run that only joined, an inline or queued child, and anything dispatched from
// inside a scheduled run).
// It is separate from the run's input.
func ScheduledSlot(ctx context.Context) (SlotDecision, bool) {
	d, ok := ctx.Value(scheduledSlotKey{}).(*SlotDecision)
	if !ok || d == nil {
		return SlotDecision{}, false
	}
	return *d, true
}

// withScheduledSlot sets (or, with nil, masks) the drive's scheduled slot.
func withScheduledSlot(ctx context.Context, d *SlotDecision) context.Context {
	return context.WithValue(ctx, scheduledSlotKey{}, d)
}

// scheduledSlotOffer is dispatch's offer of a slot to ONE drive: the *Workflow it built for the claimed run.
type scheduledSlotOffer struct {
	w    *Workflow
	slot *SlotDecision
}

type scheduledSlotOfferKey struct{}

// offerScheduledSlot offers slot (nil: none) to the drive of w only.
func offerScheduledSlot(ctx context.Context, w *Workflow, slot *SlotDecision) context.Context {
	return context.WithValue(ctx, scheduledSlotOfferKey{}, &scheduledSlotOffer{w: w, slot: slot})
}

// scopeScheduledSlot runs at the start of every Workflow drive (Execute, Tick, DeliverAndResume, an inline child):
// the drive sees a slot only if dispatch offered it to this very *Workflow, and a drive nested inside it (another
// workflow, or the same id through another *Workflow) sees none. A context carrying neither key — every drive that
// is not part of a scheduled run — is returned as is.
func scopeScheduledSlot(ctx context.Context, w *Workflow) context.Context {
	offer, _ := ctx.Value(scheduledSlotOfferKey{}).(*scheduledSlotOffer) //nolint:errcheck // absent = no offer
	if offer == nil && ctx.Value(scheduledSlotKey{}) == nil {
		return ctx
	}
	var d *SlotDecision
	if offer != nil && offer.w == w {
		d = offer.slot
	}
	ctx = context.WithValue(ctx, scheduledSlotOfferKey{}, (*scheduledSlotOffer)(nil)) // consumed: nested drives get none
	return withScheduledSlot(ctx, d)
}
