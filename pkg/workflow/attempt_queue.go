// M26 R4d-1a — storage for queued durable runs: the queued binding with its seed and its node manifest, the queue
// retry extension (wake columns and their writer guard), the consumer gate, and the obligations a settlement reads.
// The dispatcher drives queued durable runs through the queued coordinator (R4d-3, durable_queue_drive.go); only a
// queue-capable claim consumes a retry row.
package workflow

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
)

// featureAttemptQueue: some run is a queued durable run. A binary that does not know it refuses to open the store; a
// handle opened before it was recorded is held by trg_wq_retry_writer_v1 instead.
const featureAttemptQueue = "attempt_queue.v1"

// sqlRetryRunMsg is the RAISE text of the queue retry extension's triggers.
const sqlRetryRunMsg = "flow-orchestrator: queued durable run (attempt_queue.v1)"

// attemptQueueMigrations run after readyRunSchema and attemptLedgerDDL created their tables (fresh databases) and on
// every open of an upgraded one (idempotent ADD COLUMN).
var attemptQueueMigrations = []string{
	"work_queue ADD COLUMN retry_rev INTEGER NOT NULL DEFAULT 0",
	"work_queue ADD COLUMN wake_at INTEGER",     // earliest eligibility of a timed park (deferred retries, timers)
	"work_queue ADD COLUMN poll_at INTEGER",     // the next re-check of a park's external waits
	"work_queue ADD COLUMN poll_base INTEGER",   // when the current poll interval started (reversal bound)
	"work_queue ADD COLUMN decided_max INTEGER", // the latest decided_at of the parked deferrals (suspect detection)
	"work_queue ADD COLUMN park_reason INTEGER", // 1 retry, 2 mixed, 3 resolution; NULL: not a timed park
	"ready_runs ADD COLUMN retry INTEGER NOT NULL DEFAULT 0",
	"attempt_runs ADD COLUMN node_count INTEGER NOT NULL DEFAULT 0",
	"attempt_runs ADD COLUMN manifest TEXT NOT NULL DEFAULT ''",
}

// attemptQueueSchema is installed after attemptQueueMigrations.
//
//   - trg_wq_retry_writer_v1: on a retry row, a change of the claim, settlement or wake columns must bump retry_rev by
//     exactly one; an older binary's claim or settlement, which does not, aborts (its whole transaction with it).
//   - trg_wq_retry_rev_v1: retry_rev only stays or rises by one.
//   - trg_wq_wake_v1 / trg_wq_wake_insert_v1: wake columns exist only on retry rows; a new row has none.
//   - trg_ready_runs_retry_v1: the retry discriminator is never cleared, and is set only for a run with an active queued
//     binding; trg_ready_runs_retry_insert_v1: a ready row starts without it.
//   - trg_attempt_runs_manifest_v1: a binding's manifest never changes; trg_attempt_runs_queued_v1: a queued binding
//     carries one and needs the run's ready row and its claimed, top-level queue row.
//   - trg_attempt_resolutions_stop_v1: no new resolution request once the run's cancellation is requested or it halted.
const attemptQueueSchema = `
CREATE TRIGGER IF NOT EXISTS trg_wq_retry_writer_v1
    BEFORE UPDATE OF state, attempts, parked, claim_rev, wake_at, poll_at, poll_base, decided_max, park_reason ON work_queue
    WHEN EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = OLD.workflow_id AND r.retry = 1)
     AND NEW.retry_rev IS NOT OLD.retry_rev + 1
BEGIN SELECT RAISE(ABORT, '` + sqlRetryRunMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_wq_retry_rev_v1 BEFORE UPDATE OF retry_rev ON work_queue
    WHEN NEW.retry_rev IS NOT OLD.retry_rev AND NEW.retry_rev IS NOT OLD.retry_rev + 1
BEGIN SELECT RAISE(ABORT, '` + sqlRetryRunMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_wq_wake_v1 BEFORE UPDATE OF wake_at, poll_at, poll_base, decided_max, park_reason ON work_queue
    WHEN (NEW.wake_at IS NOT NULL OR NEW.poll_at IS NOT NULL OR NEW.poll_base IS NOT NULL OR NEW.decided_max IS NOT NULL
          OR NEW.park_reason IS NOT NULL)
     AND NOT EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = OLD.workflow_id AND r.retry = 1)
