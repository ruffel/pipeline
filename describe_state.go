package pipeline

import (
	"fmt"
	"slices"
	"strings"
)

// DescribeState renders a journal's state as plain text, for a status
// command: every attempt and how it ended, the plan as a tree like
// [Describe]'s with where each element stands, the elements a change of plan
// removed, the warnings, and what the operator can do next, from
// [State.Next].
//
//	attempt 1  run       failed
//	attempt 2  run       passed
//
//	passed       publish
//	skipped      ├── style.css  (earlier-attempt, done)
//	passed       └── index.html
//
//	next: nothing to do; rollback undoes it
//
// An attempt with no outcome is running if a process holds the journal, as
// [State.Live] says, and was interrupted if not, during the steps it was in
// the middle of, as [AttemptState.InFlight] lists them; one made with
// [Force], or asked to stop, says so. A skipped element says why, and whether its work
// is done. A failed step gives its error, as does a failed group that no
// failed child explains, such as an OrderFrom group with no order to run in,
// and a step whose Undo failed gives that error. A gate waiting for
// approval, a group that a stop is waiting for, a step with targets named
// with [StepContext.NewItems] that have no result, and the point of no
// return say so, and what comes next says when a rollback would be refused: for the
// point of no return, or for a step that ran and that a change of plan
// removed with its Undo. A gate is waiting only in the latest attempt, as
// [State.WaitingGates] lists them: one that an earlier attempt left waiting
// when its runner died is not, until an attempt reaches it again. If no step's Run was called, it offers no
// rollback, which would have nothing to reach. A group's failure handler comes
// after its children, as in Describe, and an OrderFrom group's children come
// in the order it settled.
//
// The text has no times in it, so the same journal always gives the same
// text. A state with no attempts gives one line that says nothing has run.
func DescribeState(st *State) string {
	next := st.Next()
	if next.Situation == SituationNothingRun {
		return "nothing has run yet\n"
	}

	var b strings.Builder

	for i := range st.Attempts {
		describeAttempt(&b, st, i)
	}

	if st.Plan != nil {
		v := stateView{st: st, b: &b, draining: map[string]bool{}, noReturn: st.PointOfNoReturn()}

		for _, path := range st.Draining() {
			v.draining[path] = true
		}

		b.WriteByte('\n')
		v.line(*st.Plan, "", "")
		v.children(*st.Plan, "")
	}

	if len(st.Removed) > 0 {
		b.WriteString("\nremoved by a change of plan:\n")

		for _, n := range st.Removed {
			fmt.Fprintf(&b, "  %-11s  %s\n", st.Element(n.Path).Status, n.Path)
		}
	}

	if warnings := st.Warnings(); len(warnings) > 0 {
		b.WriteString("\nwarnings:\n")

		for _, w := range warnings {
			where := w.Path
			if w.Item != "" {
				where += " [" + w.Item + "]"
			}

			fmt.Fprintf(&b, "  %s: %s\n", where, oneLine(w.Message))
		}
	}

	b.WriteString("\n" + describeNext(next) + "\n")

	return b.String()
}

func describeAttempt(b *strings.Builder, st *State, i int) {
	a := st.Attempts[i]

	what := "run"
	if a.Rollback {
		what = "rollback"
	}

	outcome := string(a.Outcome)

	switch {
	case outcome != "":
	case st.Live && i == len(st.Attempts)-1:
		outcome = "running"
	case len(a.InFlight) > 0:
		outcome = "interrupted during " + strings.Join(a.InFlight, ", ")
	default:
		outcome = "interrupted"
	}

	var notes []string

	if a.Forced {
		notes = append(notes, "forced")
	}

	if len(a.InputsChanged) > 0 {
		notes = append(notes, "inputs changed: "+strings.Join(a.InputsChanged, ", "))
	}

	if a.Stop != nil {
		stop := "asked to stop"
		if a.Stop.Mode == StopCancel {
			stop = "asked to cancel"
		}

		switch {
		case a.Stop.By == byStopAfter:
			stop += " after " + a.Stop.Who
		case a.Stop.Who != "":
			stop += " by " + a.Stop.Who
		}

		notes = append(notes, stop)
	}

	line := fmt.Sprintf("attempt %d  %-8s  %s", a.Attempt, what, outcome)
	if len(notes) > 0 {
		line += "  (" + strings.Join(notes, "; ") + ")"
	}

	b.WriteString(line + "\n")
}

