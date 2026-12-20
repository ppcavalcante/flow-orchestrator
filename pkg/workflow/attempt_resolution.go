package workflow

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Resolution of an unknown attempt outcome (M26 R4b-3d).
//
// When a durable node's last attempt ends with its outcome unknown (a crash or an interruption while its action may
// have run), the node rests IndeterminateBlocking: the engine cannot tell whether the effect happened, so it neither
// retries nor fails it. The host decides, after reconciling the external effect itself, by REQUESTING a resolution.
// Recording a request leaves the node, journal, lease and receipt unchanged. Execute, Tick and RepairDeferred
// can apply the request during reconciliation. If the run stops first, the stop supersedes the request.

// AttemptResolution is a host's decision about an attempt whose outcome is unknown.
type AttemptResolution uint8

// ResolveFailed records the unknown attempt as failed. A ContinueOnError node's failure is tolerated as any other;
// otherwise it is a hard failure: the run halts, or rolls back when it has compensations. Nothing is invoked. It is the
// only decision of this release: there is no safe way to restore a success's result or to grant more attempts.
const ResolveFailed AttemptResolution = 1

func (d AttemptResolution) String() string {
	if d == ResolveFailed {
		return "failed"
	}
	return fmt.Sprintf("AttemptResolution(%d)", uint8(d))
}

// ResolutionState is where a resolution request stands.
type ResolutionState uint8

// Resolution request states.
const (
	ResolutionPending    ResolutionState = 1 // recorded; the next drive applies it
	ResolutionApplied    ResolutionState = 2 // applied by a drive: AppliedSequence is its Resolved event
	ResolutionSuperseded ResolutionState = 3 // the run stopped first: the attempt stays an unknown outcome, retained
)

func (s ResolutionState) String() string {
	switch s {
	case ResolutionPending:
		return "pending"
	case ResolutionApplied:
		return "applied"
	case ResolutionSuperseded:
		return "superseded"
	}
	return fmt.Sprintf("ResolutionState(%d)", uint8(s))
}

// MaxResolutionKeyBytes bounds a resolution request's idempotency key.
const MaxResolutionKeyBytes = 128

// ErrConflict reports a resolution request for an attempt that already has one with a different key or decision.
var ErrConflict = fmt.Errorf("%w: a different request was already recorded", ErrValidation)

// ResolutionRecord is a recorded resolution request. The key is not echoed.
type ResolutionRecord struct {
	WorkflowID      string
	Node            string
	Attempt         uint32
	Decision        AttemptResolution
	State           ResolutionState
	RequestedAt     time.Time
	AppliedSequence uint64 // the Resolved event's sequence; 0 unless State is ResolutionApplied
}

