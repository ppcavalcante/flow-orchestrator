//go:build unix

package workflow

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRetentionGuard_AttemptHistory(t *testing.T) {
	ctx := t.Context()
	s, _ := retainedTestStore(t)
	// Simulate the first entry and then its crash before reconciliation.
	p, err := s.pinFamily(ctx, "rw", 0)
	require.NoError(t, err)
	require.NoError(t, p.finish(ctx, func() {}))
	var calls atomic.Int32
	w := rsCombo(t, s, &calls)
	var ee *ExecutionError
	require.ErrorAs(t, w.Execute(ctx), &ee)
	require.True(t, drRetired(t, s))
	require.Positive(t, retainedSequence(t, s, "rw"))
	applied := rsRequest(t, s, "a1", "k-a1")
	superseded := rsRequest(t, s, "a3", "k-a3")
	require.Equal(t, ResolutionApplied, applied.State)
	require.Equal(t, ResolutionSuperseded, superseded.State)
	before := map[string]AttemptSummary{}
	for _, node := range []string{"a0", "a1", "a2", "a3", "a4", "d"} {
		before[node] = ddSummary(t, s, node)
		require.Positive(t, before[node].LastSequence)
	}
	require.Equal(t, AttemptStateIndeterminateRetained, before["a0"].State)
	require.Equal(t, AttemptStateResolvedFailed, before["a1"].State)
	require.Equal(t, AttemptStateClosed, before["d"].State)
	events := rsEvents(t, s, "")
	last := events[len(events)-1].Sequence
	require.Greater(t, last, before["a1"].LastSequence)
	// Remove a later event first. Per-run and per-node cursors must
	// never retreat when lower sequences disappear in another batch.
	_, err = s.db.Exec("DELETE FROM attempt_events WHERE workflow_id='rw' AND seq=?", last)
	require.NoError(t, err)
	first, err := s.AttemptEvents(ctx, "rw", "a1", 0, 10)
	require.NoError(t, err)
	require.False(t, first.Truncated)
	require.Len(t, first.Events, 3)
	fakeRetire(t, s, "rw")
	b := directTestStore(t, s.path)
	check := func(node string, through uint64) {
		t.Helper()
		for _, after := range []uint64{0, through - 1, through, last + 1} {
			page, e := b.AttemptEvents(ctx, "rw", node, after, 5)
			require.NoError(t, e)
			require.Equal(t, after < through, page.Truncated, "%s after %d", node, after)
			require.Empty(t, page.Events)
		}
	}
	check("", last)
	for node, summary := range before {
		summary.RemovedThrough = summary.LastSequence
		require.Equal(t, summary, ddSummary(t, b, node))
		check(node, summary.LastSequence)
	}
	require.Equal(t, applied, rsRequest(t, b, "a1", "k-a1"))
	require.Equal(t, superseded, rsRequest(t, b, "a3", "k-a3"))
	_, err = b.RequestAttemptResolution(ctx, "rw", "a1", 1, ResolveFailed, "changed")
	require.ErrorIs(t, err, ErrConflict)
	_, err = b.RequestAttemptResolution(ctx, "rw", "a0", 1, ResolveFailed, "new")
	require.ErrorIs(t, err, errRetiredID)
	require.ErrorIs(t, s.DeliverSignal("rw", Signal{ID: "late", Name: "sig"}), ErrAttemptRunBound)
	require.ErrorIs(t, w.Execute(ctx), errRetiredID)
	_, err = w.RepairDeferred(ctx)
	require.ErrorIs(t, err, errRetiredID)
	_, err = w.Tick(ctx, time.Now())
	require.ErrorIs(t, err, errRetiredID)
	require.Zero(t, calls.Load())
	// No second Interrupted, Abandoned or close after losing detail.
	check("", last)
	require.Equal(t, last, ddSummary(t, b, "a2").LastSequence)
}

