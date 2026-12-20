package workflow

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"unicode/utf8"
)

// ExecutionMode selects how a workflow's nodes are scheduled (M26 R3).
//
// LevelExecution (the default) runs the graph level by level: a level's nodes all finish, then the level is
// checkpointed, then the next level starts. DurableReadyNodes launches a node as soon as the results it depends on
// are durably committed, commits each node's result on its own, and isolates concurrent nodes' writes through
// declared write sets (WritesKeys).
//
// A DurableReadyNodes graph runs as a Workflow drive (Execute, Tick, DeliverAndResume) on a store that implements
// Checkpointer (and SignalStore when it waits for signals); on a multi-process SQLite store the drive needs a claim.
// Each node runs on its own copy of the committed state; its status, output, declared data keys and wait are
// committed and synced together before any dependent launches, so a restart never re-runs a node whose completion
// was confirmed. Values are kept as every store returns them after a reload: strings, bools and finite floats as
// they are, integers and integral floats as int64, any other value as its JSON text (nil as "null"); a NaN or an
// infinity fails the node. A failed attempt publishes nothing. The first failure that is not tolerated halts the run
// in its own checkpoint: no new node launches, every node that will not run is skipped, running siblings are
// cancelled (one that still completes is committed), and a resumed drive returns the failure without running
// anything; a saga's rollback marker lands in that same checkpoint, and its rollback compensates only completions
// that were committed. An action whose completion was not committed (it was running at a crash, its checkpoint
// failed, or its result was discarded by a store fault) runs again when the run is resumed forward, so actions must
// be idempotent; a durable halt stops that replay, and a rollback compensates only recorded completions, so an
// effect that was never recorded under a halt or a rollback must be reconciled outside the engine. A store fault (a
// failed checkpoint, sync or mailbox read) stops the drive without recording a failure or compensating. Cancelling
// the context of Execute leaves unfinished nodes to run again and, for a saga, rolls back once its rollback marker is
// confirmed; under ExecuteResumable the end of the context is a host interruption instead (ErrInterrupted: nothing
// is compensated and the run resumes forward).
//
// Compensations are isolated like actions: each compensation attempt (each retry too) runs on its own copy of the
// state, and what it writes there — data keys, outputs, waits, any node's status — is discarded; the engine alone
// records the node as Compensated or CompensationFailed. (LevelExecution keeps its compensations' shared view.)
//
// A prepared drive uses [SQLiteStore.PrepareDrive] and [Workflow.ExecuteDrive] for durable operator
// cancellation. WithDurableRetry requires an ordinary direct drive on single-process SQLite or a top-level
// queued drive on multi-process SQLite. Prepared drives and queued children refuse it. A lost attempt
// consumes a number. A forward retry requires remaining budget and a due deadline. An unknown final
// outcome blocks the node until resolved or stopped. WithCompensationRetries alone works on queued ready graphs.
//
// Queue dispatch (RunNext, RunNextResult, Pool and the runs scheduled fires enqueue; SQLite) binds an ordinary or
// scheduled ready run to the queue under its first eligible claim — never a run that already has journal progress,
// which is left claimed with ErrValidation — and seeds its input, which must be a JSON object (null is refused, and so
// are top-level keys starting with "__", reserved for the engine). Once bound, the run requires a compatible ready
// definition. A missing registration leaves it for a registered worker. If construction fails, a committed halt or
// rollback keeps precedence; a pending cancellation can settle without a definition when no journal exists. A
// cancellation with a journal, an outstanding rollback, or compensable work that prevents abandonment can require a
// hold: the run keeps its business key, frees its running slot, and permits a cap-checked reclaim after its lease
// expires. Shutdown and an unconfirmed rollback can also leave a run claimed while it keeps a running slot. The drive
// renews its lease while it runs; cancellation is polled during forward execution and decided at settlement, so a
// node can launch before the drive observes a request.
//
// A level parent's AddSubWorkflowQueued child whose type builds a ready graph is a queued ready child: it is bound in
// its own enqueue (a child id that already has a journal is refused, and the enqueue rolls back), runs like a queued
// ready run, and its parent's verdict is its queue state — the parent parks while the child is pending or claimed (a
// held child included), fails when it fails or is cancelled, and reads its result only once it is done. A parent
// re-poll identifies an existing ready child from its durable row (type, pin, input bytes, parent address) without
// its factory, and refuses a row with another parent address (or, for a ready declaration, other input bytes). The
// completion signal sent after a confirmed terminal settlement is only a hint: a QUEUED parked parent becomes
// eligible again when its own lease lapses (actual progress is subject to registration, host, caps and polling); a
// directly executed parent needs its host to re-drive it. A Done child's journal must
// be kept while its parent waits. Parent workers must run this version before ready children are relied on: an older
// worker that claims the parent rebuilds the child from its factory.
//
// Not yet: a bare DAG.Execute (no durable store), inline and parked (direct) children refuse a ready graph with
// ErrValidation before running anything; a ready PARENT cannot declare AddSubWorkflowQueued; a queued child
// enqueued without the ready bind (the public EnqueueSubWorkflow, or before this version) whose factory builds a ready
// graph is left claimed for a worker that can run it (DispositionLeftClaimed, nothing executed).
type ExecutionMode uint8

