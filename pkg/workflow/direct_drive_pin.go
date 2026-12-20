package workflow

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

// A process-wide exclusion independent of Workflow.Locker. SP callers may
// have distinct handles and distinct lockers but still share a database.
var directLocal = NewInProcessLocker()

// stop_trigger encodes the first durable stop, separately from the saga
// journal's TriggerCause. Both failure paths use state 6 while draining.
const (
	directStopFailure int64 = 1 // failure with rollback
	directStopHalt    int64 = 2 // non-saga halt
	directStopCancel  int64 = 3
)

// A terminal replay has a status but no execution authority. The coordinator
// holds unlock through its last owner transaction and all owned calls.
// unlock never releases a durable lease or acknowledges a drain.
type directOpening struct {
	ledger *durableLedger
	store  *SQLiteStore
	status directStatus
	auth   directAuthority
	rev    directRevision
	data   *WorkflowData
	anchor time.Time
	nonce  [16]byte
	unlock func()
}

// openDirectDrive acquires the prepared incarnation. A committed grant
// that cannot be confirmed stays pinned even if no admission occurred.
// Its successor must conservatively report an unknown predecessor. Never
// release an ambiguous owner on the strength of predicted counters.
// It never goes through raw-start arbitration, public Claim or migration.
func (w *Workflow) openDirectDrive(ctx context.Context, ref driveRef) (*directOpening, error) {
	if err := ref.validate(); err != nil {
		return nil, err
	}
	if w.WorkflowID != ref.WorkflowID {
		return nil, errDriveRefStale
	}
	s, ok := w.Store.(*SQLiteStore)
	if !ok || s == nil {
		return nil, fmt.Errorf("%w: prepared drives need a concrete SQLiteStore", ErrValidation)
	}
	// A terminal replay remains readable after retirement or a definition change.
	// Check the entire reference before returning anything.
	if st, err := s.driveStatus(ctx, ref); err != nil {
		return nil, err
	} else if st.Terminal {
		return &directOpening{store: s, status: st, unlock: func() {}}, nil
	}
	if err := s.liveEntry(ctx, ref.WorkflowID, false); err != nil {
		return nil, err
	}
	if err := w.checkGraph(); err != nil {
		return nil, err
	}
	if !w.dag.built {
		return nil, ErrDAGNotBuilt
	}
	if w.dag.mode != DurableReadyNodes {
		return nil, fmt.Errorf("%w: prepared drives need ready nodes", ErrValidation)
	}
	if err := w.preflightReady(); err != nil {
		return nil, err
	}
	if err := w.dag.Validate(); err != nil {
		return nil, err
	}
	def, err := w.dag.definitionIdentity(map[*DAG]identity{}, map[*DAG]bool{})
	if err != nil {
		return nil, err
	}
	owner, err := w.directOwner(s)
	if err != nil {
		return nil, err
	}
	o := &directOpening{store: s, auth: directAuthority{ref: ref, digest: def.digest, owner: owner}, unlock: func() {}}
	if !s.dur.mp {
		release, aerr := directLocal.Acquire(ctx, fmt.Sprintf("%x/%s", ref.StoreID, ref.WorkflowID))
		if aerr != nil {
			return nil, aerr
		}
		// The locker's release is not idempotent: a second call would free another handle's live pin.
		var once sync.Once
		o.unlock = func() { once.Do(release) }
	}
	keep := false
	defer func() {
		if !keep {
			o.unlock()
		}
	}()
	if w.durableDrive() {
		if err = w.prepareRetry(ctx, o); err != nil {
			return o, err
		}
		if o.status.Terminal {
			return o, nil
		}
	}
	if _, err = rand.Read(o.nonce[:]); err != nil {
		return nil, err
	}
	o.anchor = s.monoNow()
	err = s.directImmediate(ctx, ref.WorkflowID, o.checkBudget, func(q directDB) error { return w.pinDirectTx(ctx, q, o) })
	if err = o.confirm(ctx, err); err != nil {
		return nil, err
	}
	if o.status.Terminal {
		return &directOpening{store: s, status: o.status, unlock: func() {}}, nil
	}
	keep = true
	return o, nil
}

// Resolve the concrete issuer without calling a user locker or acquiring
// a reentrant raw token. In SP, only the process-wide direct lock is used.
func (w *Workflow) directOwner(s *SQLiteStore) (string, error) {
	c, composite := w.Locker.(*compositeLocker)
	if !s.dur.mp {
		if _, claim := w.Locker.(tokenAcquirer); claim {
			return "", ErrValidation
		}
		return "", nil
	}
	if !composite || c == nil {
		return "", ErrValidation
	}
	l, ok := c.outer.(*claimLocker)
	if !ok || l == nil || l.ownerID == "" || l.store != s {
		return "", fmt.Errorf("%w: mismatched prepared claim issuer", ErrValidation)
	}
	return l.ownerID, nil
}