func TestRetentionGuard_AdmissionHistory(t *testing.T) {
	ctx := t.Context()
	s, _ := retainedTestStore(t, WithMultiProcess())
	peer := directTestStore(t, s.path, WithMultiProcess())
	create := Admission{RequestID: "create", WorkflowID: "winner", Type: "job", BusinessKey: "key"}
	join := Admission{RequestID: "join", WorkflowID: "unused", Type: "job", BusinessKey: "key"}
	for _, a := range []Admission{create, join} {
		r, e := s.EnqueueOrJoin(ctx, a)
		require.NoError(t, e)
		require.Equal(t, a.RequestID == "create", r.Created)
		require.Equal(t, "winner", r.WorkflowID)
	}
	item, err := s.ClaimNext("host")
	require.NoError(t, err)
	claim := s.handleClaim("winner")
	done, err := s.MarkDone("winner")
	require.NoError(t, err)
	require.True(t, done)
	require.Positive(t, retainedSequence(t, s, "winner"))
	fakeRetire(t, peer, "winner")
	replacement := Admission{RequestID: "replace", WorkflowID: "live", Type: "job", BusinessKey: "key"}
	live, err := s.EnqueueOrJoin(ctx, replacement)
	require.NoError(t, err)
	require.True(t, live.Created)
	for _, a := range []Admission{create, join} {
		r, e := s.EnqueueOrJoin(ctx, a)
		require.NoError(t, e)
		require.True(t, r.Replayed)
		require.Equal(t, "winner", r.WorkflowID)
		require.Equal(t, a.RequestID == "create", r.Created)
	}
	changed := create
	changed.Input = []byte("changed")
	_, err = s.EnqueueOrJoin(ctx, changed)
	require.ErrorIs(t, err, ErrAdmissionRequestConflict)
	stale := create
	stale.RequestID = "stale"
	_, err = s.EnqueueOrJoin(ctx, stale)
	require.ErrorIs(t, err, errRetiredID, "joining an active winner still checks the proposal")
	_, err = s.settleClaim("winner", claim, DispositionFailed, 3, true)
	require.ErrorIs(t, err, ErrFencedOut)
	got, err := peer.DispatchOutcome(ctx, "winner", item.claimSeq)
	require.NoError(t, err)
	require.Equal(t, DispositionDone, got.Disposition)
	require.False(t, got.Executed)
	history, err := s.DispatchHistory(ctx, "host", 0, 10)
	require.NoError(t, err)
	require.Equal(t, []DispatchResult{got}, history)
	// REPLACE on a different ID but the same key can bypass DELETE triggers.
	_, err = peer.db.Exec(`INSERT OR REPLACE INTO dispatch_receipts
 (claim_seq,workflow_id,type,owner_id,token,claimed_at) VALUES(?,'other','job','p',3,1)`, item.claimSeq)
	require.ErrorContains(t, err, "duplicate dispatch claim")
	_, err = peer.db.Exec(`INSERT OR REPLACE INTO admission_receipts
 (request_id,fingerprint,workflow_id,created,committed_at,proposed_id) VALUES('join',x'ff','live',0,1,'other')`)
	require.ErrorContains(t, err, "duplicate admission request")
}

func TestRetentionGuard_ScheduleHistory(t *testing.T) {
	ctx := t.Context()
	clk := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s, _ := retainedTestStore(t, WithMultiProcess(), withSQLiteClock(clk))
	_, err := s.CreateSchedule(mustSpec(t)(NewOneshotSchedule("once", "job", clk.Now())))
	require.NoError(t, err)
	ok, err := s.fireDueLocked(ctx, "once", "p")
	require.NoError(t, err)
	require.True(t, ok)
	before := decisions(t, s, "once")
	require.Len(t, before, 1)
	id := before[0].WorkflowID
	ok, err = s.CancelPending(id)
	require.NoError(t, err)
	require.True(t, ok)
	fakeRetire(t, s, id)
	for _, seq := range []int{1, 2} {
		_, err = s.db.Exec(`INSERT OR REPLACE INTO schedule_decisions
 SELECT schedule_id,?,generation,slot,reason,consumes,'other',observed_at,next FROM schedule_decisions WHERE schedule_id='once'`, seq)
		require.ErrorContains(t, err, "duplicate schedule decision")
	}
	require.Equal(t, before, decisions(t, s, "once"))
	// A historical collision remains a duplicate after its live rows vanish.
	id = scheduledRunID("collision", clk.Now().UnixNano())
	require.NoError(t, retentionWorkflow(t, s, id).Execute(ctx))
	fakeRetire(t, s, id)
	_, err = s.CreateSchedule(mustSpec(t)(NewOneshotSchedule("collision", "job", clk.Now())))
	require.NoError(t, err)
	ok, err = s.fireDueLocked(ctx, "collision", "p")
	require.False(t, ok)
	require.ErrorIs(t, err, ErrSchedule)
	require.Equal(t, []SlotReason{SlotDuplicate}, reasons(decisions(t, s, "collision")))
}

func TestRetentionGuard_PreparedHistory(t *testing.T) {
	ctx := t.Context()
	a, _ := retainedTestStore(t)
	b := directTestStore(t, a.path)
	ref, err := a.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	g := readyBuilder().WithWorkflowID(preparedID)
	g.AddNode("n").WithAction(readyNoop())
	w := readyWF(t, g, a)
	r := directPass(t, w, ref)
	require.NoError(t, r.runPass())
	delayed := *r.directOpening
	status, err := r.finishPass(nil)
	require.NoError(t, err)
	require.True(t, status.Terminal)
	require.Positive(t, retainedSequence(t, b, preparedID))
	fakeRetire(t, b, preparedID)
	require.ErrorIs(t, delayed.confirm(ctx, errDirectCommit), ErrFencedOut)
	got, err := a.driveStatus(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, status, got)
	var nonce []byte
	require.NoError(t, a.db.QueryRow("SELECT nonce FROM direct_pin_receipts WHERE workflow_id=? AND epoch=?", preparedID, status.Epoch).Scan(&nonce))
	require.Equal(t, delayed.nonce[:], nonce)
	got, err = w.executeDrive(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, status, got)
	again, err := a.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	require.Equal(t, ref, again)
	got, err = b.requestCancel(ctx, ref, 1)
	require.NoError(t, err)
	require.Equal(t, status, got)
}

