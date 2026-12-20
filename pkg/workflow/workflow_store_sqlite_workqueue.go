package workflow

// M17 ph80 — the durable work-queue substrate on SQLiteStore (DF-1): Enqueue + the atomic ClaimNext
// + CAS-guarded terminal transitions. This is the Tier-1 dispatch primitive — a pool of worker
// processes shares one .db file, each ClaimNext()ing the oldest pending row of a matching type and
// driving it. It rides the M16 fencing CAS orthogonally: ClaimNext claims the durable `leases` row
// (the sole safety arbiter, unchanged) inside the SAME BEGIN IMMEDIATE txn as the work_queue scan +
// state flip (constraint C1 — scan → claim → flip is ONE atomic txn, so N contenders never
// double-claim). The work_queue table is additive; shipped tables + the FB format are untouched.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNoWork — ClaimNext found no claimable row (empty queue, or none matched the type filter, or the
// whole pending set was contended away). A poller backs off on this (ph82); it is NOT an error
// condition, so it is errors.Is-distinguishable from ErrIO/ErrBusy (a transient fault a poller
// retries) — a poller sleeps on ErrNoWork but retries on ErrBusy.
var ErrNoWork = errors.New("no claimable work in the queue")

// WorkItem is a claimed queue entry returned by ClaimNext: the workflow to drive, its dispatch type,
// the opaque caller payload, and the M16 fencing token the claim was granted under (the executor
// checkpoints through the same store instance's tokenState — see WithMultiProcessLocker).
type WorkItem struct {
	WorkflowID string
	Type       string
	Input      []byte
	Token      FencingToken
	// ParentID / ParentSignal (M19 ph94) carry a sub-workflow child's PARENT mailbox address (the
	// parent WorkflowID + the completion-signal name), set by EnqueueSubWorkflow. Both "" for a plain
	// M17 dispatch (no parent) → RunNext emits no completion signal. Engine-set (not from the input
	// BLOB), so an attacker-controlled input can never forge the completion target.
	ParentID     string
	ParentSignal string
	// Depth (M19 ph95) is the sub-workflow NESTING depth this item runs at — engine-set at
	// EnqueueSubWorkflow (parent_depth+1), 0 for a plain M17 dispatch. RunNext seeds the child's
	// drive-stack to this depth so a type-ref chain is bounded by the ceiling across the dispatch.
	Depth int
	// childVersion (M26 R8) is the definition version a queued child's parent pinned ("" = unpinned);
	// RunNext refuses to drive a definition of any other version.
	childVersion string
	// claimSeq (M26 R6) is the claim's dispatch-receipt sequence.
	claimSeq uint64
	// A guarded dispatch starts its budget after pre-claim maintenance.
	guardAnchor time.Time
	// slot (M26 R2) is the Created decision of the schedule slot that enqueued this run (nil for a run no schedule
	// fired), resolved inside the claim transaction; RunNext hands it to the drive (ScheduledSlot).
	slot *SlotDecision
	// managed (M26 R3d-2c) is set when the claimed row was a queued ready run at the claim: dispatch routes it to the
	// queue drive, never the level ladder.
	managed bool
}

// Enqueue durably submits workflowID for dispatch as a `pending` work_queue row of the given type.
// IDEMPOTENT + DETECTABLE (DEC-M17-REENQUEUE): INSERT … ON CONFLICT(workflow_id) DO NOTHING, and it
// returns queued=true iff a new row was inserted. A re-submit of ANY existing id (pending, claimed,
// or a terminal done/failed/cancelled) is a VISIBLE no-op — queued=false, the existing row byte-
// unchanged (a `failed` id stays `failed`) — never a silent black hole. input may be nil.
func (s *SQLiteStore) Enqueue(workflowID, typ string, input []byte) (queued bool, err error) {
	if err := s.rawEntry(context.Background(), workflowID); err != nil {
		return false, err
	}
	if !s.dur.mp {
		return false, fmt.Errorf("%w: Enqueue requires a multi-process store (WithMultiProcess)", ErrValidation)
	}
	if err := validateWorkflowID(workflowID); err != nil {
		return false, err
	}
	if typ == "" {
		return false, fmt.Errorf("%w: Enqueue requires a non-empty type", ErrValidation)
	}
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := unixNanoNow() // NOT the lease clock — enqueue is not a lease op (keeps clock injection scoped to leases)
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO work_queue(workflow_id, type, input, enqueued_at, state, attempts, updated_at)
		 VALUES (?,?,?,?, 'pending', 0, ?)
		 ON CONFLICT(workflow_id) DO NOTHING`,
		workflowID, typ, input, now, now)
	if err != nil {
		return false, classifyAdmissionWriteErr("enqueue", err) // key-required trigger → ErrBusinessKeyRequired; BUSY → ErrBusy; else ErrIO.
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("%w: enqueue rows: %w", ErrIO, err)
	}
	return n == 1, nil // 1 = a new pending row landed; 0 = the id already existed (visible no-op).
}

// EnqueueSubWorkflow is Enqueue for a SUB-WORKFLOW child (M19 ph94): it durably submits childID with the
// parent's mailbox address (parentID = the parent WorkflowID, parentSig = the completion-signal name) set
// ATOMICALLY on the pending row's engine-set control columns (parent_id/parent_signal). When the child
// terminalizes, RunNext delivers a completion signal to parentID's mailbox under parentSig; a plain Enqueue
// (NULL parent columns) emits none. Idempotent + detectable like Enqueue (ON CONFLICT DO NOTHING). The
// parent address lives in the CONTROL plane, never the input BLOB — attacker-controlled input cannot forge
// the completion target (DEC-P94-PARENT-ADDRESS-COLUMN). parentID/parentSig must be non-empty (a sub-workflow
// child by definition has a parent).
func (s *SQLiteStore) EnqueueSubWorkflow(childID, typ string, input []byte, parentID, parentSig string, depth int) (queued bool, err error) {
	return s.enqueueSubWorkflow(childID, typ, input, parentID, parentSig, depth, "", nil, false, nil)
}

// enqueueSubWorkflow is EnqueueSubWorkflow with an optional pinned child definition version (M26 R8). A pinned
// insert enables featureChildVersion in the same transaction — only when it inserted the row — so an M26
// binary that cannot check pins refuses to open the store from then on.
func (s *SQLiteStore) enqueueSubWorkflow(childID, typ string, input []byte, parentID, parentSig string, depth int,
	childVersion string, conds []fenceCond, ready bool, gate func() error) (queued bool, err error) {
	if err := s.rawEntry(context.Background(), childID); err != nil {
		return false, err
	}
	if err := s.rawEntry(context.Background(), parentID); err != nil {
		return false, err
	}
	if !s.dur.mp {
		return false, fmt.Errorf("%w: EnqueueSubWorkflow requires a multi-process store (WithMultiProcess)", ErrValidation)
	}
	if err := validateWorkflowID(childID); err != nil {
		return false, err
	}
	if typ == "" {
		return false, fmt.Errorf("%w: EnqueueSubWorkflow requires a non-empty type", ErrValidation)
	}
	if err := validateWorkflowID(parentID); err != nil {
		return false, fmt.Errorf("%w: invalid parent id: %w", ErrValidation, err)
	}
	if parentSig == "" {
		return false, fmt.Errorf("%w: EnqueueSubWorkflow requires a non-empty parent signal name", ErrValidation)
	}
	if depth < 0 {
		return false, fmt.Errorf("%w: EnqueueSubWorkflow depth must be non-negative", ErrValidation)
	}
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := unixNanoNow()
	var pin any // NULL = unpinned
	if childVersion != "" {
		pin = childVersion
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, classifyTxErr("enqueue subworkflow begin", err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	// M26 R3: a parent drive enqueues its child only while every condition it runs under still holds.
	if gate != nil { // M26 R5a-1: the parent drive's lease assurance (checked again before COMMIT)
		if err := gate(); err != nil {
			return false, err
		}
	}
	if err := s.checkLiveCondsLocked(ctx, tx, conds); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO work_queue(workflow_id, type, input, enqueued_at, state, attempts, updated_at, parent_id, parent_signal, depth, child_version)
		 VALUES (?,?,?,?, 'pending', 0, ?, ?, ?, ?, ?)
		 ON CONFLICT(workflow_id) DO NOTHING`,
		childID, typ, input, now, now, parentID, parentSig, depth, pin)
	if err != nil {
		return false, classifyAdmissionWriteErr("enqueue subworkflow", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("%w: enqueue subworkflow rows: %w", ErrIO, err)
	}
	if n == 1 && childVersion != "" {
		if ferr := enableEngineFeature(ctx, tx, featureChildVersion); ferr != nil {
			return false, ferr
		}
	}
	if n == 1 && ready { // M26 R3d-2d: a ready child is bound in its own enqueue — never an ON CONFLICT winner
		if berr := bindReadyChildLocked(ctx, tx, childID, childVersion != ""); berr != nil {
			return false, berr
		}
	}
	if gate != nil {
		if err := gate(); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, classifyTxErr("enqueue subworkflow commit", err)
	}
	return n == 1, nil
}

