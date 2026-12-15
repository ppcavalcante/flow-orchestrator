package workflow

import (
	"context"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rawSpec builds a spec with an arbitrary first fire (bypassing the constructors' range checks only where a test
// needs an extreme instant).
func rawSpec(kind, spec string, first time.Time) ScheduleSpec {
	return ScheduleSpec{ID: "s", kind: kind, spec: spec, targetType: "job", firstFire: first}
}

func mustState(t *testing.T, s ScheduleSpec) ScheduleState {
	t.Helper()
	st, err := s.InitialState(1)
	require.NoError(t, err)
	return st
}

func TestPlan_InitialStateIsTheFirstFire(t *testing.T) {
	anchor := time.Date(2026, 1, 1, 8, 30, 0, 0, time.FixedZone("x", -5*3600)) // 13:30 UTC
	cron := mustSpec(t)(NewCronSchedule("c", "job", "0 * * * *", anchor))
	assert.Equal(t, time.Date(2026, 1, 1, 14, 0, 0, 0, time.UTC), mustState(t, cron).Next, "cron: first slot strictly after the anchor, UTC")
	onTheHour := mustSpec(t)(NewCronSchedule("c", "job", "0 * * * *", time.Date(2026, 1, 1, 14, 0, 0, 0, time.UTC)))
	assert.Equal(t, time.Date(2026, 1, 1, 15, 0, 0, 0, time.UTC), mustState(t, onTheHour).Next, "strictly after, not at")
	iv := mustSpec(t)(NewIntervalSchedule("i", "job", time.Minute, anchor))
	assert.Equal(t, anchor.UTC().Add(time.Minute), mustState(t, iv).Next)
	one := mustSpec(t)(NewOneshotSchedule("o", "job", anchor))
	st := mustState(t, one)
	assert.Equal(t, anchor.UTC(), st.Next)
	assert.Equal(t, one.Digest(), st.SpecDigest)
	assert.EqualValues(t, 1, st.Generation)
	assert.Zero(t, st.Revision)
	_, err := one.InitialState(0)
	assert.ErrorIs(t, err, ErrSchedule, "generation 0 is refused")
}

func TestPlan_Vectors(t *testing.T) {
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	iv := mustSpec(t)(NewIntervalSchedule("i", "job", 10*time.Minute, base)) // first fire base+10m
	st := mustState(t, iv)

	p, err := iv.Plan(st, st.Next.Add(-time.Nanosecond))
	require.NoError(t, err)
	assert.False(t, p.Due, "1ns before the slot is not due")

	p, err = iv.Plan(st, st.Next)
	require.NoError(t, err)
	assert.True(t, p.Due, "at equality the slot is due")
	assert.Equal(t, st.Next, p.Slot)
	assert.Equal(t, st.Next.Add(10*time.Minute), p.NextIfConsumed, "strictly after now")
	assert.False(t, p.Exhausts)

	// Long downtime: missed slots coalesce, the phase is kept, nothing iterates.
	now := st.Next.Add(1000*24*time.Hour + 3*time.Minute)
	p, err = iv.Plan(st, now)
	require.NoError(t, err)
	assert.Equal(t, st.Next, p.Slot, "the original slot is the one decided")
	assert.Equal(t, now.Add(7*time.Minute), p.NextIfConsumed, "the next grid slot after now")

	// A clock that moved backwards plans nothing; paused and exhausted plan nothing.
	p, err = iv.Plan(st, base.Add(-time.Hour))
	require.NoError(t, err)
	assert.False(t, p.Due)
	paused := st
	paused.Paused = true
	p, err = iv.Plan(paused, now)
	require.NoError(t, err)
	assert.False(t, p.Due)
	ex := st
	ex.Exhausted, ex.Next = true, time.Time{}
	p, err = iv.Plan(ex, now)
	require.NoError(t, err)
	assert.False(t, p.Due)

	// A 1ns period far behind is one step.
	tiny := mustSpec(t)(NewIntervalSchedule("t", "job", time.Nanosecond, base))
	ts := mustState(t, tiny)
	p, err = tiny.Plan(ts, base.Add(365*24*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, base.Add(365*24*time.Hour+time.Nanosecond), p.NextIfConsumed)

	// Cron on a leap day, and from a non-UTC observation.
	leap := mustSpec(t)(NewCronSchedule("l", "job", "0 12 29 2 *", base.AddDate(-2, 0, 0))) // from 2024-03-01
	ls := mustState(t, leap)
	assert.Equal(t, time.Date(2028, 2, 29, 12, 0, 0, 0, time.UTC), ls.Next)
	p, err = leap.Plan(ls, ls.Next.In(time.FixedZone("y", 9*3600)))
	require.NoError(t, err)
	assert.True(t, p.Due)
	assert.Equal(t, time.Date(2032, 2, 29, 12, 0, 0, 0, time.UTC), p.NextIfConsumed)

	// A one-shot exhausts.
	one := mustSpec(t)(NewOneshotSchedule("o", "job", base))
	p, err = one.Plan(mustState(t, one), base)
	require.NoError(t, err)
	assert.True(t, p.Due)
	assert.True(t, p.Exhausts)
	assert.True(t, p.NextIfConsumed.IsZero())
}

// The interval step is computed without signed overflow across the whole int64-nanosecond range.
func TestPlan_IntervalArithmeticAcrossTheRange(t *testing.T) {
	cases := []struct {
		name            string
		next, now, step int64
		want            int64
		overflow        bool
	}{
		{"across the epoch", -1, 0, 1, 1, false},
		{"min to max-1", math.MinInt64, math.MaxInt64 - 1, 1, math.MaxInt64, false},
		{"no slot after max", math.MinInt64, math.MaxInt64, 1, 0, true},
		{"large period wraps", 0, math.MaxInt64 - 5, math.MaxInt64 - 10, 0, true},
		{"phase kept across the epoch", -15, 7, 10, 15, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := rawSpec(schedInterval, strconv.FormatInt(tc.step, 10), time.Unix(0, tc.next).UTC())
			p, err := spec.Plan(mustState(t, spec), time.Unix(0, tc.now))
			if tc.overflow {
				require.ErrorIs(t, err, ErrSchedule)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, p.NextIfConsumed.UnixNano())
			got, _, err := nextSlot(schedInterval, spec.spec, tc.next, tc.now)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got, "Plan and the engine share the calculator")
		})
	}
}

func TestPlan_RefusesAStateOfAnotherRegistration(t *testing.T) {
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	iv := mustSpec(t)(NewIntervalSchedule("i", "job", time.Minute, base))
	st := mustState(t, iv)
	bad := func(mut func(*ScheduleState)) error {
		s := st
		mut(&s)
		_, err := iv.Plan(s, base.Add(time.Hour))
		return err
	}
	assert.ErrorIs(t, bad(func(s *ScheduleState) { s.ID = "other" }), ErrSchedule)
	assert.ErrorIs(t, bad(func(s *ScheduleState) { s.Generation = 0 }), ErrSchedule)
	assert.ErrorIs(t, bad(func(s *ScheduleState) { s.SpecDigest = "x" }), ErrSchedule)
	assert.ErrorIs(t, bad(func(s *ScheduleState) { s.Next = time.Time{} }), ErrSchedule, "zero next only when exhausted")
	assert.ErrorIs(t, bad(func(s *ScheduleState) { s.Next = time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC) }), ErrSchedule, "next out of range")
	_, err := iv.Plan(st, time.Date(1500, 1, 1, 0, 0, 0, 0, time.UTC))
	assert.ErrorIs(t, err, ErrSchedule, "now out of range")
	other := mustSpec(t)(NewIntervalSchedule("i", "job", 2*time.Minute, base))
	_, err = other.Plan(st, base.Add(time.Hour))
	assert.ErrorIs(t, err, ErrSchedule, "a changed spec is a different registration")
}