func (w *Workflow) pinDirectTx(ctx context.Context, q directDB, o *directOpening) error {
	a := &o.auth
	id := a.ref.WorkflowID
	if q.id != id {
		return errDirectCorrupt
	}
	st, err := readDirectStatus(ctx, q, id)
	if err != nil {
		return err
	}
	if st.Ref != a.ref {
		return errDriveRefStale
	}
	o.status = st
	if st.Terminal {
		return nil
	} // won while we waited for the writer
	var mode int64
	var digest []byte
	var activeOwner sql.NullString
	var activeToken sql.NullInt64
	if err = q.QueryRowContext(ctx, `SELECT mode,def_digest,active_owner,active_token FROM direct_drives WHERE workflow_id=?`, id).Scan(&mode, &digest, &activeOwner, &activeToken); err != nil {
		return classifyTxErr("read direct mode", err)
	}
	wantMode := 1 + boolToInt(o.store.dur.mp)
	if mode != 0 && mode != wantMode {
		return fmt.Errorf("%w: prepared drive changed store mode", ErrValidation)
	}
	if mode != 0 && string(digest) != a.digest {
		return ErrDefinitionChanged
	}
	if o.ledger == nil {
		if err = checkRetryLink(ctx, q, id, false); err != nil {
			return err
		}
	}
	if st.Epoch == math.MaxInt64 {
		return errDirectCorrupt
	}
	a.epoch = st.Epoch + 1
	if err = o.nextDirectToken(ctx, q, activeOwner, activeToken); err != nil {
		return err
	}
	state := directActive
	if st.State == directStopping || st.CancelRequested {
		state = st.State
	}
	bind := ""
	if o.ledger != nil && mode == 0 {
		if err = o.store.enableDirectAttempt(ctx, q); err != nil {
			return err
		}
		bind = " attempt_gen=1,"
	}
	if err = execOneRow(ctx, q, "pin direct drive", `UPDATE direct_drives SET`+bind+`
 mode=?1,def_digest=?2,epoch=?3,active_epoch=?3,state=?4,active_owner=NULLIF(?5,''),active_token=NULLIF(?6,0),
 predecessor_unknown=CASE WHEN active_epoch IS NOT NULL THEN 1 ELSE predecessor_unknown END,
 last_renewal=NULL,renewal_epoch=NULL,renewal_token=NULL
 WHERE workflow_id=?7 AND generation=?8 AND store_id=?9 AND epoch=?10 AND state<>7 AND w_open=0
 AND (mode=0 OR (mode=?1 AND def_digest=?2))`,
		wantMode, []byte(a.digest), a.epoch, state, a.owner, a.token, id, a.ref.Generation, a.ref.StoreID[:], st.Epoch); err != nil {
		return err
	}
	if o.store.dur.mp {
		if err = o.store.directLeaseTx(ctx, q, *a, directAcquire); err != nil {
			return err
		}
	}
	// A failed COMMIT can be followed by a different caller using the same
	// owner string and predicted epoch/token. Only this nonce identifies us.
	if err = execOneRow(ctx, q, "record direct grant", `INSERT INTO direct_pin_receipts(workflow_id,epoch,nonce) VALUES(?,?,?)
 ON CONFLICT(workflow_id) DO UPDATE SET epoch=excluded.epoch,nonce=excluded.nonce
 WHERE direct_pin_receipts.epoch<excluded.epoch`, id, a.epoch, o.nonce[:]); err != nil {
		return err
	}
	if bind != "" {
		policies, _ := durablePolicies(w.dag)
		if err = o.store.writeDirectTx(ctx, q, *a, directWrite{op: directFull, data: NewWorkflowData(id), drain: true, bind: policies}); err != nil {
			return err
		}
	}
	if err = w.loadDirectTx(ctx, q, o); err != nil {
		return err
	}
	if err = checkDirectPin(ctx, q, *a, o.store.dur.mp); err != nil {
		return err
	}
	o.status, err = readDirectStatus(ctx, q, id)
	if err != nil {
		return err
	}
	if o.status.State != state || o.status.PredecessorUnknown != (st.PredecessorUnknown || st.Active) {
		return errDirectCorrupt
	}
	if o.ledger != nil {
		if err = w.loadRetry(ctx, q, o); err != nil {
			return err
		}
	}
	return o.verifyGrant(ctx, q)
}

