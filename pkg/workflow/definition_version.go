package workflow

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"sort"
	"unicode"
	"unicode/utf8"
)

// M26 R8 — a caller-supplied semantic definition version.
//
// DefinitionDigest hashes a graph's STRUCTURE: it cannot see a changed closure body, a changed retry
// classifier inside an action, or an inline child's graph. A host that changes what a definition DOES
// declares it by bumping a version it owns; the version then joins the definition identity, so the existing
// resume guard (DefinitionMismatchError / WithDefinitionMigration) refuses a resume onto the changed
// behaviour before any action, compensation or signal acknowledgement runs.
//
// Opt-in and byte-stable: a graph that uses no versioned feature anywhere (no WithDefinitionVersion on it or on
// any inline child, no WithExpectedChildVersion) keeps its pre-M26 digest byte for byte, so existing journals
// resume unchanged.

// MaxDefinitionVersionLen bounds a definition version, in bytes.
const MaxDefinitionVersionLen = 256

// definitionIdentityDomain separates the versioned identity encoding from the structural digest and from any
// future encoding.
const definitionIdentityDomain = "flow-orchestrator/definition-identity/v1"

// ChildVersionMismatchError reports a queued child whose resolved definition version differs from the one its
// parent pinned (WithExpectedChildVersion). It is returned before the child is enqueued (by the parent) or
// before any of its actions run (by the worker). errors.Is matches ErrDefinitionChanged and ErrValidation.
type ChildVersionMismatchError struct {
	ChildID  string
	Type     string
	Expected string // the version the parent pinned
	Actual   string // the version of the definition this process's registry built ("" = unversioned)
}

func (e *ChildVersionMismatchError) Error() string {
	return fmt.Sprintf("queued child %q of type %q pins definition version %q, but this process's registry builds version %q — "+
		"run the child on a worker whose registry provides the pinned version", e.ChildID, e.Type, e.Expected, e.Actual)
}

// Is matches ErrDefinitionChanged and ErrValidation.
func (e *ChildVersionMismatchError) Is(target error) bool {
	return target == ErrDefinitionChanged || target == ErrValidation
}

// validateDefinitionVersion accepts a non-empty, bounded, valid UTF-8 string without control characters.
func validateDefinitionVersion(v string) error {
	switch {
	case v == "":
		return fmt.Errorf("%w: a definition version must not be empty", ErrValidation)
	case len(v) > MaxDefinitionVersionLen:
		return fmt.Errorf("%w: a definition version is %d bytes, above the %d-byte limit", ErrValidation, len(v), MaxDefinitionVersionLen)
	case !utf8.ValidString(v):
		return fmt.Errorf("%w: a definition version must be valid UTF-8", ErrValidation)
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: a definition version must not contain control characters", ErrValidation)
		}
	}
	return nil
}

// WithDefinitionVersion declares the semantic version of this definition: an opaque, host-owned string (a
// release number or a content digest of the action code) fixed at build. Bump it whenever behaviour changes in
// a way the structure does not show — an action body, a retry classification, a compensation. A resume of a
// run started under another version is then refused with *DefinitionMismatchError before anything executes,
// unless WithDefinitionMigration accepts it.
//
// The version must be non-empty, at most MaxDefinitionVersionLen bytes, valid UTF-8 and free of control
// characters; Build reports a violation. A journal that already made progress under an unversioned
// definition is not adopted silently: its resume is refused until a migration handler accepts it.
func (b *WorkflowBuilder) WithDefinitionVersion(version string) *WorkflowBuilder {
	b.version = version
	b.versionSet = true
	return b
}

// DefinitionVersion returns the version declared with WithDefinitionVersion, or "" if none was.
func (d *DAG) DefinitionVersion() string {
	return d.version
}

// WithExpectedChildVersion pins the definition version this node's child must have.
//
// On AddSubWorkflowQueued the pin is checked against the child the parent's registry builds before the child is
// enqueued, persisted on the child's queue row, and checked again by the worker against the definition its own
// registry builds, before any child action runs: a mismatch fails the child with *ChildVersionMismatchError. (A
// queued READY child (M26 R3d-2d) treats the mismatch as an unavailable definition: it fails when nothing is owed,
// is cancelled when a cancellation came before any journal, and is held when it owes a rollback, compensation or a
// cancellation with progress — the error is reported either way.)
// Every worker must therefore run a registry that provides the pinned version. Only engines that perform this
// check can claim a pinned child: the store refuses a claim by an older binary, and an M26 binary without
// R8 refuses to open the store once a pinned child exists.
//
// On AddSubWorkflow (inline) the child definition is known at build, so a mismatch fails Build.
//
// The pin is part of the parent's definition identity. Any other node kind fails Build.
func (n *NodeBuilder) WithExpectedChildVersion(version string) *NodeBuilder {
	if n.actionErr != nil {
		return n
	}
	if err := validateDefinitionVersion(version); err != nil {
		n.actionErr = err
		return n
	}
	switch a := n.action.(type) {
	case *queueSubWorkflowAction:
		a.expectedVersion = version
	case *subWorkflowAction:
		if a.child != nil && a.child.version != version {
			n.actionErr = fmt.Errorf("%w: inline child of node %q has definition version %q, expected %q",
				ErrDefinitionChanged, n.name, a.child.version, version)
		}
	default:
		n.actionErr = fmt.Errorf("%w: WithExpectedChildVersion applies only to AddSubWorkflow and AddSubWorkflowQueued nodes", ErrValidation)
	}
	return n
}

