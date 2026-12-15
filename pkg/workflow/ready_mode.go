package workflow

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
)

// ExecutionMode selects how a workflow's nodes are scheduled (M26 R3).
//
// LevelExecution (the default) runs the graph level by level: a level's nodes all finish, then the level is
// checkpointed, then the next level starts. DurableReadyNodes launches a node as soon as the results it depends on
// are durably committed, commits each node's result on its own, and isolates concurrent nodes' writes through
// declared write sets (WritesKeys).
//
// Status: a DurableReadyNodes graph can be built and carries its mode, typed edges and write sets in its
// definition identity, but this build cannot execute it yet: every drive entry point refuses it with
// ErrValidation before touching the store or running anything. Dispatch, which builds the graph after claiming the
// item, leaves the item claimed for a worker that can run it (DispositionLeftClaimed, nothing executed).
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

// errReadyExecutionUnavailable refuses to drive a DurableReadyNodes graph in a build without the ready executor.
var errReadyExecutionUnavailable = fmt.Errorf("%w: DurableReadyNodes graphs cannot be executed by this build yet", ErrValidation)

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

	// Two writers of one key may run concurrently unless one is an ancestor of the other. Writers of a key, in
	// topological order, are all ordered iff each is reachable from the previous one (reachability is transitive),
	// so only consecutive writers are checked, and only for keys with more than one writer.
	writers := make(map[string][]string)
	for _, name := range names {
		seen := make(map[string]bool, len(d.nodes[name].writeKeys))
		for _, k := range d.nodes[name].writeKeys {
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
	}
	return out
}
