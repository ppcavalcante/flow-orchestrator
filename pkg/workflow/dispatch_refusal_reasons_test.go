package workflow

// Typed refusal reasons for the specific-run drives, a cap-blocked marker on StuckWork, and the undo-record
// helper (codex-dojo asks, 2026-09-24).

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func refusalOf(t *testing.T, err error) *RunRefusedError {
	t.Helper()
	var re *RunRefusedError
	require.True(t, errors.As(err, &re), "want *RunRefusedError, got %v", err)
	return re
}

func TestRefusalReasons_SpecificRun(t *testing.T) {
	t.Run("not_found", func(t *testing.T) {
		s := mkDispatchStore(t)
		var ex []string
		ran, err := RunSpecific(context.Background(), s, recordingReg(t, &ex), "w", "ghost")
		require.False(t, ran)
		require.ErrorIs(t, err, ErrRunNotFound)
		require.ErrorIs(t, err, ErrNotFound, "a missing run is also the store's ErrNotFound")
		require.Equal(t, "ghost", refusalOf(t, err).WorkflowID)
	})
	t.Run("terminal", func(t *testing.T) {
		s := mkDispatchStore(t)
		var ex []string
		_, err := s.Enqueue("t", "job", nil)
		require.NoError(t, err)
		_, err = s.ClaimSpecific("w", "t")
		require.NoError(t, err)
		_, err = s.MarkDone("t")
		require.NoError(t, err)
		_, err = RunSpecific(context.Background(), s, recordingReg(t, &ex), "w", "t")
		require.ErrorIs(t, err, ErrRunTerminal)
		require.Equal(t, wqDone, refusalOf(t, err).State)
		require.Empty(t, ex)
	})
	t.Run("generic_request_on_host_bound_row", func(t *testing.T) {
		s := mkDispatchStore(t)
		var ex []string
		_, err := s.EnqueueForHost("hb", "job", nil, "host-A")
		require.NoError(t, err)
		_, err = RunSpecific(context.Background(), s, recordingReg(t, &ex), "w", "hb")
		require.ErrorIs(t, err, ErrRunBoundElsewhere)
		require.Equal(t, "host-A", refusalOf(t, err).OwnerHost)
		require.Equal(t, wqPending, wqState(t, s, "hb"))
	})
	t.Run("host_request_on_generic_or_other_host_row", func(t *testing.T) {
		s := mkDispatchStore(t)
		var ex []string
		reg := recordingReg(t, &ex)
		_, err := s.Enqueue("gen", "job", nil)
		require.NoError(t, err)
		_, err = RunSpecificForHost(context.Background(), s, reg, "w", "host-B", "gen")
		require.ErrorIs(t, err, ErrRunBoundElsewhere)
		require.Equal(t, "", refusalOf(t, err).OwnerHost, "a generic row reports no owner host")
		_, err = s.EnqueueForHost("a", "job", nil, "host-A")
		require.NoError(t, err)
		_, err = RunSpecificForHost(context.Background(), s, reg, "w", "host-B", "a")
		require.ErrorIs(t, err, ErrRunBoundElsewhere)
		require.Equal(t, "host-A", refusalOf(t, err).OwnerHost)
	})
	t.Run("claimed_by_live_owner", func(t *testing.T) {
		s := mkDispatchStore(t)
		var ex []string
		_, err := s.Enqueue("c", "job", nil)
		require.NoError(t, err)
		_, err = s.ClaimSpecific("w1", "c")
		require.NoError(t, err)
		_, err = RunSpecific(context.Background(), s, recordingReg(t, &ex), "w2", "c")
		require.ErrorIs(t, err, ErrRunClaimed)
		re := refusalOf(t, err)
		require.Equal(t, "w1", re.Owner, "the refusal names the live owner")
		require.Equal(t, wqClaimed, re.State)
	})
	t.Run("type_not_registered", func(t *testing.T) {
		s := mkDispatchStore(t)
		var ex []string
		_, err := s.Enqueue("u", "other-type", nil)
		require.NoError(t, err)
		_, err = RunSpecific(context.Background(), s, recordingReg(t, &ex), "w", "u")
		require.ErrorIs(t, err, ErrRunTypeNotRegistered)
		require.Equal(t, "other-type", refusalOf(t, err).Type)
		require.Equal(t, wqPending, wqState(t, s, "u"), "an unregistered-type run is left pending, never claimed")
	})
	t.Run("run_next_unchanged", func(t *testing.T) {
		s := mkDispatchStore(t)
		var ex []string
		ran, err := RunNext(context.Background(), s, recordingReg(t, &ex), "w")
		require.NoError(t, err, "RunNext keeps ran=false,nil for an empty queue")
		require.False(t, ran)
	})
}