// EnqueueForHost is Enqueue for a DESIGNATED-HOST run (M25 §14.B2): it durably submits workflowID with its
// `owner_host` binding set ATOMICALLY on the pending row — so admission == enqueue and there is NO theft window
// (a generic ClaimNext excludes host-bound rows; only ClaimNextForHost(host) may claim OR reclaim it). Idempotent
// + detectable like Enqueue (ON CONFLICT DO NOTHING). `host` must be non-empty; the run is otherwise an ordinary
// dispatch (same shared caps, same-store token-bound execution/checkpoints, cancellation, bounded retries and
// durable terminal/recovery semantics). Requires mp mode.
func (s *SQLiteStore) EnqueueForHost(workflowID, typ string, input []byte, host string) (queued bool, err error) {
	if err := s.rawEntry(context.Background(), workflowID); err != nil {
		return false, err
	}
	if !s.dur.mp {
		return false, fmt.Errorf("%w: EnqueueForHost requires a multi-process store (WithMultiProcess)", ErrValidation)
	}
	if err := validateWorkflowID(workflowID); err != nil {
		return false, err
	}
	if typ == "" {
		return false, fmt.Errorf("%w: EnqueueForHost requires a non-empty type", ErrValidation)
	}
	if host == "" {
		return false, fmt.Errorf("%w: EnqueueForHost requires a non-empty host (use Enqueue for a generic run)", ErrValidation)
	}
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := unixNanoNow()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO work_queue(workflow_id, type, input, enqueued_at, state, attempts, updated_at, owner_host)
		 VALUES (?,?,?,?, 'pending', 0, ?, ?)
		 ON CONFLICT(workflow_id) DO NOTHING`,
		workflowID, typ, input, now, now, host)
	if err != nil {
		return false, classifyAdmissionWriteErr("enqueue for host", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("%w: enqueue-for-host rows: %w", ErrIO, err)
	}
	return n == 1, nil
}

// wqStates — the terminal set (never re-claimed; the C2 infinite-reclaim guard lives in ClaimNext's
// `WHERE state='pending'` scan, but these name the lifecycle for the transition methods).
const (
	wqPending   = "pending"
	wqClaimed   = "claimed"
	wqDone      = "done"
	wqFailed    = "failed"
	wqCancelled = "cancelled"
)

// queueTerminalState reports a queue-dispatched child's LIFECYCLE authority for the ph94 parked-await
// gate (DEC-P94-QUEUE-TERMINAL-AUTHORITY). For a queue child the `work_queue` row IS its lifecycle
// record by M17's design (state ∈ pending|claimed|done|failed|cancelled), so the parked-await gate
// consults the row — not just the journal — to decide terminal-ness. Returns (state, exists): a child
// with NO row (a manual-signal ph92 child) yields exists=false, and the caller falls back to the
// journal-gate (ph92 behavior byte-unchanged). Read-only, under s.mu — no lifecycle mutation.
func (s *SQLiteStore) queueTerminalState(childID string) (state string, exists bool, err error) {
	if verr := validateWorkflowID(childID); verr != nil {
		return "", false, verr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.db.QueryRowContext(context.Background(),
		`SELECT state FROM work_queue WHERE workflow_id=?`, childID).Scan(&state)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil // no queue row → not a queue-dispatched child → journal-gate applies.
	case err != nil:
		return "", false, classifyTxErr("queueterminalstate", err)
	}
	return state, true, nil
}

// queueChildTypeInput reads the DURABLE queued TYPE + input for a child id (exists=false when there is
// no row). Both are authoritative for a queued child once it exists: a parent re-drive reconstructs from
// THESE and refuses a conflicting candidate (a changed type OR, for an input-aware child, a changed
// input) rather than silently reinterpreting the child (C9). Mirrors queueTerminalState's not-found handling.
func (s *SQLiteStore) queueChildTypeInput(childID string) (typ string, input []byte, childVersion string, exists bool, err error) {
	if verr := validateWorkflowID(childID); verr != nil {
		return "", nil, "", false, verr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var pin sql.NullString
	err = s.db.QueryRowContext(context.Background(),
		`SELECT type, input, child_version FROM work_queue WHERE workflow_id=?`, childID).Scan(&typ, &input, &pin)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil, "", false, nil // no queue row yet → the caller enqueues fresh.
	case err != nil:
		return "", nil, "", false, classifyTxErr("queuechildtypeinput", err)
	}
	return typ, input, pin.String, true, nil
}

// queueChildMeta is the durable identity of a queued child (M26 R3d-2d): its type, input, pin, parent address and
// ready capability (0 = not a queued ready run). exists=false when there is no row.
type queueChildMeta struct {
	typ, childVersion   string
	input               []byte
	parentID, parentSig string
	capability          int
	exists              bool
}

func (s *SQLiteStore) readQueueChildMeta(childID string) (queueChildMeta, error) {
	if verr := validateWorkflowID(childID); verr != nil {
		return queueChildMeta{}, verr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var m queueChildMeta
	var pin, pid, psig sql.NullString
	var capability sql.NullInt64
	err := s.db.QueryRowContext(context.Background(),
		`SELECT q.type, q.input, q.child_version, q.parent_id, q.parent_signal, r.capability
		 FROM work_queue q LEFT JOIN ready_runs r ON r.workflow_id = q.workflow_id WHERE q.workflow_id=?`, childID).
		Scan(&m.typ, &m.input, &pin, &pid, &psig, &capability)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return queueChildMeta{}, nil
	case err != nil:
		return queueChildMeta{}, classifyTxErr("queuechildmeta", err)
	}
	m.childVersion, m.parentID, m.parentSig, m.capability, m.exists = pin.String, pid.String, psig.String, int(capability.Int64), true
	return m, nil
}

// buildTypeFilter renders the optional `AND type IN (?,?,…)` clause + its args for a ClaimNext scan.
// Empty filter → no clause (claim any type). The values are ?-bound (never concatenated).
func buildTypeFilter(typeFilter []string) (clause string, args []interface{}) {
	if len(typeFilter) == 0 {
		return "", nil
	}
	ph := make([]string, len(typeFilter))
	args = make([]interface{}, len(typeFilter))
	for i, t := range typeFilter {
		ph[i] = "?"
		args[i] = t
	}
	return " AND type IN (" + strings.Join(ph, ",") + ")", args
}

// ClaimNext atomically claims the oldest claimable work item for ownerID (optionally filtered to the
// given types) and returns it, or ErrNoWork if none is claimable. C1 — the WHOLE operation is ONE
// BEGIN IMMEDIATE txn: scan the oldest pending row → claimLocked the M16 fencing lease for it →
// flip work_queue.state pending→claimed (CAS-guarded) → commit. N worker processes contend on the
// one write lock, so exactly one claims any given row; a terminal row is NEVER returned (the
// `state='pending'` scan filter — C2). Requires mp mode.
func (s *SQLiteStore) ClaimNext(ownerID string, typeFilter ...string) (WorkItem, error) {
	return s.claimNext(ownerID, "", "", typeFilter, readyCapNone)
}

// ClaimNextForHost is ClaimNext scoped to a DESIGNATED HOST (M25 §14.B2): it claims (and reclaims) ONLY rows
// bound to `host` (owner_host = host), and NEVER generic or other-host rows — so the host drive drives its OWN
// designated work and substitutes no other queued work. Symmetrically, the generic ClaimNext EXCLUDES every
// host-bound row (owner_host IS NULL), so a generic worker can never steal host-bound work. Reclaim is
// host-scoped too: a lapsed host-bound row is reclaimable ONLY by its host, so a dead host's work is never
// silently executed elsewhere (its durable owner_host identity persists until the same host returns). Same
// shared caps + fencing + lifecycle as ClaimNext. `host` must be non-empty. This claims the host's OLDEST
// eligible row (host-scoped FIFO); to drive a SPECIFIC requested run use ClaimSpecificForHost.
func (s *SQLiteStore) ClaimNextForHost(ownerID, host string, typeFilter ...string) (WorkItem, error) {
	if host == "" {
		return WorkItem{}, fmt.Errorf("%w: ClaimNextForHost requires a non-empty host (use ClaimNext for generic work)", ErrValidation)
	}
	return s.claimNext(ownerID, host, "", typeFilter, readyCapNone)
}

// ClaimSpecificForHost claims the SPECIFICALLY REQUESTED run `workflowID` through the same atomic host-bound,
// capped, fenced claim as ClaimNextForHost — and NOTHING ELSE (M25 §14.B2, B2-SEC-1). It fails CLOSED with
// ErrNoWork (never a fallback to other work) when the requested row is: absent, terminal, not bound to `host`
// (bound elsewhere or generic), claimed-live under another owner, or currently over a shared cap. It validates
// the requested row's durable host binding by construction — the `owner_host = host` predicate means a row
// bound to a different host (or unbound) simply is not claimable here. Reclaim of a lapsed host-bound row is
// supported (host-scoped, like ClaimNextForHost). `host` and `workflowID` must be non-empty. The one exception to
// ErrNoWork: a run refused ONLY by a cap returns a typed *CapacityError (errors.Is ErrAtCapacity) naming why.
func (s *SQLiteStore) ClaimSpecificForHost(ownerID, host, workflowID string) (WorkItem, error) {
	if host == "" {
		return WorkItem{}, fmt.Errorf("%w: ClaimSpecificForHost requires a non-empty host", ErrValidation)
	}
	if err := validateWorkflowID(workflowID); err != nil {
		return WorkItem{}, err
	}
	return s.claimNext(ownerID, host, workflowID, nil, readyCapNone)
}

// ClaimSpecific claims the SPECIFICALLY REQUESTED GENERIC (unbound) run `workflowID` through the same atomic,
// capped, fenced claim as ClaimNext — and NOTHING ELSE. It is the generic counterpart of ClaimSpecificForHost:
// the `owner_host IS NULL` predicate (host=="") means only an UNBOUND row is claimable, and the `workflow_id`
// predicate narrows the scan to that single row, so an unavailable requested run fails CLOSED with ErrNoWork
// (never a fallback to other work) when it is: absent, terminal, HOST-BOUND (use ClaimSpecificForHost for those),
// claimed-live under another owner, or currently over a shared cap. Reclaim of a lapsed generic row is supported.
// `workflowID` must be non-empty. (A run refused ONLY by a cap returns a typed *CapacityError, errors.Is
// ErrAtCapacity, instead of ErrNoWork.) This completes the claim matrix (generic/host × oldest/specific); it lets a
// worker drive exactly the pending generic rows it admitted (e.g. by a frozen per-run policy) and leave the rest
// pending+untouched, without the RunNext-oldest-then-MarkForRetry churn that inflates `attempts`.
func (s *SQLiteStore) ClaimSpecific(ownerID, workflowID string) (WorkItem, error) {
	if err := validateWorkflowID(workflowID); err != nil {
		return WorkItem{}, err
	}
	return s.claimNext(ownerID, "", workflowID, nil, readyCapNone)
}

// claimNext is the shared claim body. host=="" is a GENERIC claim (owner_host IS NULL — every pre-B2 row, so
// byte-behavior-unchanged); host!="" is a HOST-SCOPED claim (owner_host = host). wantID!="" narrows the scan to
// the single requested row (workflow_id = wantID), so an unavailable/at-cap/terminal/other-host requested row
// yields ErrNoWork with NO fallback to other work (B2-SEC-1). These predicates are the ONLY difference between
// the forms — the scan/claim/flip/cap/fencing machinery is identical.
//
// readyCap is the caller's ready dispatch capability (M26 R3d-2a): a managed ready run that needs more is neither
// claimed nor reclaimed, nor cancel-terminalized here (a specific request for it is refused with ErrReadyRunManaged).
// The raw public claims pass readyCapNone. A managed run that is claimed is claimed under the ready discriminator and
// never takes the factory-free cancel shortcut: its cancellation is decided by its queue drive.
func (s *SQLiteStore) claimNext(ownerID, host, wantID string, typeFilter []string, readyCap int) (WorkItem, error) {
	if err := s.rawEntry(context.Background(), wantID); err != nil {
		return WorkItem{}, err
	}
	if !s.dur.mp {
		return WorkItem{}, fmt.Errorf("%w: ClaimNext requires a multi-process store (WithMultiProcess)", ErrValidation)
	}
	if ownerID == "" {
		return WorkItem{}, fmt.Errorf("%w: ClaimNext requires a non-empty ownerID", ErrValidation)
	}
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()

	// Commit repairs separately so even an empty claim poll keeps its repairs.
	if readyCap >= readyCapQueue {
		if err := s.repairTimedParksLocked(ctx); err != nil {
			return WorkItem{}, err
		}
	}
	var guardAnchor time.Time
	if s.guardEvery > 0 {
		guardAnchor = s.monoNow()
	}
	tx, err := s.db.BeginTx(ctx, nil) // IMMEDIATE (mp DSN) → the write lock spans scan+claim+flip.
	if err != nil {
		return WorkItem{}, classifyTxErr("claimnext begin", err)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback() //nolint:errcheck,gosec // best-effort; the real error is already returned
		}
	}()

	typeClause, typeArgs := buildTypeFilter(typeFilter)
	// HOST BINDING (M25 §14.B2): a generic claim sees ONLY unbound rows (owner_host IS NULL — every pre-B2
	// row, so unchanged); a host-scoped claim sees ONLY its own bound rows (owner_host = host). This one
	// predicate both closes the theft window (generic can't take host-bound work) and keeps a host drive from
	// substituting other queued work. Its bind (if any) follows the reclaim-expiry bind and precedes type/exclude.
	hostClause := " AND owner_host IS NULL"
	var hostArgs []interface{}
	if host != "" {
		hostClause = " AND owner_host = ?"
		hostArgs = []interface{}{host}
	}
	// SPECIFIC-RUN SELECTION (M25 §14.B2, B2-SEC-1): narrow the scan to the single requested row. Composed with
	// the state/host/cap predicates, an unavailable requested row (terminal, other-host, at-cap, claimed-live)
	// matches nothing → ErrNoWork, with NO fallback to other work. Its bind follows the host bind in text order.
	wantClause := ""
	var wantArgs []interface{}
	if wantID != "" {
		wantClause = " AND workflow_id = ?"
		wantArgs = []interface{}{wantID}
	}

	// A claimed workflow_id is excluded from the RE-SCAN on a rare ErrClaimLost (a scanned pending row
	// whose lease is momentarily LIVE under another owner — a lapsed-then-relive edge). The re-scan
	// stays INSIDE this same IMMEDIATE txn (the write lock is held → a stable snapshot → no interleave),
	// so C1 is preserved. Bounded by the pending-set size; exhausted → ErrNoWork.
	// M17 ph82 (DISP-05): the scan is BROADENED to also discover lapsed-`claimed` rows (re-claim-after-
	// death). A `claimed` row is a reclaim candidate iff its lease has LAPSED — `expiry < now` in the
	// `leases` table (the LIVENESS heuristic, DEC-M16-D3). This is a CANDIDATE filter only; `claimLocked`
	// below is the SAFETY arbiter (a row whose lease is LIVE under another owner → ErrClaimLost → skip).
	// A LIVE-lease `claimed` row fails the EXISTS predicate → never offered → never stolen.
	//
	// The expiry comparison reads s.nowNanos() — the injected LEASE clock (DEC-M16-D3), the SAME clock
	// leaseExpiryNanos() writes expiry through. It is NOT unixNanoNow() (the enqueue/flip wall clock): a
	// FakeClock test advances THIS clock to lapse a lease deterministically, and the scan must see it.
	reclaimNow := s.nowNanos()
	var maturedClause string
	var maturedArgs []any
	if readyCap >= readyCapQueue {
		var err error
		maturedClause, maturedArgs, err = s.maturedParksLocked(ctx, tx)
		if err != nil {
			return WorkItem{}, err
		}
	}
	var tried []string
	var capRefusal *CapacityError // set only when a SPECIFIC requested run (wantID) is refused by a cap
	cancelledAny := false         // M18 ph87: true once a reclaim-terminalize-cancelled has run in this txn (BLOCKER-2)
	for {
		excludeClause, excludeArgs := buildNotInFilter(tried)
		scanSQL := `SELECT workflow_id, type, input, state, parent_id, parent_signal, depth, parked, cancel_requested, child_version, park_reason IS NOT NULL,
		                   EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = work_queue.workflow_id) FROM work_queue
		            WHERE (workflow_id NOT GLOB 'wf-drive-*' OR NOT EXISTS
                      (SELECT 1 FROM drive_namespace n WHERE n.workflow_id=work_queue.workflow_id AND n.kind=2))
                    AND ((state='pending' AND park_reason IS NULL)
		                   OR (state='claimed' AND park_reason IS NULL
		                       AND EXISTS (SELECT 1 FROM leases l
		                                   WHERE l.workflow_id = work_queue.workflow_id AND l.expiry < ?
		                                     AND (l.owner_id <> '' OR NOT EXISTS
		                                         (SELECT 1 FROM ready_runs r WHERE r.workflow_id = l.workflow_id AND r.retry = 1))))
		                   OR (` + timedParkClosed + ` AND (` + timedParkWake + maturedClause + `)))
		              AND NOT EXISTS (SELECT 1 FROM ready_runs r WHERE r.workflow_id = work_queue.workflow_id AND r.capability > ?)` +
			hostClause + wantClause + typeClause + excludeClause + `
		            ORDER BY enqueued_at LIMIT 1`
		// Bind order follows the SQL text: reclaim-expiry (`?` in the EXISTS) FIRST, then two wake instants and the
		// matured runs (R4d-2b), the capability (a retry row needs the queue's), then the host, specific-run, type and exclusion filters.
		scanArgs := []any{reclaimNow, reclaimNow, reclaimNow}
		scanArgs = append(scanArgs, maturedArgs...)
		scanArgs = append(scanArgs, readyCap)
		for _, args := range [][]any{hostArgs, wantArgs, typeArgs, excludeArgs} {
			scanArgs = append(scanArgs, args...)
		}

		var (
			wf, typ, state         string
			input                  []byte
			parentID, parentSignal sql.NullString // M19 ph94: NULL for a plain M17 dispatch (no parent)
			depthCol               sql.NullInt64  // M19 ph95: scanned defensively — a NULL is corruption, NOT a silent 0
			parkedCol              sql.NullInt64  // M20 ph98: NULL = running-slot / plain-pending; set = this reclaim candidate is a parked child re-driving
			cancelReqCol           sql.NullInt64  // M18 ph87: set = an operator cancel is pending → this row will be TERMINALIZED, not run (cap-exempt)
			childVersionCol        sql.NullString // M26 R8: the pinned child definition version (NULL = unpinned)
			timed, managed         bool           // timed park, managed ready run this caller is capable of driving
		)
		//nolint:gosec // G701: only fixed clauses and placeholders are appended. All values are bound
		scanErr := tx.QueryRowContext(ctx, scanSQL, scanArgs...).Scan(&wf, &typ, &input, &state, &parentID, &parentSignal, &depthCol, &parkedCol, &cancelReqCol, &childVersionCol, &timed, &managed)
		switch {
		case errors.Is(scanErr, sql.ErrNoRows):
			// A SPECIFIC request that came back empty for a non-cap reason names it (absent / terminal / bound
			// elsewhere / live owner / unregistered type). Read INSIDE the txn, BEFORE any commit below. Cold path;
			// the any-row scan (wantID=="") is unchanged.
			var refusal error
			if capRefusal != nil {
				refusal = capRefusal
			} else if wantID != "" {
				re, known, rErr := s.specificRefusal(ctx, tx, wantID, host, typeFilter, reclaimNow, readyCap)
				if rErr != nil {
					return WorkItem{}, rErr
				}
				if known {
					refusal = re
				}
			}
			// No runnable item. BUT if this txn terminalized any cancel-set reclaim rows (BLOCKER-2), we
			// MUST COMMIT so those `cancelled` flips persist — otherwise the defer-rollback discards them and
			// the crashed-while-cancel-pending row strands in `claimed` limbo (the exact bug the resolution
			// closes). Commit-then-ErrNoWork on that path; plain ErrNoWork (rollback, nothing to persist) else.
			if cancelledAny {
				if cErr := tx.Commit(); cErr != nil {
					return WorkItem{}, classifyTxErr("claimnext cancel-commit", cErr)
				}
				committed = true
			}
			if refusal != nil {
				return WorkItem{}, refusal // a typed reason, not a silent ErrNoWork.
			}
			return WorkItem{}, ErrNoWork // empty / no-match / whole claimable set contended away (cancelled rows cleaned up).
		case scanErr != nil:
			return WorkItem{}, classifyTxErr("claimnext scan", scanErr)
		}

		// DEFENSIVE DEPTH READ (M19 ph95, DEC-P95-DEPTH-DEFENSIVE-READ + the ph93 NULL-poison lesson): the
		// column is NOT NULL DEFAULT 0, so a legit row is NEVER NULL and is bounded ≤ the ceiling by the
		// enqueue-time refusal. A NULL, a negative, OR a depth beyond maxSubWorkflowDepthCap means schema
		// corruption (a forged/bit-rotted row — the corrupt-store-as-input-TCB, M9). Fail-safe: SKIP the row
		// (tried + continue) so it is never claimed — never read it as a silent 0 (a free ceiling BYPASS), and
		// never feed a huge depth to RunNext's withDepthSeed (F-P95-01: an allocation storm). Skipping instead
		// of returning ErrCorruptData keeps ONE corrupt row from wedging the whole queue (F-P95-03) — the row
		// is simply never claimable (same posture as an unregistered-type row), the rest of the queue flows.
		if !depthCol.Valid || depthCol.Int64 < 0 || depthCol.Int64 > maxSubWorkflowDepthCap {
			tried = append(tried, wf)
			continue
		}
		depth := int(depthCol.Int64)

		// Timed parks can wake without a live owner. Verify the binding inside the same IMMEDIATE transaction.
		// Keep a corrupt park untouched and let the next candidate compete for the slot.
		if timed {
			park, err := readClosedParkTx(ctx, tx, wf)
			if err != nil {
				if !errors.Is(err, ErrCorruptData) || wantID != "" {
					return WorkItem{}, err
				}
				tried = append(tried, wf)
				continue
			}
			// Revalidate all sources, even when a stored wake also matched. Record wall-due
			// attempts before the claim so that a later wall reversal cannot undo this offer.
			if !s.observePark(park, reclaimNow, s.monoNow()) {
				tried = append(tried, wf)
				continue
			}
		}

		// M20 ph98 — CONCURRENCY CAP GATE (DEC-P98-COUNT-IN-TXN, CAP-01..05). Gate a candidate that would
		// NEWLY occupy a RUNNING slot: a `pending` row (about to become claimed∧¬parked) OR a reclaim of a
		// `claimed∧parked` row (a re-driving parked child re-occupies its slot). A reclaim of a plain
		// `claimed∧¬parked` row is SLOT-NEUTRAL (already counted) → never gated (gating it would only reduce
		// liveness with no cap benefit, and it is the cancel-terminalize cleanup path). If the candidate would
		// occupy a slot AND a cap applies AND the running count (EXCLUDING this row) already sits at the limit,
		// SKIP it (tried + continue — BACKPRESSURE, left claimable-later), never claim, never reject (CAP-04).
		//
		// The COUNT is over durable rows INSIDE this BEGIN IMMEDIATE txn (crash-consistent, no counter to
		// desync — [[engineer-fencing-extends-to-derived-state]]: the row-COUNT is the arbiter). Running slot =
		// state='claimed' AND parked IS NULL (DEC-P98-PARKED-COLUMN — a parked child is claimed-but-not-a-slot,
		// so K parked parents awaiting a capped child never deadlock). Unbounded caps ⇒ this whole block is
		// skipped ⇒ the M17 claim path is byte-behavior-unchanged (CAP-05).
		//
		// CANCEL-EXEMPTION (F-P98-CR review, self-caught): a cancel_requested row reclaimed here is about to be
		// TERMINALIZED `cancelled` (the BLOCKER-2 cleanup block below, or runNext's post-claim gate for a requeued
		// pending one), NOT run — it will occupy NO slot. Gating its cleanup on cap availability would STRAND a
		// cancelled parked child's terminalization (and thus its parent's failure-wake) behind a saturated cap. So
		// a cancel-set candidate that is mere cleanup is not cap-gated — it flows straight to claimLocked + the
		// cancel-terminalize path. One whose journal is MID-ROLLBACK is the exception (next comment). (A cancel-set row that is NOT a reclaim target
		// is handled by its live owner's disposition gate, never reaching here.)
		// D1 (2026-09-23): a HOST-SCOPED reclaim of a claimed row is a LAPSED host-bound row (a live one never
		// matches the reclaim scan). Such a row stopped holding a slot when it lapsed (see claimWouldExceedCap),
		// so re-driving it must re-acquire one — never an over-cap reclaim.
		// M26 review: a cancel-set row whose journal is MID-ROLLBACK is NOT cleanup — it is claimed to RUN the rest
		// of its compensation, so it takes a slot like any other run and is cap-gated. That holds in BOTH states: a
		// lapsed claimed row, and a pending one that MarkForRetry requeued mid-rollback (round-4 review).
		cancelRollingBack := false
		if cancelReqCol.Valid {
			rb, rbErr := rollingBack(ctx, tx, wf)
			if rbErr != nil {
				return WorkItem{}, rbErr
			}
			cancelRollingBack = rb
		}
		cancelCleanup := cancelReqCol.Valid && !cancelRollingBack && !managed // a managed run's cancellation is its drive's
		occupiesNewSlot := (state == wqPending || (state == wqClaimed && (parkedCol.Valid || host != ""))) && !cancelCleanup
		if occupiesNewSlot && !s.caps.isUnbounded() {
			overCap, capErr := s.claimWouldExceedCap(ctx, tx, typ, wf, reclaimNow)
			if capErr != nil {
				return WorkItem{}, capErr
			}
			if overCap {
				if wantID != "" && wf == wantID && capRefusal == nil {
					// The SPECIFIC requested run is admissible except for the cap: name why (cold path).
					ce, blocked, rErr := s.capacityRefusal(ctx, tx, typ, wf, reclaimNow)
					if rErr != nil {
						return WorkItem{}, rErr
					}
					if blocked {
						capRefusal = ce
					}
				}
				tried = append(tried, wf) // at cap → skip (backpressure); re-scan the rest in-txn for a runnable item.
				continue
			}
		}

		// Claim the M16 fencing lease for this id INSIDE this txn (the sole safety arbiter, untouched).
		// A lapsed-`claimed` reclaim → claimLocked bumps the token (fencing the dead/stalled owner); a
		// row whose lease re-lived under another owner since the scan → ErrClaimLost → skip.
		token, claimErr := s.claimLockedFresh(ctx, tx, wf, ownerID, true, managed)
		if errors.Is(claimErr, ErrClaimLost) {
			tried = append(tried, wf) // a live foreign lease → skip this id, re-scan the rest in-txn.
			continue
		}
		if claimErr != nil {
			return WorkItem{}, claimErr // ErrIO/ErrBusy from the lease write.
		}

		// RECLAIM-TERMINALIZES-CANCELLED (M18 ph87, BLOCKER-2 — the liveness resolution): a lapsed-`claimed`
		// row (state==wqClaimed here, its owner presumed dead/stalled) whose `cancel_requested` is SET must
		// NOT be re-offered for reclaim (it must never resume) — but also must NOT be excluded from the scan
		// (that would STRAND a crashed-while-cancel-pending row in `claimed` limbo forever = the AF1
		// crash-window class). So we TERMINALIZE it `cancelled` HERE, inside the BEGIN IMMEDIATE txn, under
		// the reclaimer's FRESH bumped token (fencing-clean — the superseded dead owner can't defeat it),
		// then skip it (tried + continue) and re-scan for the next ACTUALLY-runnable item. This closes the
		// limbo AND satisfies never-resume (the row is cancelled, never handed to a worker). A LIVE-lease
		// cancel-set row is NOT matched by the reclaim scan (it needs expiry<now); its owner's own
		// disposition gate (disposeExecErr, BLOCKER-1) handles that case — no overlap.
		if state == wqClaimed {
			var reqTS sql.NullInt64
			if serr := tx.QueryRowContext(ctx, `SELECT cancel_requested FROM work_queue WHERE workflow_id=?`, wf).Scan(&reqTS); serr != nil {
				return WorkItem{}, classifyTxErr("claimnext cancel-check", serr)
			}
			// EXCEPT a run whose journal is MID-ROLLBACK (M26 review): its owner died while compensating. Cancelling
			// it here would leave completed nodes uncompensated and free its business key while their effects
			// stand. It is reclaimed like any lapsed row instead (cap-gated above); the new owner resumes the
			// journal, which finishes the rollback (Execute → finishRollback), and disposeExecErr settles it as for
			// the original owner (cancelled for a cancel-triggered rollback; a failure-triggered one stays failed).
			if reqTS.Valid && !cancelRollingBack && !managed {
				if _, terr := tx.ExecContext(ctx,
					`UPDATE work_queue SET state='cancelled', updated_at=?, wq_rev=wq_rev+1 WHERE workflow_id=? AND state='claimed'`,
					unixNanoNow(), wf); terr != nil {
					return WorkItem{}, classifyTxErr("claimnext cancel-terminalize", terr)
				}
				// M19 ph94 (F-P94-02): this row is a SUB-WORKFLOW child (parent_id set) being terminalized
				// `cancelled` HERE, inside ClaimNext — it never reaches RunNext, so RunNext's completion hook
				// (deliverSubWorkflowCompletion) can NEVER fire for it. Without a wake HERE the parent parks
				// FOREVER on a child that is durably terminal (cancelled). So deliver the completion signal in
				// the SAME txn (a signals INSERT), under the reclaimer's write lock — atomic with the terminal
				// flip, no re-lock (calling DeliverSignal would re-take s.mu → deadlock). Idempotent by sig_id.
				if parentID.Valid && parentID.String != "" {
					sigID := "subworkflow-complete:" + wf
					if _, serr := tx.ExecContext(ctx,
						`INSERT INTO signals(workflow_id, sig_id, name, payload, enqueued_at)
						 VALUES(?, ?, ?, '', ?)
						 ON CONFLICT(workflow_id, sig_id)
						 DO UPDATE SET name=excluded.name, enqueued_at=excluded.enqueued_at`,
						parentID.String, sigID, parentSignal.String, unixNanoNow()); serr != nil {
						return WorkItem{}, classifyTxErr("claimnext cancel-wake-parent", serr)
					}
				}
				cancelledAny = true       // a cancel-terminalize ran → the txn MUST commit even if no runnable item follows.
				tried = append(tried, wf) // cancelled + cleaned up → skip it, re-scan for the next runnable item in-txn.
				continue
			}
		}

		// The flip is SPLIT by the scanned state — both branches bump attempts + updated_at, both keep the
		// C2 "scanned row the flip can't match = corruption" invariant per-case:
		//   - pending → flip pending→claimed, guarded `WHERE state='pending'` (the ph80 C2 guard, unchanged).
		//   - claimed → a RECLAIM: the row STAYS `claimed` (a new owner under a bumped token); bump attempts
		//               + updated_at only, guarded `WHERE state='claimed'`. RunNext's F3 gate then resumes
		//               from the committed frontier (no re-seed, no lost work).
		// In BOTH branches the BEGIN IMMEDIATE write lock serializes every ClaimNext, so nothing mutates this
		// row between the scan and the flip — a 0-row flip is an INVARIANT VIOLATION (a broken scan filter
		// surfacing a row whose state disagrees). Surfacing it (not silently recovering) is what lets the C2
		// and reclaim seed-breaks REDDEN instead of the guard masking them.
		var (
			res   sql.Result
			upErr error
		)
		// M20 ph98: CLEAR the `parked` discriminator on EITHER claim path — a freshly claimed row is about to
		// RUN (not parked). A pending row was never parked (parked already NULL; clearing is a harmless no-op);
		// a reclaimed lapsed row that WAS parked (a re-offered sub-workflow child) is now running again under a
		// fresh token, so it re-occupies a running slot → parked MUST return to NULL (else it would stay excluded
		// from the cap COUNT forever, a slot leak). Riding the same flip UPDATE keeps it atomic with the claim.
		prevSeq, seqErr := maxClaimSeq(ctx, tx, wf)
		if seqErr != nil {
			return WorkItem{}, seqErr
		}
		if state == wqPending {
			res, upErr = tx.ExecContext(ctx,
				`UPDATE work_queue SET state='claimed', attempts=attempts+1, parked=NULL, updated_at=?, wq_rev=wq_rev+1, claim_rev=claim_rev+1,
				        ready_rev=ready_rev+?, `+retryRevBump+`, `+clearWake+`
				 WHERE workflow_id=? AND state='pending'`,
				unixNanoNow(), boolToInt(managed), wf)
		} else { // wqClaimed reclaim — keep state, bump attempts + clear parked under the new token.
			res, upErr = tx.ExecContext(ctx,
				`UPDATE work_queue SET attempts=attempts+1, parked=NULL, updated_at=?, claim_rev=claim_rev+1, ready_rev=ready_rev+?, `+retryRevBump+`, `+clearWake+`
				 WHERE workflow_id=? AND state='claimed'`,
				unixNanoNow(), boolToInt(managed), wf)
		}
		if upErr != nil {
			return WorkItem{}, classifyTxErr("claimnext flip", upErr)
		}
		n, _ := res.RowsAffected() //nolint:errcheck // modernc always returns it
		if n == 0 {
			return WorkItem{}, fmt.Errorf(
				"%w: claimnext invariant: scanned %s row %q flipped 0 rows (scan/flip state disagree — a broken state filter)",
				ErrCorruptData, state, wf)
		}

		claimSeq, seqErr := readClaimSeq(ctx, tx, wf, ownerID, token, prevSeq)
		if seqErr != nil {
			return WorkItem{}, seqErr
		}
		origin, scheduled, oerr := scheduledOriginTx(ctx, tx, wf) // M26 R2: refused (rolled back) if unresolvable
		if oerr != nil {
			return WorkItem{}, oerr
		}
		var slot *SlotDecision
		if scheduled {
			slot = &origin
		}
		if err := tx.Commit(); err != nil {
			return WorkItem{}, classifyTxErr("claimnext commit", err)
		}
		committed = true
		s.tokenState[wf] = token // in-process fencing token for the checkpoint CAS (mu held).
		s.claimSeqs[wf] = claimSeq
		if state == wqClaimed && !timed && s.metrics != nil {
			// RECLAIM-AFTER-DEATH (OBS-MET-01): exclude planned timed wakes. A lapsed-claimed
			// row was re-claimed by this live worker (a dead/stalled owner's item taken over under a bumped
			// token). Count the event (nil-guarded → zero-cost when metrics unset).
			s.metrics.incReclaimAfterDeath()
		}
		return WorkItem{WorkflowID: wf, Type: typ, Input: input, Token: token, ParentID: parentID.String, ParentSignal: parentSignal.String, Depth: depth,
			childVersion: childVersionCol.String, claimSeq: claimSeq, guardAnchor: guardAnchor, slot: slot, managed: managed}, nil
	}
}

// claimWouldExceedCap reports whether admitting candidate `wf` of type `typ` as a new RUNNING slot would
// violate a configured concurrency cap (M20 ph98, DEC-M20-D6). It runs the cap COUNTs INSIDE the caller's
// BEGIN IMMEDIATE txn (`tx`), so the check + the subsequent claim are one atomic unit (no TOCTOU — a sibling
// worker cannot claim between our count and our flip; the write lock is held). Running slot =
// state='claimed' AND parked IS NULL. Both COUNTs EXCLUDE `wf` itself (workflow_id<>?) so the arithmetic is
// "would this become the (running+1)th slot, exceeding the cap?": admit iff running < cap.
//
// Two AND gates (DEC-M20-D6): a per-type cap (if type is capped) AND a global cap (if set). An untyped run
// (type="") is governed by the global cap only (capForType returns capped=false for ""). Returns true iff
// EITHER gate is at/over its limit. When neither gate applies (this type + global both uncapped) it returns
// false without querying (the isUnbounded fast-path already short-circuits the common case at the call site).
// D1 (2026-09-23): a LAPSED HOST-BOUND claimed row is NOT a running slot. Only its own host may reclaim it,
// so while that host is dead nobody can resume it — counting it would let a dead host squat a shared slot
// forever and starve every other worker. (A lapsed GENERIC row stays counted: any worker reclaims it promptly,
// slot-neutrally.) The lease heartbeat keeps a LIVE drive's lease fresh, so lapse ≈ owner death. When the host
// returns, its reclaim re-acquires a slot through this same gate (occupiesNewSlot), never bypassing the cap.
func (s *SQLiteStore) claimWouldExceedCap(ctx context.Context, tx *sql.Tx, typ, wf string, now int64) (overCap bool, err error) {
	if limit, capped := s.caps.capForType(typ); capped {
		var running int
		if qerr := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM work_queue WHERE state='claimed' AND parked IS NULL AND type=? AND workflow_id<>?
				 AND NOT (owner_host IS NOT NULL AND EXISTS (SELECT 1 FROM leases l WHERE l.workflow_id = work_queue.workflow_id AND l.expiry < ?))`,
			typ, wf, now).Scan(&running); qerr != nil {
			return false, classifyTxErr("claimnext cap count (type)", qerr)
		}
		if running >= limit {
			return true, nil // per-type cap reached → this candidate must wait (backpressure).
		}
	}
	if limit, capped := s.caps.globalCap(); capped {
		var running int
		if qerr := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM work_queue WHERE state='claimed' AND parked IS NULL AND workflow_id<>?
				 AND NOT (owner_host IS NOT NULL AND EXISTS (SELECT 1 FROM leases l WHERE l.workflow_id = work_queue.workflow_id AND l.expiry < ?))`,
			wf, now).Scan(&running); qerr != nil {
			return false, classifyTxErr("claimnext cap count (global)", qerr)
		}
		if running >= limit {
			return true, nil // global cap reached → wait.
		}
	}
	return false, nil
}

// buildNotInFilter renders `AND workflow_id NOT IN (?,?,…)` for the re-scan exclusion set.
func buildNotInFilter(ids []string) (clause string, args []interface{}) {
	if len(ids) == 0 {
		return "", nil
	}
	ph := make([]string, len(ids))
	args = make([]interface{}, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
	}
	return " AND workflow_id NOT IN (" + strings.Join(ph, ",") + ")", args
}

// flipState is the CAS-guarded terminal transition primitive: UPDATE the row to `to` ONLY if it is
// currently in `from`. Returns flipped=true iff exactly one row changed. A SECOND flip of an already-
// terminal row is a 0-row UPDATE → flipped=false (detectable, never a silent double-apply — the ph83
// oracle-(a) mechanism, pulled forward). Caller holds nothing; this is its own auto-commit statement.
func (s *SQLiteStore) flipState(workflowID, from, to string) (flipped bool, err error) {
	if !s.dur.mp {
		return false, fmt.Errorf("%w: work-queue transitions require a multi-process store", ErrValidation)
	}
	if err := validateWorkflowID(workflowID); err != nil {
		return false, err
	}
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refuseReadyManagedNow("queue transition", workflowID); err != nil { // M26 R3d-2a
		return false, err
	}
	// M26 R5: a run owing saga debt is refused by trg_wq_saga_debt_not_terminal (installed with the store's first
	// debt), atomically with this UPDATE; classifyTxErr returns it as errSagaDebtOwed.
	res, err := s.retentionFlip(ctx, workflowID, to, "pending-cancel",
		`UPDATE work_queue SET state=?, updated_at=?, wq_rev=wq_rev+1 WHERE workflow_id=? AND state=?`,
		to, unixNanoNow(), workflowID, from)
	if err != nil {
		return false, classifyTxErr("workqueue transition", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("%w: transition rows: %w", ErrIO, err)
	}
	return n == 1, nil
}

// MarkDone flips a claimed work item to `done` (CAS-guarded: only from `claimed`). flipped=false if the
// row was not claimed (already terminal, or never claimed) — a detectable no-op, never a double-apply.
// M17 ph82 (ph80-F1): on a successful flip it ALSO Releases the M16 lease under the held token, so a
// successor need not wait out the TTL (also serves graceful drain).
func (s *SQLiteStore) MarkDone(workflowID string) (bool, error) {
	if err := s.rawEntry(context.Background(), workflowID); err != nil {
		return false, err
	}
	return s.flipTerminalAndRelease(workflowID, wqDone)
}

// MarkFailed flips a claimed work item to `failed` (CAS-guarded: only from `claimed`). Also Releases the
// lease on a successful flip (ph80-F1) — same rationale as MarkDone.
func (s *SQLiteStore) MarkFailed(workflowID string) (bool, error) {
	if err := s.rawEntry(context.Background(), workflowID); err != nil {
		return false, err
	}
	return s.flipTerminalAndRelease(workflowID, wqFailed)
}

// flipTerminalAndRelease flips a claimed row to a terminal state (CAS-guarded from `claimed`) and, on a
// successful flip, Releases the M16 lease this process holds for it (ph80-F1). Release is UNDER the held
// token — a superseded token (a re-claim already took the workflow) makes it a no-op DELETE (the successor
// owns a higher token; the fencing token, not the lease-row presence, is the arbiter). The lease-release is
// BEST-EFFORT: a Release error does NOT unflip the terminal transition (the durable queue state is already
// correct; the lease is a liveness convenience, and it lapses on its own at TTL). We flip FIRST, release
// SECOND: if the flip is a no-op (row wasn't claimed — already terminal or never claimed) there is no lease
// of OURS to release, so we skip it.
func (s *SQLiteStore) flipTerminalAndRelease(workflowID, to string) (bool, error) {
	flipped, err := s.flipTerminalFenced(workflowID, to)
	if err != nil {
		return false, err
	}
	if !flipped {
		return false, nil // not a claimed→terminal transition WE made → no lease of ours to release.
	}
	if s.dur.mp {
		token := s.heldToken(workflowID)
		if token != 0 {
			_ = s.Release(workflowID, token) //nolint:errcheck // best-effort; TTL lapse is the backstop.
		}
	}
	return true, nil
}

// flipTerminalFenced is the TOKEN-GUARDED claimed→terminal flip (review ph82-F1, structural defense). In
// multi-process mode it flips ONLY IF this process still holds the CURRENT fencing token for the workflow —
// the `AND fencing_token <= <held>` correlated guard makes a SUPERSEDED worker's terminal flip a 0-row
// no-op, so it can NEVER clobber a live higher-token reclaimer's queue row. The token check rides the SAME
// auto-commit UPDATE as the state CAS (one statement → atomic, no TOCTOU). A held==0 (non-claimed drive,
// e.g. single-process default) means "no claim to fence" → the guard degenerates to the plain state CAS
// (the leases subquery is skipped). Single-process (non-mp) uses the plain flipState (no leases table).
// terminalDisposition maps a terminal work_queue state to the disposition that records it.
var terminalDisposition = map[string]Disposition{wqDone: DispositionDone, wqFailed: DispositionFailed, wqCancelled: DispositionCancelled}

func (s *SQLiteStore) flipTerminalFenced(workflowID, to string) (bool, error) {
	if !s.dur.mp {
		return s.flipState(workflowID, wqClaimed, to) // single-process: no fencing, plain state CAS.
	}
	if err := validateWorkflowID(workflowID); err != nil {
		return false, err
	}
	ctx := context.Background()
	s.mu.Lock()
	// M26 R3d-2a: a queued ready run is settled only by its queue drive — refused on every path (held token or none).
	if err := s.refuseReadyManagedNow("terminal transition", workflowID); err != nil {
		s.mu.Unlock()
		return false, err
	}
	if to != wqDone {
		if err := refuseSagaDebt(ctx, s.db, workflowID); err != nil { // M26 R5: never settle a run that owes undo
			s.mu.Unlock()
			return false, err
		}
	}
	held := s.tokenState[workflowID]
	if held == 0 {
		defer s.mu.Unlock()
		// No claim of ours to fence (a non-claimed mp drive) → state CAS, inline under the held lock — but NEVER
		// while an owner holds the lease (M26 reviews): a handle that holds no claim must not terminalize a run
		// another owner is driving. A LAPSED lease is not proof the owner is gone — a slow owner can still renew
		// and keep running — so only a released lease (empty owner_id) or no lease row lets it settle. To take
		// over a lapsed run, reclaim it (ClaimNext), which bumps the token and fences the old owner.
		res, err := s.retentionFlip(ctx, workflowID, to, "unowned",
			`UPDATE work_queue SET state=?, updated_at=?, wq_rev=wq_rev+1 WHERE workflow_id=? AND state=?
			   AND NOT EXISTS (SELECT 1 FROM leases l WHERE l.workflow_id=work_queue.workflow_id AND l.owner_id<>'')`,
			to, unixNanoNow(), workflowID, wqClaimed)
		if err != nil {
			return false, classifyTxErr("workqueue terminal", err)
		}
		n, _ := res.RowsAffected() //nolint:errcheck // modernc always returns it
		return n == 1, nil
	}
	// TOKEN-GUARDED: flip claimed→terminal ONLY IF we still hold the current token (no re-claim bumped it
	// past us). A superseded worker (held < durable current) matches 0 rows → a no-op, never clobbers B.
	s.mu.Unlock()
	// M26 R6: a claimed handle settles through settleClaim, which also closes the claim's dispatch receipt in the
	// same transaction; a zero-row CAS (superseded, or no longer claimed) reports false as before.
	d, err := s.settleClaim(workflowID, s.handleClaim(workflowID), terminalDisposition[to], 0, false)
	if errors.Is(err, errNotSettled) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return d == terminalDisposition[to], nil
}

// MarkForRetry attempts to requeue a claimed work item for another attempt (M17 ph82, DF-4 retry policy).
// It is ONE atomic auto-commit UPDATE: flip `claimed`→`pending` ONLY IF the row is still `claimed` AND its
// `attempts` count is strictly below maxAttempts. Returns requeued=true iff the row was requeued (a new
// worker can now re-claim it — the `attempts` bumped on that next claim is what bounds the retry loop).
// requeued=false means either the attempt budget is exhausted (attempts>=maxAttempts) or the row was not
// claimed — in BOTH cases the caller dead-letters via MarkFailed (the terminal `failed` state). The CAS on
// `state='claimed'` keeps this consistent with the rest of the lifecycle: a row a re-claim already took is
// not requeued twice. On requeue we ALSO Release the lease under the held token so a sibling re-claims
// immediately rather than waiting out the TTL (same rationale as the terminal transitions, ph80-F1).
func (s *SQLiteStore) MarkForRetry(workflowID string, maxAttempts int) (requeued bool, err error) {
	if err := s.rawEntry(context.Background(), workflowID); err != nil {
		return false, err
	}
	if !s.dur.mp {
		return false, fmt.Errorf("%w: MarkForRetry requires a multi-process store", ErrValidation)
	}
	if err := validateWorkflowID(workflowID); err != nil {
		return false, err
	}
	if err := s.refuseReadyManagedNow("requeue", workflowID); err != nil { // M26 R3d-2a
		return false, err
	}
	held := s.heldToken(workflowID)
	if held == 0 {
		return false, nil // no claim of ours to requeue
	}
	d, err := s.settleClaim(workflowID, s.handleClaim(workflowID), DispositionRequeued, maxAttempts, false) // M26 R6
	if errors.Is(err, errNotSettled) {
		return false, nil // budget exhausted or not claimed → caller dead-letters via MarkFailed.
	}
	if err != nil || d != DispositionRequeued {
		return false, err // superseded → false; caller's MarkFailed is a fenced 0-row no-op.
	}
	return true, nil // the settlement released the lease in its own transaction
}

// CancelPending cancels a PENDING work item (CAS-guarded: only from `pending` → `cancelled`).
// DEC-M17-CANCEL: a cancel of a CLAIMED (already-running) item is REJECTED — it returns flipped=false
// (the `WHERE state='pending'` guard matches 0 rows), a detectable "not cancellable", never a
// mid-flight interruption. Cancelling an already-terminal or already-cancelled row is likewise a
// detectable 0-row no-op. So is a pending run requeued MID-ROLLBACK (M26): the database refuses to cancel it
// before its compensation finishes (trg_wq_pending_rollback_not_cancelled); it is claimed again and settled
// when its rollback completes.
func (s *SQLiteStore) CancelPending(workflowID string) (bool, error) {
	if err := s.rawEntry(context.Background(), workflowID); err != nil {
		return false, err
	}
	return s.flipState(workflowID, wqPending, wqCancelled)
}

// markWorkQueueParked records a PARK on a claimed row (M19 ph94 F-P94-01 + M20 ph98 DEC-P98-PARKED-COLUMN),
// in ONE atomic UPDATE: (1) reset attempts to 0 — a park is durable progress, not a failed attempt, so it
// must not spend the transient-infra retry budget; and (2) set the `parked` discriminator (unix-nanos of the
// park) so the concurrency cap excludes this row from the running-slot COUNT (a parked sub-workflow child is
// NOT a slot → K parked parents awaiting a capped child never deadlock the cap). The row STAYS `state='claimed'`
// (M18 read-model + dispatch state machine untouched). Guarded to `state='claimed'` (only a live-claimed row is
// parking under this worker); a terminal/pending row is a 0-row no-op. Called ONLY from the runNext park path.
//
// TOKEN-FENCED (M20 ph98, review ph98-F2): because `parked` now feeds the cap COUNT (a SAFETY-relevant
// quantity — a masked running slot is a cap under-count → over-admission), this write MUST carry the SAME
// `fencing_token <= held` guard its siblings MarkForRetry/flipTerminalFenced carry. Without it, a SUPERSEDED
// worker (reclaimed mid-drive) that returns ErrSuspended would mark the RECLAIMER's actively-running row as
// parked, masking a live slot. The fenced suspend-checkpoint SHOULD already turn a superseded park into
// ErrFencedOut (never reaching here), but gating the write makes the cap under-count STRUCTURALLY impossible
// rather than dependent on that invariant. A held==0 (single-process / non-mp drive) = no claim to fence →
// the guard degenerates to the plain state CAS (the leases subquery is skipped), byte-unchanged there.
func (s *SQLiteStore) markWorkQueueParked(workflowID string) (marked bool, err error) {
	ctx := context.Background()
	if held := s.heldToken(workflowID); held != 0 {
		d, serr := s.settleClaim(workflowID, s.handleClaim(workflowID), DispositionParked, 0, false) // M26 R6
		if errors.Is(serr, errNotSettled) {
			return false, nil
		}
		return d == DispositionParked, serr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refuseReadyManagedNow("park", workflowID); err != nil { // M26 R3d-2a
		return false, err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE work_queue SET attempts=0, parked=?, updated_at=? WHERE workflow_id=? AND state='claimed'`,
		unixNanoNow(), unixNanoNow(), workflowID)
	if err != nil {
		return false, classifyTxErr("mark parked", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("%w: mark parked rows: %w", ErrIO, err)
	}
	return n == 1, nil
}