const (
	// LevelExecution is the default level-by-level scheduler.
	LevelExecution ExecutionMode = iota
	// DurableReadyNodes launches each node once its dependencies' results are durable.
	DurableReadyNodes
)

// String names the mode.
func (m ExecutionMode) String() string {
	switch m {
	case LevelExecution:
		return "level"
	case DurableReadyNodes:
		return "ready"
	default:
		return fmt.Sprintf("ExecutionMode(%d)", uint8(m))
	}
}

// errReadyExecutionUnavailable refuses to run a DurableReadyNodes graph where this build has no ready drive: a bare
// DAG.Execute (no durable store), inline and parked children, and an unmarked queued child. A Workflow drives it
// (Execute, Tick, DeliverAndResume); queue dispatch drives a queued ready run or a queued ready child.
var errReadyExecutionUnavailable = fmt.Errorf("%w: a DurableReadyNodes graph runs only as a Workflow drive in this build", ErrValidation)

// refuseReadyExecution fails closed on a ready graph, before any store access, migration, seed or action.
func refuseReadyExecution(d *DAG) error {
	if d != nil && d.mode == DurableReadyNodes {
		return fmt.Errorf("%w (workflow %q)", errReadyExecutionUnavailable, d.name)
	}
	return nil
}

// WithExecutionMode selects the scheduler (default LevelExecution). DurableReadyNodes enables DependsOnSuccess and
// WritesKeys and refuses graph constructs it does not support yet (see validateReadyGraph). An unknown mode fails
// Build.
func (b *WorkflowBuilder) WithExecutionMode(mode ExecutionMode) *WorkflowBuilder {
	b.mode = mode
	return b
}

// DependsOnSuccess adds success-only dependencies (DurableReadyNodes only): the node runs only if each named node
// Completed. A named node that failed with WithContinueOnError skips this node (and its success-only descendants),
// where an ordinary DependsOn edge would treat the tolerated failure as resolved. A name may not be both an
// ordinary and a success-only dependency of the same node.
func (n *NodeBuilder) DependsOnSuccess(names ...string) *NodeBuilder {
	n.successDeps = append(n.successDeps, names...)
	return n
}

// WritesKeys declares the data keys the node's action may write (DurableReadyNodes only). Two nodes that may run
// concurrently (neither depends, directly or transitively, on the other) must declare disjoint keys; a write outside
// the declared set fails the node. Engine-reserved keys ("__" prefix) cannot be declared.
func (n *NodeBuilder) WritesKeys(keys ...string) *NodeBuilder {
	n.writeKeys = append(n.writeKeys, keys...)
	n.writeKeysSet = true
	return n
}

// WritesKeys declares the data keys the merge's join action writes (DurableReadyNodes only; required there for a
// merge with an action). See NodeBuilder.WritesKeys.
func (m *MergeBuilder) WritesKeys(keys ...string) *MergeBuilder {
	m.node.WritesKeys(keys...)
	return m
}

// validateBuilderMode checks the builder-level mode rules before the graph is assembled: a known mode, and the
// ready-only declarations used only in ready mode.
func validateBuilderMode(b *WorkflowBuilder) error {
	switch b.mode {
	case LevelExecution, DurableReadyNodes:
	default:
		return fmt.Errorf("%w: unknown execution mode %d", ErrValidation, uint8(b.mode))
	}
	if b.mode == DurableReadyNodes {
		return nil
	}
	for _, nb := range b.nodes {
		if len(nb.successDeps) > 0 {
			return fmt.Errorf("%w: node %q uses DependsOnSuccess, which requires WithExecutionMode(DurableReadyNodes)", ErrValidation, nb.name)
		}
		if nb.writeKeysSet {
			return fmt.Errorf("%w: node %q uses WritesKeys, which requires WithExecutionMode(DurableReadyNodes)", ErrValidation, nb.name)
		}
		if nb.durableRetry != nil { // M26 R4
			return fmt.Errorf("%w: node %q uses WithDurableRetry, which requires WithExecutionMode(DurableReadyNodes)", ErrValidation, nb.name)
		}
		if nb.compRetriesSet {
			return fmt.Errorf("%w: node %q uses WithCompensationRetries, which requires WithExecutionMode(DurableReadyNodes)", ErrValidation, nb.name)
		}
	}
	return nil
}

