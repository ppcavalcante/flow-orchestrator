package workflow

// M20 ph100 — durable schedules + the fenced single-txn fire (SCHED-01..06, DEC-P100-*). A schedule fires a run
// of its target workflow type onto the M17 work_queue when its stored next_fire_time passes. Firing is safe
// across many processes: the M16 fencing/lease lineage (reused, NOT re-invented — DEC-P100-FENCE-PER-SCHEDULE)
// gives one-writer-per-schedule, and the whole fire — {claim (fenced), capAdmits stub, enqueue, advance
// next_fire} — runs in ONE BEGIN IMMEDIATE txn so a due slot is enqueued EXACTLY ONCE even under N racing
// pollers (DEC-P100-SINGLE-TXN, the exactly-once-enqueue safety property). No network entry point: the poller is
// an in-process goroutine an embedder opts into (schedule_poller.go).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
)

// schedule kinds — the fire-advance discriminator.
const (
	schedCron     = "cron"
	schedInterval = "interval"
	schedOneshot  = "oneshot"
)

// missedSkip is the sole missed-run policy (DEC-P100-MISSED-RUN, SCHED-04): on a missed window, advance
// past all missed slots to the next future slot, coalescing them into a single fire. It is persisted in
// the `missed_policy` column as a reserved slot — a distinct per-missed-slot catch-up is a future ADDITIVE
// increment. The `WithCatchupOnce` reserved flag was removed pre-1.0 (AUD-067): it recorded a 'catchup'
// intent the engine never acted on, so it was a public promise of unimplemented behavior.
const missedSkip = "skip"

// scheduleLeaseKey namespaces a schedule id into the shared M16 leases id-space so a schedule claim
// (claimLocked) can never collide with a workflow lease (DEC-P100-FENCE-PER-SCHEDULE).
func scheduleLeaseKey(id string) string { return scheduleLeasePrefix + id }

// schedules.paused values. 0 and 1 are what every engine version reads (an older poller fires only paused=0 and
// treats 1 as paused). schedPausedKeyedActive (M26) is an ACTIVE keyed schedule: older pollers skip it — they cannot
// honor its business key — while this engine fires it; older listings show it as not paused. The
// trg_sched_keyed_hidden_* triggers keep a keyed row off paused=0 for every writer.
const (
	schedActive            = 0
	schedPaused            = 1
	schedPausedKeyedActive = 2
)

// scheduleLeasePrefix is RESERVED in the workflow id-space (M26 review): a workflow named "schedule:x" shared its
// lease row with schedule x, so DeleteSchedule("x") released that workflow's lease. The reservedLeaseIDSchema
// trigger refuses such a work_queue row for every writer, and Claim refuses such an id.
const scheduleLeasePrefix = "schedule:"

// sqlReservedIDMsg is the RAISE text of trg_wq_reserved_lease_prefix; classifyTxErr maps it to ErrValidation.
const sqlReservedIDMsg = "flow-orchestrator: workflow id uses a reserved prefix"

// reservedLeaseIDSchema binds every writer, including older engine binaries, to the reserved prefix.
const reservedLeaseIDSchema = `
CREATE TRIGGER IF NOT EXISTS trg_wq_reserved_lease_prefix
BEFORE INSERT ON work_queue
WHEN substr(NEW.workflow_id, 1, 9) = 'schedule:'
BEGIN
    SELECT RAISE(ABORT, '` + sqlReservedIDMsg + `');
END;`