// CancelRunning requests cancellation of a RUNNING (or still-pending) workflow (M18 ph87, OBS-CAN). It
// sets the durable `cancel_requested` INTENT flag — it does NOT itself terminalize the row. The intent is
// what distinguishes an operator-cancel (→ terminal `cancelled`, never resumed) from an AF1 graceful-drain
// or crash (→ leave `claimed`, resume-from-frontier later), which are byte-identical `context.Canceled` at
// the queue layer. The actual terminalization is done by the token-holding owner (its disposeExecErr
// disposition gate) or, if the owner crashed, by a reclaimer inside ClaimNext (both fencing-gated).
//
// AUTHORITY (DEC-M18-CANCEL-FENCING): requires NO fencing token — any store-handle caller (a CLI, an admin
// process, a pool worker) may request cancel. This is the operator's control surface; setting a flag on a
// separate column is fencing-safe by construction (it cannot lose to a live MarkDone nor clobber a
// reclaimer's completion — only the token-holder terminalizes). Idempotent: sets the flag only WHERE it is
// still NULL and the row is non-terminal (pending|claimed), so a double-cancel or a cancel-of-terminal is a
// detectable 0-row no-op. Returns requested=true iff this call set the flag.
func (s *SQLiteStore) CancelRunning(workflowID string) (requested bool, err error) {
	if err := s.rawEntry(context.Background(), workflowID); err != nil {
		return false, err
	}
	if !s.dur.mp {
		return false, fmt.Errorf("%w: CancelRunning requires a multi-process store", ErrValidation)
	}
	if err := validateWorkflowID(workflowID); err != nil {
		return false, err
	}
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx,
		`UPDATE work_queue SET cancel_requested=?, updated_at=?
		 WHERE workflow_id=? AND state IN ('pending','claimed') AND cancel_requested IS NULL`,
		unixNanoNow(), unixNanoNow(), workflowID)
	if err != nil {
		return false, classifyTxErr("cancelrunning", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("%w: cancelrunning rows: %w", ErrIO, err)
	}
	return n == 1, nil // 1 = the flag was set now; 0 = already-cancelled | already-terminal | not present.
}

