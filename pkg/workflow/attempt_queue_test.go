package workflow

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4d-1a: storage of queued durable runs — the bind with its seed, the manifest, the retry extension's guards,
// the consumer gate, the obligations a settlement reads and the request guards. No queued durable run is dispatched.

var aqNodes = []attemptNodePolicy{{node: "a", policyVersion: "p1", maxAttempts: 3}, {node: "b", policyVersion: "p1", maxAttempts: 2}}

type aqFix struct {
	t    *testing.T
	clk  *FakeClock
	a, b *SQLiteStore
	c    claimRef
}

// newAQ enqueues and claims "rq" (not yet bound) on handle a; b is a second handle on the same database.
func newAQ(t *testing.T) *aqFix {
	t.Helper()
	clk := NewFakeClock(time.Unix(1000, 0))
	h := openSharedLeaseStores(t, 2, clk)
	_, err := h[0].Enqueue("rq", "job", nil)
	require.NoError(t, err)
	_, err = h[0].ClaimSpecific("A", "rq")
	require.NoError(t, err)
	c := h[0].handleClaim("rq")
	require.NotZero(t, c.seq)
	return &aqFix{t: t, clk: clk, a: h[0], b: h[1], c: c}
}

func aqSeed(kv map[string]any) *WorkflowData {
	d := NewWorkflowData("rq")
	for k, v := range kv {
		d.Set(k, v)
	}
	return d
}

func (f *aqFix) bind(seed *WorkflowData) queuedBinding {
	f.t.Helper()
	qb, err := f.a.bindQueuedDurable("rq", f.c, readyCapQueue, "digest-1", aqNodes, seed)
	require.NoError(f.t, err)
	return qb
}

func (f *aqFix) count(q string, args ...any) int {
	f.t.Helper()
	var n int
	require.NoError(f.t, f.b.db.QueryRow(q, args...).Scan(&n))
	return n
}

// obligations reads rq's obligations in a transaction of handle b.
func (f *aqFix) obligations() (attemptObligations, error) {
	f.t.Helper()
	tx, err := f.b.db.BeginTx(context.Background(), nil)
	require.NoError(f.t, err)
	defer tx.Rollback() //nolint:errcheck // read-only
	return readAttemptObligationsTx(context.Background(), tx, "rq")
}

// unguard drops the named ledger triggers on this test's database, so a test can forge a state no engine writes.
func (f *aqFix) unguard(names ...string) {
	f.t.Helper()
	for _, n := range names {
		require.NoError(f.t, rawExec(f.b, "DROP TRIGGER IF EXISTS "+n))
	}
}

func TestAttemptQueue_BindWritesSeedAndManifestAtomically(t *testing.T) {
	f := newAQ(t)
	qb := f.bind(aqSeed(map[string]any{"x": "first"}))
	require.True(t, qb.fresh)
	assert.True(t, qb.auth.queued)
	assert.Equal(t, uint64(1), qb.auth.generation)

	assert.Equal(t, 1, f.count(`SELECT retry FROM ready_runs WHERE workflow_id = 'rq'`))
	assert.Equal(t, 1, f.count(`SELECT COUNT(*) FROM attempt_runs WHERE workflow_id = 'rq' AND queued = 1 AND active = 1
		AND node_count = 2 AND manifest = ?`, attemptManifest(aqNodes)))
	assert.Equal(t, 2, f.count(`SELECT COUNT(*) FROM node_attempts WHERE workflow_id = 'rq' AND state = ?`, AttemptStateNever))
	assert.Equal(t, 1, f.count(`SELECT COUNT(*) FROM engine_features WHERE name = ?`, featureAttemptQueue))
	d, err := f.b.Load("rq")
	require.NoError(t, err)
	x, ok := d.Get("x")
	require.True(t, ok)
	assert.Equal(t, "first", x)

	// A later entry (a kill after binding, then a reclaim) revalidates and never rewrites the seed.
	again, err := f.a.bindQueuedDurable("rq", f.c, readyCapQueue, "digest-1", aqNodes, aqSeed(map[string]any{"x": "second"}))
	require.NoError(t, err)
	assert.False(t, again.fresh)
	d, err = f.b.Load("rq")
	require.NoError(t, err)
	x, _ = d.Get("x")
	assert.Equal(t, "first", x)
}