// releaseScheduleLeaseTx expires (never deletes) a schedule's lease inside tx: the token survives, so the
// next claim of a same-id schedule bumps past any stale poller's token (see SQLiteStore.Release). A LEGACY
// workflow named "schedule:<id>" (created before the prefix was reserved) shares that lease row; when one exists
// the lease may be the workflow's, so it is left alone (the schedule's own lease then simply lapses).
func releaseScheduleLeaseTx(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE leases SET owner_id='', expiry=0, lease_rev = lease_rev + 1 WHERE workflow_id=?1
		   AND NOT EXISTS (SELECT 1 FROM work_queue WHERE workflow_id=?1)
		   AND NOT EXISTS (SELECT 1 FROM workflows WHERE id=?1)`, scheduleLeaseKey(id))
	return err
}

// ErrSchedule is the typed schedule-config error sentinel (bad kind, empty id/type, unparseable spec).
var ErrSchedule = fmt.Errorf("%w: invalid schedule", ErrValidation)

// ScheduleSpec is the caller's declaration of a schedule (SCHED-01). Construct via NewCronSchedule /
// NewIntervalSchedule / NewOneshotSchedule; register with SQLiteStore.CreateSchedule.
type ScheduleSpec struct {
	ID         string        // stable id (idempotent re-register target, SCHED-05)
	kind       string        // schedCron | schedInterval | schedOneshot
	spec       string        // cron: the 5-field spec; interval: period-nanos as text; oneshot: ""
	targetType string        // the work_queue dispatch type the fire enqueues
	interval   time.Duration // interval kind only
	firstFire  time.Time     // the first next_fire_time (oneshot: the fire instant; cron/interval: the anchor)
	input      []byte        // JSON-object bytes seeded into each fired run (nil = no input); set via WithInput
	// businessKey is each fired run's business key (M26 R1); nil = unkeyed. Set via WithBusinessKey.
	businessKey []byte
}

// NewCronSchedule builds a cron schedule firing target type `typ` per the 5-field `spec`. firstFire is
// cron.Next(anchor.UTC()) — the first slot strictly after `anchor`, evaluated in UTC.
//
// UTC IS LOAD-BEARING FOR CONSISTENCY (review ph100-F1): the fire-advance (advanceSchedule) evaluates the cron
// spec in UTC, so the constructor MUST too — else a caller passing time.Now() in a non-UTC zone gets a
// local-calendar FIRST fire and a UTC calendar for every fire after, silently shifting the schedule by the zone
// offset after one fire. Anchoring in UTC here makes the whole fire calendar UTC (DEC-P100-TZ default). A
// per-schedule location is a clean additive follow-up (a tz column threaded to both paths).
func NewCronSchedule(id, typ, spec string, anchor time.Time) (ScheduleSpec, error) {
	if id == "" || typ == "" {
		return ScheduleSpec{}, fmt.Errorf("%w: cron schedule requires a non-empty id and target type", ErrSchedule)
	}
	sched, err := ParseCron(spec)
	if err != nil {
		return ScheduleSpec{}, fmt.Errorf("%w: cron schedule %q: %w", ErrSchedule, id, err)
	}
	if _, rerr := planInstant("anchor", anchor); rerr != nil {
		return ScheduleSpec{}, fmt.Errorf("%w: cron schedule %q: %w", ErrSchedule, id, rerr)
	}
	first, err := sched.Next(normalizeInstant(anchor)) // UTC: consistent with the fire's calculator (ph100-F1).
	if err != nil {
		return ScheduleSpec{}, fmt.Errorf("%w: cron schedule %q has no fire time: %w", ErrSchedule, id, err)
	}
	return newScheduleSpec(id, schedCron, spec, typ, 0, first)
}

// NewIntervalSchedule builds a schedule firing `typ` every `period` starting at `anchor`+period. period must be > 0.
func NewIntervalSchedule(id, typ string, period time.Duration, anchor time.Time) (ScheduleSpec, error) {
	if id == "" || typ == "" {
		return ScheduleSpec{}, fmt.Errorf("%w: interval schedule requires a non-empty id and target type", ErrSchedule)
	}
	if period <= 0 {
		return ScheduleSpec{}, fmt.Errorf("%w: interval schedule %q requires a positive period", ErrSchedule, id)
	}
	if _, rerr := planInstant("anchor", anchor); rerr != nil {
		return ScheduleSpec{}, fmt.Errorf("%w: interval schedule %q: %w", ErrSchedule, id, rerr)
	}
	return newScheduleSpec(id, schedInterval, strconv.FormatInt(int64(period), 10), typ, period, normalizeInstant(anchor).Add(period))
}

// newScheduleSpec builds a spec whose first fire is a representable, normalized (UTC, no monotonic) instant (M26 R2).
func newScheduleSpec(id, kind, spec, typ string, period time.Duration, first time.Time) (ScheduleSpec, error) {
	first = normalizeInstant(first)
	if _, err := planInstant("first fire", first); err != nil {
		return ScheduleSpec{}, fmt.Errorf("%w: schedule %q: %w", ErrSchedule, id, err)
	}
	return ScheduleSpec{ID: id, kind: kind, spec: spec, targetType: typ, interval: period, firstFire: first}, nil
}

// NewOneshotSchedule builds a one-shot schedule firing `typ` once at `fireAt`. It auto-deletes on the fire-commit
// (DEC-M20-D7).
func NewOneshotSchedule(id, typ string, fireAt time.Time) (ScheduleSpec, error) {
	if id == "" || typ == "" {
		return ScheduleSpec{}, fmt.Errorf("%w: one-shot schedule requires a non-empty id and target type", ErrSchedule)
	}
	return newScheduleSpec(id, schedOneshot, "", typ, 0, fireAt)
}

// WithInput attaches the JSON object seeded into every run this schedule fires. The bytes are copied
// verbatim into the fired run's work_queue.input, so a node reads them exactly as it would for a manually
// enqueued run (Enqueue). Because the input is copied AT EACH FIRE, a fired run durably records the
// parameters it was actually fired with (run provenance) — re-registering the schedule with different input
// does not rewrite history. Pass nil for no input (the prior behaviour). Ignored by the constructors; it takes
// effect at CreateSchedule, which VALIDATES that a non-nil input is a JSON object (a malformed payload is
// refused there, not left to fail at every future fire).
//
// FIDELITY NOTE: seedInput unmarshals the object and Sets each value, so a node Gets JSON's native decode —
// a number arrives as float64 (NOT readable via GetInt), a nested object as map[string]any. Prefer scalar
// string values a node decodes itself if it needs typed/integer fields. (See seedInput, review ph81-F4.)
func (s ScheduleSpec) WithInput(input []byte) ScheduleSpec {
	if input != nil {
		input = append([]byte{}, input...) // a copy: a later change to the caller's slice must not change the spec
	}
	s.input = input
	return s
}

// WithBusinessKey makes every run this schedule fires carry business key `key` (M26 R1): a due fire whose key
// already has an active (non-terminal) run JOINS it — no new run, no cap slot used, the slot is consumed —
// instead of enqueueing a second run; otherwise it enqueues one keyed run under the normal cap decision. Any
// target type may be keyed; a schedule targeting a type that RequireBusinessKey made keyed must carry a key.
// Keyed schedules are hidden from pre-M26 pollers, which cannot honor a key. The key is validated (1 to
// MaxBusinessKeyLen bytes) at CreateSchedule. Returns a copy; the receiver is unchanged.
func (s ScheduleSpec) WithBusinessKey(key string) ScheduleSpec {
	s.businessKey = []byte(key)
	return s
}

// CreateSchedule durably registers (or idempotently re-registers, SCHED-05) a schedule. A re-register of an
// existing id is a VISIBLE no-op on the fire state (the row is left byte-unchanged — never a silent next_fire
// reset that would double-fire), returning created=false. Requires mp mode (the schedules fire onto the mp
// work_queue via the fenced txn).
func (s *SQLiteStore) CreateSchedule(spec ScheduleSpec) (created bool, err error) {
	if !s.dur.mp {
		return false, fmt.Errorf("%w: CreateSchedule requires a multi-process store", ErrValidation)
	}
	if spec.ID == "" || spec.targetType == "" || spec.kind == "" {
		return false, fmt.Errorf("%w: incomplete schedule spec", ErrSchedule)
	}
	// VALIDATE the schedule id (review ph100-F2): the fire mints a work_queue run id `sched:<id>:<slot>` from
	// spec.ID — every OTHER enqueue path (Enqueue/EnqueueSubWorkflow) runs validateWorkflowID first. A
	// traversal-shaped id (containing `/` or `..`) would mint a run that every validated store op (Save/
	// checkpoint/Claim) then REJECTS with ErrValidation → the run can never persist, is re-claimed + re-failed
	// forever (and re-opens the path-traversal surface if the id reaches a file-backed store). Refuse it here.
	if verr := validateWorkflowID(spec.ID); verr != nil {
		return false, fmt.Errorf("%w: schedule id %q: %w", ErrSchedule, spec.ID, verr)
	}
	// VALIDATE the input at CREATE, not at fire (same reasoning as the id check above, review ph100-F2):
	// seedInput requires a JSON object, so a malformed input accepted here would make EVERY future fire enqueue
	// a run that fails at seedInput/claim forever, with the cause far from the mistake. Refuse a non-object now.
	if spec.input != nil {
		var probe map[string]interface{}
		if jerr := json.Unmarshal(spec.input, &probe); jerr != nil {
			return false, fmt.Errorf("%w: schedule %q input is not a JSON object: %w", ErrSchedule, spec.ID, jerr)
		}
	}
	if spec.businessKey != nil {
		if kerr := validateBusinessKey(string(spec.businessKey)); kerr != nil {
			return false, fmt.Errorf("%w: schedule %q: %w", ErrSchedule, spec.ID, kerr)
		}
	}
	// Every schedule persists the sole missed-run policy, skip-to-next (missed slots coalesce into one
	// fire). The column is a reserved slot for a future additive catch-up policy (AUD-067 removed the
	// WithCatchupOnce flag that used to write 'catchup' without any distinct behavior).
	policy := missedSkip
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := unixNanoNow()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, classifyTxErr("create schedule begin", err)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback() //nolint:errcheck,gosec // best-effort; the real error is already returned
		}
	}()
	// An idempotent re-register of an existing id writes nothing at all (not even the cutover): byte-unchanged.
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schedules WHERE id=?`, spec.ID).Scan(&exists); err != nil {
		return false, classifyTxErr("create schedule lookup", err)
	}
	if exists > 0 {
		return false, nil
	}
	// M26 R2: a created schedule records its decisions, so its creation is the cutover (if none happened yet) and it
	// takes the id's next generation — never one an earlier, deleted registration of the id used. Every active
	// schedule is stored hidden from older pollers (paused=schedPausedKeyedActive), which cannot record decisions.
	if err := cutoverSchedulesTx(ctx, tx); err != nil {
		return false, err
	}
	gen, err := nextScheduleGenerationTx(ctx, tx, spec.ID)
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO schedules(id, kind, spec, target_type, next_fire_time, missed_policy, paused, created_at, updated_at, input,
		   business_key, generation, revision, spec_digest, first_fire)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,0,?,?)`,
		spec.ID, spec.kind, spec.spec, spec.targetType, spec.firstFire.UnixNano(), policy, schedPausedKeyedActive, now, now,
		spec.input, spec.businessKey, int64(gen), spec.Digest(), spec.firstFire.UnixNano()) //nolint:gosec // a generation fits int64
	if err != nil {
		return false, classifyAdmissionWriteErr("create schedule", err) // unkeyed schedule for a keyed type → ErrBusinessKeyRequired
	}
	if n, _ := res.RowsAffected(); n != 1 { //nolint:errcheck // modernc always returns it
		return false, fmt.Errorf("%w: create schedule inserted %d rows", ErrCorruptData, n)
	}
	// The store's first keyed use is recorded with the keyed schedule it creates, in the same commit.
	if spec.businessKey != nil {
		if ferr := enableEngineFeature(ctx, tx, featureBusinessKey); ferr != nil {
			return false, ferr
		}
	}
	if cerr := tx.Commit(); cerr != nil {
		return false, classifyTxErr("create schedule commit", cerr)
	}
	committed = true
	return true, nil
}

// PauseSchedule sets paused=1 (a paused schedule never fires; SCHED-03). Idempotent; a missing id is a 0-row no-op.
func (s *SQLiteStore) PauseSchedule(id string) (bool, error) { return s.setSchedulePaused(id, true) }

// ResumeSchedule clears paused (fires again on the next due slot). Idempotent.
func (s *SQLiteStore) ResumeSchedule(id string) (bool, error) { return s.setSchedulePaused(id, false) }

func (s *SQLiteStore) setSchedulePaused(id string, paused bool) (bool, error) {
	if !s.dur.mp {
		return false, fmt.Errorf("%w: schedule pause/resume requires a multi-process store", ErrValidation)
	}
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	// Resuming a KEYED schedule — or any schedule after the cutover (M26 R2) — restores schedPausedKeyedActive,
	// never 0 (it stays hidden from older pollers). Every write bumps the revision.
	res, err := s.db.ExecContext(ctx,
		`UPDATE schedules SET paused = CASE WHEN ? THEN ? WHEN business_key IS NOT NULL
		   OR EXISTS (SELECT 1 FROM engine_features WHERE name=?) THEN ? ELSE ? END, revision=revision+1, updated_at=?
		 WHERE id=? AND revision < ?`, paused, schedPaused, featureScheduleDecisions, schedPausedKeyedActive, schedActive,
		unixNanoNow(), id, int64(math.MaxInt64))
	if err != nil {
		return false, classifyTxErr("pause schedule", err)
	}
	n, _ := res.RowsAffected() //nolint:errcheck // modernc always returns it
	return n == 1, nil
}

// DeleteSchedule removes a schedule (stops all fires) AND releases its lease row so the id is immediately
// re-registerable (else the lease would block a same-id re-create from firing for up to the TTL). Idempotent; a
// missing id is a 0-row no-op. The schedule + lease deletes ride ONE BEGIN IMMEDIATE txn (atomic — review
// ph100-F4: the prior code deleted only the schedule row while the comment claimed a lease release it never did).
func (s *SQLiteStore) DeleteSchedule(id string) (bool, error) {
	if !s.dur.mp {
		return false, fmt.Errorf("%w: DeleteSchedule requires a multi-process store", ErrValidation)
	}
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, classifyTxErr("delete schedule begin", err)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback() //nolint:errcheck,gosec // best-effort; the real error is already returned
		}
	}()
	res, err := tx.ExecContext(ctx, `DELETE FROM schedules WHERE id=?`, id)
	if err != nil {
		return false, classifyTxErr("delete schedule", err)
	}
	n, _ := res.RowsAffected() //nolint:errcheck // modernc always returns it
	// Release the schedule's lease ONLY when a schedule was actually deleted (M26 review: a missing id must touch
	// nothing in the shared lease id-space), and EXPIRE it rather than delete it so a re-created schedule's next
	// claim bumps the token past any stale poller (token monotonicity — see Release).
	if n == 1 {
		if lerr := releaseScheduleLeaseTx(ctx, tx, id); lerr != nil {
			return false, classifyTxErr("delete schedule lease release", lerr)
		}
	}
	if cerr := tx.Commit(); cerr != nil {
		return false, classifyTxErr("delete schedule commit", cerr)
	}
	committed = true
	return n == 1, nil
}

// enqueueRunLocked is the tx-scoped enqueue used INSIDE the fire txn (G3): it inserts a pending work_queue row on
// the passed `tx` (NOT a fresh auto-commit txn like the public Enqueue), so the enqueue is atomic with the
// schedule claim + next-fire advance. Idempotent by workflow_id (ON CONFLICT DO NOTHING) like Enqueue.
func (s *SQLiteStore) enqueueRunLocked(ctx context.Context, tx *sql.Tx, workflowID, typ string, input, businessKey []byte, origin SlotDecision) (inserted bool, err error) {
	now := unixNanoNow()
	res, err := tx.ExecContext(ctx,
		`INSERT INTO work_queue(workflow_id, type, input, enqueued_at, state, attempts, updated_at, business_key, sched_id, sched_seq)
		 VALUES (?,?,?,?, 'pending', 0, ?, ?, ?, ?)
		 ON CONFLICT(workflow_id) DO NOTHING`,
		workflowID, typ, input, now, now, businessKey, origin.ScheduleID, int64(origin.Sequence)) //nolint:gosec // a sequence fits int64
	if err != nil {
		return false, classifyAdmissionWriteErr("schedule enqueue run", err)
	}
	n, _ := res.RowsAffected() //nolint:errcheck // modernc always returns it
	return n == 1, nil         // false = the run id already existed (ON CONFLICT no-op) → NOT a fresh enqueue (ph100-MINOR-1).
}

// capAdmits is the SCHED×CAP backlog-admission gate (M20 ph101, DEC-M20-D2 / DEC-P101-BACKLOG-CEILING): the
// fire-txn asks whether a scheduled run of `typ` may be enqueued under the concurrency caps. A false → the fire
// is a MISSED slot (fireDueLocked advances next_fire WITHOUT enqueuing = skip-to-next), so the (running+pending)
// population of `typ` is BOUNDED to cap(typ) — a schedule firing faster than workers drain can never grow the
// backlog unbounded (the barred catch-up-all footgun).
//
// THE DELIBERATE ASYMMETRY vs ph98 ClaimNext (DEC-P101-BACKLOG-CEILING): this counts running (claimed∧¬parked)
// PLUS pending, whereas ClaimNext's cap counts running-only. A schedule fires on wall-clock regardless of drain
// rate; if a fire-at-running-cap merely enqueued a pending item (ClaimNext semantics, where a pending item
// WAITS), the pending backlog would grow without bound. Counting pending too — and DROPPING the fire at the
// ceiling — bounds the total population. Same immutable WithCaps config value (DEC-P101-REUSE-CAP-CONFIG), a
// different referent SET, by design.
//
// The COUNTs run INSIDE the passed fire txn `tx` (DEC-M20-D3, crash-consistent, no fenced counter — the
// row-COUNT is the arbiter, [[engineer-fencing-extends-to-derived-state]]). Both caps AND (DEC-M20-D6): admitted
// iff under the per-type cap AND under the global cap. An untyped run (typ=="") is governed by the global cap
// only (capForType("") is uncapped). NO `workflow_id<>?` self-exclude (DEC-P101-NO-SELF-EXCLUDE): the scheduled
// run does not yet exist in work_queue, so the EXISTING population < ceiling means admitting one keeps it ≤
// ceiling. Unset caps ⇒ the isUnbounded() fast path ⇒ always-true ⇒ ph100 behavior byte-unchanged (CAP-05).
func (s *SQLiteStore) capAdmits(ctx context.Context, tx *sql.Tx, typ string) (bool, error) {
	if s.caps.isUnbounded() {
		return true, nil // no caps configured → ph100 semantics, byte-unchanged.
	}
	// Per-type gate: count running (claimed∧¬parked) + pending of this type.
	if limit, capped := s.caps.capForType(typ); capped {
		var pop int
		if qerr := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM work_queue WHERE type=? AND ((state='claimed' AND parked IS NULL) OR state='pending')`,
			typ).Scan(&pop); qerr != nil {
			return false, classifyTxErr("capadmits count (type)", qerr)
		}
		if pop >= limit {
			return false, nil // at the per-type backlog ceiling → this fire is a missed slot.
		}
	}
	// Global gate: count running + pending across ALL types.
	if limit, capped := s.caps.globalCap(); capped {
		var pop int
		if qerr := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM work_queue WHERE ((state='claimed' AND parked IS NULL) OR state='pending')`).
			Scan(&pop); qerr != nil {
			return false, classifyTxErr("capadmits count (global)", qerr)
		}
		if pop >= limit {
			return false, nil // at the global backlog ceiling → missed slot.
		}
	}
	return true, nil // under both gates → admit the fire.
}

// scheduledRunID is the run id of a fired slot. The scheduled run's WorkflowID is deterministic per registration and
// slot, so an earlier run of the same slot can be recognized (and is never silently reused — see the collision
// quarantine in fireDueLocked). Generation 1 keeps the original sched:<id>:<slot> (ids already allocated are
// unchanged); a later generation appends :g<generation> after the slot, so the last field tells the encodings apart
// even for a schedule id that itself contains colons (M26 R2).
func scheduledRunID(scheduleID string, slot int64) string {
	return "sched:" + scheduleID + ":" + strconv.FormatInt(slot, 10)
}

func scheduledRunIDGen(scheduleID string, generation uint64, slot int64) string {
	id := scheduledRunID(scheduleID, slot)
	if generation > 1 {
		id += ":g" + strconv.FormatUint(generation, 10)
	}
	return id
}

// fireDueLocked runs the fenced single-txn fire for one due schedule row (DEC-P100-SINGLE-TXN); it takes s.mu
// itself. The WHOLE operation — claim the schedule lease (fenced), decide the slot with the shared calculator
// (nextSlot), record the decision (M26 R2), enqueue or join the run, and advance next_fire (or delete a one-shot) —
// is ONE BEGIN IMMEDIATE txn: N racing pollers serialize on the write lock and exactly one decides the slot.
// Returns fired=true iff this call enqueued a run. A lost claim, a not-due or paused row → fired=false, no error.
func (s *SQLiteStore) fireDueLocked(ctx context.Context, id, ownerID string) (fired bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil) // IMMEDIATE (mp DSN) → the write lock spans the whole fire.
	if err != nil {
		return false, classifyTxErr("fire begin", err)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback() //nolint:errcheck,gosec // best-effort; the real error is already returned
		}
	}()
	on, err := scheduleDecisionsEnabled(ctx, tx)
	if err != nil {
		return false, err
	}
	if !on {
		return false, fmt.Errorf("%w: schedule %q cannot fire before the schedule cutover", ErrValidation, id)
	}

	// Re-read the row INSIDE the txn (a sibling poller may have fired + advanced it since the poller's scan).
	var (
		kind, spec, targetType string
		nextFire, gen, rev     int64
		paused                 int
		input                  []byte // NULL → nil → a nil-input run
		businessKey            []byte // M26 R1: NULL → nil → an unkeyed run
	)
	scanErr := tx.QueryRowContext(ctx,
		`SELECT kind, spec, target_type, next_fire_time, paused, input, business_key, generation, revision FROM schedules WHERE id=?`, id).
		Scan(&kind, &spec, &targetType, &nextFire, &paused, &input, &businessKey, &gen, &rev)
	switch {
	case errors.Is(scanErr, sql.ErrNoRows):
		return false, nil // deleted since the scan → nothing to fire.
	case scanErr != nil:
		return false, classifyTxErr("fire read", scanErr)
	}
	now := s.nowNanos() // the INJECTED clock (DEC-P100-CLOCK-SEAM) — a FakeClock drives due-ness.
	if paused == schedPaused || nextFire > now {
		return false, nil // paused, or not yet due (a sibling already advanced it past now) → no fire.
	}
	if gen < 1 {
		return false, fmt.Errorf("%w: schedule %q has no generation after the cutover", ErrCorruptData, id)
	}

	// FENCE: claim the schedule's lease (one-writer-per-schedule). A live foreign lease → ErrClaimLost → skip.
	if _, claimErr := s.claimLocked(ctx, tx, scheduleLeaseKey(id), ownerID); claimErr != nil {
		if errors.Is(claimErr, ErrClaimLost) {
			return false, nil // a live poller owns this schedule's fire → back off.
		}
		return false, claimErr
	}

	d := SlotDecision{ScheduleID: id, Generation: uint64(gen), Slot: time.Unix(0, nextFire).UTC(), ObservedAt: time.Unix(0, now).UTC()}
	// rowWrite changes this registration's row only if it is still the one read above (generation and revision).
	rowWrite := func(what, set string, args ...any) error {
		return execOneRow(ctx, tx, what, `UPDATE schedules SET `+set+`, revision=revision+1, updated_at=?
			 WHERE id=? AND generation=? AND revision=? AND revision < ?`,
			append(args, unixNanoNow(), id, gen, rev, int64(math.MaxInt64))...)
	}
	commit := func() error {
		if cerr := tx.Commit(); cerr != nil {
			return classifyTxErr("fire commit", cerr)
		}
		committed = true
		return nil
	}
	// quarantine pauses the schedule instead of deciding the slot (fail-safe: one bad row never wedges the poller,
	// and is operator-visible as paused): the slot is not consumed.
	quarantine := func(reason SlotReason, workflowID string, cause error) (bool, error) {
		d.Reason, d.WorkflowID, d.Next = reason, workflowID, d.Slot
		if _, rerr := recordSlotDecisionTx(ctx, tx, &d); rerr != nil {
			return false, rerr
		}
		if werr := rowWrite("fire quarantine", `paused=?`, schedPaused); werr != nil {
			return false, werr
		}
		if cerr := commit(); cerr != nil {
			return false, cerr
		}
		return false, cause
	}

	succ, exhausts, planErr := nextSlot(kind, spec, nextFire, now)
	if planErr != nil {
		// A CORRUPT SPEC or an overflow (review ph100-MINOR-2): impossible via the validating constructors, so direct
		// DB tamper / bit-rot. Rolling back and re-firing every tick would spin the poller silently forever.
		return quarantine(SlotPausedInvalid, "", planErr)
	}
	if !exhausts {
		d.Next = time.Unix(0, succ).UTC()
	}

	// M26 R1: a KEYED fire checks the key's active winner BEFORE the caps. If one exists the fire JOINS it: the slot
	// is consumed but nothing is enqueued, no cap slot is used, and the winner's drive is unchanged.
	winner := ""
	if businessKey != nil {
		if winner, err = activeKeyWinnerTx(ctx, tx, businessKey); err != nil {
			return false, err
		}
	}
	admit := true
	if winner == "" {
		if admit, err = s.capAdmits(ctx, tx, targetType); err != nil {
			return false, err
		}
	}
	switch {
	case winner != "":
		if err := refuseDirect(ctx, tx, winner); err != nil {
			return false, err
		}
		d.Reason, d.WorkflowID = SlotJoined, winner
	case !admit && exhausts:
		// RETAIN a cap-blocked one-shot (DEC-P101-ONESHOT-AT-CAP-RETAIN): a one-shot has no next slot to skip to, so
		// dropping it on a transient cap would lose it. It stays due and fires once the cap drains; the held slot is
		// recorded once however many times it is observed, and is not consumed.
		d.Reason, d.Next = SlotHeldByCap, d.Slot
		if _, rerr := recordSlotDecisionTx(ctx, tx, &d); rerr != nil {
			return false, rerr
		}
		if cerr := commit(); cerr != nil {
			return false, cerr
		}
		s.countMissedFire()
		return false, nil
	case !admit:
		d.Reason = SlotSkippedByCap // recurring at cap: skip-to-next (D2), bounding the backlog.
	default:
		runID := scheduledRunIDGen(id, d.Generation, nextFire)
		// RUN-ID COLLISION (M26 review): an existing row under this slot's run id was written by someone else —
		// unrelated queued work, or a journal-only workflow that a fresh queue row would wrongly resume. Quarantine.
		var taken int
		if qerr := tx.QueryRowContext(ctx,
			`SELECT (SELECT COUNT(*) FROM work_queue WHERE workflow_id=?) + (SELECT COUNT(*) FROM workflows WHERE id=?)`,
			runID, runID).Scan(&taken); qerr != nil {
			return false, classifyTxErr("fire run id collision check", qerr)
		}
		if s.retention {
			if err := liveID(ctx, tx, runID); errors.Is(err, errRetiredID) {
				taken++
			} else if err != nil {
				return false, err
			}
		}
		if taken > 0 {
			return quarantine(SlotDuplicate, runID,
				fmt.Errorf("%w: schedule %q paused: its run id %q is already used by another workflow", ErrSchedule, id, runID))
		}
		d.Reason, d.WorkflowID = SlotCreated, runID
		// The Created decision is the first history for this run. Enroll
		// before it, under the writer that will insert the queue row.
		if s.retention {
			if err := enrollRoot(ctx, tx, runID, "queue"); err != nil {
				return false, err
			}
		}
	}
	if _, rerr := recordSlotDecisionTx(ctx, tx, &d); rerr != nil {
		return false, rerr
	}
	if d.Reason == SlotCreated {
		inserted, eerr := s.enqueueRunLocked(ctx, tx, d.WorkflowID, targetType, input, businessKey, d)
		if eerr != nil {
			return false, eerr
		}
		if !inserted {
			return false, fmt.Errorf("%w: schedule %q: run %q was not enqueued", ErrCorruptData, id, d.WorkflowID)
		}
	}
	// Consume the slot IN THE SAME TXN: advance a recurring schedule, delete an exhausted one-shot (its decisions and
	// the id's registry remain) and release its lease.
	if exhausts {
		if derr := execOneRow(ctx, tx, "fire oneshot delete",
			`DELETE FROM schedules WHERE id=? AND generation=? AND revision=?`, id, gen, rev); derr != nil {
			return false, derr
		}
		if lerr := releaseScheduleLeaseTx(ctx, tx, id); lerr != nil {
			return false, classifyTxErr("fire oneshot lease release", lerr)
		}
	} else if werr := rowWrite("fire advance", `next_fire_time=?`, succ); werr != nil {
		return false, werr
	}
	if cerr := commit(); cerr != nil {
		return false, cerr
	}
	if d.Reason == SlotSkippedByCap {
		s.countMissedFire()
	}
	return d.Reason == SlotCreated, nil
}

// countMissedFire counts a committed cap-blocked slot (M20 ph103): only after the commit, so a rolled-back fire does
// not over-count.
func (s *SQLiteStore) countMissedFire() {
	if s.metrics != nil {
		s.metrics.incMissedFire()
	}
}