BEGIN SELECT RAISE(ABORT, '` + sqlRetryRunMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_wq_wake_insert_v1 BEFORE INSERT ON work_queue
    WHEN NEW.retry_rev IS NOT 0 OR NEW.wake_at IS NOT NULL OR NEW.poll_at IS NOT NULL OR NEW.poll_base IS NOT NULL
      OR NEW.decided_max IS NOT NULL OR NEW.park_reason IS NOT NULL
BEGIN SELECT RAISE(ABORT, '` + sqlRetryRunMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_ready_runs_retry_v1 BEFORE UPDATE OF retry ON ready_runs
    WHEN NEW.retry IS NOT OLD.retry
     AND (OLD.retry IS NOT 0 OR NEW.retry IS NOT 1
          OR NOT EXISTS (SELECT 1 FROM attempt_runs a WHERE a.workflow_id = NEW.workflow_id AND a.queued = 1 AND a.active = 1))
BEGIN SELECT RAISE(ABORT, '` + sqlRetryRunMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_ready_runs_retry_insert_v1 BEFORE INSERT ON ready_runs
    WHEN NEW.retry IS NOT 0
      OR EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = NEW.workflow_id AND r.retry = 1)
BEGIN SELECT RAISE(ABORT, '` + sqlRetryRunMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_runs_manifest_v1 BEFORE UPDATE OF node_count, manifest ON attempt_runs
    WHEN NEW.node_count IS NOT OLD.node_count OR NEW.manifest IS NOT OLD.manifest
BEGIN SELECT RAISE(ABORT, '` + sqlRetryRunMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_runs_queued_v1 BEFORE INSERT ON attempt_runs
    WHEN NEW.queued IS NOT 0
     AND (NEW.queued IS NOT 1 OR NEW.node_count < 1 OR length(NEW.manifest) IS NOT 64
          OR NOT EXISTS (SELECT 1 FROM ready_runs r JOIN work_queue q ON q.workflow_id = r.workflow_id
                         WHERE r.workflow_id = NEW.workflow_id AND r.capability = 1 AND q.state = 'claimed' AND q.parent_id IS NULL))
BEGIN SELECT RAISE(ABORT, '` + sqlRetryRunMsg + `'); END;
CREATE TRIGGER IF NOT EXISTS trg_attempt_resolutions_stop_v1 BEFORE INSERT ON attempt_resolutions
    WHEN EXISTS (SELECT 1 FROM work_queue q WHERE q.workflow_id = NEW.workflow_id AND q.cancel_requested IS NOT NULL)
      OR EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = NEW.workflow_id AND r.halted = 1)
BEGIN SELECT RAISE(ABORT, '` + sqlRetryRunMsg + `'); END;`

// retryRevBump is the SQL expression that bumps a work_queue row's retry_rev exactly when it is a retry row: every
// managed writer of a guarded column adds it.
const retryRevBump = `retry_rev = retry_rev + (SELECT COUNT(*) FROM ready_runs rr WHERE rr.workflow_id = work_queue.workflow_id AND rr.retry = 1)`

// attemptManifest is the canonical identity of a binding's durable node set: the SHA-256 of the sorted (node, policy
// version, max attempts) tuples, each field length-prefixed.
func attemptManifest(nodes []attemptNodePolicy) string {
	sorted := append([]attemptNodePolicy(nil), nodes...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].node < sorted[j].node })
	h := sha256.New()
	for _, p := range sorted {
		for _, f := range []string{p.node, p.policyVersion, strconv.FormatUint(uint64(p.maxAttempts), 10)} {
			h.Write([]byte(strconv.Itoa(len(f)) + ":" + f)) //nolint:errcheck // hash.Hash never fails
		}
		h.Write([]byte{';'}) //nolint:errcheck // hash.Hash never fails
	}
	return hex.EncodeToString(h.Sum(nil))
}

// queuedBinding is a queued durable run's binding as bindQueuedDurable found or made it.
type queuedBinding struct {
	auth  *ledgerAuthority
	fresh bool // bound by this call, with its seed; false: an existing binding was revalidated (no seed written)
}

// bindQueuedDurable binds the queued run id, claimed under c, to the attempt ledger at its first durable drive: in one
// FULL transaction it verifies the exact open claim, binds the ready row (before any anchor exists), writes the queued
// binding with its manifest, the identity and a Never row per durable node, sets the retry discriminator and the
// features, and persists seed in the same gap. A later entry revalidates the existing binding and writes nothing.
//
// Refused: a child row; a run already bound as a non-durable ready run (ErrDefinitionChanged: its factory now builds
// durable nodes); a direct or retired binding; a binding of another definition or node set (ErrDefinitionChanged).
// ErrFencedOut: c is not the current open claim.
func (s *SQLiteStore) bindQueuedDurable(id string, c claimRef, capability int, digest string, nodes []attemptNodePolicy,
	seed *WorkflowData) (queuedBinding, error) {
	ctx := context.Background()
	if err := validateWorkflowID(id); err != nil {
		return queuedBinding{}, err
	}
	if !s.dur.mp {
		return queuedBinding{}, fmt.Errorf("%w: a queued durable run needs a multi-process *SQLiteStore", ErrValidation)
	}
	if capability != readyCapQueue {
		return queuedBinding{}, fmt.Errorf("%w: queued durable runs require the top-level queue capability", ErrValidation)
	}
	if seed != nil && seed.GetWorkflowID() != id {
		return queuedBinding{}, fmt.Errorf("%w: a seed of %q for queued run %q", ErrValidation, seed.GetWorkflowID(), id)
	}
	manifest := attemptManifest(nodes)
	s.mu.Lock()
	defer s.mu.Unlock()
	var out queuedBinding
	err := s.fullTxGuardedLocked(ctx, c.guard.check, func(ctx context.Context, tx *sql.Tx) error { // M26 R5a-2: authorized last
		if err := checkExactClaimLocked(ctx, tx, id, c); err != nil {
			return err
		}
		var (
			child                      int
			readyCap, retry            sql.NullInt64
			gen, queued, active, count sql.NullInt64
			boundDigest, boundManifest sql.NullString
		)
		if err := tx.QueryRowContext(ctx, `SELECT q.parent_id IS NOT NULL,
			(SELECT capability FROM ready_runs WHERE workflow_id = q.workflow_id),
			(SELECT retry FROM ready_runs WHERE workflow_id = q.workflow_id),
			a.generation, a.queued, a.active, a.node_count, a.digest, a.manifest
			FROM work_queue q LEFT JOIN attempt_runs a ON a.workflow_id = q.workflow_id WHERE q.workflow_id = ?`, id).
			Scan(&child, &readyCap, &retry, &gen, &queued, &active, &count, &boundDigest, &boundManifest); err != nil {
			return classifyTxErr("queued durable binding", err)
		}
		switch {
		case child != 0:
			return fmt.Errorf("%w: queued child %q: %w", ErrValidation, id, errDurableRetryUnavailable)
		case gen.Valid && queued.Int64 != 1:
			return fmt.Errorf("%w: workflow %q is bound to a direct drive", ErrValidation, id)
		case gen.Valid && active.Int64 != 1:
			return fmt.Errorf("%w: workflow %q is retired: start new work under a fresh id", ErrAttemptRunBound, id)
		case gen.Valid && (boundDigest.String != digest || boundManifest.String != manifest || count.Int64 != int64(len(nodes))):
			return fmt.Errorf("%w: queued run %q was bound to another definition or durable node set", ErrDefinitionChanged, id)
		case gen.Valid && (!readyCap.Valid || readyCap.Int64 != int64(capability) || retry.Int64 != 1):
			return fmt.Errorf("%w: queued durable run %q has an inconsistent binding", ErrCorruptData, id)
		case gen.Valid:
			if _, err := readAttemptObligationsTx(ctx, tx, id); err != nil {
				return err
			}
			out = queuedBinding{auth: &ledgerAuthority{id: id, generation: uint64(gen.Int64), digest: digest, queued: true}} //nolint:gosec // G115: positive in readAttemptObligationsTx
			return nil
		case retry.Int64 != 0:
			return fmt.Errorf("%w: queued durable run %q has no attempt binding", ErrCorruptData, id)
		case readyCap.Valid:
			return fmt.Errorf("%w: queued run %q started as a run without durable nodes", ErrDefinitionChanged, id)
		}
		if seed != nil {
			if err := checkQueuedSeed(seed); err != nil {
				return err
			}
		}
		if err := bindReadyRowLocked(ctx, tx, id, capability); err != nil {
			return err
		}
		if err := bindAttemptRunTx(ctx, tx, id, true, digest, nodes, seed, unixNanoNow()); err != nil {
			return err
		}
		if err := execOneRow(ctx, tx, "queued durable discriminator", `UPDATE ready_runs SET retry = 1 WHERE workflow_id = ?`, id); err != nil {
			return err
		}
		if err := enableEngineFeature(ctx, tx, featureAttemptQueue); err != nil {
			return err
		}
		var enabled int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM engine_features WHERE name = ?`, featureAttemptQueue).
			Scan(&enabled); err != nil {
			return classifyTxErr("queued durable feature", err)
		}
		if enabled != 1 {
			return fmt.Errorf("%w: the queued durable feature was not recorded", ErrCorruptData)
		}
		out = queuedBinding{auth: &ledgerAuthority{id: id, generation: 1, digest: digest, queued: true}, fresh: true}
		return nil
	})
	if err != nil && !errors.Is(err, errFullTxCleanup) {
		return queuedBinding{}, err
	}
	return out, nil
}

