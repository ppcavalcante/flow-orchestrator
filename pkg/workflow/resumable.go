package workflow

import (
	"context"
	"errors"
	"fmt"
)

// ErrInterrupted reports that ExecuteResumable stopped because its caller's context ended (a host shutdown or a
// deadline), after durably keeping what finished: the run is resumable from its committed state by driving the same
// workflow id again. The error also matches the context's error (context.Canceled or context.DeadlineExceeded) and,
// when one was given, the context's own cause (errors.Is can match a cause only if its value compares safely).
// ExecuteResumable's result matches it only for the drive's own
// interruption: when an action, a migration or a compensation returns the interruption of a drive it started itself,
// the result reports that error (its text, and errors.Is and errors.As for every other target) without matching
// ErrInterrupted.
var ErrInterrupted = errors.New("workflow interrupted: resumable from its committed state")

// ExecuteResumable drives a DurableReadyNodes workflow like Execute, except for what the end of ctx means. Here it is a
// host interruption, not a cancellation of the run:
//
//   - no new node launches; the running ones are asked to stop through their context and drained;
//   - a node that completed is committed (and synced) as usual, and a node stopped by the request goes back to
//     Pending, so it runs again when the run is resumed; a waiting node keeps its wait;
//   - nothing is compensated and no rollback starts: the run is not rolled back because the host went away;
//   - the call returns an error matching ErrInterrupted only once that state is checkpointed, synced and, on a claimed
//     store, still owned by this drive (otherwise it returns the store fault or ErrFencedOut).
//
// The call reports an interruption when the request kept work from running: a node it stopped, or a node the drive
// did not get to that is ready (a Pending node whose dependencies are resolved, or a waiting node whose wake the
// drive never checked). A node blocked behind a wait is not such work: when the drain leaves only waits, the call
// returns ErrSuspended, and when it settles the run, the run's outcome.
//
// A node is counted as interrupted only when its action returned a cancellation error (one that matches
// context.Canceled, context.DeadlineExceeded or the context's cause) after the request reached it. A cause is
// recognized by errors.Is only when the cause's value compares safely with ==: with a cause of a non-comparable
// type (a slice, a map) or one holding a non-comparable value (an interface field holding a slice), an action must
// return ctx.Err() (or wrap it), or its return is a genuine failure. Return ctx.Err() whenever unsure. A node's own
// timeout, or any other error, is a genuine failure. An action that fails on its own while being cancelled should
// return its own error without wrapping the context's; an error that joins both is classified as interrupted.
//
// Precedence: a hard failure committed before or during the drain wins, and the call reports it as Execute would
// (rolling back a saga); a node whose own timeout fired is a failure even if the host stopped afterwards. A run whose
// rollback already started only resumes the rollback.
//
// Resume with the same workflow id, through Execute or ExecuteResumable. Committed nodes never run again; an action
// that was running when the host stopped may run again, so actions must be idempotent (keep stable effect keys).
// Only the drive that ExecuteResumable starts has these semantics: a workflow an action drives from inside it uses
// its own entry point's. ExecuteResumable refuses a level graph (ErrValidation), before it acquires anything; a level
// graph keeps Execute's caller-cancel behaviour.
func (w *Workflow) ExecuteResumable(ctx context.Context) (err error) {
	if err := w.checkGraph(); err != nil {
		return err
	}
	if w.dag.mode != DurableReadyNodes {
		return fmt.Errorf("%w: ExecuteResumable drives a DurableReadyNodes graph; workflow %q is a level graph (use Execute)",
			ErrValidation, w.WorkflowID)
	}
	if err := w.preflightReadyFor(queueOffered(ctx, w)); err != nil {
		return err
	}
	if err := w.reserveRawStart(ctx); err != nil {
		return err
	}
	inv := &resumableInvocation{w: w}
	dctx, release, err := w.acquireDrive(ctx)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) { // the host went away before the drive began: nothing changed
			return interruptedError(ctx, inv)
		}
		return shieldNestedInterruption(inv, err) // a Locker's own error is not this call's interruption
	}
	defer finishDriveGrant(dctx, w, release, &err)
	return shieldNestedInterruption(inv, w.executeLocked(context.WithValue(dctx, resumableOfferKey{}, inv)))
}

// resumableInvocation identifies one ExecuteResumable call: its drive's interruption is the only result of that call
// that matches ErrInterrupted. The *Workflow alone cannot tell two calls apart (a migration or a Locker can drive the
// same Workflow again), and the field keeps every invocation a distinct allocation.
type resumableInvocation struct{ w *Workflow }

// driveInterruption is the error of a drive's own interruption (interruptedError), naming the call it belongs to.
type driveInterruption struct {
	inv *resumableInvocation
	err error
}

func (e *driveInterruption) Error() string { return e.err.Error() }
func (e *driveInterruption) Unwrap() error { return e.err }

// interruptedError is the error ExecuteResumable returns for an interruption: it matches ErrInterrupted, the
// context's error (context.Canceled or context.DeadlineExceeded) and, when one was given, the context's own cause.
func interruptedError(ctx context.Context, inv *resumableInvocation) error {
	err, cause := ctx.Err(), context.Cause(ctx)
	switch {
	case cause == nil:
		return &driveInterruption{inv, fmt.Errorf("%w: %w", ErrInterrupted, err)}
	case errors.Is(cause, err): // the cause is the context's error, or already carries it
		return &driveInterruption{inv, fmt.Errorf("%w: %w", ErrInterrupted, cause)}
	default:
		return &driveInterruption{inv, fmt.Errorf("%w: %w (%w)", ErrInterrupted, cause, err)}
	}
}

// shieldNestedInterruption keeps a result that is not this call's own interruption from matching ErrInterrupted: an
// action, a migration, a compensation or a Locker that returns the interruption of another drive (of this workflow
// too) has its error reported, but that interruption is not this call's.
func shieldNestedInterruption(inv *resumableInvocation, err error) error {
	if err == nil {
		return nil
	}
	if di, ok := err.(*driveInterruption); ok && di.inv == inv { //nolint:errorlint // the call's own result, never wrapped
		return err
	}
	if !errors.Is(err, ErrInterrupted) {
		return err
	}
	return nestedInterruption{err}
}

// nestedInterruption reports err unchanged (its text, errors.Is for every other target, errors.As) except that it
// does not match ErrInterrupted. It does not unwrap, so errors.Is cannot reach the nested sentinel through it.
type nestedInterruption struct{ err error }

func (e nestedInterruption) Error() string { return e.err.Error() }

func (e nestedInterruption) Is(target error) bool {
	return target != ErrInterrupted && errors.Is(e.err, target) //nolint:errorlint // identity of the sentinel
}

func (e nestedInterruption) As(target any) bool { return errors.As(e.err, target) }

// resumableOfferKey carries the call (*resumableInvocation) whose drive ExecuteResumable started.
type resumableOfferKey struct{}

// scopeResumable runs at the start of every drive body: the drive serves an ExecuteResumable call only if that call
// offered it to this very *Workflow, and a drive nested inside it (an action driving a workflow) serves none.
func scopeResumable(ctx context.Context, w *Workflow) (context.Context, *resumableInvocation) {
	v := ctx.Value(resumableOfferKey{})
	if v == nil {
		return ctx, nil
	}
	offered, _ := v.(*resumableInvocation) //nolint:errcheck // a masked offer is a typed nil
	ctx = context.WithValue(ctx, resumableOfferKey{}, (*resumableInvocation)(nil))
	if offered == nil || offered.w != w {
		return ctx, nil
	}
	return ctx, offered
}
