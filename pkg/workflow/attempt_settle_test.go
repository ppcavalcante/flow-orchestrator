package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4d-1b: the settlement of a queued durable run (S5 guard and order, S6 transaction). Obligations are forged
// directly in the ledger: no queued durable run is dispatched yet.

type aqState struct {
	state     string
	parked    bool
	receipt   Disposition
	owner     string
	active    int
	retryRevs int
}

func (f *aqFix) state() aqState {
	f.t.Helper()
	var s aqState
	var parked *int64
	require.NoError(f.t, f.b.db.QueryRowContext(context.Background(), `SELECT q.state, q.parked, q.retry_rev,
		(SELECT disposition FROM dispatch_receipts WHERE claim_seq = ?), COALESCE((SELECT owner_id FROM leases WHERE workflow_id = 'rq'), ''),
		COALESCE((SELECT active FROM attempt_runs WHERE workflow_id = 'rq'), -1)
		FROM work_queue q WHERE q.workflow_id = 'rq'`, int64(f.c.seq)).Scan(&s.state, &parked, &s.retryRevs, &s.receipt, &s.owner, &s.active)) //nolint:gosec // a claim sequence fits int64
	s.parked = parked != nil
	return s
}

func (f *aqFix) settle(o readyOutcome) (Disposition, error) {
	return f.a.settleReadyClaim("rq", f.c, readySettle{outcome: o, maxAttempts: 3}, true)
}

// owe forges a Deferred retry of node b, with its journal wait.
func (f *aqFix) owe() {
	f.t.Helper()
	f.unguard("trg_node_attempts_update_v1")
	require.NoError(f.t, rawExec(f.b, `UPDATE node_attempts SET state = 3, used = 1, decided_at = 100, delay = 1000000, next_eligible = 1000100
		WHERE workflow_id = 'rq' AND node_name = 'b'`))
	require.NoError(f.t, rawExec(f.b, `INSERT INTO nodes(workflow_id,node_name,status,output,has_output) VALUES ('rq','b','waiting','',0)`))
	require.NoError(f.t, rawExec(f.b, `INSERT INTO waits(workflow_id,node_name,fire_at) VALUES ('rq','b',1000100)`))
	o, err := f.obligations()
	require.NoError(f.t, err)
	require.Equal(f.t, 1, o.deferred)
}

func (f *aqFix) requireHeld(d Disposition, err error) {
	f.t.Helper()
	require.NoError(f.t, err)
	assert.Equal(f.t, DispositionLeftClaimed, d)
	s := f.state()
	assert.Equal(f.t, aqState{state: wqClaimed, parked: true, receipt: DispositionLeftClaimed, owner: "A", active: 1, retryRevs: s.retryRevs}, s)
}

func TestAttemptSettle_TerminalRetiresInTheSameTransaction(t *testing.T) {
	for o, want := range map[readyOutcome]Disposition{readySucceeded: DispositionDone, readyPoison: DispositionFailed,
		readyUnavailable: DispositionFailed} {
		f := newAQ(t)
		f.bind(nil)
		d, err := f.settle(o)
		require.NoError(t, err)
		assert.Equal(t, want, d)
		s := f.state()
		assert.Equal(t, 0, s.active, "the binding retires with its terminal settlement")
		assert.Equal(t, want, s.receipt)
		assert.Empty(t, s.owner)
	}
	t.Run("a cancellation", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		require.NoError(t, rawExec(f.b, `UPDATE work_queue SET cancel_requested = 1 WHERE workflow_id = 'rq'`))
		d, err := f.settle(readyCancelled)
		require.NoError(t, err)
		assert.Equal(t, DispositionCancelled, d)
		assert.Equal(t, 0, f.state().active)
	})
}

func TestAttemptSettle_AFailedSettlementRollsBackTogether(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	before := f.state()
	boom := errors.New("injected")
	f.a.settleFaultForTest = func(at string) error {
		if at == "commit" {
			return boom
		}
		return nil
	}
	_, err := f.settle(readySucceeded)
	require.ErrorIs(t, err, boom)
	assert.Equal(t, before, f.state(), "row, receipt, lease and retirement roll back together")
	f.a.settleFaultForTest = nil
	d, err := f.settle(readySucceeded)
	require.NoError(t, err)
	assert.Equal(t, DispositionDone, d)
}

func TestAttemptSettle_ObligationsHoldEveryOutcomeButAPark(t *testing.T) {
	for _, o := range []readyOutcome{readySucceeded, readyRetry, readyPoison, readyShutdown, readyFallback, readyUnavailable} {
		f := newAQ(t)
		f.bind(nil)
		f.owe()
		d, err := f.settle(o)
		f.requireHeld(d, err)
	}
	t.Run("a cancellation that still owes", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		f.owe()
		require.NoError(t, rawExec(f.b, `UPDATE work_queue SET cancel_requested = 1 WHERE workflow_id = 'rq'`))
		d, err := f.settle(readyCancelled)
		f.requireHeld(d, err)
	})
}

func TestAttemptSettle_AForwardParkKeepsItsWakes(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	f.owe()
	d, err := f.settle(readyParked)
	require.NoError(t, err)
	assert.Equal(t, DispositionParked, d)
	s := f.state()
	assert.Equal(t, 1, s.active)
	assert.Equal(t, DispositionParked, s.receipt)
	o, err := f.obligations()
	require.NoError(t, err)
	assert.Equal(t, 1, o.deferred, "the deferred retry is kept as the park's wake")
}

func TestAttemptSettle_OpenOrInconsistentLedgerHolds(t *testing.T) {
	t.Run("an open reservation", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		f.unguard("trg_node_attempts_update_v1")
		require.NoError(t, rawExec(f.b, `UPDATE node_attempts SET state = 2, used = 1, reserved = 1 WHERE workflow_id = 'rq' AND node_name = 'a'`))
		require.NoError(t, rawExec(f.b, `INSERT INTO nodes(workflow_id,node_name,status,output,has_output) VALUES ('rq','a','pending','',0)`))
		d, err := f.settle(readyParked)
		f.requireHeld(d, err)
	})
	t.Run("an inconsistent ledger", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		f.unguard("trg_node_attempts_update_v1")
		require.NoError(t, rawExec(f.b, `UPDATE node_attempts SET state = 2, used = 1, reserved = 0 WHERE workflow_id = 'rq' AND node_name = 'a'`))
		_, err := f.obligations()
		require.ErrorIs(t, err, ErrCorruptData)
		d, err := f.settle(readySucceeded)
		f.requireHeld(d, err)
	})
}

func TestAttemptSettle_CancellationBeatsAForwardPark(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	f.owe()
	require.NoError(t, rawExec(f.b, `UPDATE work_queue SET cancel_requested = 1 WHERE workflow_id = 'rq'`))
	before := f.state()
	_, err := f.settle(readyParked)
	require.ErrorIs(t, err, errSettleRedirectCancel)
	assert.Equal(t, before, f.state(), "a redirect writes nothing")
}

func TestAttemptSettle_NeverOnThePlainRunner(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	ctx := context.Background()
	tx, err := f.a.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck // test cleanup
	_, _, err = f.a.settleTx(ctx, tx, "rq", f.c, DispositionUnknown, 3, false, &readySettle{outcome: readySucceeded}, false)
	require.ErrorIs(t, err, errSettleNeedsFull, "a queued durable run settles only in a FULL transaction")
}
