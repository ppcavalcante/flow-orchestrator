package workflow

// M26 R2 — the pure schedule-slot planner. A host that owns a schedule's state in its own database plans each due
// slot with ScheduleSpec.Plan inside its own write transaction; the engine's poller fires engine-owned schedules
// through the SAME calculator (nextSlot). Nothing here does I/O or reads the process clock.

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"time"
)

// ScheduleState is one schedule's durable planning state. A host that owns a schedule stores it; the engine
// returns its own with SQLiteStore.ScheduleState.
//
// A host decides each slot under its own write lock: read the state, Plan, record the admission or skip, and write
// the advanced state (Revision+1, Next = the plan's NextIfConsumed, Exhausted on a consumed one-shot) in that same
// transaction, conditional on the ID, Generation, Revision and SpecDigest it read. If that write matches no row,
// roll back everything the decision wrote and decide again from a fresh read. Generation identifies one
// registration of an ID: a replacement (delete and recreate, or a changed spec) takes a generation never used
// before for that ID, so a decision made against an earlier registration can never match. Never run an engine
// poller for a schedule a host owns.
type ScheduleState struct {
	ID         string
	SpecDigest string    // ScheduleSpec.Digest of the registration this state belongs to
	Generation uint64    // >= 1; never reused for an ID
	Revision   uint64    // +1 on every write to the state
	Next       time.Time // the next slot; zero only when Exhausted
	Paused     bool      // a paused schedule plans nothing
	Exhausted  bool      // a consumed one-shot plans nothing
}

// SlotPlan is what Plan decided for one observation.
type SlotPlan struct {
	Due            bool      // a slot is due: Slot <= now
	Slot           time.Time // the due slot (the stored Next), when Due
	NextIfConsumed time.Time // a due recurring schedule's next slot once this one is consumed: strictly after now
	Exhausts       bool      // consuming this slot exhausts the schedule (a one-shot)
}

// scheduleDigestVersion versions Digest's encoding.
const scheduleDigestVersion = "flow-orchestrator/schedule-digest/v1"

// Digest identifies the immutable configuration of this schedule registration: id, kind, timing spec, target
// type, input, business key and first fire. Two specs with equal digests plan identically.
func (s ScheduleSpec) Digest() string {
	h := sha256.New()
	field := func(b []byte) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:]) //nolint:errcheck,gosec // hash.Hash.Write never fails
		h.Write(b)    //nolint:errcheck,gosec // hash.Hash.Write never fails
	}
	field([]byte(scheduleDigestVersion))
	field([]byte(s.ID))
	field([]byte(s.kind))
	field([]byte(s.spec))
	field([]byte(s.targetType))
	field(optionalBytes(s.input))
	field(optionalBytes(s.businessKey))
	field([]byte(strconv.FormatInt(s.firstFire.UnixNano(), 10)))
	return hex.EncodeToString(h.Sum(nil))
}

// optionalBytes distinguishes "absent" from "empty" in the digest.
func optionalBytes(b []byte) []byte {
	if b == nil {
		return []byte{0}
	}
	return append([]byte{1}, b...)
}

// InitialState is the state of a new registration of this schedule at `generation` (>= 1): Next is the first
// fire — for cron the first slot strictly after the anchor (UTC), for an interval the anchor plus one period, for a
// one-shot its instant.
func (s ScheduleSpec) InitialState(generation uint64) (ScheduleState, error) {
	if err := s.validatePlanning(); err != nil {
		return ScheduleState{}, err
	}
	if generation == 0 {
		return ScheduleState{}, fmt.Errorf("%w: schedule %q: generation must be >= 1", ErrSchedule, s.ID)
	}
	return ScheduleState{ID: s.ID, SpecDigest: s.Digest(), Generation: generation, Next: s.firstFire}, nil
}