func TestRetentionGuard_DelayedGrant(t *testing.T) {
	ctx := t.Context()
	s, _ := retainedTestStore(t)
	b := directTestStore(t, s.path)
	ref, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	o, err := directPinWorkflow(t, s, preparedID, false).openDirectDrive(ctx, ref)
	require.NoError(t, err)
	defer o.unlock()
	require.NoError(t, o.confirm(ctx, errDirectCommit))
	// Deliberately keep ALL pin facts matching, unlike a legal retirement,
	// to isolate the marker predicate on the ambiguous-grant reread.
	_, err = b.db.Exec("INSERT INTO retired_ids SELECT id,generation,0 FROM family_members WHERE id=?", preparedID)
	require.NoError(t, err)
	require.ErrorIs(t, o.confirm(ctx, errDirectCommit), ErrFencedOut)
	_, err = o.observeGrant(ctx, s.db, nil)
	require.ErrorIs(t, err, ErrFencedOut)
	require.ErrorIs(t, s.writeDirect(ctx, o.auth, directWrite{op: directFull, data: o.data}), ErrFencedOut)
}

func TestRetentionGuard_AfterExpiry(t *testing.T) {
	ctx := t.Context()
	a, _ := retainedTestStore(t, WithMultiProcess())
	b := directTestStore(t, a.path, WithMultiProcess())
	proposal := Admission{RequestID: "request", WorkflowID: "past", Type: "job", BusinessKey: "key"}
	_, err := a.EnqueueOrJoin(ctx, proposal)
	require.NoError(t, err)
	item, err := a.ClaimNext("host")
	require.NoError(t, err)
	stale := a.handleClaim("past")
	// Complete elsewhere, leaving both token and claim sequence cached at A.
	b.setToken("past", stale.token)
	b.claimSeqs["past"] = item.claimSeq
	ok, err := b.MarkDone("past")
	require.NoError(t, err)
	require.True(t, ok)
	fakeRetire(t, b, "past")
	tx, err := b.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck // also on fatal assertion
	restore := suspendRetentionGuards(t, tx, "trg_retired_dispatch_receipts_workflow_id_DELETE", "trg_retired_admission_receipts_workflow_id_DELETE")
	require.NoError(t, execOneRow(ctx, tx, "expired dispatch", "DELETE FROM dispatch_receipts WHERE workflow_id='past'"))
	require.NoError(t, execOneRow(ctx, tx, "expired admission", "DELETE FROM admission_receipts WHERE workflow_id='past'"))
	restore()
	// No remaining live rows, manifests or receipts can mask a missing
	// permanent marker when the old caller makes a new request.
	require.NoError(t, execOneRow(ctx, tx, "expired manifest", "DELETE FROM family_manifest WHERE root='past'"))
	require.NoError(t, execOneRow(ctx, tx, "expired member", "DELETE FROM family_members WHERE root='past'"))
	require.NoError(t, execOneRow(ctx, tx, "expired family", "DELETE FROM retention_families WHERE root='past'"))
	require.NoError(t, tx.Commit())
	require.Equal(t, stale.token, a.tokenState["past"])
	require.Equal(t, item.claimSeq, a.claimSeqs["past"])
	require.Empty(t, a.handleClaim("past"))
	require.NotContains(t, a.tokenState, "past")
	require.NotContains(t, a.claimSeqs, "past")
	_, err = a.DispatchOutcome(ctx, "past", item.claimSeq)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = a.settleClaim("past", stale, DispositionFailed, 3, true)
	require.ErrorIs(t, err, ErrFencedOut)
	_, err = a.EnqueueOrJoin(ctx, proposal)
	require.ErrorIs(t, err, errRetiredID)
	require.ErrorIs(t, a.DeliverSignal("past", Signal{ID: "late", Name: "sig"}), errRetiredID)
	proposal.WorkflowID = "next"
	got, err := a.EnqueueOrJoin(ctx, proposal)
	require.NoError(t, err)
	require.True(t, got.Created)
	fresh, err := a.ClaimNext("host")
	require.NoError(t, err)
	require.Greater(t, fresh.claimSeq, item.claimSeq)
	require.Greater(t, fresh.Token, stale.token)
}