// rollingBack reports whether workflowID's journal is mid-rollback (workflows.rolling_back=1) or owes saga debt (M26
// R5: workflows.saga_debt, e.g. an inline child's rollback), read through q (the store's db, or a txn). Either way
// the run must be driven, never cleaned up. A missing journal is not rolling back.
func rollingBack(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, workflowID string) (bool, error) {
	rb, debt, err := sagaJournalState(ctx, q, workflowID)
	return rb || debt != 0, err
}

// sagaJournalState reads workflowID's rollback marker and saga debt (M26 R5). A missing journal has neither.
func sagaJournalState(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, workflowID string) (rolling bool, debt int64, err error) {
	var rb, d sql.NullInt64
	err = q.QueryRowContext(ctx, `SELECT rolling_back, saga_debt FROM workflows WHERE id=?`, workflowID).Scan(&rb, &d)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, classifyTxErr("rolling-back check", err)
	}
	return rb.Valid && rb.Int64 != 0, d.Int64, nil
}

// rollbackGuardSchema binds every writer, including older engine binaries: a run requeued (pending) MID-ROLLBACK is
// not cancelled by CancelPending — that would leave its completed nodes uncompensated while their effects stand
// (M26 review). The update is skipped (CancelPending reports false); the run is claimed again, finishes its
// rollback, and is settled as for its original owner. Other pending cancels are unchanged.
const rollbackGuardSchema = `
CREATE TRIGGER IF NOT EXISTS trg_wq_pending_rollback_not_cancelled BEFORE UPDATE OF state ON work_queue
    WHEN OLD.state = 'pending' AND NEW.state = 'cancelled'
     AND EXISTS (SELECT 1 FROM workflows WHERE id = OLD.workflow_id AND rolling_back = 1)
BEGIN SELECT RAISE(IGNORE); END;`

