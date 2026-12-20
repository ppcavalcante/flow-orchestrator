package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"time"
)

// M26 R4d-3: the queued durable drive. A top-level queued run whose graph has durable nodes is driven by the same
// durable coordinator as a direct drive, under its queue claim: it binds (and seeds) at its first entry, writes every
// ledger-bearing checkpoint under the exact claim, never retires (its terminal settlement does, in the same FULL
// transaction), reconciles a committed cancellation as a stop of its own (C1, C2) and refuses a reservation or an
// invocation once the cancellation is committed (C3). Its results are tagged on the queue run, as R3's are.

// executeQueuedDurableLocked opens the queued durable run under qr's claim and drives it. Caller holds the drive's
// locker; fence is qr's queue fence.
func (w *Workflow) executeQueuedDurableLocked(ctx context.Context, qr *queueRun, fence driveFence,
	resumable *resumableInvocation) error {
	o, err := w.openQueuedDurable(qr, fence)
	if err != nil {
		return tagQueuedOpen(qr, err)
	}
	defer o.data.endDeltaCapture()
	// Timers read the same store wall clock as the ledger and the claim scan.
	return w.driveDurable(withClock(ctx, qr.s.clock), o, resumable)
}

// openQueuedDurable binds the run to its ledger under the claim (or revalidates its binding), reads its validated
// snapshot and checks it against the run's sticky facts read under the claim, at the same journal revision.
func (w *Workflow) openQueuedDurable(qr *queueRun, fence driveFence) (*openedDurable, error) {
	s, id := qr.s, w.WorkflowID
	if !w.dag.built {
		return nil, fmt.Errorf("%w: workflow %q", ErrDAGNotBuilt, id)
	}
	if err := w.dag.Validate(); err != nil {
		return nil, fmt.Errorf("workflow validation failed: %w", err)
	}
	// The journal the drive resumes is made durable first (an owed barrier is paid), under the claim's conditions.
	if err := s.prepareDrive(id, fence); err != nil {
		return nil, err
	}
	policies, byName := durablePolicies(w.dag)
	digest := w.dag.DefinitionDigest()
	// The run was bound (and seeded) at its first dispatch (prepareQueuedDurable): revalidated here, nothing written.
	b, err := s.bindQueuedDurable(id, qr.a.claim, readyCapQueue, digest, policies, nil)
	if err != nil {
		if errors.Is(err, ErrFencedOut) {
			qr.a.lost.Store(true)
		}
		return nil, ledgerFault{fmt.Errorf("revalidate the attempt ledger binding of %q: %w", id, err)}
	}
	if b.fresh {
		return nil, fmt.Errorf("%w: queued durable run %q had no binding at its drive", ErrCorruptData, id)
	}
	snap, err := s.readLedgerSnapshotOf(id, digest, policies, true)
	if err != nil {
		return nil, ledgerFault{fmt.Errorf("read the attempt ledger of %q: %w", id, err)}
	}
	if *snap.auth != *b.auth {
		return nil, fmt.Errorf("%w: workflow %q was rebound during its drive", ErrJournalChanged, id)
	}
	facts, err := s.readQueuedFacts(id, qr.a)
	if err != nil {
		return nil, err
	}
	if facts.journalRev != snap.rev {
		return nil, fmt.Errorf("%w: workflow %q moved from revision %d to %d while it was opened", ErrJournalChanged,
			id, snap.rev, facts.journalRev)
	}
	data := snap.data
	if err := w.checkGraphIdentity(data); err != nil {
		return nil, err
	}
	if err := readyNormalizeBase(data); err != nil {
		return nil, err
	}
	if err := checkReadyJournal(w.dag, w.hasCompensations(), data, facts); err != nil {
		return nil, err
	}
	qr.cancelOnly = facts.cancelRequested && !facts.halted && !facts.rollingBack
	if w.MetricsConfig != nil {
		data.attachMetricsFromConfig(w.MetricsConfig)
		w.metrics = data.GetMetrics()
	}
	// The store's clocks decide a queued run's deferrals: the claim scan judged its wake on them, and the handle's
	// bounds (the claim's due observation included) are kept by note.
	l := &durableLedger{s: s, auth: snap.auth, rev: snap.rev, rows: snap.attempts, requests: snap.requests,
		policies: byName, live: s.clock, deadlines: make(map[string]time.Time), rnd: rand.Float64, //nolint:gosec // jitter, not security
		fence: fence, qr: qr, mono: s.monoNow}
	now := l.now()
	rebase := l.observeDeferrals(now, now, l.monoNow())
	data.beginDeltaCapture()
	return &openedDurable{data: data, l: l, rebase: rebase}, nil
}

