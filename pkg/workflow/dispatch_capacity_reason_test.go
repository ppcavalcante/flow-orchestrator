package workflow

// A specific run refused by a concurrency cap must say WHY (requested by codex-dojo, 2026-09-24): a plain
// ran=false,err=nil made a cap-blocked scheduled run take hours to diagnose. The specific-run drives now return a
// typed *CapacityError (errors.Is ErrAtCapacity) naming the refused run, the cap scope + limit, and the runs
// holding the slots. RunNext/Pool keep ran=false,nil — "nothing admissible" is their backoff contract.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCapacityReason_RunSpecific_PerTypeCap(t *testing.T) {
	s := mkDispatchStore(t, WithCaps(Caps{PerType: map[string]int{"job": 1}}))
	var executed []string
	reg := recordingReg(t, &executed)
	_, err := s.Enqueue("occupant", "job", nil)
	require.NoError(t, err)
	_, err = s.ClaimNext("occupant-w", "job")
	require.NoError(t, err)
	_, err = s.Enqueue("req", "job", nil)
	require.NoError(t, err)

	ran, rerr := RunSpecific(context.Background(), s, reg, "w", "req")
	require.False(t, ran)
	require.ErrorIs(t, rerr, ErrAtCapacity, "a cap refusal is a typed reason, not a silent ran=false")
	var ce *CapacityError
	require.True(t, errors.As(rerr, &ce))
	require.Equal(t, "req", ce.WorkflowID)
	require.Equal(t, "job", ce.Type)
	require.Equal(t, CapScopeType, ce.Scope)
	require.Equal(t, 1, ce.Limit)
	require.Equal(t, []string{"occupant"}, ce.Holders, "the refusal names the run holding the slot")
	require.Contains(t, rerr.Error(), "occupant")
	require.NotErrorIs(t, rerr, ErrNoWork)

	require.Empty(t, executed)
	require.Equal(t, wqPending, wqState(t, s, "req"), "a refused run stays pending (backpressure, not failure)")
	require.Equal(t, 0, attemptsOfSpecific(t, s, "req"), "the refusal does not consume an attempt")
}

func TestCapacityReason_ClaimSpecificForHost_GlobalCap(t *testing.T) {
	s := mkDispatchStore(t, WithCaps(Caps{Global: 1}))
	_, err := s.Enqueue("occupant", "other", nil)
	require.NoError(t, err)
	_, err = s.ClaimNext("occupant-w", "other")
	require.NoError(t, err)
	_, err = s.EnqueueForHost("req", "job", nil, "host-A")
	require.NoError(t, err)

	_, err = s.ClaimSpecificForHost("A", "host-A", "req")
	var ce *CapacityError
	require.True(t, errors.As(err, &ce), "got %v", err)
	require.Equal(t, CapScopeGlobal, ce.Scope)
	require.Equal(t, 1, ce.Limit)
	require.Equal(t, []string{"occupant"}, ce.Holders)
}

// A dead host's lapsed host-bound claim is NOT a holder (it holds no slot — defect D1), so it is not named.
func TestCapacityReason_HoldersExcludeLapsedHostBound(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkDispatchStore(t, withSQLiteClock(clk), withSQLiteLeaseTTL(5*time.Second), WithCaps(Caps{Global: 1}))
	_, err := s.EnqueueForHost("dead", "job", nil, "host-X")
	require.NoError(t, err)
	_, err = s.ClaimNextForHost("X", "host-X", "job")
	require.NoError(t, err)
	clk.Advance(6 * time.Second) // host-X dies
	_, err = s.Enqueue("live", "job", nil)
	require.NoError(t, err)
	_, err = s.ClaimNext("g", "job") // takes the freed slot
	require.NoError(t, err)
	_, err = s.Enqueue("req", "job", nil)
	require.NoError(t, err)

	_, err = s.ClaimSpecific("w", "req")
	var ce *CapacityError
	require.True(t, errors.As(err, &ce), "got %v", err)
	require.Equal(t, []string{"live"}, ce.Holders, "only runs actually holding a slot are named")
}

// Non-cap refusals and the generic drive keep their existing contract.
func TestCapacityReason_OtherRefusalsAndRunNextUnchanged(t *testing.T) {
	s := mkDispatchStore(t, WithCaps(Caps{PerType: map[string]int{"job": 1}}))
	var executed []string
	reg := recordingReg(t, &executed)

	ran, err := RunSpecific(context.Background(), s, reg, "w", "ghost")
	require.ErrorIs(t, err, ErrRunNotFound, "an absent run gets its own reason, not a capacity reason")
	require.NotErrorIs(t, err, ErrAtCapacity)
	require.False(t, ran)

	_, err = s.Enqueue("occupant", "job", nil)
	require.NoError(t, err)
	_, err = s.ClaimNext("occupant-w", "job")
	require.NoError(t, err)
	_, err = s.Enqueue("waiting", "job", nil)
	require.NoError(t, err)
	ran, err = RunNext(context.Background(), s, reg, "w")
	require.NoError(t, err, "RunNext keeps ran=false,nil when everything admissible is cap-blocked (Pool backoff contract)")
	require.False(t, ran)
}
