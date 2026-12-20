package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Only admission is visible to an engine wrapper. Journal authority is
// passed explicitly, never offered to a workflow invoked by an action.
type preparedGate func(context.Context) error
type preparedGateKey struct{}

func clearPreparedGate(ctx context.Context) context.Context {
	if gate, ok := ctx.Value(preparedGateKey{}).(preparedGate); !ok || gate == nil {
		return ctx
	}
	return context.WithValue(ctx, preparedGateKey{}, preparedGate(nil))
}

func admitPrepared(ctx context.Context) error {
	if ctx != nil {
		if gate, ok := ctx.Value(preparedGateKey{}).(preparedGate); ok && gate != nil {
			if err := gate(ctx); err != nil {
				if errors.Is(err, errAdmissionCancelled) {
					return context.Canceled
				}
				return err
			}
		}
	}
	return nil
}

// The coordinator alone mutates the opening's data, revisions and status.
// Workers and the watcher use only the immutable grant and the loss latch.
type directRun struct {
	*directOpening
	w         *Workflow
	ctx       context.Context
	interrupt context.CancelCauseFunc
	loss      context.Context
	lose      context.CancelCauseFunc

	result        readyOutcome
	rollbackProof directRevision
	cleanup       error
}

func (w *Workflow) newDirectRun(ctx context.Context, o *directOpening) *directRun {
	clock := w.Clock
	if clock == nil {
		clock = SystemClock()
	}
	ctx = withClock(withoutCurrentAttempt(scopeScheduledSlot(ctx, w)), clock)
	ctx = context.WithValue(ctx, driveScopeKey{}, (*driveScope)(nil))
	ctx = context.WithValue(ctx, inheritScopeKey{}, (*driveScope)(nil))
	ctx = context.WithValue(ctx, driveFenceOfferKey{}, (*driveFenceOffer)(nil))
	loss, lose := context.WithCancelCause(context.Background())
	r := &directRun{directOpening: o, w: w, loss: loss, lose: lose}
	ctx = clearPreparedGate(ctx)
	if o.ledger != nil {
		o.ledger.direct = r
	}
	r.ctx, r.interrupt = context.WithCancelCause(ctx)
	return r
}

func (r *directRun) close() {
	r.interrupt(nil)
	r.lose(errLeaseClosed)
	r.unlock()
}

func (r *directRun) check() error {
	if err := context.Cause(r.loss); err != nil {
		return err
	}
	return r.auth.guard.check()
}

func (r *directRun) lost(err error) error {
	if !errors.Is(err, ErrFencedOut) {
		err = fmt.Errorf("%w: %w", errLeaseAssuranceLost, err)
	}
	r.lose(err)
	r.interrupt(err)
	if g := r.auth.guard; g != nil {
		return g.lose(err)
	}
	return context.Cause(r.loss)
}

// observe linearizes admission in one fresh snapshot, including the grant
// receipt, exact MP lease and stop. A slow watcher can delay interruption
// but never grant permission. Publish unverifiable ownership under s.mu.
func (r *directRun) observe() (int64, error) {
	s := r.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := r.check(); err != nil {
		return 0, err
	}
	stop, err := r.observeGrant(context.Background(), s.db, nil)
	// SP holds the process-wide pin across a transient read failure.
	// Retry the entire observation once. Never retry a missing grant, or
	// admit from a cached result if the fresh snapshot is still unavailable.
	if s.retryDirectRead(err) {
		stop, err = r.observeGrant(context.Background(), s.db, nil)
	}
	if err != nil {
		return 0, r.lost(err)
	}
	if err = r.check(); err != nil {
		return 0, err
	}
	if stop == directStopCancel {
		r.interrupt(errAdmissionCancelled)
	}
	return stop, nil
}

func (s *SQLiteStore) retryDirectRead(err error) bool {
	return err != nil && !s.dur.mp && !errors.Is(err, ErrFencedOut) && (errors.Is(err, ErrBusy) || errors.Is(err, ErrIO))
}

func (r *directRun) forward(ctx context.Context) error {
	stop, err := r.observe()
	if err != nil {
		return err
	}
	if stop == directStopCancel {
		return errAdmissionCancelled
	}
	if stop != 0 {
		return errFailFast
	}
	return ctx.Err()
}

func (r *directRun) undo(ctx context.Context) error {
	stop, err := r.observe()
	if err != nil {
		return err
	}
	if stop != directStopFailure && stop != directStopCancel {
		return errDirectCorrupt
	}
	return ctx.Err()
}

// Keep polling through host interruption and rollback. Join outside all
// locks before the final transaction so a released pin never looks lost.
func (r *directRun) watch() func() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(50 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-r.loss.Done():
				return
			case <-t.C:
				if _, err := r.observe(); err != nil {
					return
				}
			}
		}
	}()
	return func() { close(stop); <-done }
}

// The first committed stop wins. Record the failure and rollback marker
// in the same FULL write. A prior cancellation survives a late failure.
func (r *directRun) recordStop(ctx context.Context, q directDB) error {
	d := r.data
	saga := r.w.hasCompensations()
	var stop int64
	err := q.QueryRowContext(ctx, `SELECT coalesce(stop_trigger,0) FROM direct_drives WHERE workflow_id=?`, q.id).Scan(&stop)
	if err != nil {
		return classifyTxErr("direct stop", err)
	}
	halted := len(readyHardFailures(r.w.dag, d)) != 0
	if stop == 0 {
		if !halted {
			return errDirectCorrupt
		}
		stop = directStopHalt
		if saga {
			stop = directStopFailure
		}
	}
	if stop != directStopCancel && !halted {
		return errDirectCorrupt
	}
	(&readyDrive{base: d}).disarmWaits()
	if saga {
		d.SetRollingBack(true)
		trigger := TriggerFailure
		if stop == directStopCancel {
			trigger = TriggerCanceled
		}
		d.SetTriggerCause(trigger)
	}
	// A plain cancellation without a failure remains in state 5 until
	// settlement. State 6 always has a durable halt or rollback marker.
	if !saga && !halted {
		return nil
	}
	return execOneRow(ctx, q, "direct stop", `UPDATE direct_drives SET state=6,stop_trigger=?
 WHERE workflow_id=? AND active_epoch=? AND w_open=0 AND state IN (2,5,6)`, stop, q.id, r.auth.epoch)
}