// sagaDebtGuard (M26 R5) is the backstop for every writer outside the settlement transaction: a run owing saga debt
// (a committed rollback not yet confirmed, an inline child's) is never flipped failed or cancelled. It ABORTS with
// sqlSagaDebtMsg rather than skipping the row, so no writer commits its other effects believing the run terminal (an
// older binary's ClaimNext cancel cleanup would also commit a parent's completion wake). Engine paths get
// errSagaDebtOwed (flipState via this abort; flipTerminalFenced and Delete check first); settleTx holds instead;
// ClaimNext's cancel gate reclaims such a run to finish it. 'done' is not covered: no drive succeeds while it owes.
// It fires first on a run that is also mid-rollback, so CancelPending's refusal there is typed too.
//
// It costs about 3us of statement preparation per work_queue state UPDATE (measured), so it is installed lazily: the
// first write that records debt enables featureSagaDebt and installs it in that transaction, before the bit. A store
// that never owes pays nothing. An older binary is therefore protected only after a store's first debt; before it
// there is nothing to protect. An M26 binary that does not know featureSagaDebt refuses to open such a store; a
// pre-M26 binary, which does not read engine_features, is held off by the guard. Every open reinstalls the guard of
// an enabled store, read-only when it is present. sqlite_schema keeps the text without IF NOT EXISTS.
const sagaDebtGuard = `CREATE TRIGGER IF NOT EXISTS trg_wq_saga_debt_not_terminal BEFORE UPDATE OF state ON work_queue
    WHEN NEW.state IN ('failed', 'cancelled')
     AND EXISTS (SELECT 1 FROM workflows WHERE id = OLD.workflow_id AND saga_debt <> 0)
BEGIN SELECT RAISE(ABORT, '` + sqlSagaDebtMsg + `'); END`

