package workflow

import (
	"context"
	"fmt"
	"math"
	"time"
)

// Durable node retries (M26 R4). A node of a DurableReadyNodes graph can carry a DurableRetryPolicy: each attempt is
// reserved in the journal before its action runs, its outcome is committed with the node's transition, and a
// retryable failure waits a persisted, jittered delay before the next attempt. The attempt history records kinds,
// numeric codes and timings only — never error text, inputs, outputs or stacks.
//
// Use a single-process *SQLiteStore for direct drives. Top-level queue drives require WithMultiProcess.
// A queue worker can run other nodes during backoff. When the run parks, it releases its slot and lease.
// Eligible workers can reclaim a due run subject to host binding and capacity limits.

// Durable retry bounds.
const (
	MaxDurableAttempts      = 1000                // a policy's total attempts, the first included
	MinDurableRetryDelay    = time.Millisecond    // the smallest delay between attempts
	MaxDurableRetryDelay    = 30 * 24 * time.Hour // the largest delay between attempts
	MaxDurableRetryFactor   = 100.0               // the largest backoff factor
	MaxPublicAttemptCode    = 0x7FFF              // classifier codes above this are recorded as 0 (generic)
	MaxCompensationRetries  = 100                 // WithCompensationRetries' upper bound
	maxRetryPolicyVersion   = 64                  // bytes of a PolicyVersion
	maxAttemptEventsPerPage = 1000                // AttemptEvents' and AttemptRuns' page limit
)

// RetryDecision is a classifier's verdict on one failed attempt: whether it may be retried, and a public numeric code
// recorded in the attempt history (1..MaxPublicAttemptCode; anything else is recorded as 0, generic).
type RetryDecision struct {
	Retry bool
	Code  uint16
}

// DurableRetryPolicy bounds and paces a node's attempts. Every field is validated at Build.
type DurableRetryPolicy struct {
	// MaxAttempts is the total number of attempts, the first included: 1..MaxDurableAttempts.
	MaxAttempts uint32
	// InitialDelay is the delay after the first failed attempt; MaxDelay caps every delay.
	// MinDurableRetryDelay <= InitialDelay <= MaxDelay <= MaxDurableRetryDelay.
	InitialDelay, MaxDelay time.Duration
	// Factor multiplies the delay after each failed attempt: finite, 1..MaxDurableRetryFactor.
	Factor float64
	// Jitter spreads each delay by up to ±Jitter of itself, drawn once per delay: finite, 0..1.
	Jitter float64
	// Classify decides whether a failure may be retried. nil retries every failure, with code 0. A classifier that
	// panics is treated as Retry=false, code 0. Version its semantics with PolicyVersion.
	Classify func(error) RetryDecision
	// PolicyVersion names this policy's semantics, Classify's included: 1..64 printable ASCII bytes. It is part of
	// the definition identity, so a changed policy is refused over a run's existing attempts.
	PolicyVersion string
}

// validate checks p for node.
func (p DurableRetryPolicy) validate(node string) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: node %q: durable retry policy: %s", ErrValidation, node, fmt.Sprintf(format, args...))
	}
	switch {
	case p.MaxAttempts < 1 || p.MaxAttempts > MaxDurableAttempts:
		return bad("MaxAttempts %d is outside 1..%d", p.MaxAttempts, MaxDurableAttempts)
	case p.InitialDelay < MinDurableRetryDelay:
		return bad("InitialDelay %v is below %v", p.InitialDelay, MinDurableRetryDelay)
	case p.MaxDelay < p.InitialDelay:
		return bad("MaxDelay %v is below InitialDelay %v", p.MaxDelay, p.InitialDelay)
	case p.MaxDelay > MaxDurableRetryDelay:
		return bad("MaxDelay %v is above %v", p.MaxDelay, MaxDurableRetryDelay)
	case math.IsNaN(p.Factor) || math.IsInf(p.Factor, 0) || p.Factor < 1 || p.Factor > MaxDurableRetryFactor:
		return bad("Factor %v is not a finite value in 1..%v", p.Factor, MaxDurableRetryFactor)
	case math.IsNaN(p.Jitter) || math.IsInf(p.Jitter, 0) || p.Jitter < 0 || p.Jitter > 1:
		return bad("Jitter %v is not a finite value in 0..1", p.Jitter)
	case validatePolicyVersion(p.PolicyVersion) != nil:
		return bad("PolicyVersion must be 1..%d printable ASCII bytes", maxRetryPolicyVersion)
	}
	return nil
}