func (r *directRun) checkpoint(w directWrite, stopping bool) error {
	ctx := context.Background() // a stopped host still owes its returned results
	w.before, w.drain = r.rev, true
	var next directStatus
	err := r.store.directImmediate(ctx, r.auth.ref.WorkflowID, r.check, func(q directDB) error {
		if err := r.check(); err != nil {
			return err
		}
		if err := r.verifyGrant(ctx, q); err != nil {
			if r.ledger != nil && errors.Is(err, ErrFencedOut) {
				return r.lost(err)
			}
			return err
		}
		if lw := w.ledger; lw != nil {
			st, e := readDirectStatus(ctx, q, q.id)
			if e != nil {
				return e
			}
			if lw.requests != nil && st.StopTrigger != r.status.StopTrigger {
				return errResolutionsChanged
			}
			if st.StopTrigger != 0 && lw.reserves() {
				return errAdmissionCancelled
			}
			if st.StopTrigger != 0 && lw.resolves() {
				return errResolutionsChanged
			}
		}
		if stopping {
			if err := r.recordStop(ctx, q); err != nil {
				return err
			}
		}
		if err := r.store.writeDirectTx(ctx, q, r.auth, w); err != nil {
			return err
		}
		var e error
		next, e = readDirectStatus(ctx, q, q.id)
		return e
	})
	if errors.Is(err, errFullTxCleanup) {
		r.cleanup = err
	} else if err != nil {
		return err
	}
	r.status = next
	r.rev.writer++
	if w.op != directAck {
		r.rev.journal++
	}
	if next.CancelRequested {
		r.interrupt(errAdmissionCancelled)
	}
	return r.check()
}

func (r *directRun) save(d *WorkflowData) error {
	if r.ledger != nil {
		return r.ledger.save(d)
	}
	return r.checkpoint(directWrite{op: directFull, data: d}, false)
}

func (r *directRun) runForward() error {
	d := r.data
	d.setReserved(defDigestKey, r.auth.digest)
	if r.rev.journal == 0 {
		if err := r.save(d); err != nil {
			return err
		}
	}
	d.beginDeltaCapture()
	defer d.endDeltaCapture()
	commit := func() error {
		if r.ledger != nil {
			return r.ledger.commit(d)
		}
		delta, _ := d.drainDeltaCapture()
		if len(readyHardFailures(r.w.dag, d)) != 0 {
			return r.checkpoint(directWrite{op: directFull, data: d}, true)
		}
		return r.checkpoint(directWrite{op: directDelta, data: d, delta: delta}, false)
	}
	ack := func(ids []string) error { return r.checkpoint(directWrite{op: directAck, ack: ids}, false) }
	inv := &resumableInvocation{w: r.w}
	err := r.w.executeReady(r.ctx, d, commit, ack, r.save, r.store, inv, nil, r.ledger, r)
	return shieldNestedInterruption(inv, err)
}

// runPass returns a diagnostic. Only the coordinator's explicit result
// authorizes finalization, never errors.Is on an application error.
func (r *directRun) runPass() error {
	join := r.watch()
	defer join()
	r.result = 0
	var cause error
	if r.ledger != nil {
		if err := r.reconcile(); err != nil {
			return err
		}
	}
	if r.status.StopTrigger == 0 {
		cause = r.runForward()
		if r.result == 0 {
			return cause
		}
		if r.status.StopTrigger == 0 {
			return cause
		}
	}
	r.result = 0
	if r.ledger != nil {
		if err := r.reconcile(); err != nil {
			return err
		}
	}
	if r.status.State != directStopping {
		r.data.setReserved(defDigestKey, r.auth.digest)
		var err error
		if r.ledger != nil {
			r.ledger.checkRequests = true
			err = r.ledger.save(r.data)
		} else {
			err = r.checkpoint(directWrite{op: directFull, data: r.data}, true)
		}
		if err != nil {
			return err
		}
	}
	switch r.status.StopTrigger {
	case directStopCancel:
		cause = context.Canceled
	case directStopHalt, directStopFailure:
		if cause == nil {
			cause = newExecutionError(readyHardFailures(r.w.dag, r.data))
		}
	default:
		return errDirectCorrupt
	}
	if !r.data.IsRollingBack() {
		r.result = readyHalted
		if r.status.StopTrigger == directStopCancel {
			r.result = readyCancelled
		}
		return cause
	}
	opts := rollbackOpts{
		strict: true, isolate: true, admit: r.undo, prepared: r.undo,
		owner: &leaseOwnership{scope: &driveScope{}, admit: r.check, check: r.check, lost: r.loss.Done()},
		finalSave: func(d *WorkflowData) error {
			if err := r.save(d); err != nil {
				return err
			}
			if err := r.undo(context.Background()); err != nil {
				return err
			}
			r.rollbackProof = r.rev
			r.result = readyRolledBack
			return nil
		},
	}
	return r.w.finishRollbackWith(r.data, cause, r.save, opts)
}