func (o *directOpening) nextDirectToken(ctx context.Context, q directDB, owner sql.NullString, token sql.NullInt64) error {
	var old string
	var previous, expiry int64
	err := q.QueryRowContext(ctx, `SELECT owner_id,fencing_token,expiry FROM leases WHERE workflow_id=?`, q.id).Scan(&old, &previous, &expiry)
	if errors.Is(err, sql.ErrNoRows) {
		if !o.store.dur.mp {
			return nil
		}
		if o.status.Epoch != 0 {
			return errDirectCorrupt
		}
		o.auth.token, err = o.store.firstToken(ctx, q)
		return err
	}
	if err != nil {
		return classifyTxErr("verify prior prepared lease", err)
	}
	if !o.store.dur.mp || o.status.Epoch == 0 || previous <= 0 || previous == math.MaxInt64 {
		return errDirectCorrupt
	}
	if o.status.Active {
		if old == "" || old != owner.String || previous != token.Int64 {
			return errDirectCorrupt
		}
		// Even the same owner must wait for lapse. Process-local owner strings
		// do not constitute permission to replace a live incarnation.
		if expiry > o.store.clock.Now().UnixNano() {
			return ErrClaimLost
		}
	} else if old != "" || expiry != 0 {
		return errDirectCorrupt
	}
	o.auth.token = previous + 1
	return nil
}

// verifyGrant is a single snapshot, including on an ambiguous acknowledgement.
// Recovery does not repeat acquisition or assume wall freshness proves ownership.
func (o *directOpening) verifyGrant(ctx context.Context, q rowQuerier) error {
	_, err := o.observeGrant(ctx, q, &o.rev)
	return err
}

// Admission uses the immutable grant alone, since a sibling may publish a
// new checkpoint concurrently. The writer also requires the exact revisions.
func (o *directOpening) observeGrant(ctx context.Context, q rowQuerier, rev *directRevision) (int64, error) {
	a := o.auth
	var writer, journal any
	if rev != nil {
		writer, journal = rev.writer, rev.journal
	}
	var stop int64
	query := `SELECT coalesce(d.stop_trigger,0) FROM direct_drives d
 JOIN direct_pin_receipts p USING(workflow_id) JOIN store_identity i ON i.store_id=d.store_id
 JOIN drive_namespace n USING(workflow_id)
 WHERE d.workflow_id=?1 AND d.generation=?2 AND d.store_id=?3 AND d.active_epoch=?4 AND d.epoch=?4
 AND p.epoch=?4 AND p.nonce=?5 AND d.def_digest=?6 AND d.mode=?7 AND d.w_open=0 AND d.state IN (2,5,6) AND n.kind=2
 AND (?8 IS NULL OR (d.w_rev=?8 AND coalesce((SELECT rev FROM journal_revs WHERE workflow_id=?1),0)=?9))
 AND NOT EXISTS(SELECT 1 FROM direct_lease_steps WHERE workflow_id=?1)
 AND EXISTS(SELECT 1 FROM engine_features WHERE name='direct_drive.v1')
 AND ((d.mode=1 AND NOT EXISTS(SELECT 1 FROM leases WHERE workflow_id=?1))
 OR (d.mode=2 AND d.active_owner=?10 AND d.active_token=?11 AND EXISTS
 (SELECT 1 FROM leases WHERE workflow_id=?1 AND owner_id=?10 AND fencing_token=?11)))`
	if o.ledger != nil {
		query += ` AND EXISTS(SELECT 1 FROM engine_features WHERE name='direct_attempt.v1')
 AND d.attempt_gen=1 AND EXISTS(SELECT 1 FROM attempt_runs ar JOIN workflows j ON j.id=ar.workflow_id
 WHERE ar.workflow_id=d.workflow_id AND ar.generation=d.attempt_gen AND ar.active=1 AND ar.queued=0
 AND CAST(ar.digest AS BLOB)=?6 AND ar.committed_rev=j.attempt_rev)`
	}
	if o.store.retention {
		query += " AND NOT EXISTS(SELECT 1 FROM retired_ids WHERE id=d.workflow_id)"
	}
	err := q.QueryRowContext(ctx, query,
		a.ref.WorkflowID, a.ref.Generation, a.ref.StoreID[:], a.epoch, o.nonce[:], []byte(a.digest), 1+boolToInt(o.store.dur.mp), writer, journal, a.owner, a.token).Scan(&stop)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrFencedOut
	}
	if err != nil {
		return 0, classifyTxErr("confirm prepared grant", err)
	}
	return stop, nil
}