// RequestAttemptResolution records the host's decision about attempt number attempt of node in workflow id, whose
// outcome is unknown (its summary is IndeterminateBlocking for exactly that attempt). key is the host's idempotency
// key, 1..MaxResolutionKeyBytes bytes; it is stored for replay and never logged, returned or put in an error.
//
// A request for an attempt that already has one is compared FIRST: the same key and decision return the recorded
// request in whatever state it now has, also after the run retired or its journal was deleted; anything else is
// ErrConflict. A new request needs an active run whose node waits for exactly that attempt and that is not rolling
// back: an unknown id or node is ErrNotFound, a retired run ErrAttemptRunBound, any other state ErrValidation.
//
// A successful new request is durable and pending. For a direct run, Execute, Tick or RepairDeferred can apply
// it. Call Execute after a repair reports a change, since the request may have been the only wake. A pending
// request makes a parked queued run eligible for dispatch. A committed cancellation or halt prevents new
// requests and takes precedence over pending ones. The host owns reconciling the external effect, including
// an action that may still be running and evidence of a success arriving later.
func (s *SQLiteStore) RequestAttemptResolution(ctx context.Context, id, node string, attempt uint32,
	d AttemptResolution, key string) (ResolutionRecord, error) {
	if err := refuseDirect(ctx, s.db, id); err != nil {
		return ResolutionRecord{}, err
	}
	if err := validateWorkflowID(id); err != nil {
		return ResolutionRecord{}, err
	}
	if err := validateResolutionTarget(node, attempt); err != nil {
		return ResolutionRecord{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rec := ResolutionRecord{WorkflowID: id, Node: node, Attempt: attempt, Decision: d}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.fullTxLocked(ctx, func(ctx context.Context, tx *sql.Tx) error {
		found, err := replayResolutionTx(ctx, tx, &rec, key)
		if err != nil || found {
			return err
		}
		if err := s.liveLocked(ctx, tx, id, false); err != nil {
			return err
		}
		return insertResolution(ctx, tx, &rec, key)
	})
	if err != nil && !errors.Is(err, errFullTxCleanup) {
		return ResolutionRecord{}, err
	}
	return rec, nil // a cleanup failure after the commit: the request is recorded
}

func validateResolutionTarget(node string, attempt uint32) error {
	switch {
	case node == "":
		return fmt.Errorf("%w: a resolution request needs a node name", ErrValidation)
	case attempt == 0 || attempt > MaxDurableAttempts:
		return fmt.Errorf("%w: attempt %d is not an attempt number", ErrValidation, attempt)
	}
	return nil
}

func insertResolution(ctx context.Context, tx directSQL, rec *ResolutionRecord, key string) error {
	id, node, attempt, d := rec.WorkflowID, rec.Node, rec.Attempt, rec.Decision
	if len(key) == 0 || len(key) > MaxResolutionKeyBytes {
		return fmt.Errorf("%w: a resolution key is 1 to %d bytes", ErrValidation, MaxResolutionKeyBytes)
	}
	if d != ResolveFailed { // only a new request needs a decision this release supports
		return fmt.Errorf("%w: resolution %v is not supported", ErrValidation, d)
	}
	gen, err := checkResolvableTx(ctx, tx, id, node, attempt)
	if err != nil {
		return err
	}
	rec.State, rec.RequestedAt = ResolutionPending, time.Unix(0, unixNanoNow()).UTC()
	res, err := tx.ExecContext(ctx, `INSERT INTO attempt_resolutions (workflow_id, node_name, attempt, generation,
			decision, key, requested_at, state) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, node, attempt, gen, d, []byte(key), rec.RequestedAt.UnixNano(), ResolutionPending)
	if err != nil {
		return attemptBoundErr("record a resolution request", classifyTxErr("resolution request", err))
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("%w: resolution request of node %q: insert did not affect one row", ErrCorruptData, node)
	}
	return nil
}

// RequestDriveAttemptResolution records a decision for a prepared drive's
// last unknown attempt. Repeating the same key and decision returns the
// recorded state, even after cancellation or retirement. Call ExecuteDrive
// to apply it. A committed stop supersedes pending requests.
func (s *SQLiteStore) RequestDriveAttemptResolution(ctx context.Context, ref DriveRef, node string, attempt uint32, d AttemptResolution, key string) (ResolutionRecord, error) {
	if err := ref.ref.validate(); err != nil {
		return ResolutionRecord{}, err
	}
	if err := validateResolutionTarget(node, attempt); err != nil {
		return ResolutionRecord{}, err
	}
	rec := ResolutionRecord{WorkflowID: ref.WorkflowID(), Node: node, Attempt: attempt, Decision: d}
	read := func(q directSQL) (bool, error) {
		st, err := readDirectRef(ctx, q, ref.ref)
		if err != nil {
			return false, err
		}
		found, err := replayResolutionTx(ctx, q, &rec, key)
		if err != nil {
			return false, err
		}
		if !found {
			switch {
			case st.Terminal:
				return false, fmt.Errorf("%w: drive already settled", ErrValidation)
			case st.CancelRequested:
				return false, fmt.Errorf("%w: drive cancellation requested", ErrValidation)
			case st.StopTrigger != 0:
				return false, fmt.Errorf("%w: drive already stopping", ErrValidation)
			}
		}
		var gen int64
		if err = q.QueryRowContext(ctx, "SELECT generation FROM attempt_runs WHERE workflow_id=? AND queued=0", rec.WorkflowID).Scan(&gen); errors.Is(err, sql.ErrNoRows) {
			return false, ErrNotFound
		}
		if err != nil {
			return false, classifyTxErr("prepared resolution binding", err)
		}
		var valid bool
		if err = q.QueryRowContext(ctx, `SELECT attempt_gen IS ?2 AND EXISTS(SELECT 1 FROM attempt_runs ar WHERE ar.workflow_id=?1
 AND CAST(ar.digest AS BLOB)=direct_drives.def_digest) AND NOT EXISTS(SELECT 1 FROM attempt_resolutions WHERE workflow_id=?1 AND generation<>?2)
 FROM direct_drives WHERE workflow_id=?1`, rec.WorkflowID, gen).Scan(&valid); err != nil {
			return false, classifyTxErr("prepared resolution generation", err)
		}
		if !valid || gen != 1 {
			return false, errDirectCorrupt
		}
		return found, nil
	}
	snapshot := func() (bool, error) {
		tx, e := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if e != nil {
			return false, classifyTxErr("prepared resolution snapshot", e)
		}
		defer tx.Rollback() //nolint:errcheck // read only
		return read(tx)
	}
	if found, e := snapshot(); e != nil {
		return ResolutionRecord{}, e
	} else if found {
		return rec, nil
	}
	err := s.directImmediate(ctx, ref.WorkflowID(), nil, func(q directDB) error {
		found, e := read(q)
		if e != nil || found {
			return e
		}
		return insertResolution(ctx, q, &rec, key)
	})
	if errors.Is(err, errRetiredID) || errors.Is(err, errDirectCommit) {
		if found, e := snapshot(); e == nil && found {
			return rec, nil
		} else if e != nil {
			return ResolutionRecord{}, e
		}
	}
	if err != nil && !errors.Is(err, errFullTxCleanup) {
		return ResolutionRecord{}, err
	}
	return rec, nil
}

// replayResolutionTx fills rec from the recorded request for its attempt, if there is one: the same key and decision
// replay it, anything else is ErrConflict.
func replayResolutionTx(ctx context.Context, tx directSQL, rec *ResolutionRecord, key string) (bool, error) {
	var (
		decision, state, requested, seq int64
		stored                          []byte
	)
	err := tx.QueryRowContext(ctx, `SELECT decision, key, state, requested_at, applied_seq FROM attempt_resolutions
		WHERE workflow_id = ? AND node_name = ? AND attempt = ?`, rec.WorkflowID, rec.Node, rec.Attempt).
		Scan(&decision, &stored, &state, &requested, &seq)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, classifyTxErr("resolution request", err)
	}
	if len(stored) != len(key) || subtle.ConstantTimeCompare(stored, []byte(key)) != 1 || decision != int64(rec.Decision) {
		return false, fmt.Errorf("%w: attempt %d of node %q in workflow %q", ErrConflict, rec.Attempt, rec.Node, rec.WorkflowID)
	}
	if state < int64(ResolutionPending) || state > int64(ResolutionSuperseded) || requested <= 0 || seq < 0 ||
		(state == int64(ResolutionApplied)) != (seq > 0) {
		return false, fmt.Errorf("%w: an inconsistent resolution request of node %q", ErrCorruptData, rec.Node)
	}
	rec.State, rec.RequestedAt, rec.AppliedSequence = ResolutionState(state), time.Unix(0, requested).UTC(), uint64(seq) //nolint:gosec // G115: bounded above
	return true, nil
}

// checkResolvableTx checks that a new request may be recorded for attempt of node in id, and returns the binding's
// generation the request is made against.
func checkResolvableTx(ctx context.Context, tx directSQL, id, node string, attempt uint32) (int64, error) {
	var gen, active, rolling, atRest int64
	err := tx.QueryRowContext(ctx, `SELECT r.generation, r.active, COALESCE(w.rolling_back, 0),
		COALESCE(w.attempt_rev = r.committed_rev, 0)
		FROM attempt_runs r LEFT JOIN workflows w ON w.id = r.workflow_id WHERE r.workflow_id = ?`, id).
		Scan(&gen, &active, &rolling, &atRest)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: workflow %q has no durable attempt ledger", ErrNotFound, id)
	}
	if err != nil {
		return 0, classifyTxErr("resolution request", err)
	}
	if active != 1 {
		return 0, fmt.Errorf("%w: workflow %q is retired: start new work under a fresh id", ErrAttemptRunBound, id)
	}
	if atRest != 1 {
		return 0, fmt.Errorf("%w: workflow %q: its journal anchor is missing or not at rest", ErrCorruptData, id)
	}
	if rolling != 0 {
		return 0, fmt.Errorf("%w: workflow %q is rolling back: its unknown outcomes are retained", ErrValidation, id)
	}
	var stopping int
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM work_queue WHERE workflow_id = ?1 AND cancel_requested IS NOT NULL)
		OR EXISTS (SELECT 1 FROM ready_runs WHERE workflow_id = ?1 AND halted = 1)`, id).Scan(&stopping); err != nil {
		return 0, classifyTxErr("resolution request", err)
	}
	if stopping != 0 { // M26 R4d (S4): the cancellation or halt retains its unknown outcomes
		return 0, fmt.Errorf("%w: workflow %q is being cancelled or has halted: its unknown outcomes are retained",
			ErrValidation, id)
	}
	var state, used, reserved, maxA, waiting int64
	var status sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT a.state, a.used, a.reserved, a.max_attempts,
		(SELECT n.status FROM nodes n WHERE n.workflow_id = a.workflow_id AND n.node_name = a.node_name),
		EXISTS (SELECT 1 FROM waits x WHERE x.workflow_id = a.workflow_id AND x.node_name = a.node_name)
		FROM node_attempts a WHERE a.workflow_id = ? AND a.node_name = ?`,
		id, node).Scan(&state, &used, &reserved, &maxA, &status, &waiting)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: workflow %q has no durable attempt state for node %q", ErrNotFound, id, node)
	}
	if err != nil {
		return 0, classifyTxErr("resolution request", err)
	}
	if state != int64(AttemptStateIndeterminateBlocking) || reserved != 0 || used != int64(attempt) || used != maxA ||
		status.String != string(Pending) || waiting != 0 {
		return 0, fmt.Errorf("%w: attempt %d of node %q in workflow %q is not awaiting a resolution", ErrValidation,
			attempt, node, id)
	}
	return gen, nil
}

// pendingResolutionsTx reads id's pending requests: node → attempt.
func pendingResolutionsTx(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, id string) (map[string]uint32, error) {
	// Validate the full pending instruction before projecting it to node and attempt.
	// An unrecognized decision must never be treated as ResolveFailed.
	rows, err := q.QueryContext(ctx, `SELECT q.node_name, q.attempt,
		q.decision = ? AND q.applied_seq = 0 AND q.requested_at > 0
		AND typeof(q.key) = 'blob' AND length(q.key) BETWEEN 1 AND ?
		AND EXISTS (SELECT 1 FROM attempt_runs r WHERE r.workflow_id = q.workflow_id
		    AND r.active = 1 AND r.generation = q.generation)
		FROM attempt_resolutions q WHERE q.workflow_id = ? AND q.state = ?`,
		ResolveFailed, MaxResolutionKeyBytes, id, ResolutionPending)
	if err != nil {
		return nil, classifyTxErr("resolution requests", err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	out := make(map[string]uint32)
	for rows.Next() {
		var (
			node    string
			attempt int64
			valid   bool
		)
		if err := rows.Scan(&node, &attempt, &valid); err != nil {
			return nil, classifyTxErr("resolution requests", err)
		}
		if attempt < 1 || attempt > MaxDurableAttempts {
			return nil, fmt.Errorf("%w: a resolution request of node %q names attempt %d", ErrCorruptData, node, attempt)
		}
		if _, duplicate := out[node]; duplicate || !valid {
			return nil, fmt.Errorf("%w: invalid pending resolution for node %q", ErrCorruptData, node)
		}
		out[node] = uint32(attempt) //nolint:gosec // G115: bounded above
	}
	if err := rows.Err(); err != nil {
		return nil, classifyTxErr("resolution requests", err)
	}
	return out, nil
}

// sameResolutions reports whether two pending-request sets are equal.
func sameResolutions(a, b map[string]uint32) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}