// featureSagaDebt is enabled by the first write that records saga debt on a store (see sagaDebtGuard).
const featureSagaDebt = "saga_debt.v1"

// installSagaDebtGuard installs sagaDebtGuard and checks its definition (IF NOT EXISTS accepts a same-name trigger
// with another body). enable also records featureSagaDebt: the caller is about to write debt in this transaction.
// Without enable it installs only on a store that already enabled the feature (the open path), reading only when the
// guard is present.
func installSagaDebtGuard(ctx context.Context, q directSQL, enable bool) error {
	if enable {
		if err := enableEngineFeature(ctx, q, featureSagaDebt); err != nil {
			return err
		}
	} else {
		var enabled bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine_features WHERE name=?)`, featureSagaDebt).Scan(&enabled); err != nil {
			return classifyTxErr("read saga debt feature", err)
		}
		if !enabled {
			return nil
		}
	}
	if _, err := q.ExecContext(ctx, sagaDebtGuard); err != nil {
		return classifyTxErr("install saga debt guard", err)
	}
	var ok bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND sql=?)`,
		strings.Replace(sagaDebtGuard, " IF NOT EXISTS", "", 1)).Scan(&ok); err != nil {
		return classifyTxErr("verify saga debt guard", err)
	}
	if !ok {
		return fmt.Errorf("%w: saga debt guard definition differs", ErrCorruptData)
	}
	return nil
}

