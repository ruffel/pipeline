package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/internal/eventtext"
)

// DescribeState renders a journal's state as plain text, for a status
// command: every attempt and how it ended, the plan as a tree like
// [Describe]'s with where each element stands, the elements a change of plan
// removed, the warnings, and what the operator can do next, from
// [pipeline.State.Next].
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
// [pipeline.State.Live] says, and was interrupted if not, during the steps it was in
// the middle of, as [pipeline.AttemptState.InFlight] lists them; one made with
// [pipeline.Force], or asked to stop, says so. A skipped element says why, and whether its work
// is done. A failed step gives its error, as does a failed group that no
// failed child explains, such as an OrderFrom group with no order to run in,
// and a step whose Undo failed gives that error. A gate waiting for
// approval, a group that a stop is waiting for, a step with targets named
// with [pipeline.StepContext.NewItems] that have no result, and the point of no
// return say so, and what comes next says when a rollback would be refused: for the
// point of no return, or for a step that ran and that a change of plan
// removed with its Undo. A gate is waiting only in the latest attempt, as
// [pipeline.Next.Gates] lists them: one that an earlier attempt left waiting
// when its runner died is not, until an attempt reaches it again. If no step's Run was called, it offers no
// rollback, which would have nothing to reach. A group's failure handler comes
// after its children, as in Describe, and an OrderFrom group's children come
// in the order it settled.
//
// The text has no times in it, so the same journal always gives the same
// text. A state with no attempts gives one line that says nothing has run.
func DescribeState(st *pipeline.State) string {
	next := st.Next()
	if next.Situation == pipeline.SituationNothingRun {
		return "nothing has run yet\n"
	}

	var b strings.Builder

	for i := range st.Attempts {
		describeAttempt(&b, st, i)
	}

	if st.Plan != nil {
		v := stateView{st: st, b: &b, last: st.Attempts[len(st.Attempts)-1], noReturn: next.PointOfNoReturn}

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

			fmt.Fprintf(&b, "  %s: %s\n", where, eventtext.OneLine(w.Message))
		}
	}

	b.WriteString("\n" + describeNext(next) + "\n")

	return b.String()
}