// checkQueuedSeed requires a data-only seed, as produced by decoding the queue input.
// Neither engine state nor reserved data belongs to the caller.
func checkQueuedSeed(seed *WorkflowData) error {
	seed.mu.RLock()
	defer seed.mu.RUnlock()
	if seed.rollingBack || seed.triggerCause != TriggerNone || len(seed.nodeStatus)+len(seed.outputs)+len(seed.waits) != 0 {
		return fmt.Errorf("%w: queued input contains journal state", ErrValidation)
	}
	for key := range seed.data {
		if isReservedKey(key) {
			return fmt.Errorf("%w: queued input contains a reserved key", ErrValidation)
		}
	}
	return nil
}

// attemptObligations is what a queued durable run still owes, read from its ledger in the settlement transaction.
type attemptObligations struct {
	bound    bool // a queued durable run (ready_runs.retry = 1)
	retired  bool
	open     int // Open rows or reservations
	deferred int
	blocking int // Indeterminate-blocking rows
	pending  int // pending resolution requests
}

// any reports whether anything is still owed.
func (o attemptObligations) any() bool { return o.open+o.deferred+o.blocking+o.pending > 0 }

// readAttemptObligationsTx reads id's obligations without the factory: the binding (active, queued, at rest), its
// manifest against the node rows in both directions, each row's shape and timing equation, and the pending requests'
// identities. A run with neither discriminator nor queued binding has none. An inconsistent binding or ledger is
// ErrCorruptData — a missing row never proves zero obligations.
func readAttemptObligationsTx(ctx context.Context, tx *sql.Tx, id string) (attemptObligations, error) {
	return collectObligationsTx(ctx, tx, id, nil)
}