// identity is one DAG's computed definition identity.
type identity struct {
	digest    string
	versioned bool // the digest is the versioned encoding, not the structural digest
	height    int  // inline nesting below this definition (0 = no inline child), memoized with the digest
}

// definitionIdentity computes d's identity. Inline children are visited once each (memo), so a child shared by
// several nodes costs one visit and the walk is linear in the distinct definitions; a graph reachable from itself
// (only constructible by bypassing the builder) is an error. The inline nesting height is memoized with the digest,
// so a shared child cannot bypass the depth check; that check applies only to a VERSIONED identity (more than
// maxSubWorkflowDepthCap levels of inline nesting), so a deep unversioned graph that built before M26 still builds.
func (d *DAG) definitionIdentity(memo map[*DAG]identity, onPath map[*DAG]bool) (identity, error) {
	if id, ok := memo[d]; ok {
		return id, nil
	}
	if onPath[d] {
		return identity{}, fmt.Errorf("%w: definition %q contains itself through an inline sub-workflow", ErrValidation, d.name)
	}
	onPath[d] = true
	defer delete(onPath, d)

	structural := d.structuralDigest()
	type entry struct{ kind, name, a, b string }
	var entries []entry
	height := 0
	names := make([]string, 0, len(d.nodes))
	for name := range d.nodes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		switch a := d.nodes[name].action.(type) {
		case *subWorkflowAction:
			if a.child == nil {
				continue
			}
			cid, err := a.child.definitionIdentity(memo, onPath)
			if err != nil {
				return identity{}, err
			}
			height = max(height, cid.height+1)
			if cid.versioned {
				entries = append(entries, entry{"inline", name, cid.digest, ""})
			}
		case *queueSubWorkflowAction:
			if a.expectedVersion != "" {
				entries = append(entries, entry{"queued", name, a.childType, a.expectedVersion})
			}
		}
	}
	if d.version == "" && len(entries) == 0 && d.mode != DurableReadyNodes {
		id := identity{digest: structural, height: height}
		memo[d] = id
		return id, nil
	}
	if height > maxSubWorkflowDepthCap {
		return identity{}, fmt.Errorf("%w: versioned definition %q nests inline sub-workflows %d levels deep, above %d",
			ErrValidation, d.name, height, maxSubWorkflowDepthCap)
	}
	h := sha256.New()
	writeLP(h, definitionIdentityDomain)
	writeLP(h, structural)
	writeLP(h, d.version)
	for _, e := range entries {
		writeLP(h, e.kind)
		writeLP(h, e.name)
		writeLP(h, e.a)
		writeLP(h, e.b)
	}
	if d.mode == DurableReadyNodes { // M26 R3: a ready graph binds its mode, typed edges, routing and write sets
		writeLP(h, "ready")
		for _, s := range readyIdentityEntries(d) {
			writeLP(h, s)
		}
	}
	id := identity{digest: hex.EncodeToString(h.Sum(nil)), versioned: true, height: height}
	memo[d] = id
	return id, nil
}

// usesDefinitionIdentity reports whether d, or an inline child, opts into the versioned identity.
func (d *DAG) usesDefinitionIdentity() bool {
	id, err := d.definitionIdentity(map[*DAG]identity{}, map[*DAG]bool{})
	return err != nil || id.versioned
}

// writeLP writes s length-prefixed (8-byte big-endian length), so no two field sequences encode alike.
func writeLP(h hash.Hash, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	h.Write(n[:])      //nolint:errcheck,gosec // sha256 hash.Hash.Write never returns an error (documented)
	h.Write([]byte(s)) //nolint:errcheck,gosec // sha256 hash.Hash.Write never returns an error (documented)
}

