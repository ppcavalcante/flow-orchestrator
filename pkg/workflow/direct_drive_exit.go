package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	directSuccess int64 = iota + 1
	directCancelled
	directFailure
	directCompensationFailed
)

var errDirectRedirect = errors.New("prepared settlement observed a pending cancellation")

func (w *Workflow) executeDrive(ctx context.Context, ref driveRef) (directStatus, error) {
	o, err := w.openDirectDrive(ctx, ref)
	if err != nil {
		if o != nil && errors.Is(err, ErrRunNotDue) {
			return o.status, err
		}
		return directStatus{}, err
	}
	if o.status.Terminal {
		return o.status, nil
	}
	r := w.newDirectRun(ctx, o)
	defer r.close()
	if s := r.store; s.guardEvery > 0 {
		a := r.auth
		g := newLeaseGuard(s, ref.WorkflowID, a.owner, FencingToken(a.token), r.anchor, func(err error) {
			r.lose(err)
			r.interrupt(err)
		}, r.renew)
		r.auth.guard = g
		g.start(r.anchor)
		defer g.stopAndJoin()
	}
	return r.finishPass(r.runPass())
}

// A guarded prepared grant cannot use the raw direct UPDATE. Keep the
// bounded BEGIN/commit protocol, changing only the typed lease step.
func (r *directRun) renew(ctx context.Context, g *leaseGuard, budget time.Duration) error {
	return r.store.renewGuardedTx(ctx, g, budget, func(ctx context.Context, tx *sql.Tx) error {
		q := directDB{directSQL: tx, id: r.auth.ref.WorkflowID}
		err := r.store.directLeaseTx(ctx, q, r.auth, directRenew)
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrFencedOut) {
			return err
		}
		if ctx.Err() != nil {
			return errRenewBusy
		}
		return fmt.Errorf("%w: prepared renewal: %w", errLeaseAssuranceLost, err)
	})
}

func (r *directRun) finishPass(diag error) (directStatus, error) {
	g := r.auth.guard
	for pass := 0; pass < 2; pass++ {
		// The watcher and all action calls have joined. Keep the watchdog
		// live through the last authorization, even while renewal is paused.
		g.pauseRenewal()
		if err := r.check(); err != nil {
			return directStatus{}, err
		}
		if r.result == 0 {
			// No attested exit. The pin stays for recovery. In particular a
			// failed save must not certify that all late effects were recorded.
			if diag == nil {
				diag = errDirectCorrupt
			}
			return directStatus{}, diag
		}
		st, err := r.finalize()
		if errors.Is(err, errDirectRedirect) && pass == 0 {
			r.status = st
			if err = g.resumeRenewal(); err != nil {
				return directStatus{}, err
			}
			diag = r.runPass()
			continue
		}
		if err != nil && !errors.Is(err, errFullTxCleanup) {
			return directStatus{}, err
		}
		g.close()
		if err != nil || r.cleanup != nil {
			return st, errors.Join(diag, err, r.cleanup)
		}
		return st, diag
	}
	return directStatus{}, errDirectCorrupt
}

