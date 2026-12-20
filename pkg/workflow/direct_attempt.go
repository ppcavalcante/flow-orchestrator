package workflow

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"time"
)

// prepareRetry runs after SP exclusion but before any writer or epoch bump.
// The writer repeats all binding and journal checks. Inputs arriving after
// this read remain durable and can be driven by the next call.
func (w *Workflow) prepareRetry(ctx context.Context, o *directOpening) error {
	s := o.store
	clock := w.Clock
	if clock == nil {
		clock = SystemClock()
	}
	l := &durableLedger{s: s, live: clock, mono: s.monoNow, rnd: rand.Float64, deadlines: make(map[string]time.Time)}
	o.ledger = l
	now := l.now() // never call a supplied clock with the only connection pinned
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return classifyTxErr("prepared wake", err)
	}
	defer tx.Rollback() //nolint:errcheck // read only
	st, err := readDirectRef(ctx, tx, o.auth.ref)
	if err != nil {
		return err
	}
	o.status = st
	if st.State != directParked || st.Active || st.CancelRequested {
		return nil
	}
	id := st.Ref.WorkflowID
	// A drive parked by a plain definition has no ledger and may even
	// predate the attempt_gen column. Match the definition before either
	// lookup, in the same snapshot used for the due decision.
	var mode int64
	var digest []byte
	if err = tx.QueryRowContext(ctx, "SELECT mode,def_digest FROM direct_drives WHERE workflow_id=?", id).Scan(&mode, &digest); err != nil {
		return classifyTxErr("prepared wake definition", err)
	}
	if mode != 0 && string(digest) != o.auth.digest {
		return ErrDefinitionChanged
	}
	policies, _ := durablePolicies(w.dag)
	if l.auth, err = validateLedgerBindingTx(ctx, tx, id, o.auth.digest, policies, false); err != nil {
		return err
	}
	l.rows = make(map[string]attemptRow)
	var match bool
	if err = tx.QueryRowContext(ctx, `SELECT attempt_gen IS 1 FROM direct_drives WHERE workflow_id=?`, id).Scan(&match); err != nil {
		return classifyTxErr("prepared wake binding", err)
	}
	if !match || l.auth.generation != 1 {
		return errDirectCorrupt
	}
	ob, err := boundObligations(ctx, tx, id, 0, l.rows)
	if err != nil {
		return err
	}
	if ob.pending != 0 || ob.open != 0 {
		return nil
	}
	if len(l.observeDeferrals(now, now, l.monoNow())) != 0 {
		return nil
	}
	for name, row := range l.rows {
		if l.isDue(name, row) {
			return nil
		}
	}
	if !st.NextWake.IsZero() && st.NextWake.UnixNano() <= now {
		return nil
	}
	// A signal for an unrelated (or already consumed) node is not a wake.
	for name, n := range w.dag.nodes {
		var signal string
		switch a := n.action.(type) {
		case *waitForSignalAction:
			signal = a.signalName
		case *waitForSignalOrTimeoutAction:
			signal = a.signalName
		case *approvalAction:
			signal = a.signalName
		case *waitForConditionAction: // explicitly polled external condition
		default:
			continue
		}
		var due bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM nodes WHERE workflow_id=?1 AND node_name=?2 AND status='waiting')
 AND (?3='' OR EXISTS(SELECT 1 FROM signals WHERE workflow_id=?1 AND name=?3))`, id, name, signal).Scan(&due)
		if err != nil {
			return classifyTxErr("prepared signal wake", err)
		}
		if due {
			return nil
		}
	}
	return ErrRunNotDue
}

// Read the complete manifest and journal in the same snapshot as the pin.
func (w *Workflow) loadRetry(ctx context.Context, q directDB, o *directOpening) error {
	policies, byName := durablePolicies(w.dag)
	auth, err := validateLedgerBindingTx(ctx, q, q.id, o.auth.digest, policies, false)
	if err != nil {
		return err
	}
	if auth.generation != 1 {
		return errDirectCorrupt
	}
	if _, err = boundObligations(ctx, q, q.id, 0, nil); err != nil {
		return err
	}
	rows, err := readAttemptRowsTx(ctx, q, q.id, o.data)
	if err != nil {
		return err
	}
	req, err := pendingResolutionsTx(ctx, q, q.id)
	if err != nil {
		return err
	}
	if l := o.ledger; l != nil {
		l.auth, l.rows, l.requests, l.rev, l.policies = auth, rows, req, o.rev.journal, byName
	}
	return nil
}

// The outer direct writer opens first and closes last. One journal bump
// advances both protocols, even when retiring with no node changes.
func (w directWrite) writeAttempts(ctx context.Context, q directDB, id string) error {
	lw := w.ledger
	if err := lw.consume(w.data); err != nil {
		return err
	}
	pre, err := beginLedgerWriteTx(ctx, q, lw)
	if err != nil {
		return err
	}
	if lw.retire {
		err = openAttemptGap(ctx, q, id)
	} else {
		err = openLedgerAnchorTx(ctx, q, id, w.data, pre)
	}
	if err != nil {
		return err
	}
	if !lw.retire {
		if err = w.writeRows(ctx, q, id); err != nil {
			return err
		}
	}
	if err = finishLedgerWriteTx(ctx, q, id, lw, nil, true); err != nil {
		return err
	}
	lw.committedRev = pre + 1
	return nil
}

func (r *directRun) reconcile() error {
	ctx := context.Background()
	l := r.ledger
	// At most one new request per durable node and one cancellation can
	// invalidate plans under this grant. Fail closed on any further churn.
	for retries := len(l.rows) + 1; retries >= 0; retries-- {
		// A concurrent request or intent can only change a plan once per
		// blocking node. Reload after a refusal. Never reuse speculative edits.
		err := r.store.directImmediate(ctx, r.auth.ref.WorkflowID, r.check, func(q directDB) error {
			if err := r.verifyGrant(ctx, q); err != nil {
				return err
			}
			st, err := readDirectStatus(ctx, q, q.id)
			if err != nil {
				return err
			}
			r.status = st
			if err = r.w.loadDirectTx(ctx, q, r.directOpening); err != nil {
				return err
			}
			return r.w.loadRetry(ctx, q, r.directOpening)
		})
		if err != nil {
			return err
		}
		now := l.now()
		rb := l.observeDeferrals(now, now, l.monoNow())
		r.data.beginDeltaCapture()
		err = r.w.reconcileDurable(r.data, l, rb)
		r.data.endDeltaCapture()
		if !errors.Is(err, errResolutionsChanged) {
			return err
		}
	}
	return errResolutionsChanged
}

func (r *directRun) writeRetry(lw *attemptWrite, d *WorkflowData, op directOperation, delta ChangeSet) error {
	stopping := len(readyHardFailures(r.w.dag, d)) != 0 || (lw.requests != nil && r.status.StopTrigger != 0)
	if stopping {
		op = directFull
	}
	return r.checkpoint(directWrite{op: op, data: d, delta: delta, ledger: lw}, stopping)
}

// Check the precise reservation and pin together immediately before
// invocation. Only the coordinator ever reads or writes the ledger maps.
func (r *directRun) admitAttempt(ctx context.Context, name string, number uint32) error {
	if err := r.check(); err != nil {
		return err
	}
	stop, err := r.observeAttempt(name, number)
	if r.store.retryDirectRead(err) {
		stop, err = r.observeAttempt(name, number)
	}
	if err != nil {
		return r.lost(err)
	}
	if stop == directStopCancel {
		r.interrupt(errAdmissionCancelled)
		return errAdmissionCancelled
	}
	if stop != 0 {
		return errDirectStopped
	}
	if err = r.check(); err != nil {
		return err
	}
	return ctx.Err()
}

// Start a fresh snapshot on each try so a cancellation committed after
// the first grant read is visible when rechecking the reservation.
func (r *directRun) observeAttempt(name string, number uint32) (int64, error) {
	bg := context.Background()
	tx, err := r.store.db.BeginTx(bg, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, classifyTxErr("read prepared reservation", err)
	}
	defer tx.Rollback() //nolint:errcheck // read only
	stop, err := r.observeGrant(bg, tx, nil)
	if err != nil {
		return 0, err
	}
	var ok bool
	err = tx.QueryRowContext(bg, `SELECT EXISTS(SELECT 1 FROM node_attempts WHERE workflow_id=?1 AND node_name=?2 AND state=?3 AND reserved=?4 AND used=?4)`, r.auth.ref.WorkflowID, name, AttemptStateOpen, number).Scan(&ok)
	if err != nil {
		return 0, classifyTxErr("read prepared reservation", err)
	}
	if !ok {
		return 0, errDirectCorrupt
	}
	return stop, nil
}
