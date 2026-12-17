package pipeline

import (
	"fmt"
	"slices"
	"strings"
)

// Describe renders the plan as a tree: every element that may run, with its
// kind, what it can do on resume and rollback, and its description.
//
//	upgrade
//	├── prechecks (parallel, limit 8, continue on error)
//	│   └── ring (observe)
//	├── backup (effect, check, undo) — Snapshot the data directory
//	├── packages (effect, 3 tries, 10s apart, timeout 2m0s)
//	└── node1
//	    └── maintenance (ensure, until node1 passes)
//
// An Ensure step inside a group is marked with how long it holds: a resume
// applies it again only until its group has passed, because a group that
// passed is skipped whole. An Ensure step at the root has no such mark, and
// is applied on every attempt.
//
// A step's tries show with the wait between them, and its timeout is the
// bound on each try and on Undo. A step marked [StepNode.NoUndo] shows why it
// has nothing of its own to undo. A step or group that a condition can skip,
// given with [StepNode.SkipWhen] or [GroupNode.SkipWhen], is marked
// conditional.
//
// Describe of a nil plan, or one not made by [NewPlan] or
// [NewPlanFromGroup], is empty.
func Describe(p *Plan) string {
	if p.usable() != nil {
		return ""
	}

	var b strings.Builder

	b.WriteString(describeLine(p.root))
	b.WriteByte('\n')
	describeChildren(&b, p.root, "")

	return b.String()
}

func describeChildren(b *strings.Builder, n *node, indent string) {
	children := n.children
	if n.handler != nil {
		children = append(slices.Clone(children), n.handler)
	}

	for i, c := range children {
		branch, next := "├── ", "│   "
		if i == len(children)-1 {
			branch, next = "└── ", "    "
		}

		var extra []string

		switch {
		case c == n.handler && n.recovers:
			extra = []string{"recovers the group on failure"}
		case c == n.handler:
			extra = []string{"cleans up on failure"}
		case c.kind == KindEnsure && indent != "":
			// Only the root's own children have no indent. In any other
			// group, an Ensure step is applied again on resume only until
			// the group has passed: after that the group is skipped whole.
			extra = []string{"until " + n.name + " passes"}
		}

		b.WriteString(indent + branch + describeLine(c, extra...))
		b.WriteByte('\n')
		describeChildren(b, c, indent+next)
	}
}

func describeLine(n *node, extra ...string) string {
	line := n.name

	if notes := append(describeNotes(n), extra...); len(notes) > 0 {
		line += " (" + strings.Join(notes, ", ") + ")"
	}

	if n.description != "" {
		line += " — " + n.description
	}

	return line
}

func describeNotes(n *node) []string {
	var notes []string

	switch n.kind {
	case KindGroup:
		notes = groupNotes(n)
	case KindEffect, KindEnsure, KindObserve:
		notes = append(notes, string(n.kind))

		if n.hasCheck {
			notes = append(notes, "check")
		}

		if n.hasUndo {
			notes = append(notes, "undo")
		}

		if n.irreversible {
			notes = append(notes, "irreversible")
		}

		if n.noUndo != "" {
			notes = append(notes, "no undo: "+n.noUndo)
		}

		notes = append(notes, retryNotes(n)...)
	case KindGate:
		notes = append(notes, string(n.kind))

		if n.gate.timeout > 0 {
			notes = append(notes, fmt.Sprintf("%s after %s", n.gate.onTimeout, n.gate.timeout))
		}
	}

	if n.conditional {
		notes = append(notes, "conditional")
	}

	return notes
}

// groupNotes says how a group runs its children.
func groupNotes(n *node) []string {
	var notes []string

	if n.parallel {
		notes = append(notes, "parallel")

		if n.limit > 0 {
			notes = append(notes, fmt.Sprintf("limit %d", n.limit))
		}
	}

	switch n.failure {
	case FailureCancel:
		notes = append(notes, "cancel on error")
	case FailureContinue:
		notes = append(notes, "continue on error")
	case FailureStop:
	}

	if n.drain {
		notes = append(notes, "finishes before a stop")
	}

	if n.order != nil {
		notes = append(notes, fmt.Sprintf("in the order %s records as %q", n.order.Path, n.order.Key))
	}

	return notes
}

// DescribeSpec renders a plan from its spec, as [Describe] renders the plan:
// the same tree, with the same notes. It is for a tool that has the journal
// but not the steps, such as a status command: [State.Plan] is the spec of
// the latest attempt's plan.
//
// DescribeSpec(p.Spec()) is Describe(p). A spec read from a journal shows
// only what the version of the library that wrote it recorded. DescribeSpec
// of a spec with no name is empty.
func DescribeSpec(spec NodeSpec) string {
	if spec.Name == "" {
		return ""
	}

	root := nodeFromSpec(spec)

	var b strings.Builder

	b.WriteString(describeLine(root))
	b.WriteByte('\n')
	describeChildren(&b, root, "")

	return b.String()
}

// nodeFromSpec rebuilds as much of a node as describing it needs: the step
// functions and approvers are not in the spec.
func nodeFromSpec(spec NodeSpec) *node {
	n := &node{
		name:         spec.Name,
		path:         spec.Path,
		kind:         spec.Kind,
		description:  spec.Description,
		parallel:     spec.Parallel,
		limit:        spec.Limit,
		failure:      spec.Failure,
		recovers:     spec.Recovers,
		drain:        spec.DrainOnStop,
		hasCheck:     spec.Check,
		hasUndo:      spec.Undo,
		tries:        spec.Tries,
		backoff:      spec.Backoff,
		timeout:      spec.Timeout,
		irreversible: spec.Irreversible,
		noUndo:       spec.NoUndo,
		conditional:  spec.SkipWhen,
	}

	if spec.OrderFrom != nil {
		from := *spec.OrderFrom
		n.order = &from
	}

	if spec.Kind == KindGate {
		// A gate's timeout is its own, not a step's.
		n.gate = &gateSettings{prompt: spec.Prompt, timeout: spec.Timeout, onTimeout: spec.OnTimeout}
		n.timeout = 0
	}

	for _, c := range spec.Children {
		n.children = append(n.children, nodeFromSpec(c))
	}

	if spec.OnFailure != nil {
		n.handler = nodeFromSpec(*spec.OnFailure)
		n.handler.handles = n
	}

	return n
}

// retryNotes says how many tries a step has, how long it waits between
// them, and how long each may take.
func retryNotes(n *node) []string {
	var notes []string

	if n.tries > 1 {
		tries := fmt.Sprintf("%d tries", n.tries)
		if n.backoff > 0 {
			tries += fmt.Sprintf(", %s apart", n.backoff)
		}

		notes = append(notes, tries)
	}

	if n.timeout > 0 {
		notes = append(notes, fmt.Sprintf("timeout %s", n.timeout))
	}

	return notes
}