func TestAttemptQueue_ManifestIsOrderIndependentAndExact(t *testing.T) {
	rev := []attemptNodePolicy{aqNodes[1], aqNodes[0]}
	assert.Equal(t, attemptManifest(aqNodes), attemptManifest(rev))
	other := []attemptNodePolicy{aqNodes[0], {node: "b", policyVersion: "p1", maxAttempts: 3}}
	assert.NotEqual(t, attemptManifest(aqNodes), attemptManifest(other))
	// Length prefixes: moving a byte between fields changes the identity.
	assert.NotEqual(t, attemptManifest([]attemptNodePolicy{{node: "ab", policyVersion: "c", maxAttempts: 1}}),
		attemptManifest([]attemptNodePolicy{{node: "a", policyVersion: "bc", maxAttempts: 1}}))
}

func TestAttemptQueue_BindRefusals(t *testing.T) {
	t.Run("stale claim", func(t *testing.T) {
		f := newAQ(t)
		stale := f.c
		stale.token++
		_, err := f.a.bindQueuedDurable("rq", stale, readyCapQueue, "digest-1", aqNodes, nil)
		require.ErrorIs(t, err, ErrFencedOut)
		assert.Equal(t, 0, f.count(`SELECT COUNT(*) FROM ready_runs WHERE workflow_id = 'rq'`))
	})
	t.Run("a run started without durable nodes", func(t *testing.T) {
		f := newAQ(t)
		require.NoError(t, bindReady(f.a, "rq", f.c, readyCapQueue))
		_, err := f.a.bindQueuedDurable("rq", f.c, readyCapQueue, "digest-1", aqNodes, nil)
		require.ErrorIs(t, err, ErrDefinitionChanged)
		assert.Equal(t, 0, f.count(`SELECT COUNT(*) FROM attempt_runs WHERE workflow_id = 'rq'`))
	})
	t.Run("another definition", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		_, err := f.a.bindQueuedDurable("rq", f.c, readyCapQueue, "digest-2", aqNodes, nil)
		require.ErrorIs(t, err, ErrDefinitionChanged)
	})
	t.Run("another durable node set", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		_, err := f.a.bindQueuedDurable("rq", f.c, readyCapQueue, "digest-1", aqNodes[:1], nil)
		require.ErrorIs(t, err, ErrDefinitionChanged)
	})
	t.Run("a child", func(t *testing.T) {
		f := newAQ(t)
		require.NoError(t, rawExec(f.b, `UPDATE work_queue SET parent_id = 'p', parent_signal = 's' WHERE workflow_id = 'rq'`))
		_, err := f.a.bindQueuedDurable("rq", f.c, readyCapQueue, "digest-1", aqNodes, nil)
		require.ErrorIs(t, err, errDurableRetryUnavailable)
		assert.Equal(t, 0, f.count(`SELECT COUNT(*) FROM ready_runs WHERE workflow_id = 'rq'`))
	})
	t.Run("an existing journal", func(t *testing.T) {
		f := newAQ(t)
		require.NoError(t, rawExec(f.b, `INSERT INTO data_kv (workflow_id, key, kind, s_val) VALUES ('rq', 'k', 1, 'v')`))
		_, err := f.a.bindQueuedDurable("rq", f.c, readyCapQueue, "digest-1", aqNodes, nil)
		require.ErrorIs(t, err, ErrValidation)
		assert.Equal(t, 0, f.count(`SELECT COUNT(*) FROM ready_runs WHERE workflow_id = 'rq'`))
	})
	t.Run("a single-process store", func(t *testing.T) {
		s, _ := ledgerStore(t)
		_, err := s.bindQueuedDurable("rq", claimRef{token: 1, seq: 1}, readyCapQueue, "digest-1", aqNodes, nil)
		require.ErrorIs(t, err, ErrValidation)
	})
}

