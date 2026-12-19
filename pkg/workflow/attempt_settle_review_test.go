package workflow

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReviewR4d1b_CorruptHoldNeedsFull(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	f.unguard("trg_node_attempts_delete_v1")
	require.NoError(t, rawExec(f.b, "DELETE FROM node_attempts WHERE workflow_id='rq' AND node_name='a'"))
	// Model a missed pre-read. Even the hold for a corrupt ledger needs FULL.
	ctx := context.Background()
	tx, err := f.a.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, _, err = f.a.settleTx(ctx, tx, "rq", f.c, DispositionUnknown, 3, false, &readySettle{outcome: readyUnavailable}, false)
	require.NoError(t, tx.Rollback())
	require.ErrorIs(t, err, errSettleNeedsFull)
	before := snapshotQueue(t, f.b, "rq")
	f.clk.Advance(time.Second)
	got, err := f.settle(readyUnavailable)
	f.requireHeld(got, err)
	after := snapshotQueue(t, f.b, "rq")
	require.Equal(t, before.Attempts, after.Attempts)
	require.Equal(t, before.LeaseExpiry+int64(time.Second), after.LeaseExpiry)
}

func TestReviewR4d1b_RetiredWhileClaimed(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	// The impossible half of a terminal settlement is an inconsistent ledger under an exact open claim.
	f.a.mu.Lock()
	err := f.a.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error { return retireAttemptRunTx(ctx, tx, "rq") })
	f.a.mu.Unlock()
	require.NoError(t, err)
	before := snapshotQueue(t, f.b, "rq")
	f.clk.Advance(time.Second)
	got, err := f.settle(readyRetry)
	require.NoError(t, err)
	require.Equal(t, DispositionLeftClaimed, got)
	after := snapshotQueue(t, f.b, "rq")
	require.Equal(t, wqClaimed, after.State)
	require.Equal(t, before.Attempts, after.Attempts)
	require.Equal(t, before.LeaseExpiry+int64(time.Second), after.LeaseExpiry)
	require.True(t, f.state().parked)
}

// A transaction sees its own triggers. A new Open between the first decision
// and retirement must abort even when there is no proof to recheck.
func TestReviewR4d1b_IndependentReread(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	before := snapshotQueue(t, f.b, "rq")
	require.NoError(t, rawExec(f.b, `CREATE TRIGGER owe AFTER UPDATE OF state ON work_queue BEGIN
        UPDATE workflows SET attempt_rev=attempt_rev+1 WHERE id='rq';
        UPDATE node_attempts SET state=2,used=1,reserved=1,gen=gen+1 WHERE workflow_id='rq' AND node_name='a';
        INSERT INTO nodes(workflow_id,node_name,status,output,has_output) VALUES ('rq','a','pending','',0);
        UPDATE attempt_runs SET committed_rev=committed_rev+1 WHERE workflow_id='rq';
    END`))
	got, err := f.settle(readySucceeded)
	require.ErrorIs(t, err, ErrCorruptData)
	require.Equal(t, DispositionUnknown, got)
	require.Equal(t, before, snapshotQueue(t, f.b, "rq"))
	require.Equal(t, 1, f.state().active)
	o, err := f.obligations()
	require.NoError(t, err)
	require.False(t, o.any())
}