// driveQueuedDurable chooses the queued run's mode after reconcile, R3's precedence: a rollback in progress (or the
// cancellation marker this pass wrote with its cleanup) is resumed under the claim; a stored non-saga halt is
// reported; a cancellation with nothing to compensate is confirmed and reported; otherwise the run goes forward.
func (w *Workflow) driveQueuedDurable(ctx context.Context, data *WorkflowData, l *durableLedger,
	resumable *resumableInvocation) error {
	qr := l.qr
	switch {
	case data.IsRollingBack():
		qr.executed.Store(true)
		var cause error
		if l.marked {
			// Reconcile wrote the marker (a cancellation's cleanup, or a hard resolution): confirmed (synced, then
			// admitted) before any undo.
			if data.TriggerCause() == TriggerCanceled {
				cause = fmt.Errorf("%w: cancellation requested", context.Canceled)
			} else {
				cause = newExecutionError(readyHardFailures(w.dag, data))
			}
			if err := w.confirmQueuedLedger(qr); err != nil {
				qr.tagStop(err)
				return fmt.Errorf("queued drive of %q stopped: %w (rolling back after: %v)", w.WorkflowID, err, cause) //nolint:errorlint // diagnostic text only
			}
		}
		return w.queueRollback(qr, data, cause, l.save)
	case len(readyHardFailures(w.dag, data)) > 0:
		err := newExecutionError(readyHardFailures(w.dag, data))
		qr.tag(queueEndOutcome, readyHalted, err)
		return err
	case qr.cancelOnly:
		// Nothing may be owed (Retained is not owed): reconcile closed or retained every attempt. The cleanup (if
		// any) is confirmed before the cancellation is reported.
		for name, row := range l.rows {
			switch row.state {
			case AttemptStateOpen, AttemptStateDeferred, AttemptStateIndeterminateBlocking:
				err := fmt.Errorf("%w: cancelled run %q still owes node %q (%v)", ErrCorruptData, w.WorkflowID, name, row.state)
				qr.tag(queueEndOutcome, readyFallback, err) // the settlement decides: a protected hold
				return err
			}
		}
		if err := w.confirmQueuedLedger(qr); err != nil {
			qr.tagStop(err)
			return err
		}
		qr.tag(queueEndOutcome, readyCancelled, nil)
		return nil
	default:
		qr.executed.Store(true)
		return w.executeReadyDurable(ctx, data, l, resumable)
	}
}

// confirmQueuedLedger makes the run's last ledger write durable and confirms the claim afterwards.
func (w *Workflow) confirmQueuedLedger(qr *queueRun) error {
	if err := qr.s.Sync(qr.id); err != nil {
		return err
	}
	return qr.admit(context.Background())
}

// tagQueuedOpen tags a queued durable run that could not be opened, by the origin of the error, and returns it.
func tagQueuedOpen(qr *queueRun, err error) error {
	var (
		mismatch *DefinitionMismatchError
		ledger   ledgerFault
	)
	switch {
	case !qr.a.usable():
		qr.tag(queueEndLost, readyFallback, err)
	case errors.As(err, &ledger) && errors.Is(err, ErrCorruptData):
		// An inconsistent ledger under a valid exact claim: the settlement decides (a protected hold, S5), never a
		// corrupt end that skips it.
		qr.tag(queueEndOutcome, readyFallback, err)
	case errors.Is(err, ErrCorruptData):
		qr.tag(queueEndCorrupt, readyFallback, err)
	case errors.As(err, &mismatch), errors.Is(err, ErrDefinitionChanged), errors.Is(err, ErrAttemptRunBound),
		errors.Is(err, ErrValidation), errors.Is(err, ErrDAGNotBuilt):
		qr.tag(queueEndRejected, readyPoison, err)
	default:
		qr.tag(queueEndTransient, readyRetry, err) // busy, I/O, a journal that moved
	}
	return err
}

// tagQueuedFault handles ledger writes only. A skipped write may leave an Open reservation or
// other debt. Settlement checks the claim facts independently before deciding whether to hold.
func tagQueuedFault(qr *queueRun, err error) {
	switch {
	case !qr.a.usable():
		qr.tag(queueEndLost, readyFallback, err)
	case errors.Is(err, ErrCorruptData):
		qr.tag(queueEndOutcome, readyFallback, err)
	default:
		qr.tag(queueEndTransient, readyRetry, err)
	}
}

// requireQueuedBindingNow requires id's active queued attempt binding (a queued durable drive's ownership check).
func (s *SQLiteStore) requireQueuedBindingNow(id string) error {
	var queued, active sql.NullInt64
	err := s.db.QueryRowContext(context.Background(), `SELECT queued, active FROM attempt_runs WHERE workflow_id = ?`, id).
		Scan(&queued, &active)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: queued durable run %q has no attempt binding", ErrCorruptData, id)
	case err != nil:
		return classifyTxErr("queued attempt binding", err)
	case queued.Int64 != 1:
		return attemptBoundError("drive", id)
	case active.Int64 != 1:
		return fmt.Errorf("%w: workflow %q is retired: start new work under a fresh id", ErrAttemptRunBound, id)
	}
	return nil
}