func TestAttemptQueue_StorageGuards(t *testing.T) {
	f2 := newAQ(t)
	f2.bind(nil)
	for name, q := range map[string]string{
		"clear the discriminator":            `UPDATE ready_runs SET retry = 0 WHERE workflow_id = 'rq'`,
		"rewrite the manifest":               `UPDATE attempt_runs SET manifest = '` + attemptManifest(aqNodes[:1]) + `' WHERE workflow_id = 'rq'`,
		"rewrite the node count":             `UPDATE attempt_runs SET node_count = 1 WHERE workflow_id = 'rq'`,
		"a claim without the retry bump":     `UPDATE work_queue SET attempts = attempts + 1, ready_rev = ready_rev + 1 WHERE workflow_id = 'rq'`,
		"a park without the retry bump":      `UPDATE work_queue SET parked = 7, ready_rev = ready_rev + 1 WHERE workflow_id = 'rq'`,
		"a wake write without the bump":      `UPDATE work_queue SET wake_at = 9 WHERE workflow_id = 'rq'`,
		"a retry_rev jump":                   `UPDATE work_queue SET retry_rev = retry_rev + 2 WHERE workflow_id = 'rq'`,
		"a new row with a retry revision":    `INSERT INTO work_queue (workflow_id, type, state, enqueued_at, updated_at, retry_rev) VALUES ('n1', 'job', 'pending', 1, 1, 1)`,
		"a new ready row with the retry bit": `INSERT INTO ready_runs (workflow_id, capability, bound_at, retry) VALUES ('rq2', 1, 1, 1)`,
	} {
		err := rawExec(f2.b, q)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "flow-orchestrator", name)
	}
	// A bumped wake write is the writer's own: accepted.
	require.NoError(t, rawExec(f2.b, `UPDATE work_queue SET wake_at = 9, retry_rev = retry_rev + 1 WHERE workflow_id = 'rq'`))
}

func TestAttemptQueue_WakeColumnsOnlyOnRetryRows(t *testing.T) {
	f := newAQ(t)
	err := rawExec(f.b, `UPDATE work_queue SET wake_at = 5 WHERE workflow_id = 'rq'`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), sqlRetryRunMsg)
}

func TestAttemptQueue_OldClaimRollsBackWhole(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	before := snapshotQueue(t, f.b, "rq")
	// A pre-opened older binary's reclaim: it renews the lease and opens a receipt before it updates the row (or
	// after — either way one transaction), and does not know retry_rev.
	tx, err := f.b.db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	_, err = tx.Exec(`UPDATE leases SET owner_id = 'old', lease_rev = lease_rev + 1, ready_rev = ready_rev + 1 WHERE workflow_id = 'rq'`)
	require.NoError(t, err)
	_, err = tx.Exec(`UPDATE work_queue SET attempts = attempts + 1, claim_rev = claim_rev + 1, ready_rev = ready_rev + 1
		WHERE workflow_id = 'rq'`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), sqlRetryRunMsg)
	require.NoError(t, tx.Rollback())
	assert.Equal(t, before, snapshotQueue(t, f.b, "rq"))
}

func TestAttemptQueue_RetryRowsAreNotConsumedYet(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	f.clk.Advance(time.Hour)                                 // the lease lapsed: an ordinary claimed row would be reclaimable
	_, err := f.b.claimNext("B", "", "", nil, readyCapQueue) // a worker able to drive queued ready runs
	require.ErrorIs(t, err, ErrNoWork)
	_, err = f.b.ClaimSpecific("B", "rq")
	var re *RunRefusedError
	require.ErrorAs(t, err, &re)
	assert.ErrorIs(t, re.Reason, ErrReadyRunManaged)

	// The claim writer itself bumps retry_rev (the gate is the only thing in the way).
	queuedRetryDispatch = true
	t.Cleanup(func() { queuedRetryDispatch = false })
	rev := f.count(`SELECT retry_rev FROM work_queue WHERE workflow_id = 'rq'`)
	_, err = f.b.claimNext("B", "", "", nil, readyCapQueue)
	require.NoError(t, err)
	assert.Equal(t, rev+1, f.count(`SELECT retry_rev FROM work_queue WHERE workflow_id = 'rq'`))
}