// exitDecision uses a fresh verified journal inside the writer. Explicit
// outcomes from the joined coordinator are required even if every visible
// node looks terminal. A compensation failure is a settled failure, not
// evidence that the effect was undone.
func (r *directRun) exitDecision(st directStatus, d *WorkflowData) (directState, int64, error) {
	var waiting, pending, failedUndo, armed bool
	d.ForEachWait(func(string, int64) { armed = true })
	for name := range r.w.dag.nodes {
		status, _ := d.GetNodeStatus(name)
		switch status {
		case Waiting:
			waiting = true
		case CompensationFailed:
			failedUndo = true
		default:
			pending = pending || !isTerminalStatus(status)
		}
	}
	if st.StopTrigger == 0 && !st.CancelRequested {
		switch r.result {
		case readySucceeded:
			if !waiting && !pending && !armed {
				return directSettled, directSuccess, nil
			}
		case readyParked:
			if waiting || (r.ledger != nil && st.Indeterminate) {
				return directParked, 0, nil
			}
		case readyShutdown:
			return directInterrupted, 0, nil
		}
		return 0, 0, errDirectCorrupt
	}
	if armed {
		return 0, 0, errDirectCorrupt
	}
	if d.IsRollingBack() {
		if r.result != readyRolledBack || r.rollbackProof != r.rev || r.rev.journal <= 0 || r.w.hasPendingCompensation(d) {
			return 0, 0, errRollbackUnproven
		}
		if failedUndo {
			return directSettled, directCompensationFailed, nil
		}
	} else if r.w.hasCompensations() ||
		(st.StopTrigger == directStopCancel && r.result != readyCancelled) ||
		(st.StopTrigger == directStopHalt && r.result != readyHalted) {
		return 0, 0, errDirectCorrupt
	}
	switch st.StopTrigger {
	case directStopCancel:
		return directSettled, directCancelled, nil
	case directStopHalt, directStopFailure:
		return directSettled, directFailure, nil
	default:
		return 0, 0, errDirectCorrupt
	}
}

