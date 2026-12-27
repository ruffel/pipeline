package pipeline

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// Rollback undoes what the journal's attempts did, as derived from the
// journal: nobody writes the reverse plan by hand. It is recorded in j as an
// attempt of its own, so [Inspect] shows it.
//
// It takes every Effect and Ensure step whose Run an attempt called, whether
// that Run passed, failed or was interrupted, and that no rollback has undone
// since. A step that Check found already done was never Run, and is not taken.
// In reverse plan order, one at a time, it calls each one's Undo, bounded by
// the step's Timeout and not retried. The steps of a [GroupNode.OrderFrom]
// group are undone in the reverse of the order they ran in. A step without an
// Undo is recorded as skipped, with reason [ReasonNoUndo], and keeps its
// outcome. One marked [StepNode.NoUndo] is recorded the same way, after a
// message that gives its reason, and keeps its outcome only until the
// rollback passes.
//
// An Undo can read what the step's Run recorded, with
// [StepContext.Recorded], even if that Run was interrupted. A step undone
// goes back to never started, its recorded values, items and warnings are
// forgotten, and the groups around it are no longer settled: [ElementState]
// says where they then stand. The warnings its Undo recorded, and its warned
// items, stand: [State.Warnings] lists them. Once a rollback passes, gates wait again, and every step
// marked NoUndo that it reached goes back to never started, as one undone
// does: another step's Undo has taken its work back. [Run] then runs again
// what the rollback undid, and those steps with it.
//
// Rollback stops at the first Undo that fails, and returns its error in a
// [StepError]. The step keeps its outcome, with the error beside it in
// [ElementState.UndoError]. A stop or cancel, as for Run, keeps the next Undo from
// starting, and the Result's Stop says who asked: a [Stopper] or
// [RequestStop], as a rollback waits at no gate and refuses
// [WithStopAfter]. Until a rollback passes, Run refuses the journal with
// [ErrRollbackUnfinished]; calling Rollback again carries on where the last
// one stopped, without undoing anything twice.
//
// Rollback goes back past no step marked [StepNode.Irreversible]. Once an
// attempt has called the Run of one, Rollback refuses the journal with an
// [*IrreversibleError], which matches [ErrIrreversible]. What counts is what
// the step was when it ran, which the journal has: a plan that no longer
// marks the step, or no longer has it, is refused all the same. With
// [WithStrictUndo] it also refuses, with [ErrNoUndo], when a step it would
// reach has no Undo and is not marked [StepNode.NoUndo]. Either way it
// refuses before it undoes anything, and records nothing, so Run still
// resumes the journal.
//
// Rollback refuses, with [ErrNothingToRollBack], a journal in which it
// would reach no step: one with no attempts, or whose attempts called the
// Run of no Effect or Ensure step that no rollback has undone since, as when
// Check found every step already done, or a rollback has passed and undid
// them all. It records nothing then either: a rollback that reached nothing
// would let Run start over a journal whose latest attempt passed. A step
// that ran and has no Undo is still reached, and recorded as skipped, as
// above, so a journal whose steps that ran have no Undo is rolled back all
// the same; [WithStrictUndo] refuses it, with [ErrNoUndo], unless those
// steps are marked [StepNode.NoUndo]. A rollback that has not finished is
// carried on with, whatever is left, so that it can pass.
//
// Rollback takes the options Run does, and refuses a journal whose attempts
// used a plan of a different shape ([ErrPlanChanged]) or other inputs
// ([ErrInputsChanged]), as Run does. Under [WithPlanChange] it undoes what
// the new plan still has, and refuses if a step that ran and had an Undo is
// no longer in the plan. Like Run, it returns an error for a nil plan or
// journal, and ignores nil options, and a journal that has an attempt in
// progress, a run or a rollback, is refused with an error that matches
// [ErrJournalBusy].
func Rollback(ctx context.Context, plan *Plan, j *Journal, opts ...Option) (*Result, error) {
	return attempt(ctx, plan, j, opts, true)
}

// undoAll undoes the steps a rollback takes, in reverse plan order, until
// one fails or a stop or cancel is requested.
func (r *runner) undoAll(ctx context.Context) error {
	steps, err := toUndo(r.prior, r.plan)
	if err != nil {
		return err
	}

	for _, n := range steps {
		if r.cancelled(ctx) {
			r.markCut()

			return context.Cause(ctx)
		}

		if r.stopping() {
			r.halt()

			return ErrStopped
		}

		if err := r.undo(ctx, n); err != nil {
			return err
		}
	}

	return nil
}

// toUndo returns the Effect and Ensure steps whose Run an attempt called,
// and no rollback has undone since, in reverse plan order: a group's
// failure handler after its children, the children of an OrderFrom group
// in the order they ran in, and an Expand element's steps from every group
// it was built into, the latest first.
func toUndo(prior *State, plan *Plan) ([]*node, error) {
	built, err := rebuiltAll(prior, plan.root)
	if err != nil {
		return nil, err
	}

	var steps []*node

	// The children of a group that settled an order ran in it, whatever
	// the plan says of the group now, and whether or not a forced attempt
	// has unsettled it since.
	ranIn := func(n *node) []*node {
		if names, ok := prior.ranIn[n.path]; ok {
			if order, err := n.arranged(names); err == nil {
				return order
			}
		}

		return n.children
	}

	var walk func(n *node)

	walk = func(n *node) {
		if n.expand != nil {
			for _, g := range built[n.path] {
				walk(g)
			}

			return
		}

		if (n.kind == KindEffect || n.kind == KindEnsure) && prior.Element(n.path).RunCalled {
			steps = append(steps, n)
		}

		for _, c := range ranIn(n) {
			walk(c)
		}

		if n.handler != nil {
			walk(n.handler)
		}
	}

	walk(plan.root)

	// A step in more than one build is undone once, where the latest build
	// puts it.
	slices.Reverse(steps)

	seen := map[string]bool{}

	return slices.DeleteFunc(steps, func(n *node) bool {
		dup := seen[n.path]
		seen[n.path] = true

		return dup
	}), nil
}