// StuckWork marks a stuck pending row whose cap is currently full, without adding rows or changing reasons.
func TestStuckWork_CapBlockedMarker(t *testing.T) {
	clk := NewFakeClock(time.Unix(1000, 0))
	s := mkDispatchStore(t, withSQLiteClock(clk), WithCaps(Caps{PerType: map[string]int{"job": 1}}))
	_, err := s.Enqueue("occupant", "job", nil)
	require.NoError(t, err)
	_, err = s.ClaimNext("o", "job")
	require.NoError(t, err)
	_, err = s.Enqueue("blocked", "job", nil)
	require.NoError(t, err)
	_, err = s.Enqueue("free", "other", nil)
	require.NoError(t, err)

	items, err := s.StuckWork(time.Now().Add(time.Hour).UnixNano(), nil) // everything counts as "old"
	require.NoError(t, err)
	got := map[string]StuckItem{}
	for _, it := range items {
		got[it.WorkflowID] = it
	}
	require.Equal(t, StuckTooOldPending, got["blocked"].Reason, "the reason is unchanged (additive marker only)")
	require.True(t, got["blocked"].CapBlocked, "the cap is what holds it back")
	require.False(t, got["free"].CapBlocked, "an uncapped type is not cap-blocked")
}

// The undo-record helper: bytes recorded by the forward action survive a real store reload byte-for-byte and are
// read back by that node's compensation during a saga rollback.
func TestUndoRecord_ForwardRecordsCompensationReads(t *testing.T) {
	undo := []byte{0x00, 0xff, '{', '"', 'x', '"', ':', '1', '}', 0x80} // arbitrary, non-UTF-8 bytes
	require.Equal(t, "undo:write", UndoKey("write"))

	var seen []byte
	b := NewWorkflowBuilder().WithWorkflowID("u1")
	b.AddStartNode("write").
		WithAction(ActionFunc(func(_ context.Context, d *WorkflowData) error { RecordUndo(d, "write", undo); return nil })).
		WithCompensationFunc(func(_ context.Context, d *WorkflowData) error {
			got, ok, err := UndoRecord(d, "write")
			if err != nil || !ok {
				return fmt.Errorf("undo record missing: ok=%v err=%v", ok, err)
			}
			seen = got
			return nil
		})
	b.AddNode("boom").DependsOn("write").WithAction(ActionFunc(func(context.Context, *WorkflowData) error {
		return errors.New("fail to trigger rollback")
	}))
	dag, err := b.Build()
	require.NoError(t, err)
	s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "u.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // cleanup
	w := newWorkflowForTest(s)
	w.WorkflowID = "u1"
	w.dag = dag
	require.Error(t, w.Execute(context.Background()))
	require.Equal(t, undo, seen, "the compensation read back the exact bytes the forward action recorded")

	loaded, err := s.Load("u1")
	require.NoError(t, err)
	got, ok, err := UndoRecord(loaded, "write")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, undo, got, "the undo record survives a real store reload byte-for-byte")
	_, ok, err = UndoRecord(loaded, "boom")
	require.NoError(t, err)
	require.False(t, ok, "a node that recorded nothing has no undo record")
}