// stateView draws the plan with where each element stands.
type stateView struct {
	st       *State
	b        *strings.Builder
	draining map[string]bool
	noReturn string
}

func (v stateView) children(n NodeSpec, indent string) {
	children := v.ordered(n)
	if n.OnFailure != nil {
		children = append(children, *n.OnFailure)
	}

	for i, c := range children {
		branch, next := "├── ", "│   "
		if i == len(children)-1 {
			branch, next = "└── ", "    "
		}

		role := ""

		switch {
		case n.OnFailure != nil && c.Path == n.OnFailure.Path && n.Recovers:
			role = "recovers the group on failure"
		case n.OnFailure != nil && c.Path == n.OnFailure.Path:
			role = "cleans up on failure"
		}

		v.line(c, indent+branch, role)
		v.children(c, indent+next)
	}
}

// ordered returns the children of n in the order they run: an OrderFrom
// group's settled order, if it has one, and otherwise the plan's.
func (v stateView) ordered(n NodeSpec) []NodeSpec {
	children := slices.Clone(n.Children)

	order := v.st.Order(n.Path)
	if order == nil {
		return children
	}

	slices.SortStableFunc(children, func(a, b NodeSpec) int {
		return indexOr(order, a.Name) - indexOr(order, b.Name)
	})

	return children
}

// indexOr returns where name is in order, or after the end if it is not.
func indexOr(order []string, name string) int {
	if i := slices.Index(order, name); i >= 0 {
		return i
	}

	return len(order)
}

func (v stateView) line(n NodeSpec, prefix, role string) {
	el := v.st.Element(n.Path)

	var notes []string

	if role != "" {
		notes = append(notes, role)
	}

	if why := outcomeNote(n, el, v.st); why != "" {
		notes = append(notes, why)
	}

	if el.UndoError != nil {
		notes = append(notes, "undo failed: "+errorLine(el.UndoError))
	}

	if n.Kind != KindGroup {
		if waiting := targetsNote(v.st.Items(n.Path)); waiting != "" {
			notes = append(notes, waiting)
		}
	}

	if v.st.waitingNow(n.Path) {
		notes = append(notes, "waiting for approval")
	}

	switch {
	case v.draining[n.Path] && v.st.Live:
		notes = append(notes, "finishing before the stop")
	case v.draining[n.Path]:
		// Its runner died part-way through it: nothing is finishing it.
		notes = append(notes, "was finishing before the stop")
	}

	if n.Path == v.noReturn {
		notes = append(notes, "point of no return")
	}

	line := fmt.Sprintf("%-11s  %s%s", el.Status, prefix, n.Name)
	if len(notes) > 0 {
		line += "  (" + strings.Join(notes, "; ") + ")"
	}

	v.b.WriteString(line + "\n")
}

// targetsNote says how many of a step's targets have no result, and how
// many of those answered, if any targets have none.
func targetsNote(items map[string]ItemState) string {
	var pending, answered int

	for _, it := range items {
		switch it.Status { //nolint:exhaustive // Every result counts the same.
		case ItemPending:
			pending++
		case ItemAnswered:
			answered++
		}
	}

	if pending+answered == 0 {
		return ""
	}

	note := fmt.Sprintf("%d of %s without a result", pending+answered, count(len(items), "target"))
	if answered > 0 {
		note += fmt.Sprintf(", %d answered", answered)
	}

	return note
}