// Plan decides whether a slot of this schedule is due at `now`, from `state`. It is pure and deterministic: no
// I/O, no process clock, UTC. Paused, exhausted and not-yet-due states (including a clock that moved backwards)
// plan nothing. When state.Next <= now, that slot is due; a recurring schedule's NextIfConsumed is its first slot
// strictly after now (an interval keeps its phase), so missed slots coalesce into this one without iterating over
// downtime; a one-shot Exhausts. An error means the state does not belong to this spec (ID, generation or digest)
// or an instant is outside the representable range (the int64-nanosecond range) — both wrap ErrSchedule.
func (s ScheduleSpec) Plan(state ScheduleState, now time.Time) (SlotPlan, error) {
	if err := s.validatePlanning(); err != nil {
		return SlotPlan{}, err
	}
	if state.ID != s.ID {
		return SlotPlan{}, fmt.Errorf("%w: state of schedule %q planned with spec %q", ErrSchedule, state.ID, s.ID)
	}
	if state.Generation == 0 {
		return SlotPlan{}, fmt.Errorf("%w: schedule %q: generation must be >= 1", ErrSchedule, s.ID)
	}
	if state.SpecDigest != s.Digest() {
		return SlotPlan{}, fmt.Errorf("%w: schedule %q: the state belongs to a different spec (digest mismatch)", ErrSchedule, s.ID)
	}
	nowNS, err := planInstant("now", now)
	if err != nil {
		return SlotPlan{}, fmt.Errorf("%w: schedule %q: %w", ErrSchedule, s.ID, err)
	}
	if state.Next.IsZero() && !state.Exhausted {
		return SlotPlan{}, fmt.Errorf("%w: schedule %q: a state that is not exhausted needs a next slot", ErrSchedule, s.ID)
	}
	var nextNS int64
	if !state.Next.IsZero() { // an exhausted state may carry the zero sentinel, but a supplied instant is validated
		if nextNS, err = planInstant("next", state.Next); err != nil {
			return SlotPlan{}, fmt.Errorf("%w: schedule %q: %w", ErrSchedule, s.ID, err)
		}
	}
	if state.Exhausted {
		return SlotPlan{}, nil
	}
	if state.Paused || nowNS < nextNS {
		return SlotPlan{}, nil
	}
	succ, exhausts, err := nextSlot(s.kind, s.spec, nextNS, nowNS)
	if err != nil {
		return SlotPlan{}, fmt.Errorf("schedule %q: %w", s.ID, err) // wraps ErrSchedule
	}
	p := SlotPlan{Due: true, Slot: time.Unix(0, nextNS).UTC(), Exhausts: exhausts}
	if !exhausts {
		p.NextIfConsumed = time.Unix(0, succ).UTC()
	}
	return p, nil
}

// validatePlanning refuses a spec the constructors never return (a zero value or a corrupted copy).
func (s ScheduleSpec) validatePlanning() error {
	if s.ID == "" || s.targetType == "" || s.kind == "" {
		return fmt.Errorf("%w: incomplete schedule spec", ErrSchedule)
	}
	if _, err := planInstant("first fire", s.firstFire); err != nil {
		return fmt.Errorf("%w: schedule %q: %w", ErrSchedule, s.ID, err)
	}
	return nil
}

var (
	minPlanInstant = time.Unix(0, math.MinInt64).UTC()
	maxPlanInstant = time.Unix(0, math.MaxInt64).UTC()
)

// planInstant converts t to unix nanoseconds, refusing an instant outside the int64-nanosecond range (UnixNano
// would silently wrap it). The monotonic reading, if any, is ignored.
func planInstant(name string, t time.Time) (int64, error) {
	if t.Before(minPlanInstant) || t.After(maxPlanInstant) {
		return 0, fmt.Errorf("%s %s is outside the representable range", name, t.UTC().Format(time.RFC3339Nano))
	}
	return t.UnixNano(), nil
}

// normalizeInstant strips the monotonic reading and the location, so the digest and the stored value agree.
func normalizeInstant(t time.Time) time.Time { return t.Round(0).UTC() }

// nextSlot is the shared slot calculator for a due slot at nextNS observed at nowNS (nowNS >= nextNS): a
// recurring schedule's first slot strictly after now, or exhausts for a one-shot. Shared by Plan and the engine's
// fire, so a host and the poller decide identically. An error (ErrSchedule) is a corrupt spec or an overflow.
func nextSlot(kind, spec string, nextNS, nowNS int64) (succNS int64, exhausts bool, err error) {
	switch kind {
	case schedOneshot:
		return 0, true, nil
	case schedInterval:
		period, perr := strconv.ParseInt(spec, 10, 64)
		if perr != nil || period <= 0 {
			return 0, false, fmt.Errorf("%w: corrupt interval spec %q", ErrSchedule, spec)
		}
		// The first slot after now on the next+k*period grid: step = period - (now-next) mod period, in (0, period].
		// The difference is taken in uint64 (it cannot exceed 2^64-1), so a span across the epoch never overflows.
		delta := uint64(nowNS) - uint64(nextNS)      //nolint:gosec // modular difference, see above
		step := period - int64(delta%uint64(period)) //nolint:gosec // period > 0; the remainder < period
		if nowNS > math.MaxInt64-step {
			return 0, false, fmt.Errorf("%w: interval schedule's next slot is outside the representable range", ErrSchedule)
		}
		return nowNS + step, false, nil
	case schedCron:
		sched, cerr := ParseCron(spec)
		if cerr != nil {
			return 0, false, fmt.Errorf("%w: corrupt cron spec %q: %w", ErrSchedule, spec, cerr)
		}
		next, nerr := sched.Next(time.Unix(0, nowNS).UTC())
		if nerr != nil {
			return 0, false, fmt.Errorf("%w: cron schedule has no next slot: %w", ErrSchedule, nerr)
		}
		ns, rerr := planInstant("next slot", next)
		if rerr != nil {
			return 0, false, fmt.Errorf("%w: %w", ErrSchedule, rerr)
		}
		return ns, false, nil
	default:
		return 0, false, fmt.Errorf("%w: unknown schedule kind %q", ErrSchedule, kind)
	}
}