func TestScheduleSpec_DigestAndConstructorBounds(t *testing.T) {
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	a := mustSpec(t)(NewIntervalSchedule("i", "job", time.Minute, base))
	seen := map[string]string{a.Digest(): "base"}
	for name, v := range map[string]ScheduleSpec{
		"id":     mustSpec(t)(NewIntervalSchedule("j", "job", time.Minute, base)),
		"type":   mustSpec(t)(NewIntervalSchedule("i", "job2", time.Minute, base)),
		"period": mustSpec(t)(NewIntervalSchedule("i", "job", 2*time.Minute, base)),
		"anchor": mustSpec(t)(NewIntervalSchedule("i", "job", time.Minute, base.Add(time.Second))),
		"input":  a.WithInput([]byte(`{}`)),
		"key":    a.WithBusinessKey("k"),
		"empty":  a.WithInput([]byte{}),
	} {
		_, dup := seen[v.Digest()]
		assert.False(t, dup, "%s changes the digest", name)
		seen[v.Digest()] = name
	}
	// A monotonic reading or a zone does not change the digest.
	b := mustSpec(t)(NewIntervalSchedule("i", "job", time.Minute, time.Now()))
	c := mustSpec(t)(NewIntervalSchedule("i", "job", time.Minute, b.firstFire.Add(-time.Minute).In(time.FixedZone("z", 3600))))
	assert.Equal(t, b.Digest(), c.Digest())

	in := []byte(`{"a":1}`)
	d := a.WithInput(in)
	in[2] = 'b'
	assert.Equal(t, `{"a":1}`, string(d.input), "WithInput copies")

	_, err := NewOneshotSchedule("o", "job", time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC))
	assert.ErrorIs(t, err, ErrSchedule)
	_, err = NewIntervalSchedule("i", "job", time.Hour, time.Unix(0, math.MaxInt64))
	assert.ErrorIs(t, err, ErrSchedule, "a first fire past the range")
	_, err = NewCronSchedule("c", "job", "* * * * *", time.Date(1500, 1, 1, 0, 0, 0, 0, time.UTC))
	assert.ErrorIs(t, err, ErrSchedule)
}