// snapshotReadyAction copies a choice or merge action at Build, so a retained ChoiceBuilder or MergeBuilder cannot
// change the built graph (its routing, tails or join action) after validation. Ready mode only: level graphs keep
// their pre-M26 behavior.
func snapshotReadyAction(a Action) Action {
	switch x := a.(type) {
	case *choiceAction:
		c := *x
		c.branches = slices.Clone(x.branches)
		return &c
	case *mergeAction:
		m := *x
		m.tails = slices.Clone(x.tails)
		return &m
	}
	return a
}

// validateReadyGraph refuses what DurableReadyNodes does not support yet, on the fully built graph (choice and merge
// edges folded, reconvergence's synthetic dependencies appended):
//   - fan-out and every sub-workflow form (inline, parked, queued);
//   - a merge with a join action but no WritesKeys;
//   - a success-only edge touching a choice/merge construct (a choice, a choice branch target, a merge or a merge
//     tail), whose Bypassed semantics a success edge would make ambiguous;
//   - two nodes consuming the same signal name;
//   - engine-reserved keys in a write set, and overlapping write sets of nodes that may run concurrently.
func validateReadyGraph(d *DAG) error {
	names := make([]string, 0, len(d.nodes))
	for name := range d.nodes {
		names = append(names, name)
	}
	sort.Strings(names)
	// Names and keys are persisted: one a JSON store would rewrite (invalid UTF-8) could merge two writers or rename a
	// node across a restart.
	for _, name := range names {
		if !utf8.ValidString(name) {
			return fmt.Errorf("%w: node name %q is not valid UTF-8", ErrValidation, name)
		}
		for _, k := range d.nodes[name].writeKeys {
			if !utf8.ValidString(k) {
				return fmt.Errorf("%w: node %q declares write key %q, which is not valid UTF-8", ErrValidation, name, k)
			}
		}
	}

	construct := make(map[string]bool) // choices, choice targets, merges, merge tails
	signalOwner := make(map[string]string)
	for _, name := range names {
		n := d.nodes[name]
		switch a := n.action.(type) {
		case *fanOutAction:
			return readyRefusal(name, "fan-out")
		case *subWorkflowAction, *parkedSubWorkflowAction, *queueSubWorkflowAction:
			return readyRefusal(name, "a sub-workflow")
		case *choiceAction:
			construct[name] = true
			for _, br := range a.branches {
				construct[br.target] = true
			}
			if a.hasDefault {
				construct[a.defaultTarget] = true
			}
		case *mergeAction:
			construct[name] = true
			for _, t := range a.tails {
				construct[t] = true
			}
			if a.userAction != nil && !n.writeKeysSet {
				return fmt.Errorf("%w: merge %q has a join action but no WritesKeys (required in DurableReadyNodes)", ErrValidation, name)
			}
		case *waitForSignalAction:
			if err := claimSignal(signalOwner, a.signalName, name); err != nil {
				return err
			}
		case *waitForSignalOrTimeoutAction:
			if err := claimSignal(signalOwner, a.signalName, name); err != nil {
				return err
			}
		case *approvalAction:
			if err := claimSignal(signalOwner, a.signalName, name); err != nil {
				return err
			}
		}
		for _, k := range n.writeKeys {
			if k == "" || isReservedKey(k) {
				return fmt.Errorf("%w: node %q declares write key %q, which is empty or engine-reserved", ErrValidation, name, k)
			}
		}
	}
	for _, name := range names {
		n := d.nodes[name]
		for dep := range n.successDeps {
			if construct[name] || construct[dep] {
				return fmt.Errorf("%w: success-only edge %q -> %q touches a choice/merge construct (unsupported in DurableReadyNodes)", ErrValidation, dep, name)
			}
		}
	}

	return checkWriteOverlap(d, func(n *Node) []string { return n.writeKeys })
}