func TestAttemptQueue_Obligations(t *testing.T) {
	t.Run("a run without the discriminator owes nothing here", func(t *testing.T) {
		f := newAQ(t)
		o, err := f.obligations()
		require.NoError(t, err)
		assert.False(t, o.bound)
	})
	t.Run("a fresh binding owes nothing", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		o, err := f.obligations()
		require.NoError(t, err)
		assert.True(t, o.bound)
		assert.False(t, o.any())
	})
	t.Run("counted per kind", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		f.unguard("trg_node_attempts_update_v1")
		require.NoError(t, rawExec(f.b, `UPDATE node_attempts SET state = 2, used = 1, reserved = 1 WHERE workflow_id = 'rq' AND node_name = 'a'`))
		require.NoError(t, rawExec(f.b, `UPDATE node_attempts SET state = 3, used = 1, decided_at = 100, delay = 1000000, next_eligible = 1000100
			WHERE workflow_id = 'rq' AND node_name = 'b'`))
		require.NoError(t, rawExec(f.b, `INSERT INTO nodes(workflow_id,node_name,status,output,has_output)
            VALUES ('rq','a','pending','',0), ('rq','b','waiting','',0)`))
		require.NoError(t, rawExec(f.b, `INSERT INTO waits(workflow_id,node_name,fire_at) VALUES ('rq','b',1000100)`))
		o, err := f.obligations()
		require.NoError(t, err)
		assert.Equal(t, attemptObligations{bound: true, open: 1, deferred: 1}, o)
	})
	for name, forge := range map[string]string{
		"a broken retry timing": `UPDATE node_attempts SET state = 3, used = 1, decided_at = 100, delay = 10, next_eligible = 500
			WHERE workflow_id = 'rq' AND node_name = 'b'`,
		"an inconsistent row":   `UPDATE node_attempts SET state = 2, used = 1, reserved = 0 WHERE workflow_id = 'rq' AND node_name = 'a'`,
		"a missing node":        `DELETE FROM node_attempts WHERE workflow_id = 'rq' AND node_name = 'b'`,
		"an extra node":         `INSERT INTO node_attempts (workflow_id, node_name, policy_version, max_attempts, state) VALUES ('rq', 'c', 'p1', 1, 1)`,
		"another policy":        `UPDATE node_attempts SET max_attempts = 3 WHERE workflow_id = 'rq' AND node_name = 'b'`,
		"an anchor not at rest": `UPDATE workflows SET attempt_rev = attempt_rev + 1 WHERE id = 'rq'`,
		"a missing binding":     `DELETE FROM attempt_runs WHERE workflow_id = 'rq'`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newAQ(t)
			f.bind(nil)
			f.unguard("trg_node_attempts_update_v1", "trg_node_attempts_delete_v1", "trg_node_attempts_insert_v1",
				"trg_attempt_anchor_update_v1", "trg_attempt_runs_delete_v1")
			require.NoError(t, rawExec(f.b, forge))
			_, err := f.obligations()
			require.ErrorIs(t, err, ErrCorruptData)
		})
	}
}

// aqBlocking forges node a as awaiting a resolution of its last attempt (the shape a drive commits).
func (f *aqFix) blocking() {
	f.t.Helper()
	f.unguard("trg_node_attempts_update_v1")
	require.NoError(f.t, rawExec(f.b, `UPDATE node_attempts SET state = 7, used = 3 WHERE workflow_id = 'rq' AND node_name = 'a'`))
	require.NoError(f.t, rawExec(f.b, `INSERT INTO nodes (workflow_id, node_name, status, output, has_output) VALUES ('rq', 'a', 'pending', '', 0)`))
}

func TestAttemptQueue_RequestsRefusedOnceStopping(t *testing.T) {
	ctx := context.Background()
	t.Run("a pending request is an obligation", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		f.blocking()
		_, err := f.b.RequestAttemptResolution(ctx, "rq", "a", 3, ResolveFailed, "k1")
		require.NoError(t, err)
		o, err := f.obligations()
		require.NoError(t, err)
		assert.Equal(t, attemptObligations{bound: true, blocking: 1, pending: 1}, o)
	})
	t.Run("after a cancellation", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		f.blocking()
		_, err := f.b.RequestAttemptResolution(ctx, "rq", "a", 3, ResolveFailed, "k0")
		require.NoError(t, err) // replay stays first: the same key still reads its request after the cancellation
		require.NoError(t, rawExec(f.b, `UPDATE work_queue SET cancel_requested = 1 WHERE workflow_id = 'rq'`))
		rec, err := f.b.RequestAttemptResolution(ctx, "rq", "a", 3, ResolveFailed, "k0")
		require.NoError(t, err)
		assert.Equal(t, ResolutionPending, rec.State)
	})
	t.Run("a new request after a cancellation", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		f.blocking()
		require.NoError(t, rawExec(f.b, `UPDATE work_queue SET cancel_requested = 1 WHERE workflow_id = 'rq'`))
		_, err := f.b.RequestAttemptResolution(ctx, "rq", "a", 3, ResolveFailed, "k1")
		require.ErrorIs(t, err, ErrValidation)
		// A pre-opened R4b handle does not check the queue: the trigger refuses its insert.
		err = rawExec(f.b, `INSERT INTO attempt_resolutions (workflow_id, node_name, attempt, generation, decision, key,
			requested_at, state) VALUES ('rq', 'a', 3, 1, 1, X'6B31', 5, 1)`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), sqlRetryRunMsg)
	})
	t.Run("a new request after a halt", func(t *testing.T) {
		f := newAQ(t)
		f.bind(nil)
		f.blocking()
		require.NoError(t, rawExec(f.b, `UPDATE ready_runs SET halted = 1 WHERE workflow_id = 'rq'`))
		_, err := f.b.RequestAttemptResolution(ctx, "rq", "a", 3, ResolveFailed, "k1")
		require.ErrorIs(t, err, ErrValidation)
	})
}

