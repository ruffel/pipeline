package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ruffel/pipeline"
)

// Describe renders a plan as a tree: every element that may run, with its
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
// It takes the plan's spec, so a tool that has the journal but not the
// steps, such as a status command, can describe [pipeline.State.Plan], the
// latest attempt's, as one that builds the plan describes
// [pipeline.Plan.Spec]. A spec read from a journal shows only what the
// version of the library that wrote it recorded.
//
// An Ensure step inside a group is marked with how long it holds: a resume
// applies it again only until its group has passed, because a group that
// passed is skipped whole. An Ensure step at the root has no such mark, and
// is applied on every attempt.
//
// A step's tries show with the wait between them, and its timeout is the
// bound on each try and on Undo. A step marked [pipeline.StepNode.NoUndo]
// shows why it has nothing of its own to undo. A step or group that a
// condition can skip, given with [pipeline.StepNode.SkipWhen] or
// [pipeline.GroupNode.SkipWhen], is marked conditional.
//
// Describe of a spec with no name, such as the zero spec, is empty.
func Describe(spec pipeline.NodeSpec) string {
	if spec.Name == "" {
		return ""
	}

	var b strings.Builder

	b.WriteString(describeLine(spec, ""))
	b.WriteByte('\n')
	describeChildren(&b, spec, "")

	return b.String()
}

func describeChildren(b *strings.Builder, n pipeline.NodeSpec, indent string) {
	for i, c := range withHandler(n, n.Children) {
		branch, next := branches(i, n)

		// Only the root's own children have no indent. In any other group,
		// an Ensure step is applied again on resume only until the group has
		// passed: after that the group is skipped whole.
		note := handlerNote(n, c)
		if note == "" && c.Kind == pipeline.KindEnsure && indent != "" {
			note = "until " + n.Name + " passes"
		}

		b.WriteString(indent + branch + describeLine(c, note))
		b.WriteByte('\n')
		describeChildren(b, c, indent+next)
	}
}

// withHandler returns children with the group's failure handler after them,
// if it has one.
func withHandler(n pipeline.NodeSpec, children []pipeline.NodeSpec) []pipeline.NodeSpec {
	if n.OnFailure == nil {
		return children
	}

	return append(slices.Clone(children), *n.OnFailure)
}

// branches returns what the tree draws before the i'th element beneath n,
// its handler included, and before what is beneath that element.
func branches(i int, n pipeline.NodeSpec) (string, string) {
	last := len(n.Children) - 1
	if n.OnFailure != nil {
		last++
	}

	if i == last {
		return "└── ", "    "
	}

	return "├── ", "│   "
}

// handlerNote says that c is the failure handler of n, if it is.
func handlerNote(n, c pipeline.NodeSpec) string {
	switch {
	case n.OnFailure == nil || c.Path != n.OnFailure.Path:
		return ""
	case n.Recovers:
		// Only a journal of v0.11 or earlier has one.
		return "recovers the group on failure"
	default:
		return "cleans up on failure"
	}
}

func describeLine(n pipeline.NodeSpec, extra string) string {
	line := n.Name

	notes := describeNotes(n)
	if extra != "" {
		notes = append(notes, extra)
	}

	if len(notes) > 0 {
		line += " (" + strings.Join(notes, ", ") + ")"
	}

	if n.Description != "" {
		line += " — " + n.Description
	}

	return line
}

func describeNotes(n pipeline.NodeSpec) []string {
	var notes []string

	switch n.Kind {
	case pipeline.KindGroup:
		notes = groupNotes(n)
	case pipeline.KindEffect, pipeline.KindEnsure, pipeline.KindObserve:
		notes = append(notes, string(n.Kind))

		if n.Check {
			notes = append(notes, "check")
		}

		if n.Undo {
			notes = append(notes, "undo")
		}

		if n.Irreversible {
			notes = append(notes, "irreversible")
		}

		if n.NoUndo != "" {
			notes = append(notes, "no undo: "+n.NoUndo)
		}

		notes = append(notes, retryNotes(n)...)
	case pipeline.KindGate:
		notes = append(notes, string(n.Kind))

		if n.Timeout > 0 {
			notes = append(notes, fmt.Sprintf("%s after %s", n.OnTimeout, n.Timeout))
		}
	}

	if n.SkipWhen {
		notes = append(notes, "conditional")
	}

	return notes
}

// groupNotes says how a group runs its children.
func groupNotes(n pipeline.NodeSpec) []string {
	var notes []string

	if n.Parallel {
		notes = append(notes, "parallel")

		if n.Limit > 0 {
			notes = append(notes, fmt.Sprintf("limit %d", n.Limit))
		}
	}

	switch n.Failure {
	case pipeline.FailureCancel:
		notes = append(notes, "cancel on error")
	case pipeline.FailureContinue:
		notes = append(notes, "continue on error")
	case pipeline.FailureStop:
	}

	if n.DrainOnStop {
		notes = append(notes, "finishes before a stop")
	}

	if n.OrderFrom != nil {
		notes = append(notes, fmt.Sprintf("in the order %s records as %q", n.OrderFrom.Path, n.OrderFrom.Key))
	}

	return notes
}

// retryNotes says how many tries a step has, how long it waits between
// them, and how long each may take.
func retryNotes(n pipeline.NodeSpec) []string {
	var notes []string

	if n.Tries > 1 {
		tries := fmt.Sprintf("%d tries", n.Tries)
		if n.Backoff > 0 {
			tries += fmt.Sprintf(", %s apart", n.Backoff)
		}

		notes = append(notes, tries)
	}

	if n.Timeout > 0 {
		notes = append(notes, fmt.Sprintf("timeout %s", n.Timeout))
	}

	return notes
}
