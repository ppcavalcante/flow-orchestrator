//go:build unix

package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPreparedRetry_Retention(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	w, ref := retryFixture(t, s, preparedID, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil })
	w.Clock = NewFakeClock(c.wall.Now().Add(365 * 24 * time.Hour))
	st, e := w.ExecuteDrive(ctx, ref)
	require.NoError(t, e)
	require.Equal(t, DriveSucceeded, st.Outcome)
	require.Equal(t, c.wall.Now().UnixNano(), retryCountRows(t, s, "SELECT terminal_at FROM direct_drives"))
	require.EqualValues(t, 1, retryCountRows(t, s, "SELECT count(*) FROM family_terminals"))
	p, e := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, e)
	require.Zero(t, p.Retired)
	c.advance(25 * time.Hour)
	p, e = s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, e)
	require.Equal(t, 1, p.Retired)
	// A terminal replay must not rely on the post-writer fallback for a
	// concurrent prune. It must also succeed when no writer is available.
	other := directTestStore(t, s.path, withSQLiteDriverName(registerFaultDriver()))
	writer := &faultPlan{kind: "exec", sqlSubstr: "BEGIN IMMEDIATE", err: errFaultInjected}
	disarm := armFault(writer)
	again, e := other.PrepareDrive(ctx, preparedID)
	disarm()
	require.False(t, writer.fired)
	require.NoError(t, e)
	require.Equal(t, ref, again)
	for _, node := range []string{"", "a"} {
		page, e := other.AttemptEvents(ctx, preparedID, node, 0, 10)
		require.NoError(t, e)
		require.True(t, page.Truncated)
	}
	summary, e := other.AttemptSummary(ctx, preparedID, "a")
	require.NoError(t, e)
	require.Equal(t, AttemptStateSucceeded, summary.State)
}

func TestPreparedRetry_UpgradeOrders(t *testing.T) {
	ctx := t.Context()
	s, peer, _ := directPeers(t)
	w, ref := retryFixture(t, s, preparedID, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil })
	require.Zero(t, retryCountRows(t, s, "SELECT count(*) FROM engine_features WHERE name='direct_attempt.v1'"))
	_, e := peer.RequestCancel(ctx, ref, 1)
	require.NoError(t, e)
	st, e := w.ExecuteDrive(ctx, ref)
	require.ErrorIs(t, e, context.Canceled)
	require.True(t, st.Terminal && st.Drained)
	retryEvents(t, s)
	require.EqualValues(t, 1, retryCountRows(t, s, "SELECT count(*) FROM engine_features WHERE name='direct_attempt.v1'"))
	_, e = peer.db.Exec("UPDATE direct_drives SET attempt_gen=NULL")
	require.Error(t, e)
	_, e = peer.db.Exec("UPDATE attempt_runs SET removed_through=1")
	require.Error(t, e)
	require.NoError(t, peer.Close())
	require.NoError(t, s.Close())
	_, e = enableRetention(ctx, s.path, retentionPolicy{})
	require.NoError(t, e)
	upgraded := directTestStore(t, s.path)
	g, rr := retryFixture(t, upgraded, preparedID+"new", ddPolicy(1), func(context.Context, *WorkflowData) error { return nil })
	_, e = g.ExecuteDrive(ctx, rr)
	require.NoError(t, e)
}

func TestPreparedRetry_RetainedResolution(t *testing.T) {
	ctx := t.Context()
	s, c := sweepFixture(t)
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	w, ref := retryFixture(t, s, preparedID, ddPolicy(1), func(ctx context.Context, _ *WorkflowData) error { cancel(); return ctx.Err() })
	st, e := w.ExecuteDrive(run, ref)
	require.Error(t, e)
	require.True(t, st.Indeterminate, "%v", e)
	require.False(t, st.Terminal)
	page, e := s.AttemptEvents(ctx, preparedID, "a", 0, 10)
	require.NoError(t, e)
	require.Len(t, page.Events, 2)
	require.Equal(t, InterruptHost, page.Events[1].Reason)
	request := func() (ResolutionRecord, error) {
		return s.RequestDriveAttemptResolution(ctx, ref, "a", 1, ResolveFailed, "resolution")
	}
	_, e = request()
	require.NoError(t, e)
	st, e = w.ExecuteDrive(ctx, ref)
	require.Error(t, e)
	require.Equal(t, DriveFailed, st.Outcome, "%v", e)
	before, e := request()
	require.NoError(t, e)
	require.Equal(t, ResolutionApplied, before.State)
	c.advance(25 * time.Hour)
	p, e := s.pruneFamilies(ctx, c.opts(), nil)
	require.NoError(t, e)
	require.Equal(t, 1, p.Retired)
	after, e := request()
	require.NoError(t, e)
	require.Equal(t, before, after)
	replay, e := w.ExecuteDrive(ctx, ref)
	require.NoError(t, e)
	require.Equal(t, st, replay)
}