// Exercise the proof boundary independently of the obligation reread.
func TestReviewR4d1b_RetirementBoundary(t *testing.T) {
	for name, effect := range map[string]string{
		"new revision": `UPDATE workflows SET attempt_rev=attempt_rev+1 WHERE id='rq';
        INSERT INTO data_kv(workflow_id,key,kind,s_val) SELECT workflow_id,'changed',kind,s_val FROM data_kv WHERE workflow_id='rq' LIMIT 1;
        UPDATE attempt_runs SET committed_rev=committed_rev+1 WHERE workflow_id='rq';`,
		"wrong receipt":   `UPDATE dispatch_receipts SET disposition=259 WHERE workflow_id='rq';`,
		"skip retirement": `SELECT RAISE(IGNORE);`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newAQ(t)
			qb := f.bind(nil)
			data, err := f.a.Load("rq")
			require.NoError(t, err)
			data.SetRollingBack(true)
			data.SetTriggerCause(TriggerFailure)
			fence := claimedFence("rq", f.c.token, nil)
			fence.queue = &queueAuthority{claim: f.c, factsOf: func(*WorkflowData) (bool, bool) { return true, true }}
			lw := &attemptWrite{auth: qb.auth, expectRev: journalRevOf(t, f.a, "rq")}
			require.NoError(t, f.a.saveLedger(data, fence, lw))
			proof := &rollbackProof{claim: f.c, trigger: TriggerFailure, journalRev: fence.queue.lastRev.Load()}
			rs := readySettle{outcome: readyRolledBack, proof: proof}
			before := snapshotQueue(t, f.b, "rq")
			state := f.state()
			on := "AFTER UPDATE OF state ON work_queue"
			if name == "skip retirement" {
				on = "BEFORE UPDATE OF active ON attempt_runs"
			}
			require.NoError(t, rawExec(f.b, "CREATE TRIGGER drift "+on+" BEGIN "+effect+" END"))
			got, err := f.a.settleReadyClaim("rq", f.c, rs, true)
			require.ErrorIs(t, err, ErrCorruptData)
			require.Equal(t, DispositionUnknown, got)
			require.Equal(t, before, snapshotQueue(t, f.b, "rq"))
			require.Equal(t, state, f.state())
			require.Equal(t, f.c, f.a.handleClaim("rq"))
			require.NoError(t, rawExec(f.b, "DROP TRIGGER drift"))
			proof.journalRev--
			_, err = f.a.settleReadyClaim("rq", f.c, rs, true)
			require.ErrorIs(t, err, ErrCorruptData)
			require.Equal(t, before, snapshotQueue(t, f.b, "rq"))
			proof.journalRev++
			got, err = f.a.settleReadyClaim("rq", f.c, rs, true)
			require.NoError(t, err)
			require.Equal(t, DispositionFailed, got)
			require.Equal(t, proof.journalRev+1, journalRevOf(t, f.b, "rq"))
			require.Zero(t, f.state().active)
		})
	}
}

func TestReviewR4d1b_CommitKnowledge(t *testing.T) {
	for _, stage := range []string{"restore", "ack"} {
		t.Run(stage, func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1000, 0))
			h := openSharedLeaseStores(t, 2, clk, WithSQLiteDurability(SQLiteBatched(3)))
			_, err := h[0].Enqueue("rq", "job", nil)
			require.NoError(t, err)
			_, err = h[0].ClaimSpecific("A", "rq")
			require.NoError(t, err)
			f := &aqFix{t: t, a: h[0], b: h[1], clk: clk, c: h[0].handleClaim("rq")}
			f.bind(nil)
			lost := errors.New("lost ack")
			restores := 0
			fullTxRestoreHook = func(context.Context, *sql.Conn) error { restores++; return errors.New("restore refused") }
			defer func() { fullTxRestoreHook = nil }()
			f.a.settleFaultForTest = func(at string) error {
				if stage == "ack" && at == "ack" {
					return lost
				}
				return nil
			}
			got, err := f.settle(readySucceeded)
			require.Equal(t, 1, restores)
			if stage == "restore" {
				require.NoError(t, err)
				require.Equal(t, DispositionDone, got)
			} else {
				require.ErrorIs(t, err, lost)
				require.Equal(t, DispositionUnknown, got)
			}
			require.Equal(t, claimRef{}, f.a.handleClaim("rq"))
			require.Zero(t, f.state().active)
			receipt, err := f.b.DispatchOutcome(context.Background(), "rq", f.c.seq)
			require.NoError(t, err)
			require.Equal(t, DispositionDone, receipt.Disposition)
		})
	}
}

func TestReviewR4d1b_CorruptProbe(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	// 264 narrows to Superseded if the stored disposition is truncated to uint8.
	require.NoError(t, rawExec(f.b, `UPDATE leases SET fencing_token=fencing_token+1,lease_rev=lease_rev+1,ready_rev=ready_rev+1 WHERE workflow_id='rq'`))
	require.NoError(t, rawExec(f.b, `UPDATE dispatch_receipts SET disposition=264 WHERE workflow_id='rq'`))
	before := snapshotQueue(t, f.b, "rq")
	got, err := f.a.settleReadyClaim("rq", f.c, readySettle{probe: true}, true)
	require.ErrorIs(t, err, ErrCorruptData)
	require.Equal(t, DispositionUnknown, got)
	require.Equal(t, before, snapshotQueue(t, f.b, "rq"))
	_, err = f.b.DispatchOutcome(context.Background(), "rq", f.c.seq)
	require.ErrorIs(t, err, ErrCorruptData)
}