func (o *directOpening) confirm(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, errDirectCommit):
		if o.status.Terminal {
			current, e := o.store.driveStatus(ctx, o.auth.ref)
			if e != nil || current != o.status {
				return err
			}
		} else {
			// Refresh intent as well as proving that our exact grant committed.
			st, e := o.store.driveStatus(ctx, o.auth.ref)
			if e != nil {
				return errors.Join(err, e)
			}
			if e = o.verifyGrant(ctx, o.store.db); e != nil {
				return errors.Join(err, e)
			}
			o.status = st
		}
	case err != nil && !errors.Is(err, errFullTxCleanup):
		return err
	}
	return o.checkBudget()
}

// Sample both before the granting COMMIT and after its confirmation. The
// renewer must inherit this original anchor rather than resetting it.
func (o *directOpening) checkBudget() error {
	if !o.status.Terminal && o.store.guardEvery > 0 && !o.store.monoNow().Before(o.anchor.Add(o.store.leaseTTL-o.store.guardEvery)) {
		return errLeaseUncertain
	}
	return nil
}

// Recovery uses the writer snapshot. It never calls a migration or a
// user hook. A corrupt snapshot rolls back both the pin and its MP grant.
func (w *Workflow) loadDirectTx(ctx context.Context, q directDB, o *directOpening) error {
	rev, err := readDirectRevision(ctx, q, q.id)
	if err != nil {
		return err
	}
	o.rev = rev
	if rev.journal == 0 {
		var orphan bool
		if err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM nodes WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM waits WHERE workflow_id=?1) OR EXISTS(SELECT 1 FROM data_kv WHERE workflow_id=?1)`, q.id).Scan(&orphan); err != nil {
			return classifyTxErr("check empty prepared journal", err)
		}
		if orphan || o.status.State == directStopping || o.status.State == directParked {
			return errDirectCorrupt
		}
		o.data = NewWorkflowData(q.id)
		return nil
	}
	d, err := loadSQLiteWorkflow(ctx, q, q.id)
	if err != nil {
		return err
	}
	if err = w.checkGraphIdentity(d); err != nil {
		return err
	}
	if err = readyNormalizeBase(d); err != nil {
		return err
	}
	var malformed bool
	if err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflows WHERE id=?1 AND (rolling_back NOT IN (0,1) OR trigger_cause NOT IN (0,1,2)))
 OR EXISTS(SELECT 1 FROM waits w WHERE w.workflow_id=?1 AND NOT EXISTS
 (SELECT 1 FROM nodes n WHERE n.workflow_id=w.workflow_id AND n.node_name=w.node_name AND n.status='waiting'))
 OR EXISTS(SELECT 1 FROM nodes WHERE workflow_id=?1 AND status IN ('','running'))`, q.id).Scan(&malformed); err != nil {
		return classifyTxErr("validate prepared journal", err)
	}
	if malformed {
		return errDirectCorrupt
	}
	compensable, halted := readyFactsOf(w.dag, d)
	saga := w.hasCompensations()
	facts := readyFacts{compensable: compensable, halted: halted, rollingBack: d.IsRollingBack(), trigger: d.TriggerCause()}
	if err = checkReadyJournal(w.dag, saga, d, facts); err != nil {
		return err
	}
	// A late failed call does not turn an earlier cancellation into a
	// failure rollback. Only a confirmed journal marker admits compensation.
	switch o.status.StopTrigger {
	case 0:
		if halted || facts.rollingBack || facts.trigger != TriggerNone {
			return errDirectCorrupt
		}
	case directStopFailure:
		if !saga || !halted || !facts.rollingBack || facts.trigger != TriggerFailure || o.status.State != directStopping {
			return errDirectCorrupt
		}
	case directStopHalt:
		if saga || !halted || facts.rollingBack || facts.trigger != TriggerNone || o.status.State != directStopping {
			return errDirectCorrupt
		}
	case directStopCancel:
		if !o.status.CancelRequested {
			return errDirectCorrupt
		}
		if facts.rollingBack {
			if !saga || facts.trigger != TriggerCanceled || o.status.State != directStopping {
				return errDirectCorrupt
			}
		} else if facts.trigger != TriggerNone || (o.status.State == directStopping && (saga || !halted)) {
			// A non-saga hard failure during a cancellation drain records
			// state 6 and Failed. Intent still owns the outcome. No undo marker.
			return errDirectCorrupt
		}
	default:
		return errDirectCorrupt
	}
	o.data = d
	return nil
}