// collectObligationsTx optionally returns all Deferred rows from the same validation pass.
// The caller uses them only after the complete manifest and journal have passed.
func collectObligationsTx(ctx context.Context, tx *sql.Tx, id string, deferred map[string]attemptRow) (attemptObligations, error) {
	var retry, capability sql.NullInt64
	var bound bool
	err := tx.QueryRowContext(ctx, `SELECT
        (SELECT retry FROM ready_runs WHERE workflow_id = ?1),
        (SELECT capability FROM ready_runs WHERE workflow_id = ?1),
        EXISTS(SELECT 1 FROM attempt_runs WHERE workflow_id = ?1 AND queued = 1)`, id).Scan(&retry, &capability, &bound)
	if err != nil {
		return attemptObligations{}, classifyTxErr("attempt obligations", err)
	}
	if retry.Int64 == 0 && !bound {
		return attemptObligations{}, nil
	}
	if retry.Int64 != 1 || capability.Int64 != readyCapQueue {
		return attemptObligations{}, fmt.Errorf("%w: queued durable run %q: missing or inconsistent retry discriminator", ErrCorruptData, id)
	}
	return boundObligations(ctx, tx, id, 1, deferred)
}

// Reuse the full manifest and row validation when retiring either kind of run.
func boundObligations(ctx context.Context, tx sqliteWorkflowQueryer, id string, wantQueue int64, deferred map[string]attemptRow) (attemptObligations, error) {
	corrupt := func(why string) (attemptObligations, error) {
		return attemptObligations{}, fmt.Errorf("%w: queued durable run %q: %s", ErrCorruptData, id, why)
	}
	var (
		gen, queued, active, committed, count int64
		anchor                                sql.NullInt64
		manifest, digest                      string
	)
	err := tx.QueryRowContext(ctx, `SELECT r.generation, r.queued, r.active, r.committed_rev, r.node_count, r.manifest, r.digest,
		(SELECT w.attempt_rev FROM workflows w WHERE w.id = r.workflow_id)
		FROM attempt_runs r WHERE r.workflow_id = ?`, id).
		Scan(&gen, &queued, &active, &committed, &count, &manifest, &digest, &anchor)
	if errors.Is(err, sql.ErrNoRows) {
		return corrupt("no attempt binding")
	}
	if err != nil {
		return attemptObligations{}, classifyTxErr("attempt obligations", err)
	}
	if queued != wantQueue || gen < 1 || count < 1 || len(manifest) != 64 || digest == "" ||
		(active != 0 && active != 1) || committed <= 0 {
		return corrupt("an invalid binding")
	}
	o := attemptObligations{bound: true, retired: active == 0}
	if !anchor.Valid || anchor.Int64 != committed {
		return corrupt("its anchor is not at rest")
	}
	if err := checkLedgerDigest(ctx, tx, id, digest); err != nil {
		return attemptObligations{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT a.node_name, a.policy_version, a.max_attempts, a.used, a.reserved,
		a.state, a.decided_at, a.delay, a.next_eligible, a.gen, a.rebased_for,
        n.status, COALESCE(n.has_output,0), w.fire_at
        FROM node_attempts a
        LEFT JOIN nodes n ON n.workflow_id = a.workflow_id AND n.node_name = a.node_name
        LEFT JOIN waits w ON w.workflow_id = a.workflow_id AND w.node_name = a.node_name
        WHERE a.workflow_id = ?`, id)
	if err != nil {
		return attemptObligations{}, classifyTxErr("attempt obligations", err)
	}
	var nodes []attemptNodePolicy
	blockingAt := make(map[string]uint32)
	bad := ""
	for rows.Next() {
		var (
			node, version                                                        string
			maxA, used, reserved, state, decided, delay, nx, gn, rebased, output int64
			status                                                               sql.NullString
			wait                                                                 sql.NullInt64
		)
		if err := rows.Scan(&node, &version, &maxA, &used, &reserved, &state, &decided, &delay, &nx,
			&gn, &rebased, &status, &output, &wait); err != nil {
			rows.Close() //nolint:errcheck,gosec // read-only cursor
			// Next returned a row. A value that cannot be decoded is bad data.
			return corrupt("undecodable attempt row")
		}
		row, ok := decodeTimedAttemptRow(maxA, used, reserved, state, nx, gn, decided, delay, rebased)
		if !ok || (output != 0 && row.state != AttemptStateSucceeded) ||
			!attemptNodeShapeOK(row.state, NodeStatus(status.String), wait.Int64, wait.Valid, nx) {
			bad = "an inconsistent ledger or journal for node " + strconv.Quote(node)
			break
		}
		nodes = append(nodes, attemptNodePolicy{node: node, policyVersion: version, maxAttempts: row.maxAttempts})
		switch {
		case row.reserved != 0 || row.state == AttemptStateOpen:
			o.open++
		case row.state == AttemptStateDeferred:
			o.deferred++
			if deferred != nil {
				deferred[node] = row
			}
		case row.state == AttemptStateIndeterminateBlocking:
			o.blocking++
			blockingAt[node] = row.used
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close() //nolint:errcheck,gosec // read-only cursor
		return attemptObligations{}, classifyTxErr("attempt obligations", err)
	}
	rows.Close() //nolint:errcheck,gosec // read-only cursor
	switch {
	case bad != "":
		return corrupt(bad)
	case int64(len(nodes)) != count || attemptManifest(nodes) != manifest:
		return corrupt("its durable nodes differ from its manifest")
	}
	pending, err := pendingResolutionsTx(ctx, tx, id)
	if err != nil {
		return attemptObligations{}, err
	}
	for node, attempt := range pending {
		if at, ok := blockingAt[node]; !ok || at != attempt {
			return corrupt("a pending resolution request for node " + strconv.Quote(node) + " that is not awaiting one")
		}
	}
	o.pending = len(pending)
	if o.retired && o.any() {
		return corrupt("a retired run with obligations")
	}
	return o, nil
}

// Park kinds of a queued durable run's timed park (M26 R4d-2, work_queue.park_reason).
const (
	parkRetry      = 1 // deferred retries or timers: wakes at wake_at
	parkMixed      = 2 // also an external wait (signal, approval, condition, child, dual): polled at poll_at
	parkResolution = 3 // only an Indeterminate(blocking) attempt: wakes on its request or a cancellation
)

// parkWake is a queued durable drive's proposed wake information for its park (P3): whether the graph has an
// external wait (a dual wait included) at the journal revision it read. Settlement checks it against the committed
// journal; a missing, stale or contradicted proposal polls.
type parkWake struct {
	journalRev int64
	external   bool
}

// parkColumns are a timed park's wake columns.
type parkColumns struct {
	wakeAt, decidedMax, pollAt, pollBase sql.NullInt64
	reason                               int64
}

// timedParkTx derives, in the settlement transaction, a queued durable run's timed park from its ledger and journal:
// wake_at is the earliest timer (a deferred retry's wait included), decided_max the latest deferral decision, and an
// external wait (proposed, or a waiting node with no timer) or a park with no other wake source polls at now + ttl.
// A pending request makes the run wakeable at once through the claim scan; a blocking-only park waits for one.
func timedParkTx(ctx context.Context, tx *sql.Tx, id string, ob attemptObligations, w *parkWake, now, ttl int64) (parkColumns, error) {
	var (
		pc      parkColumns
		rev     int64
		untimed bool
	)
	if err := tx.QueryRowContext(ctx, `SELECT
        (SELECT MIN(fire_at) FROM waits WHERE workflow_id = ?1),
        (SELECT MAX(decided_at) FROM node_attempts WHERE workflow_id = ?1 AND state = ?2),
        COALESCE((SELECT rev FROM journal_revs WHERE workflow_id = ?1), 0),
        EXISTS (SELECT 1 FROM nodes n WHERE n.workflow_id = ?1 AND n.status = ?3
                  AND NOT EXISTS (SELECT 1 FROM waits t WHERE t.workflow_id = n.workflow_id AND t.node_name = n.node_name))`,
		id, int64(AttemptStateDeferred), string(Waiting)).Scan(&pc.wakeAt, &pc.decidedMax, &rev, &untimed); err != nil {
		return parkColumns{}, classifyTxErr("timed park wake", err)
	}
	external := w == nil || w.journalRev != rev || w.external || untimed
	if !pc.wakeAt.Valid && ob.blocking == 0 && ob.pending == 0 {
		external = true // no other wake source: never park without one
	}
	switch {
	case external:
		if ttl <= 0 || now > math.MaxInt64-ttl {
			return parkColumns{}, fmt.Errorf("%w: %q: a poll deadline out of range", ErrValidation, id)
		}
		pc.pollAt = sql.NullInt64{Int64: now + ttl, Valid: true}
		pc.pollBase = sql.NullInt64{Int64: now, Valid: true}
		pc.reason = parkMixed
	case pc.wakeAt.Valid:
		pc.reason = parkRetry
	default:
		pc.reason = parkResolution
	}
	return pc, nil
}

// timedParkClosed identifies the claim that a timed wake may replace. Check the latest receipt across ALL
// tokens, then match it to the released token. Validate the selected candidate's full binding before taking a slot.
var timedParkClosed = `state = 'claimed' AND parked IS NOT NULL AND attempts = 0 AND parent_id IS NULL
      AND park_reason IN (1, 2, 3)
      AND EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = work_queue.workflow_id AND r.retry = 1)
      AND EXISTS (SELECT 1 FROM leases l JOIN dispatch_receipts d ON d.workflow_id = l.workflow_id
           WHERE l.workflow_id = work_queue.workflow_id AND l.owner_id = '' AND l.expiry = 0
             AND l.fencing_token > 0 AND l.fencing_token < 9223372036854775807
             AND d.claim_seq = (SELECT MAX(x.claim_seq) FROM dispatch_receipts x WHERE x.workflow_id = l.workflow_id)
             AND d.token = l.fencing_token AND d.type = work_queue.type AND d.owner_id <> ''
             AND d.disposition = ` + strconv.Itoa(int(DispositionParked)) + `)`

// timedParkWake takes two binds for the same scan instant.
var timedParkWake = `(cancel_requested IS NOT NULL OR wake_at <= ? OR poll_at <= ?
           OR EXISTS (SELECT 1 FROM attempt_resolutions ar WHERE ar.workflow_id = work_queue.workflow_id
                      AND ar.state = ` + strconv.Itoa(int(ResolutionPending)) + `))`

// clearWake clears every wake column (every exit from a timed park).
const clearWake = `wake_at = NULL, poll_at = NULL, poll_base = NULL, decided_max = NULL, park_reason = NULL`