// sqlSagaDebtMsg is trg_wq_saga_debt_not_terminal's abort message; classifyTxErr maps it to errSagaDebtOwed.
const sqlSagaDebtMsg = "flow-orchestrator: the run owes a saga rollback"

// errSagaDebtOwed refuses to settle, cancel or delete a run that owes saga debt (M26 R5): a committed rollback not yet
// confirmed, or an inline child's. Only a drive that finishes the rollback discharges it.
var errSagaDebtOwed = fmt.Errorf("%w: the run owes a saga rollback", ErrValidation)

// refuseSagaDebt returns errSagaDebtOwed when workflowID owes saga debt, read through q (M26 R5).
func refuseSagaDebt(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, workflowID string) error {
	_, debt, err := sagaJournalState(ctx, q, workflowID)
	if err != nil {
		return err
	}
	if debt != 0 {
		return fmt.Errorf("%w: %q", errSagaDebtOwed, workflowID)
	}
	return nil
}

// isCancelRequested reports whether a workflow's cancel_requested flag is SET (non-NULL). Lock-free BY
// DESIGN — it does NOT hold s.mu (unlike the granular store methods): its callers (the cancelWatcher
// goroutine, the disposition gate in disposeExecErr, the post-reclaim re-read) run OUTSIDE the store lock,
// and a lone SELECT is atomic regardless under MaxOpenConns(1)+WAL (it serializes on the single conn
// behind any in-flight write txn). Safe because the flag is monotonic (NULL→set, never cleared) and every
// caller treats a read error as best-effort (not-cancelled, retry next poll). The reclaim path does NOT
// use this method — it inlines its own cancel_requested SELECT inside ClaimNext's IMMEDIATE txn (BLOCKER-2).
// Used by the disposition gate (BLOCKER-1) + the post-reclaim re-read. A missing row → false (nothing to cancel).
func (s *SQLiteStore) isCancelRequested(ctx context.Context, workflowID string) (bool, error) {
	var ts sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT cancel_requested FROM work_queue WHERE workflow_id=?`, workflowID).Scan(&ts)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, classifyTxErr("iscancelrequested", err)
	}
	return ts.Valid, nil
}

// PendingItem is a stuck-work-visibility row (DEC-M17-STUCKVIS): a pending work_queue entry an operator
// can inspect. Type + EnqueuedAt let a host spot stuck work — an UNREGISTERED type (no worker claims it)
// or a too-OLD item (enqueued long ago, still unclaimed = the pool can't keep up or nothing handles it).
type PendingItem struct {
	WorkflowID string
	Type       string
	EnqueuedAt int64 // unix-nanos (the enqueue wall clock, unixNanoNow)
	Attempts   int   // requeues so far (a high count = a poison item cycling toward its dead-letter)
}

// ListPending returns the PENDING work items, oldest-first (FIFO — the claim order), optionally filtered
// to those enqueued at or before `olderThan` (unix-nanos; <=0 = no age filter → all pending). The
// stuck-work-visibility query (DEC-M17-STUCKVIS): an operator lists pending items to find work no worker
// is draining (an unregistered type stays pending forever; a too-old item signals the pool is behind or
// the type is unhandled). Read-only, indexed by idx_wq_claimable (the partial index on pending rows).
// Requires mp mode (the work_queue only exists on an mp store).
func (s *SQLiteStore) ListPending(olderThan int64) ([]PendingItem, error) {
	if !s.dur.mp {
		return nil, fmt.Errorf("%w: ListPending requires a multi-process store", ErrValidation)
	}
	ctx := context.Background()
	query := `SELECT workflow_id, type, enqueued_at, attempts FROM work_queue WHERE state='pending'`
	var args []interface{}
	if olderThan > 0 {
		query += ` AND enqueued_at <= ?`
		args = append(args, olderThan)
	}
	query += ` ORDER BY enqueued_at`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%w: list pending: %w", ErrIO, err)
	}
	defer rows.Close() //nolint:errcheck // read-only query
	var out []PendingItem
	for rows.Next() {
		var it PendingItem
		if err := rows.Scan(&it.WorkflowID, &it.Type, &it.EnqueuedAt, &it.Attempts); err != nil {
			return nil, fmt.Errorf("%w: scan pending row: %w", ErrCorruptData, err)
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%w: pending rows: %w", ErrCorruptData, err)
	}
	return out, nil
}

// pinnedChildVersion returns the definition version a queued child's parent pinned on workflowID's queue row
// (M26 R8). Read on every store mode: a pinned row written by a multi-process handle is still pinned when the
// file is reopened single-process.
func (s *SQLiteStore) pinnedChildVersion(workflowID string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var pin sql.NullString
	err := s.db.QueryRowContext(context.Background(),
		`SELECT child_version FROM work_queue WHERE workflow_id = ?`, workflowID).Scan(&pin)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, classifyTxErr("read child pin", err)
	}
	return pin.String, pin.Valid, nil
}