// validatePolicyVersion checks a PolicyVersion: 1..64 printable ASCII bytes.
func validatePolicyVersion(v string) error {
	if len(v) == 0 || len(v) > maxRetryPolicyVersion {
		return ErrValidation
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; c < 0x20 || c > 0x7E {
			return ErrValidation
		}
	}
	return nil
}

// publicAttemptCode maps a classifier's code to the recorded one: codes outside 1..MaxPublicAttemptCode are 0.
func publicAttemptCode(c uint16) uint16 {
	if c > MaxPublicAttemptCode {
		return 0
	}
	return c
}

// AttemptKind is the kind of an attempt event.
type AttemptKind uint8

// Attempt event kinds. Started reserves a number; exactly one closing kind (Succeeded, Retrying, Failed, Exhausted,
// Interrupted, Abandoned) ends it. Rebased and Resolved are separate transitions of the node's attempt state.
const (
	AttemptStarted     AttemptKind = 1 // reserved and durable before the action was called
	AttemptSucceeded   AttemptKind = 2
	AttemptRetrying    AttemptKind = 3 // failed, retryable, budget left: NextEligible set
	AttemptFailed      AttemptKind = 4 // failed and not retryable (or failed while the run was stopping)
	AttemptExhausted   AttemptKind = 5 // failed and retryable on the last attempt
	AttemptInterrupted AttemptKind = 6 // the attempt's outcome is unknown; Reason says why
	AttemptAbandoned   AttemptKind = 7 // reserved but provably never invoked (refused at admission)
	AttemptRebased     AttemptKind = 8 // a deferred attempt's eligibility was rebased after a wall-clock regression
	AttemptResolved    AttemptKind = 9 // a host resolution of an unknown outcome was applied
)

var attemptKindNames = [...]string{"", "started", "succeeded", "retrying", "failed", "exhausted", "interrupted",
	"abandoned", "rebased", "resolved"}

func (k AttemptKind) String() string {
	if int(k) < len(attemptKindNames) && k != 0 {
		return attemptKindNames[k]
	}
	return fmt.Sprintf("AttemptKind(%d)", uint8(k))
}

// InterruptReason says why an attempt was interrupted.
type InterruptReason uint8

// Interrupt reasons.
const (
	InterruptNone   InterruptReason = 0
	InterruptCrash  InterruptReason = 1 // the process died with the attempt reserved; found on recovery
	InterruptHost   InterruptReason = 2 // the host stopped the drive (ExecuteResumable's interruption)
	InterruptCancel InterruptReason = 3 // the caller or an operator cancelled the run
	InterruptHalt   InterruptReason = 4 // another node's hard failure halted the run
)

// AttemptState is a node's attempt state.
type AttemptState uint8

// Attempt states.
const (
	AttemptStateNever                 AttemptState = 1  // no attempt yet
	AttemptStateOpen                  AttemptState = 2  // an attempt is reserved and its outcome not yet recorded
	AttemptStateDeferred              AttemptState = 3  // waiting for NextEligible
	AttemptStateSucceeded             AttemptState = 4  // final
	AttemptStateFailed                AttemptState = 5  // final
	AttemptStateExhausted             AttemptState = 6  // final
	AttemptStateIndeterminateBlocking AttemptState = 7  // the last attempt's outcome is unknown: the node waits for a resolution
	AttemptStateIndeterminateRetained AttemptState = 8  // an attempt's outcome is unknown, recorded after the run stopped
	AttemptStateResolvedFailed        AttemptState = 9  // an unknown outcome the host resolved as failed
	AttemptStateClosed                AttemptState = 10 // closed by a cancellation or halt with no attempt open
)

var attemptStateNames = [...]string{"", "never", "open", "deferred", "succeeded", "failed", "exhausted",
	"indeterminate-blocking", "indeterminate-retained", "resolved-failed", "closed"}

func (s AttemptState) String() string {
	if int(s) < len(attemptStateNames) && s != 0 {
		return attemptStateNames[s]
	}
	return fmt.Sprintf("AttemptState(%d)", uint8(s))
}

func (s AttemptState) valid() bool { return s >= AttemptStateNever && s <= AttemptStateClosed }

// AttemptEvent is one entry of a node's attempt history.
type AttemptEvent struct {
	Sequence     uint64 // the committed sequence: page by it, never by time
	WorkflowID   string
	Node         string
	Attempt      uint32 // the attempt number (Rebased/Resolved: the attempt they concern)
	Remaining    uint32 // attempts left after this event
	Kind         AttemptKind
	Reason       InterruptReason // Interrupted only
	Code         uint16          // the classifier's public code; 0 = generic
	At           time.Time       // UTC
	NextEligible time.Time       // UTC; set by Retrying and Rebased (and an Interrupted attempt that will be retried)
	Elapsed      time.Duration
	ElapsedKnown bool // false when the attempt's duration is unknown (e.g. recovered after a crash)
}