func TestScheduledRunID_IsInjective(t *testing.T) {
	assert.Equal(t, "sched:x:42", scheduledRunIDGen("x", 1, 42), "generation 1 keeps the original id")
	assert.NotEqual(t, scheduledRunIDGen("x:g2", 1, 42), scheduledRunIDGen("x", 2, 42))
	assert.NotEqual(t, scheduledRunIDGen("x:42", 1, 7), scheduledRunIDGen("x", 2, 7))
	assert.Equal(t, "sched:x:42:g2", scheduledRunIDGen("x", 2, 42))
}

// The host's planner and the engine's poller decide the same slots from the same state.
func TestPlan_MatchesThePoller(t *testing.T) {
	ctx := context.Background()
	for _, mk := range []func(time.Time) (ScheduleSpec, error){
		func(a time.Time) (ScheduleSpec, error) { return NewIntervalSchedule("v", "job", 7*time.Minute, a) },
		func(a time.Time) (ScheduleSpec, error) { return NewCronSchedule("v", "job", "*/5 * * * *", a) },
	} {
		clk := NewFakeClock(time.Date(2026, 2, 28, 23, 58, 0, 0, time.UTC))
		s := mkSchedStore(t, clk)
		spec := mustSpec(t)(mk(clk.Now()))
		_, err := s.CreateSchedule(spec)
		require.NoError(t, err)
		host := mustState(t, spec)
		for _, step := range []time.Duration{3 * time.Minute, 2 * time.Hour, 24 * time.Hour, time.Second} {
			clk.Advance(step)
			engine, err := s.ScheduleState(ctx, "v")
			require.NoError(t, err)
			require.Equal(t, host.Next, engine.Next)
			require.Equal(t, host.SpecDigest, engine.SpecDigest)
			require.Equal(t, host.Generation, engine.Generation)
			p, err := spec.Plan(host, clk.Now())
			require.NoError(t, err)
			fired, err := s.fireDueLocked(ctx, "v", "poller")
			require.NoError(t, err)
			require.Equal(t, p.Due, fired)
			if p.Due {
				host.Next, host.Revision = p.NextIfConsumed, host.Revision+1
				ds, err := s.SlotDecisions(ctx, "v", 0, MaxSlotDecisions)
				require.NoError(t, err)
				last := ds[len(ds)-1]
				assert.Equal(t, p.Slot, last.Slot)
				assert.Equal(t, p.NextIfConsumed, last.Next)
			}
		}
	}
}