// reachesNoUndo reports whether a rollback of plan against a journal that
// stands at prior has a step marked NoUndo to reach.
func reachesNoUndo(prior *State, plan *Plan) bool {
	steps, _ := toUndo(prior, plan)

	return slices.ContainsFunc(steps, func(n *node) bool { return n.noUndo != "" })
}

// canUndo reports why a rollback of plan may not start against a journal
// that stands at prev, which has attempts: an irreversible step has run, a
// step that ran was removed from the plan with its Undo, if strict, a step
// the rollback would reach has no Undo and is not marked NoUndo, or it would
// reach no step at all. It is decided before the attempt is recorded, because
// a rollback that was recorded and then refused would leave the journal with
// an unfinished rollback, which Run refuses.
func canUndo(prev *State, plan *Plan, strict bool) error {
	if err := irreversibleRan(prev, plan); err != nil {
		return err
	}

	gone, noUndo := removedRan(prev)

	if len(gone) > 0 {
		return fmt.Errorf("%w: %s ran and was then removed from the plan, and its Undo with it",
			ErrPlanChanged, strings.Join(gone, ", "))
	}

	steps, err := toUndo(prev, plan)
	if err != nil {
		return err
	}

	if strict {
		slices.Reverse(noUndo)

		for _, n := range steps {
			if !n.hasUndo && n.noUndo == "" {
				noUndo = append(noUndo, n.path)
			}
		}

		if len(noUndo) > 0 {
			return &NoUndoError{Paths: noUndo}
		}
	}

	// A rollback that has not finished is carried on with, even with nothing
	// left to undo, so that it can pass and Run take the journal again.
	last := prev.Attempts[len(prev.Attempts)-1]
	unfinished := last.Rollback && last.Outcome != OutcomePassed

	if !unfinished && len(steps) == 0 {
		return ErrNothingToRollBack
	}

	return nil
}

// irreversibleRan returns an [*IrreversibleError] for the first step that
// keeps a rollback of plan from starting, or nil: one whose Run an attempt
// called while it was irreversible, whatever plan says of it now, or one
// that ran and that plan marks. A step that a change of plan removed counts:
// it is no easier to undo.
func irreversibleRan(prev *State, plan *Plan) error {
	spec := plan.Spec()

	path, at, ok := prev.pointOfNoReturn(&spec)
	if !ok {
		return nil
	}

	return &IrreversibleError{Path: path, Attempt: at.attempt, unplanned: at.unplanned}
}

// removedRan returns the Effect and Ensure steps that a change of plan
// removed after their Run was called: gone are those that had an Undo, which
// went with them, come first, and those that had none, and were not marked
// NoUndo, second.
func removedRan(prev *State) ([]string, []string) {
	var gone, noUndo []string

	for _, n := range prev.Removed {
		switch {
		case !prev.Element(n.Path).RunCalled || (n.Kind != KindEffect && n.Kind != KindEnsure):
		case n.Undo:
			gone = append(gone, n.Path)
		case n.NoUndo != "":
		default:
			noUndo = append(noUndo, n.Path)
		}
	}

	return gone, noUndo
}

// undo calls a step's Undo, if it has one, and records how it went.
func (r *runner) undo(ctx context.Context, n *node) error {
	undoer, ok := n.step.(Undoer)
	if !ok {
		// Whoever follows the rollback sees why the step is left as it is.
		if n.noUndo != "" {
			_ = r.emit(Event{Kind: EventMessage, Path: n.path, Level: LevelInfo, Message: "no undo: " + n.noUndo})
		}

		// One marked NoUndo goes back to never started once the rollback
		// passes, and its event says so: not before, because the Undo that
		// takes its work back may be still to run, and may fail.
		return r.emit(Event{
			Kind: EventUndoFinished, Path: n.path, Outcome: OutcomeSkipped, Reason: ReasonNoUndo, NoUndo: n.noUndo,
		})
	}

	start := r.clock.Now()

	if err := r.emit(Event{Kind: EventUndoStarted, Path: n.path}); err != nil {
		return err
	}

	uctx, cancel := r.withTimeout(ctx, n.timeout)
	defer cancel()

	sc := &StepContext{r: r, n: n}
	err := safely(func() error { return undoer.Undo(uctx, sc) })

	// As for a try: an Undo that returns after a cancel, or after its
	// timeout, has failed, whatever it returns.
	if late := returnedLate(ctx, uctx, n.timeout, err); late != nil {
		err = late
	}

	// As for a step: nothing the Undo writes may follow undo.finished.
	sc.close()

	if err != nil && ctx.Err() != nil {
		r.markCut()
	}

	outcome := OutcomeUndone
	if err != nil {
		outcome = OutcomeFailed
	}

	if ferr := r.emit(Event{
		Kind: EventUndoFinished, Path: n.path, Outcome: outcome, Error: errorInfo(err), DurationMs: r.since(start),
	}); ferr != nil {
		return ferr
	}

	if err != nil {
		return &StepError{Path: n.path, Err: r.redact.err(err)}
	}

	return nil
}