// AttemptSummary is a node's attempt state. It outlives the detailed events.
type AttemptSummary struct {
	WorkflowID     string
	Node           string
	PolicyVersion  string
	MaxAttempts    uint32
	Used           uint32 // numbers reserved so far; the next attempt is Used+1
	Remaining      uint32 // MaxAttempts - Used
	State          AttemptState
	Reserved       uint32    // the open attempt's number (State Open), else 0
	NextEligible   time.Time // State Deferred: when the next attempt may start (UTC)
	LastSequence   uint64    // the sequence of the node's latest event (0: none)
	RemovedThrough uint64    // events with a sequence up to this one have been removed (0: none)
}

// AttemptPage is one page of attempt events. Truncated reports that events after the requested cursor have been
// removed: the page is not the complete history since that cursor.
type AttemptPage struct {
	Events    []AttemptEvent
	Truncated bool
}

// AttemptRun is an active direct binding of the durable attempt ledger: a workflow whose durable drive has not
// finished. After a process restart each needs a drive to recover its attempts.
type AttemptRun struct {
	WorkflowID string
	Generation uint64
}

// ErrAttemptRunBound reports a write to a workflow whose durable attempt ledger is active, by a writer that does not
// maintain the ledger (a public Save, SaveCheckpoint, SaveDeltaCheckpoint or Delete, or an older engine), or the reuse
// of a retired id. It wraps ErrValidation.
var ErrAttemptRunBound = fmt.Errorf("%w: the workflow is bound to a durable attempt ledger", ErrValidation)

// errDurableRetryUnavailable refuses a child, multi-process direct or mismatched queued drive of a graph with a durable
// node (M26 R4d).
var errDurableRetryUnavailable = fmt.Errorf("%w: durable node retries (WithDurableRetry) require a direct drive "+
	"on a single-process *SQLiteStore or a top-level queue drive with WithMultiProcess and a matching definition", ErrValidation)

type currentAttemptKey struct{}

type currentAttempt struct{ number, remaining uint32 }

// CurrentAttempt reports, inside a durable node's action, the attempt number and the attempts left after it. ok is
// false outside a durable attempt (and in a nested drive started from one).
func CurrentAttempt(ctx context.Context) (number, remaining uint32, ok bool) {
	if ctx == nil {
		return 0, 0, false
	}
	a, ok := ctx.Value(currentAttemptKey{}).(currentAttempt)
	if !ok {
		return 0, 0, false
	}
	return a.number, a.remaining, true
}

// withoutCurrentAttempt hides an enclosing attempt from a nested drive.
func withoutCurrentAttempt(ctx context.Context) context.Context {
	if _, ok := ctx.Value(currentAttemptKey{}).(currentAttempt); !ok {
		return ctx
	}
	return context.WithValue(ctx, currentAttemptKey{}, nil)
}

// WithDurableRetry gives a DurableReadyNodes node a durable retry policy. Drive the workflow directly on a
// single-process *SQLiteStore or enqueue a top-level run on a *SQLiteStore opened with WithMultiProcess.
// Prepared retries require single-process SQLite. Use ExecuteDrive for execution and recovery.
// Keep IdempotencyKey(data, nodeName) stable across retries because a prior attempt may already have produced
// its external effect. CurrentAttempt is diagnostic.
// Build rejects a positive WithRetries count, a RetryableAction, or a suspendable, routing, merge, fan-out or
// sub-workflow node. Retry wrappers hidden inside an ActionFunc (the retry middlewares) cannot be detected: do not
// wrap a durable node's action in one.
func (n *NodeBuilder) WithDurableRetry(p DurableRetryPolicy) *NodeBuilder {
	cp := p
	n.durableRetry = &cp
	return n
}

// WithCompensationRetries sets how many times the node's compensation is retried after a failed undo during a
// rollback (0..MaxCompensationRetries), independently of its forward retries (DurableReadyNodes graphs only; the node
// needs WithCompensation). Without it a node's compensation inherits WithRetries, and a durable node's compensation
// is tried once. Compensation retries are not crash-durable.
func (n *NodeBuilder) WithCompensationRetries(count int) *NodeBuilder {
	n.compRetries = count
	n.compRetriesSet = true
	return n
}