// hasNodeProgress reports whether data carries any engine state of a run that has started — a node past Pending,
// a node output, a durable wait (timer or signal deadline), a rollback or its trigger cause — as opposed to a
// data-only seed, which carries consumer keys and at most Pending statuses.
func hasNodeProgress(data *WorkflowData) bool {
	data.mu.RLock()
	defer data.mu.RUnlock()
	if data.rollingBack || data.triggerCause != TriggerNone || len(data.outputs) > 0 || len(data.waits) > 0 {
		return true
	}
	for _, st := range data.nodeStatus {
		if st != Pending {
			return true
		}
	}
	return false
}

// identitySaver is implemented by a store that can make the identity write conditional (*SQLiteStore). A drive
// reads journalRevision BEFORE it loads the journal, and saveIfIdentity writes only if the journal is unchanged
// since (same revision) and no other owner holds it. Drives that hold no claim are not fenced, so this is what
// serializes two drives binding or migrating the same journal (M26 R8).
type identitySaver interface {
	journalRevision(workflowID string) (int64, error)
	saveIfIdentity(data *WorkflowData, rev int64) error
}

// journalRevSchema keeps a per-workflow revision that every journal write bumps — by trigger, so it binds every
// writer (an older binary included) — in a side table that survives Save's delete-and-rewrite and Delete, so a
// revision is never reused for the same id. Every journal writer (Save, checkpoints, Delete) touches the
// workflows row.
const journalRevSchema = `
CREATE TABLE IF NOT EXISTS journal_revs (
    workflow_id TEXT PRIMARY KEY,
    rev         INTEGER NOT NULL
);
CREATE TRIGGER IF NOT EXISTS trg_workflows_rev_insert AFTER INSERT ON workflows
BEGIN INSERT INTO journal_revs(workflow_id, rev) VALUES (NEW.id, 1) ON CONFLICT(workflow_id) DO UPDATE SET rev = rev + 1; END;
CREATE TRIGGER IF NOT EXISTS trg_workflows_rev_update AFTER UPDATE ON workflows
BEGIN INSERT INTO journal_revs(workflow_id, rev) VALUES (NEW.id, 1) ON CONFLICT(workflow_id) DO UPDATE SET rev = rev + 1; END;
CREATE TRIGGER IF NOT EXISTS trg_workflows_rev_delete AFTER DELETE ON workflows
BEGIN INSERT INTO journal_revs(workflow_id, rev) VALUES (OLD.id, 1) ON CONFLICT(workflow_id) DO UPDATE SET rev = rev + 1; END;`

// ErrJournalChanged reports that another drive wrote a workflow's journal between this drive's read of it and the
// point where it would act on it (M26 R8). Nothing was run or written; re-drive to resume from the new journal. It
// wraps ErrBusy, so dispatch retries it like any transient contention. An identity write refused this way also
// matches ErrDefinitionChanged.
var ErrJournalChanged = fmt.Errorf("%w: workflow journal changed since this drive read it", ErrBusy)

// errIdentityUnavailable is the digest of a definition whose identity cannot be computed (a self-containing or
// over-deep graph, which build() refuses); it never equals a real digest.
var errIdentityUnavailable = errors.New("definition identity unavailable")

// featureChildVersion is enabled by the first pinned queued child (enqueueSubWorkflow). An M26 binary that
// does not know it refuses to open the store; a pre-M26 binary, which does not read engine_features, is held
// off by trg_wq_pinned_claim instead.
const featureChildVersion = "child_version.v1"

// sqlPinnedClaimMsg is the trg_wq_pinned_claim refusal.
const sqlPinnedClaimMsg = "flow-orchestrator: this queued child pins a definition version; only an engine that checks the pin may claim it"

// childVersionSchema refuses, for every writer, a claim (an attempts increment) of a pinned queued child that
// does not also bump claim_rev — which only an engine that checks the pin does (claimNext). A pre-M26 binary's
// claim therefore aborts instead of driving a child of the wrong definition.
const childVersionSchema = `
CREATE TRIGGER IF NOT EXISTS trg_wq_pinned_claim BEFORE UPDATE OF attempts ON work_queue
    WHEN NEW.attempts > OLD.attempts AND OLD.child_version IS NOT NULL AND NEW.claim_rev = OLD.claim_rev
BEGIN SELECT RAISE(ABORT, '` + sqlPinnedClaimMsg + `'); END;`

// childPinReader is implemented by a store that records queued-child definition pins (*SQLiteStore).
type childPinReader interface {
	pinnedChildVersion(workflowID string) (version string, pinned bool, err error)
}

// ownershipVerifier is implemented by a store that fences drives by claim (*SQLiteStore in multi-process mode).
type ownershipVerifier interface {
	verifyOwnership(workflowID string) error
}