func TestAttemptQueue_PendingRequestMustAwaitIt(t *testing.T) {
	f := newAQ(t)
	f.bind(nil)
	f.blocking()
	_, err := f.b.RequestAttemptResolution(context.Background(), "rq", "a", 3, ResolveFailed, "k1")
	require.NoError(t, err)
	// Forge the row out of Blocking with its request left pending (no engine writes this).
	require.NoError(t, rawExec(f.b, `UPDATE node_attempts SET state = 8 WHERE workflow_id = 'rq' AND node_name = 'a'`))
	_, err = f.obligations()
	require.ErrorIs(t, err, ErrCorruptData)
}

func TestAttemptQueue_ResolutionAfterCancellationIsStale(t *testing.T) {
	f := newAQ(t)
	qb := f.bind(nil)
	f.blocking()
	_, err := f.b.RequestAttemptResolution(context.Background(), "rq", "a", 3, ResolveFailed, "k1")
	require.NoError(t, err)
	rev := f.count(`SELECT rev FROM journal_revs WHERE workflow_id = 'rq'`)
	lw := &attemptWrite{auth: qb.auth, expectRev: int64(rev), ops: []ledgerOp{{kind: opResolve}}}
	begin := func() error {
		tx, err := f.b.db.BeginTx(context.Background(), nil)
		require.NoError(t, err)
		defer tx.Rollback() //nolint:errcheck // a probe
		_, err = beginLedgerWriteTx(context.Background(), tx, lw)
		return err
	}
	require.NoError(t, begin()) // planned and applied before any cancellation: admitted
	require.NoError(t, rawExec(f.b, `UPDATE work_queue SET cancel_requested = 1 WHERE workflow_id = 'rq'`))
	err = begin()
	require.ErrorIs(t, err, errResolutionsChanged)
	require.ErrorIs(t, err, ErrJournalChanged)
}

func TestAttemptQueue_QueuedLedgerWriteNeedsTheQueueClaim(t *testing.T) {
	f := newAQ(t)
	qb := f.bind(nil)
	err := f.a.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		return f.a.ledgerFence(ctx, tx, "rq", driveFence{}, qb.auth, nil)
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrReadyRunManaged) || errors.Is(err, ErrValidation), err)
}

func TestAttemptQueue_UpgradeInstallsTheExtension(t *testing.T) {
	path := t.TempDir() + "/up.db"
	s, err := NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err)
	// Make it look like a database from before R4d: no extension triggers, no extension columns.
	for _, trg := range []string{"trg_wq_retry_writer_v1", "trg_wq_retry_rev_v1", "trg_wq_wake_v1", "trg_wq_wake_insert_v1",
		"trg_ready_runs_retry_v1", "trg_ready_runs_retry_insert_v1", "trg_attempt_runs_manifest_v1",
		"trg_attempt_runs_queued_v1", "trg_attempt_resolutions_stop_v1"} {
		require.NoError(t, rawExec(s, "DROP TRIGGER "+trg))
	}
	for _, col := range []string{"work_queue DROP COLUMN retry_rev", "work_queue DROP COLUMN wake_at",
		"work_queue DROP COLUMN park_reason", "ready_runs DROP COLUMN retry", "attempt_runs DROP COLUMN manifest"} {
		require.NoError(t, rawExec(s, "ALTER TABLE "+col), col)
	}
	require.NoError(t, s.Close())
	s, err = NewSQLiteStore(path, WithMultiProcess())
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() }) //nolint:errcheck // test cleanup
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE type = 'trigger' AND name IN
		('trg_wq_retry_writer_v1', 'trg_ready_runs_retry_v1', 'trg_attempt_resolutions_stop_v1')`).Scan(&n))
	assert.Equal(t, 3, n)
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('work_queue') WHERE name IN ('retry_rev', 'wake_at', 'park_reason')`).Scan(&n))
	assert.Equal(t, 3, n)
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('ready_runs') WHERE name = 'retry'`).Scan(&n))
	assert.Equal(t, 1, n)
}