// validateDurableNode checks a node's durable retry and compensation options against the built node (mode-checked by
// validateBuilderMode before).
func validateDurableNode(nb *NodeBuilder, action Action) error {
	if nb.compRetriesSet {
		if nb.compRetries < 0 || nb.compRetries > MaxCompensationRetries {
			return fmt.Errorf("%w: node %q: WithCompensationRetries(%d) is outside 0..%d", ErrValidation, nb.name,
				nb.compRetries, MaxCompensationRetries)
		}
		if nb.compensation == nil {
			return fmt.Errorf("%w: node %q uses WithCompensationRetries without WithCompensation", ErrValidation, nb.name)
		}
	}
	if nb.durableRetry == nil {
		return nil
	}
	if nb.name == "" {
		return fmt.Errorf("%w: a durable retry requires a non-empty node name", ErrValidation)
	}
	if err := nb.durableRetry.validate(nb.name); err != nil {
		return err
	}
	if nb.retryCount > 0 {
		return fmt.Errorf("%w: node %q combines WithDurableRetry with WithRetries", ErrValidation, nb.name)
	}
	if isSuspendableAction(action) {
		return fmt.Errorf("%w: node %q: a suspendable action (a wait, timer, approval or condition) cannot have a "+
			"durable retry policy", ErrValidation, nb.name)
	}
	switch action.(type) {
	case *choiceAction, *mergeAction, *fanOutAction, *subWorkflowAction, *queueSubWorkflowAction,
		*parkedSubWorkflowAction:
		return fmt.Errorf("%w: node %q: a %T node cannot have a durable retry policy", ErrValidation, nb.name, action)
	}
	if hasRetryWrapper(action) {
		return fmt.Errorf("%w: node %q combines WithDurableRetry with a RetryableAction", ErrValidation, nb.name)
	}
	return nil
}

// hasRetryWrapper reports whether a contains a RetryableAction, directly or inside (nested) CompositeActions.
func hasRetryWrapper(a Action) bool {
	seen := map[*CompositeAction]bool{}
	var walk func(Action) bool
	walk = func(a Action) bool {
		switch x := a.(type) {
		case *RetryableAction:
			return true
		case *CompositeAction:
			if x == nil || seen[x] {
				return false
			}
			seen[x] = true
			for _, c := range x.actions {
				if walk(c) {
					return true
				}
			}
		}
		return false
	}
	return walk(a)
}

// snapshotComposite copies a durable node's CompositeAction tree at Build, so a later Add cannot change the built node
// (a self-containing composite keeps its cycle, pointing into the copy).
func snapshotComposite(a Action) Action {
	copies := map[*CompositeAction]*CompositeAction{}
	var cp func(Action) Action
	cp = func(a Action) Action {
		x, ok := a.(*CompositeAction)
		if !ok || x == nil {
			return a
		}
		if c, done := copies[x]; done {
			return c
		}
		c := &CompositeAction{}
		copies[x] = c
		c.actions = make([]Action, len(x.actions))
		for i, inner := range x.actions {
			c.actions[i] = cp(inner)
		}
		return c
	}
	return cp(a)
}

// durableIdentityEntries is a node's durable retry and compensation options for the definition identity; empty when
// the node has neither, so unconfigured graphs keep their digest bytes.
func durableIdentityEntries(n *Node) []string {
	var out []string
	if p := n.durableRetry; p != nil {
		classify := "all"
		if p.Classify != nil {
			classify = "custom"
		}
		out = append(out, "durable-retry", p.PolicyVersion, fmt.Sprint(p.MaxAttempts),
			fmt.Sprint(int64(p.InitialDelay)), fmt.Sprint(int64(p.MaxDelay)),
			fmt.Sprint(math.Float64bits(p.Factor)), fmt.Sprint(math.Float64bits(p.Jitter)), classify)
	}
	if n.compRetriesSet {
		out = append(out, "compensation-retries", fmt.Sprint(n.compRetries))
	}
	return out
}

// refuseDurableRetry refuses a drive of a graph with a durable forward node (WithDurableRetry) where the durable
// coordinator does not run it (a child; a direct multi-process drive). WithCompensationRetries alone is not refused (M26 R4b-3): it only
// bounds one rollback pass's undo retries, on every store and in queued runs, and needs no attempt ledger.
func refuseDurableRetry(d *DAG) error {
	if d == nil {
		return nil
	}
	for _, n := range d.nodes {
		if n.durableRetry != nil {
			return errDurableRetryUnavailable
		}
	}
	return nil
}
