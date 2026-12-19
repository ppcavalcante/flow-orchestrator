package workflow

// Typed refusal reasons for the SPECIFIC-run drives (RunSpecific/ClaimSpecific and their ForHost variants),
// requested by codex-dojo (2026-09-24). A request for ONE run that cannot be claimed now says why instead of a
// silent ran=false: absent, terminal, bound to another host (or generic vs host-bound mismatch), held by a live
// owner, or of a type this worker has not registered. A cap refusal is the separate *CapacityError
// (ErrAtCapacity). RunNext/ClaimNext/Pool are unchanged: for an any-row scan "nothing admissible now" is the
// backoff signal, not an error.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Refusal sentinels for errors.Is. Each is returned wrapped in a *RunRefusedError carrying the details.
var (
	// ErrRunNotFound: no work_queue row has that id. It also matches the store's ErrNotFound.
	ErrRunNotFound = fmt.Errorf("%w: requested run does not exist", ErrNotFound)
	// ErrRunTerminal: the run is already done, failed or cancelled; it is never re-executed.
	ErrRunTerminal = errors.New("requested run is terminal")
	// ErrRunBoundElsewhere: the run's host binding does not match the request — a generic request for a
	// host-bound run, or a host request for a generic run or another host's run.
	ErrRunBoundElsewhere = errors.New("requested run is bound to a different host")
	// ErrRunClaimed: another owner holds a LIVE lease on the run (it is running, or parked and not yet lapsed).
	ErrRunClaimed = errors.New("requested run is claimed by a live owner")
	// ErrRunTypeNotRegistered: this worker's registry does not build the run's type; it is left pending for a
	// worker that does.
	ErrRunTypeNotRegistered = errors.New("requested run's type is not registered by this worker")
	// ErrRunNotDue: the run is parked waiting for a durable retry, a timer, an external wait or a resolution request,
	// and none is due yet (M26 R4d-2). It is claimable once one is, or once it is cancelled.
	ErrRunNotDue = errors.New("requested run is parked and not yet due")
)

// RunRefusedError is the typed reason a specific run could not be claimed. It unwraps to one of the Err* refusal
// sentinels above. Fields beyond WorkflowID are filled when the row exists.
type RunRefusedError struct {
	WorkflowID string
	Reason     error  // one of ErrRunNotFound, ErrRunTerminal, ErrRunBoundElsewhere, ErrRunClaimed, ErrRunTypeNotRegistered, ErrRunNotDue
	Type       string // the run's dispatch type
	State      string // the run's work_queue state
	OwnerHost  string // the run's host binding ("" = generic)
	Owner      string // the live lease owner, for ErrRunClaimed
}

func (e *RunRefusedError) Error() string {
	msg := fmt.Sprintf("run %q refused: %v", e.WorkflowID, e.Reason)
	if e.State != "" {
		msg += fmt.Sprintf(" (state=%s type=%s owner_host=%q", e.State, e.Type, e.OwnerHost)
		if e.Owner != "" {
			msg += fmt.Sprintf(" owner=%q", e.Owner)
		}
		msg += ")"
	}
	return msg
}

// Unwrap makes errors.Is(err, <sentinel>) hold.
func (e *RunRefusedError) Unwrap() error { return e.Reason }

// specificRefusal explains why the requested run `wf` was not claimed by a specific-run scan that found nothing,
// reading the row inside the SAME claim txn. ok=false when no known reason applies (the caller then keeps ErrNoWork). Cold path: only reached after a specific request came back empty.
func (s *SQLiteStore) specificRefusal(ctx context.Context, tx *sql.Tx, wf, host string, typeFilter []string, now int64, readyCap int) (re *RunRefusedError, ok bool, err error) {
	var (
		typ, state             string
		ownerHost, leaseBy     sql.NullString
		expiry                 sql.NullInt64
		readyNeeds, retry      sql.NullInt64
		timedPark, closed, due bool
	)
	err = tx.QueryRowContext(ctx,
		`SELECT q.type, q.state, q.owner_host, l.owner_id, l.expiry, r.capability, r.retry,
		        q.park_reason IS NOT NULL,
		        EXISTS (SELECT 1 FROM work_queue WHERE work_queue.workflow_id = q.workflow_id AND `+timedParkClosed+`),
		        EXISTS (SELECT 1 FROM work_queue WHERE work_queue.workflow_id = q.workflow_id AND `+timedParkWake+`)
		 FROM work_queue q LEFT JOIN leases l ON l.workflow_id = q.workflow_id
		 LEFT JOIN ready_runs r ON r.workflow_id = q.workflow_id
		 WHERE q.workflow_id = ?`, now, now, wf).Scan(&typ, &state, &ownerHost, &leaseBy, &expiry, &readyNeeds, &retry, &timedPark, &closed, &due)
	if errors.Is(err, sql.ErrNoRows) {
		return &RunRefusedError{WorkflowID: wf, Reason: ErrRunNotFound}, true, nil
	}
	if err != nil {
		return nil, false, classifyTxErr("specific refusal read", err)
	}
	re = &RunRefusedError{WorkflowID: wf, Type: typ, State: state, OwnerHost: ownerHost.String}
	switch {
	case state == wqDone || state == wqFailed || state == wqCancelled:
		re.Reason = ErrRunTerminal
	case readyNeeds.Valid && readyNeeds.Int64 > int64(readyCap): // M26 R3d-2a: a queued ready run this caller cannot drive
		re.Reason = ErrReadyRunManaged
	case retry.Valid && retry.Int64 != 0 && !queuedRetryDispatch: // M26 R4d: a queued durable run this binary cannot drive yet
		re.Reason = ErrReadyRunManaged
	case ownerHost.String != host: // generic request ("") vs bound row, or host request vs generic/other host
		re.Reason = ErrRunBoundElsewhere
	case timedPark && len(typeFilter) > 0 && !containsString(typeFilter, typ):
		re.Reason = ErrRunTypeNotRegistered
	case timedPark && !closed:
		return nil, false, fmt.Errorf("%w: inconsistent timed park of %q", ErrCorruptData, wf)
	case timedPark && !due: // M26 R4d-2: a released timed park waits for its wake
		re.Reason = ErrRunNotDue
	case state == wqClaimed && expiry.Valid && expiry.Int64 >= now:
		re.Reason, re.Owner = ErrRunClaimed, leaseBy.String
	case len(typeFilter) > 0 && !containsString(typeFilter, typ):
		re.Reason = ErrRunTypeNotRegistered
	default:
		return nil, false, nil // no known reason (e.g. a corrupt row the scan skips) → ErrNoWork
	}
	return re, true, nil
}

func containsString(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