func describeAttempt(b *strings.Builder, st *pipeline.State, i int) {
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
		if a.Stop.Mode == pipeline.StopCancel {
			stop = "asked to cancel"
		}

		switch {
		case a.Stop.By == eventtext.ByStopAfter:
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
	st       *pipeline.State
	b        *strings.Builder
	last     pipeline.AttemptState
	noReturn string
}

func (v stateView) children(n pipeline.NodeSpec, indent string) {
	for i, c := range withHandler(n, v.ordered(n)) {
		branch, next := branches(i, n)

		v.line(c, indent+branch, handlerNote(n, c))
		v.children(c, indent+next)
	}
}

// ordered returns the children of n in the order they run: an OrderFrom
// group's settled order, if it has one, and otherwise the plan's.
func (v stateView) ordered(n pipeline.NodeSpec) []pipeline.NodeSpec {
	children := slices.Clone(n.Children)

	order := v.st.Order(n.Path)
	if order == nil {
		return children
	}

	slices.SortStableFunc(children, func(a, b pipeline.NodeSpec) int {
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

func (v stateView) line(n pipeline.NodeSpec, prefix, role string) {
	el := v.st.Element(n.Path)

	var notes []string

	if role != "" {
		notes = append(notes, role)
	}

	if why := outcomeNote(n, el, v.st); why != "" {
		notes = append(notes, why)
	}

	if el.UndoError != nil {
		notes = append(notes, "undo failed: "+eventtext.Error(el.UndoError))
	}

	if n.Kind != pipeline.KindGroup {
		if waiting := targetsNote(v.st.Items(n.Path)); waiting != "" {
			notes = append(notes, waiting)
		}
	}

	// A gate that an earlier attempt left waiting when its runner died is not
	// waiting until an attempt reaches it again.
	if el.Waiting && el.Run == v.last.Run {
		notes = append(notes, "waiting for approval")
	}

	switch {
	case v.draining(n, el) && v.st.Live:
		notes = append(notes, "finishing before the stop")
	case v.draining(n, el):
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

// draining reports whether the stop the latest attempt was asked for is
// waiting for the group.
func (v stateView) draining(n pipeline.NodeSpec, el pipeline.ElementState) bool {
	return n.DrainOnStop && el.Status == pipeline.StatusStarted && el.Run == v.last.Run &&
		v.last.Outcome == "" && v.last.Stop != nil && v.last.Stop.Mode == pipeline.StopGraceful
}

// targetsNote says how many of a step's targets have no result, if any have
// none.
func targetsNote(items map[string]pipeline.ItemState) string {
	pending := 0

	for _, it := range items {
		if it.Status == pipeline.ItemPending {
			pending++
		}
	}

	if pending == 0 {
		return ""
	}

	return fmt.Sprintf("%d of %s without a result", pending, eventtext.Count(len(items), "target"))
}

// outcomeNote says why an element was skipped, and whether its work is
// done, or why a step failed.
func outcomeNote(n pipeline.NodeSpec, el pipeline.ElementState, st *pipeline.State) string {
	switch {
	case el.Status == pipeline.StatusSkipped && el.Reason == pipeline.ReasonDone:
		return "done"
	case el.Status == pipeline.StatusSkipped && el.Done:
		return string(el.Reason) + ", done"
	case el.Status == pipeline.StatusSkipped:
		return string(el.Reason)
	case el.Status == pipeline.StatusFailed && el.Error != nil && (n.Kind != pipeline.KindGroup || !childFailed(n, st)):
		// A group's error is usually its children's, which say it
		// themselves; one that failed before any child could, such as an
		// OrderFrom group with no order to run in, says it here.
		return eventtext.Error(el.Error)
	}

	return ""
}

// childFailed reports whether a child of the group, or its failure handler,
// failed, and so explains the group's failure.
func childFailed(n pipeline.NodeSpec, st *pipeline.State) bool {
	return slices.ContainsFunc(withHandler(n, n.Children), func(c pipeline.NodeSpec) bool {
		return st.Element(c.Path).Status == pipeline.StatusFailed
	})
}

// describeNext says what the operator can do next, as [pipeline.State.Next] says it.
func describeNext(next pipeline.Next) string {
	undo := rollbackNote(next)

	switch next.Situation {
	case pipeline.SituationNothingRun:
		return "next: run starts it"
	case pipeline.SituationDraining, pipeline.SituationStopping:
		return "next: wait, it is stopping"
	case pipeline.SituationWaiting, pipeline.SituationRollingBack, pipeline.SituationRunning:
		return "next: wait, it is running now"
	case pipeline.SituationRolledBack:
		return "next: run does again what the rollback undid"
	case pipeline.SituationFinishRollback:
		return "next: rollback again; run is refused until it passes"
	case pipeline.SituationFinished:
		if undo == "" {
			return "next: nothing to do, and nothing to roll back"
		}

		return "next: nothing to do; " + undo
	case pipeline.SituationResume:
	}

	switch {
	case undo == "":
		return "next: run resumes it; there is nothing to roll back"
	case next.Rollback == pipeline.RollbackUndoes:
		return "next: run resumes it, or " + undo
	default:
		return "next: run resumes it; " + undo
	}
}

// rollbackNote says what a rollback would do, as [pipeline.Next.Rollback] says it:
// undo it, or be refused, or, with nothing to reach or while an attempt is
// running, nothing, as "".
func rollbackNote(next pipeline.Next) string {
	switch next.Rollback {
	case pipeline.RollbackIrreversible:
		return "rollback is refused: " + next.PointOfNoReturn + " can't be undone"
	case pipeline.RollbackRemoved:
		if len(next.Removed) == 1 {
			return "rollback is refused: " + next.Removed[0] + " ran and was removed from the plan, with its Undo"
		}

		return "rollback is refused: " + strings.Join(next.Removed, ", ") + " ran and were removed from the plan, with their Undo"
	case pipeline.RollbackUndeclared:
		if len(next.Undeclared) == 1 {
			return "rollback is refused: " + next.Undeclared[0] + " has no Undo, and gives no reason"
		}

		return "rollback is refused: " + few(next.Undeclared) + " have no Undo, and give no reason"
	case pipeline.RollbackUndoes:
		return "rollback undoes it"
	case pipeline.RollbackBusy, pipeline.RollbackNothingToUndo:
	}

	return ""
}

// few joins the first of paths, and says how many more there are: a line for
// an operator, where [pipeline.Next] has them all.
func few(paths []string) string {
	const most = 3

	if len(paths) <= most {
		return strings.Join(paths, ", ")
	}

	return fmt.Sprintf("%s and %d more", strings.Join(paths[:most], ", "), len(paths)-most)
}