// checkWriteOverlap refuses two writers of one key that may run concurrently (neither is an ancestor of the other).
// Writers of a key, in topological order, are all ordered iff each is reachable from the previous one (reachability
// is transitive), so only consecutive writers are checked, and only for keys with more than one writer.
func checkWriteOverlap(d *DAG, keysOf func(*Node) []string) error {
	names := make([]string, 0, len(d.nodes))
	for name := range d.nodes {
		names = append(names, name)
	}
	sort.Strings(names)
	writers := make(map[string][]string)
	for _, name := range names {
		keys := keysOf(d.nodes[name])
		seen := make(map[string]bool, len(keys))
		for _, k := range keys {
			if !seen[k] {
				seen[k] = true
				writers[k] = append(writers[k], name)
			}
		}
	}
	var order map[string]int
	keys := make([]string, 0, len(writers))
	for k, ws := range writers {
		if len(ws) > 1 {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if order == nil {
			order = topoOrder(d, names)
		}
		ws := writers[k]
		sort.Slice(ws, func(i, j int) bool { return order[ws[i]] < order[ws[j]] })
		for i := 1; i < len(ws); i++ {
			if !dependsTransitively(d.nodes[ws[i]], ws[i-1]) {
				return fmt.Errorf("%w: nodes %q and %q may run concurrently and both declare write key %q", ErrValidation, ws[i-1], ws[i], k)
			}
		}
	}
	return nil
}

// topoOrder numbers the nodes in a topological order (dependencies first).
func topoOrder(d *DAG, names []string) map[string]int {
	order := make(map[string]int, len(names))
	next := 0
	var visit func(n *Node)
	visit = func(n *Node) {
		if _, ok := order[n.name]; ok {
			return
		}
		order[n.name] = -1 // the graph is acyclic (validated before this runs)
		for _, dep := range n.dependsOn {
			visit(dep)
		}
		order[n.name] = next // after every dependency: dependencies get smaller numbers
		next++
	}
	for _, name := range names {
		visit(d.nodes[name])
	}
	return order
}

// dependsTransitively reports whether ancestor is a (transitive) dependency of n.
func dependsTransitively(n *Node, ancestor string) bool {
	seen := make(map[string]bool)
	stack := []*Node{n}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, dep := range cur.dependsOn {
			if dep.name == ancestor {
				return true
			}
			if !seen[dep.name] {
				seen[dep.name] = true
				stack = append(stack, dep)
			}
		}
	}
	return false
}

func readyRefusal(node, what string) error {
	return fmt.Errorf("%w: node %q is %s, which DurableReadyNodes does not support", ErrValidation, node, what)
}

func claimSignal(owner map[string]string, signal, node string) error {
	if prev, dup := owner[signal]; dup {
		return fmt.Errorf("%w: nodes %q and %q both consume signal %q (unsupported in DurableReadyNodes)", ErrValidation, prev, node, signal)
	}
	owner[signal] = node
	return nil
}

// readyIdentityEntries encodes what a ready graph's scheduling depends on beyond the structural digest: the mode,
// each node's edges by kind (ordinary, success-only, merge tail), each choice's ordered routing, and each node's
// write set (a set: sorted, duplicates dropped). Merge tails are encoded apart from a merge's ordinary dependencies:
// the two give different runs for the same predecessor set. Every list is encoded as its length followed by its
// elements, each element its own (length-prefixed) entry, so no two different graphs encode alike.
func readyIdentityEntries(d *DAG) []string {
	names := make([]string, 0, len(d.nodes))
	for name := range d.nodes {
		names = append(names, name)
	}
	sort.Strings(names)
	out := []string{"mode", d.mode.String()}
	list := func(tag string, items []string) {
		out = append(out, tag, strconv.Itoa(len(items)))
		out = append(out, items...)
	}
	for _, name := range names {
		n := d.nodes[name]
		tails := map[string]bool{}
		if m, ok := n.action.(*mergeAction); ok {
			for _, t := range m.tails {
				tails[t] = true
			}
		}
		var ordinary, success, merge []string
		for _, dep := range n.dependsOn {
			switch {
			case n.successDeps[dep.name]:
				success = append(success, dep.name)
			case tails[dep.name]:
				merge = append(merge, dep.name)
			default:
				ordinary = append(ordinary, dep.name)
			}
		}
		sort.Strings(ordinary)
		sort.Strings(success)
		sort.Strings(merge)
		keys := slices.Compact(slices.Sorted(slices.Values(n.writeKeys)))
		out = append(out, "node", name, fmt.Sprintf("writes-declared=%t", n.writeKeysSet))
		list("deps", ordinary)
		list("success", success)
		list("merge", merge)
		list("writes", keys)
		if c, ok := n.action.(*choiceAction); ok {
			targets := make([]string, 0, len(c.branches))
			for _, br := range c.branches {
				targets = append(targets, br.target)
			}
			list("choice", targets)
			out = append(out, fmt.Sprintf("default=%t", c.hasDefault), c.defaultTarget)
		}
		out = append(out, durableIdentityEntries(n)...) // M26 R4: empty unless configured (digest bytes unchanged)
	}
	return out
}