// outcomeNote says why an element was skipped, and whether its work is
// done, or why a step failed.
func outcomeNote(n NodeSpec, el ElementState, st *State) string {
	switch {
	case el.Status == StatusSkipped && el.Reason == ReasonDone:
		return "done"
	case el.Status == StatusSkipped && el.Done:
		return string(el.Reason) + ", done"
	case el.Status == StatusSkipped:
		return string(el.Reason)
	case el.Status == StatusFailed && el.Error != nil && (n.Kind != KindGroup || !childFailed(n, st)):
		// A group's error is usually its children's, which say it
		// themselves; one that failed before any child could, such as an
		// OrderFrom group with no order to run in, says it here.
		return errorLine(el.Error)
	}

	return ""
}

// childFailed reports whether a child of the group, or its failure handler,
// failed, and so explains the group's failure.
func childFailed(n NodeSpec, st *State) bool {
	children := n.Children
	if n.OnFailure != nil {
		children = append(slices.Clone(children), *n.OnFailure)
	}

	return slices.ContainsFunc(children, func(c NodeSpec) bool {
		return st.Element(c.Path).Status == StatusFailed
	})
}

// describeNext says what the operator can do next, as [State.Next] says it.
func describeNext(next Next) string {
	undo := rollbackNote(next)

	switch next.Situation {
	case SituationNothingRun:
		return "next: run starts it"
	case SituationDraining, SituationStopping:
		return "next: wait, it is stopping"
	case SituationWaiting, SituationRollingBack, SituationRunning:
		return "next: wait, it is running now"
	case SituationRolledBack:
		return "next: run does again what the rollback undid"
	case SituationFinishRollback:
		return "next: rollback again; run is refused until it passes"
	case SituationFinished:
		if undo == "" {
			return "next: nothing to do, and nothing to roll back"
		}

		return "next: nothing to do; " + undo
	case SituationResume:
	}

	if undo == "" {
		return "next: run resumes it; there is nothing to roll back"
	}

	return "next: run resumes it, or " + undo
}

// rollbackNote says what a rollback would do, as [Next.Rollback] says it:
// undo it, or be refused, or, with nothing to reach or while an attempt is
// running, nothing, as "".
func rollbackNote(next Next) string {
	switch next.Rollback {
	case RollbackIrreversible:
		return "rollback is refused: " + next.PointOfNoReturn + " can't be undone"
	case RollbackRemoved:
		if len(next.Removed) == 1 {
			return "rollback is refused: " + next.Removed[0] + " ran and was removed from the plan, with its Undo"
		}

		return "rollback is refused: " + strings.Join(next.Removed, ", ") + " ran and were removed from the plan, with their Undo"
	case RollbackUndoes:
		return "rollback undoes it"
	case RollbackBusy, RollbackNothingToUndo:
	}

	return ""
}

// ranSince reports whether an Effect or Ensure step of the latest plan had
// its Run called, and no rollback has undone it since: if none has, [Rollback]
// has no step to reach, and refuses with [ErrNothingToRollBack].
func ranSince(st *State) bool {
	if st.Plan == nil {
		return false
	}

	var ran func(n *NodeSpec) bool

	ran = func(n *NodeSpec) bool {
		if (n.Kind == KindEffect || n.Kind == KindEnsure) && st.Element(n.Path).RunCalled {
			return true
		}

		for i := range n.Children {
			if ran(&n.Children[i]) {
				return true
			}
		}

		return n.OnFailure != nil && ran(n.OnFailure)
	}

	return ran(st.Plan)
}

// removedWithUndo returns the Effect and Ensure steps that a change of plan
// removed after their Run was called, and that had an Undo: [Rollback]
// refuses while there are any, as it has no Undo to call for them.
func removedWithUndo(st *State) []string {
	var gone []string

	for _, n := range st.Removed {
		if (n.Kind == KindEffect || n.Kind == KindEnsure) && n.Undo && st.Element(n.Path).RunCalled {
			gone = append(gone, n.Path)
		}
	}

	return gone
}
