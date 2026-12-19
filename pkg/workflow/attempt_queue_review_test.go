package workflow

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReviewR4d1a_RetryIsSticky(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	require.NoError(t, rawExec(f.b, "PRAGMA recursive_triggers = OFF"))
	err := rawExec(f.b, `INSERT OR REPLACE INTO ready_runs(workflow_id, capability, bound_at)
        SELECT workflow_id, capability, bound_at FROM ready_runs WHERE workflow_id='rq'`)
	require.Error(t, err)
	require.Equal(t, 1, f.count("SELECT retry FROM ready_runs WHERE workflow_id='rq'"))
}

func TestReviewR4d1a_VerifyTheWholeBinding(t *testing.T) {
	for name, sqlText := range map[string]string{
		"completed without an attempt": `INSERT INTO nodes (workflow_id,node_name,status,output,has_output) VALUES ('rq','a','completed','',0)`,
		"wait on Never":                `INSERT INTO waits(workflow_id,node_name,fire_at) VALUES ('rq','a',100)`,
		"digest lost":                  `DELETE FROM data_kv WHERE workflow_id='rq'`,
		"negative generation":          `UPDATE node_attempts SET gen=-1 WHERE workflow_id='rq'`,
		"timing left on Never":         `UPDATE node_attempts SET delay=1 WHERE workflow_id='rq'`,
		"lost retry bit":               `UPDATE ready_runs SET retry=0 WHERE workflow_id='rq'`,
		"missing node":                 `DELETE FROM node_attempts WHERE workflow_id='rq' AND node_name='a'`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newAQ(t)
			f.bind(nil)
			f.unguard("trg_node_attempts_update_v1", "trg_node_attempts_delete_v1", "trg_ready_runs_retry_v1")
			require.NoError(t, rawExec(f.b, sqlText))
			_, err := f.obligations()
			require.ErrorIs(t, err, ErrCorruptData)
			_, err = f.a.bindQueuedDurable("rq", f.c, readyCapQueue, "digest-1", aqNodes, nil)
			require.ErrorIs(t, err, ErrCorruptData)
		})
	}
}

func TestReviewR4d1a_DeferredShape(t *testing.T) {
	for name, extra := range map[string]string{
		"wait mismatch":         `UPDATE waits SET fire_at=1`,
		"invalid rebase":        `UPDATE node_attempts SET rebased_for=2 WHERE node_name='a'`,
		"inconsistent equation": `UPDATE node_attempts SET decided_at=101 WHERE node_name='a'`,
		"short delay":           `UPDATE node_attempts SET decided_at=1000099,delay=1 WHERE node_name='a'`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newAQ(t)
			f.bind(nil)
			f.unguard("trg_node_attempts_update_v1")
			require.NoError(t, rawExec(f.b, `UPDATE node_attempts SET state=3, used=1, decided_at=100, delay=1000000, next_eligible=1000100 WHERE node_name='a'`))
			require.NoError(t, rawExec(f.b, `INSERT INTO nodes(workflow_id,node_name,status,output,has_output) VALUES ('rq','a','waiting','',0)`))
			require.NoError(t, rawExec(f.b, `INSERT INTO waits(workflow_id,node_name,fire_at) VALUES ('rq','a',1000100)`))
			o, err := f.obligations()
			require.NoError(t, err)
			require.Equal(t, 1, o.deferred)
			require.NoError(t, rawExec(f.b, extra))
			_, err = f.obligations()
			require.ErrorIs(t, err, ErrCorruptData)
		})
	}
}

func TestReviewR4d1a_Bind(t *testing.T) {
	t.Run("retired with the original claim still open", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		f.a.mu.Lock()
		err := f.a.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error { return retireAttemptRunTx(ctx, tx, "rq") })
		f.a.mu.Unlock()
		require.NoError(t, err)
		_, err = f.a.bindQueuedDurable("rq", f.c, readyCapQueue, "digest-1", aqNodes, nil)
		require.ErrorIs(t, err, ErrAttemptRunBound)
	})
	t.Run("cancel before bind", func(t *testing.T) {
		f := newAQ(t)
		requested, err := f.b.CancelRunning("rq")
		require.NoError(t, err)
		require.True(t, requested)
		f.bind(aqSeed(map[string]any{"x": "queued"}))
		require.Equal(t, 1, f.count("SELECT count(*) FROM work_queue WHERE workflow_id='rq' AND cancel_requested IS NOT NULL"))
		require.Zero(t, f.count("SELECT count(*) FROM attempt_events"))
	})
	t.Run("rejected seed", func(t *testing.T) {
		f := newAQ(t)
		_, err := f.a.bindQueuedDurable("rq", f.c, readyCapQueue, "digest-1", aqNodes, aqSeed(map[string]any{"__engine__": "reserved"}))
		require.ErrorIs(t, err, ErrValidation)
		require.Zero(t, f.count("SELECT count(*) FROM ready_runs"))
	})
	t.Run("skipped seed insert", func(t *testing.T) {
		f := newAQ(t)
		require.NoError(t, rawExec(f.b, `CREATE TRIGGER skip_seed BEFORE INSERT ON data_kv WHEN NEW.key='x' BEGIN SELECT RAISE(IGNORE); END`))
		_, err := f.a.bindQueuedDurable("rq", f.c, readyCapQueue, "digest-1", aqNodes, aqSeed(map[string]any{"x": "queued"}))
		require.ErrorIs(t, err, ErrCorruptData)
		for _, q := range []string{"SELECT count(*) FROM ready_runs", "SELECT count(*) FROM workflows", "SELECT count(*) FROM attempt_runs", "SELECT count(*) FROM data_kv"} {
			require.Zero(t, f.count(q))
		}
	})
	t.Run("wrong capability", func(t *testing.T) {
		f := newAQ(t)
		_, err := f.a.bindQueuedDurable("rq", f.c, readyCapChild, "digest-1", aqNodes, nil)
		require.ErrorIs(t, err, ErrValidation)
	})
}