// finalize holds a FULL immediate writer from the decisive intent read
// through the release and publication. A redirect rolls the transaction
// back unchanged, retaining this incarnation for cancellation cleanup.
func (r *directRun) finalize() (directStatus, error) {
	ctx := context.Background()
	a := r.auth
	var after directStatus
	err := r.store.directImmediate(ctx, a.ref.WorkflowID, r.check, func(q directDB) error {
		if err := r.check(); err != nil {
			return err
		}
		if err := r.verifyGrant(ctx, q); err != nil {
			return err
		}
		st, err := readDirectStatus(ctx, q, q.id)
		if err != nil {
			return err
		}
		if st.CancelRequested && st.StopTrigger == directStopCancel && (r.result == readySucceeded || r.result == readyParked || r.result == readyShutdown) {
			after = st
			return errDirectRedirect
		}
		snapshot := directOpening{store: r.store, auth: a, status: st}
		if err = r.w.loadDirectTx(ctx, q, &snapshot); err != nil {
			return err
		}
		if snapshot.rev != r.rev || r.rev.journal == 0 {
			return ErrJournalChanged
		}
		var foreign bool
		if err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM work_queue WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM ready_runs WHERE workflow_id=?1)
 OR (?2 AND EXISTS(SELECT 1 FROM attempt_runs WHERE workflow_id=?1))`, q.id, r.ledger == nil).Scan(&foreign); err != nil {
			return classifyTxErr("prepared obligations", err)
		}
		if foreign {
			return errDirectCorrupt
		}
		state, outcome, err := r.exitDecision(st, snapshot.data)
		if err != nil {
			return err
		}
		if r.ledger != nil {
			policies, _ := durablePolicies(r.w.dag)
			if _, err = validateLedgerBindingTx(ctx, q, q.id, a.digest, policies, false); err != nil {
				return err
			}
			ob, e := boundObligations(ctx, q, q.id, 0, nil)
			if e != nil {
				return e
			}
			if ob.open > 0 || (state == directSettled && ob.any()) {
				return errDirectCorrupt
			}
			if state == directSettled {
				lw := &attemptWrite{auth: r.ledger.auth, expectRev: r.rev.journal, retire: true}
				if e = r.store.writeDirectTx(ctx, q, a, directWrite{op: directFull, before: r.rev, data: snapshot.data, drain: true, ledger: lw}); e != nil {
					return e
				}
			}
		}
		if r.store.dur.mp {
			if err = r.store.directLeaseTx(ctx, q, a, directRelease); err != nil {
				return err
			}
		}
		if state == directSettled && r.ledger != nil {
			if err = checkRetryLink(ctx, q, q.id, true); err != nil {
				return err
			}
			ob, e := boundObligations(ctx, q, q.id, 0, nil)
			if e != nil {
				return e
			}
			if !ob.retired || ob.any() {
				return errDirectCorrupt
			}
		}
		if err = r.publishExitTx(ctx, q, st, state, outcome); err != nil {
			return err
		}
		after, err = readDirectStatus(ctx, q, q.id)
		if err != nil {
			return err
		}
		want := st
		want.Active = false
		want.LastRenewal = time.Time{}
		want.State, want.Outcome, want.Terminal = state, outcome, state == directSettled
		if st.CancelRequested {
			want.Drained, want.DrainedEpoch = true, a.epoch
		}
		if after != want {
			return errDirectCorrupt
		}
		if r.store.retention && after.Terminal && !after.PredecessorUnknown {
			return publishMember(ctx, q, q.id, terminalProof{store: r.store, authority: "prepared", epoch: int64(a.epoch), token: int64(a.token), //nolint:gosec // positive SQLite counters
				outcome: fmt.Sprint(outcome), nonce: r.nonce[:], dag: r.w.dag, rollback: r.rollbackProof == r.rev}, r.store.clock.Now())
		}
		return nil
	})
	st, err := r.confirmExit(after, err)
	if st.Terminal && r.ledger != nil {
		r.store.bounds.dropRun(a.ref.WorkflowID)
	}
	return st, err
}

// publishExitTx is the final compare-and-swap inside finalize's writer.
// It independently rejects an obsolete epoch or success after intent.
func (r *directRun) publishExitTx(ctx context.Context, q directDB, st directStatus, state directState, outcome int64) error {
	a := r.auth
	rev := r.rev
	if state == directSettled && r.ledger != nil {
		rev.writer++
		rev.journal++
	}
	return execOneRow(ctx, q, "settle prepared drive", `UPDATE direct_drives SET
 active_epoch=NULL,active_owner=NULL,active_token=NULL,last_renewal=NULL,renewal_epoch=NULL,renewal_token=NULL,
 state=?1,outcome=NULLIF(?2,0),terminal_at=CASE WHEN ?1=7 THEN ?3 END,
 drained_epoch=CASE WHEN ?1=7 AND cancel_at IS NOT NULL THEN epoch END
 WHERE workflow_id=?4 AND generation=?5 AND store_id=?6 AND active_epoch=?7 AND w_open=0 AND w_rev=?8
 AND active_owner IS NULLIF(?9,'') AND active_token IS NULLIF(?10,0)
 AND (SELECT rev FROM journal_revs WHERE workflow_id=?4)=?11
 AND (cancel_at IS NOT NULL)=?12 AND (cancel_at IS NULL OR (?1=7 AND ?2<>1))
 AND stop_trigger IS NULLIF(?13,0)`, state, outcome, r.store.clock.Now().UnixNano(), q.id, a.ref.Generation, a.ref.StoreID[:], a.epoch,
		rev.writer, a.owner, a.token, rev.journal, st.CancelRequested, st.StopTrigger)
}

func (r *directRun) confirmExit(after directStatus, err error) (directStatus, error) {
	if errors.Is(err, errDirectCommit) {
		// A concurrent redrive may already have advanced a nonterminal exit.
		// Never claim its outcome or automatically repeat the previous call.
		current, e := r.store.driveStatus(context.Background(), r.auth.ref)
		if e == nil && current == after && after.Ref == r.auth.ref && after.Epoch == r.auth.epoch && !after.Active {
			if current.Terminal && r.ledger != nil {
				if e = checkRetryLink(context.Background(), r.store.db, current.Ref.WorkflowID, true); e != nil {
					return directStatus{}, e
				}
			}
			return current, nil
		}
	}
	if err != nil && !errors.Is(err, errFullTxCleanup) && !errors.Is(err, errDirectRedirect) {
		return directStatus{}, err
	}
	return after, err
}