// admitQueuedDurable is a queued durable run's forward admission read (C3), one observation under the store lock: the
// drive's fence conditions, its exact current open claim, the run's active queued binding and top-level retry row,
// and whether its cancellation is committed.
func (s *SQLiteStore) admitQueuedDurable(id string, f driveFence) (cancel bool, err error) {
	if f.queue == nil {
		return false, fmt.Errorf("%w: a queued durable admission needs queue authority", ErrValidation)
	}
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	// Publish loss before another local worker can pass its gate or checkpoint.
	defer func() {
		if err != nil {
			err = f.latchOnFail(err)
		}
	}()
	if !f.queue.usable() {
		return false, fmt.Errorf("%w: %q: this drive lost its queue claim", ErrFencedOut, id)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, classifyTxErr("queued admission begin", err)
	}
	defer tx.Rollback() //nolint:errcheck // read-only
	if err := s.checkLiveCondsLocked(ctx, tx, f.conds); err != nil {
		return false, err
	}
	if err := checkExactClaimLocked(ctx, tx, id, f.queue.claim); err != nil {
		return false, err
	}
	var bound, cancelled bool
	err = tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM attempt_runs WHERE workflow_id = ?1 AND queued = 1 AND active = 1)
		  AND EXISTS (SELECT 1 FROM ready_runs WHERE workflow_id = ?1 AND retry = 1 AND capability = ?2),
		q.cancel_requested IS NOT NULL
		FROM work_queue q WHERE q.workflow_id = ?1 AND q.parent_id IS NULL`, id, readyCapQueue).Scan(&bound, &cancelled)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, fmt.Errorf("%w: %q is not a top-level queued run", ErrFencedOut, id)
	case err != nil:
		return false, classifyTxErr("queued admission", err)
	case !bound:
		return false, fmt.Errorf("%w: queued durable run %q lost its binding", ErrCorruptData, id)
	}
	return cancelled, nil
}

// ledgerFault marks an error of the run's attempt ledger (its binding or snapshot), as opposed to its claim facts.
type ledgerFault struct{ err error }

func (e ledgerFault) Error() string { return e.err.Error() }
func (e ledgerFault) Unwrap() error { return e.err }

// prepareQueuedDurable is a queued durable run's first dispatch (M26 R4d-3), before any managed setup: the built,
// validated graph and its fresh input (a JSON object without reserved keys) are bound to the queue and the attempt
// ledger under the exact claim, the seed in the same FULL transaction (bindQueuedDurable). An existing binding is
// revalidated and nothing is written. errBadQueuedInput: the input was refused before anything was bound.
func prepareQueuedDurable(s *SQLiteStore, dag *DAG, id string, c claimRef, input []byte) error {
	if !dag.built {
		return fmt.Errorf("%w: workflow %q", ErrDAGNotBuilt, id)
	}
	if err := dag.Validate(); err != nil {
		return fmt.Errorf("%w: workflow validation failed: %w", ErrValidation, err)
	}
	// Signal keys depend on this ID. Reject a collision before binding and persisting the input.
	w := Workflow{dag: dag, WorkflowID: id, Store: s}
	if err := w.preflightReadyFor(true); err != nil {
		return fmt.Errorf("%w: %w", errBadQueuedDefinition, err)
	}
	var seed *WorkflowData
	if len(input) > 0 {
		d, err := queuedSeedData(id, input)
		if err != nil {
			return fmt.Errorf("%w: %w", errBadQueuedInput, err)
		}
		seed = d
	}
	policies, _ := durablePolicies(dag)
	_, err := s.bindQueuedDurable(id, c, readyCapQueue, dag.DefinitionDigest(), policies, seed)
	return err
}

// errBadQueuedDefinition identifies a poison definition before any binding is written.
var errBadQueuedDefinition = errors.New("queued durable definition refused")

// errBadQueuedInput: a queued durable run's input refused at its first dispatch (nothing bound).
var errBadQueuedInput = errors.New("queued durable input refused")

// queuedRetryRow reports whether id is a queued durable run (its ready row carries the retry discriminator).
func (s *SQLiteStore) queuedRetryRow(id string) (bool, error) {
	var retry sql.NullInt64
	err := s.db.QueryRowContext(context.Background(), `SELECT retry FROM ready_runs WHERE workflow_id = ?`, id).Scan(&retry)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, classifyTxErr("queued retry row", err)
	}
	return retry.Int64 == 1, nil
}