func TestReviewR4d1a_ResolutionWrite(t *testing.T) {
	for _, scenario := range []string{"cancel first", "resolve first", "halt first", "no plan", "late request"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			f := newAQ(t)
			qb := f.bind(nil)
			f.blocking()
			request := func() ResolutionRecord {
				r, err := f.b.RequestAttemptResolution(ctx, "rq", "a", 3, ResolveFailed, "key")
				require.NoError(t, err)
				return r
			}
			require.Equal(t, ResolutionPending, request().State)
			fence := claimedFence("rq", f.c.token, nil)
			fence.queue = &queueAuthority{claim: f.c, factsOf: func(*WorkflowData) (bool, bool) { return false, true }}
			data, err := f.a.Load("rq")
			require.NoError(t, err)
			data.SetNodeStatus("a", Failed)
			lw := &attemptWrite{auth: qb.auth, expectRev: journalRevOf(t, f.a, "rq"), requests: map[string]uint32{"a": 3},
				ops: []ledgerOp{{kind: opResolve, node: "a", at: 100, expect: attemptRow{state: AttemptStateIndeterminateBlocking, used: 3, maxAttempts: 3}}}}
			switch scenario {
			case "cancel first":
				_, err = f.b.CancelRunning("rq")
				require.NoError(t, err)
			case "halt first":
				require.NoError(t, rawExec(f.b, "UPDATE ready_runs SET halted=1 WHERE workflow_id='rq'"))
			case "no plan":
				lw.requests = nil
			case "late request":
				lw.requests = map[string]uint32{}
			}
			err = f.a.saveLedger(data, fence, lw)
			if scenario != "resolve first" {
				require.ErrorIs(t, err, errResolutionsChanged)
				require.Equal(t, ResolutionPending, request().State)
				require.Zero(t, f.count("SELECT count(*) FROM attempt_events"))
				require.Zero(t, fence.queue.lastRev.Load())
				return
			}
			require.NoError(t, err)
			require.Equal(t, lw.expectRev+1, fence.queue.lastRev.Load())
			require.Equal(t, 1, f.count("SELECT halted FROM ready_runs WHERE workflow_id='rq'"))
			requested, err := f.b.CancelRunning("rq")
			require.NoError(t, err)
			require.True(t, requested)
			require.Equal(t, ResolutionApplied, request().State)
			o, err := f.obligations()
			require.NoError(t, err)
			require.False(t, o.any())
		})
	}
}

func TestReviewR4d1a_QueuedFence(t *testing.T) {
	for _, scenario := range []string{"missing facts", "lost discriminator", "retire outside settlement", "stale receipt", "confirmed delta"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAQ(t)
			qb := f.bind(nil)
			fence := claimedFence("rq", f.c.token, nil)
			fence.queue = &queueAuthority{claim: f.c, factsOf: func(*WorkflowData) (bool, bool) { return true, false }}
			data, err := f.a.Load("rq")
			require.NoError(t, err)
			lw := &attemptWrite{auth: qb.auth, expectRev: journalRevOf(t, f.a, "rq")}
			wantErr := ErrValidation
			switch scenario {
			case "missing facts":
				fence.queue.factsOf = nil
			case "lost discriminator":
				f.unguard("trg_ready_runs_retry_v1")
				require.NoError(t, rawExec(f.b, "UPDATE ready_runs SET retry=0 WHERE workflow_id='rq'"))
				wantErr = ErrCorruptData
			case "retire outside settlement":
				lw.retire = true
			case "stale receipt":
				fence.queue.claim.seq++
				wantErr = ErrFencedOut
			case "confirmed delta":
				wantErr = nil
			}
			pre := snapshotQueue(t, f.b, "rq")
			err = f.a.saveDeltaLedger(ChangeSet{}, data, fence, lw)
			if wantErr != nil {
				require.ErrorIs(t, err, wantErr)
				require.Equal(t, pre, snapshotQueue(t, f.b, "rq"))
				require.Zero(t, fence.queue.lastRev.Load())
				return
			}
			require.NoError(t, err)
			require.Equal(t, lw.expectRev+1, fence.queue.lastRev.Load())
			require.Equal(t, 1, f.count("SELECT compensable FROM ready_runs WHERE workflow_id='rq'"))
			require.Equal(t, pre.LeaseReadyRev+1, snapshotQueue(t, f.b, "rq").LeaseReadyRev)
		})
	}
}
