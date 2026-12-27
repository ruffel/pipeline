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
// group are undone in the reverse of the order they ran in. A step marked
// [StepNode.NoUndo] is recorded as skipped, with reason [ReasonNoUndo], after
// a message that gives the mark's reason, and keeps its outcome until the
// rollback passes.
//
// An Undo can read what the step's Run recorded, with
// [Record.Load], even if that Run was interrupted. A step undone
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
// marks the step, or no longer has it, is refused all the same.
//
// Rollback refuses, with a [*NoUndoError], which matches [ErrNoUndo] and
// names every such step, when a step it would reach has no Undo and is not
// marked [StepNode.NoUndo]: it can't take the step's work back, and the plan
// doesn't say that nothing needs to. Give the step an Undo or the mark.
// Neither is part of the plan's shape, so a build that adds one rolls the
// same journal back. Either way Rollback refuses before it undoes anything,
// and records nothing, so Run still resumes the journal.
//
// Rollback refuses, with [ErrNothingToRollBack], a journal in which it
// would reach no step: one with no attempts, or whose attempts called the
// Run of no Effect or Ensure step that no rollback has undone since, as when
// Check found every step already done, or a rollback has passed and undid
// them all. It records nothing then either: a rollback that reached nothing
// would let Run start over a journal whose latest attempt passed. A rollback
// that has not finished is carried on with, whatever is left, so that it can
// pass.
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
	spec := r.plan.Spec()

	for _, step := range r.prior.reached(&spec) {
		if r.cancelled(ctx) {
			r.markCut()

			return context.Cause(ctx)
		}

		if r.stopping() {
			r.halt()

			return ErrStopped
		}

		if err := r.undo(ctx, r.plan.nodes[step.Path]); err != nil {
			return err
		}
	}

	return nil
}

// reached returns the steps a rollback of plan would reach, in the order it
// would reach them: the Effect and Ensure steps whose Run an attempt called,
// and no rollback has undone since, in reverse plan order: a group's failure
// handler before its children, and the children of an OrderFrom group in the
// reverse of the order they ran in.
func (s *State) reached(plan *NodeSpec) []NodeSpec {
	var (
		steps []NodeSpec
		visit func(n NodeSpec)
	)

	visit = func(n NodeSpec) {
		if n.changes() && s.Element(n.Path).RunCalled {
			steps = append(steps, n)
		}

		children := n.Children

		// The children of a group that settled an order ran in it, whatever
		// the plan says of the group now, and whether or not a forced
		// attempt has unsettled it since.
		if names, ok := s.ranIn[n.Path]; ok {
			if order, err := arrange(children, func(c NodeSpec) string { return c.Name }, names); err == nil {
				children = order
			}
		}

		for _, c := range children {
			visit(c)
		}

		if n.OnFailure != nil {
			visit(*n.OnFailure)
		}
	}

	if plan != nil {
		visit(*plan)
	}

	slices.Reverse(steps)

	return steps
}

// changes reports whether the element is a step that changes the system,
// which is what a rollback takes back.
func (n NodeSpec) changes() bool {
	return n.Kind == KindEffect || n.Kind == KindEnsure
}

// judgeRollback says whether a rollback of plan would start on the journal,
// which has attempts, the latest of them ended, and if not, why, in the
// fields of [Next] that are about a rollback. [Rollback] decides by it, and
// so does [State.Next], with the plan the latest attempt recorded.
func (s *State) judgeRollback(plan *NodeSpec) Next {
	next := Next{Rollback: RollbackUndoes}
	next.PointOfNoReturn, _ = s.pointOfNoReturn(plan)

	// The steps that ran and that a change of plan removed since: those that
	// had an Undo, which went with them, and those that had none and gave no
	// reason. They are no longer in any order, and come first.
	for _, n := range s.Removed {
		switch {
		case !n.changes() || !s.Element(n.Path).RunCalled:
		case n.Undo:
			next.Removed = append(next.Removed, n.Path)
		case n.NoUndo == "":
			next.Undeclared = append(next.Undeclared, n.Path)
		}
	}

	slices.Reverse(next.Undeclared)

	steps := s.reached(plan)

	for _, n := range steps {
		if !n.Undo && n.NoUndo == "" {
			next.Undeclared = append(next.Undeclared, n.Path)
		}
	}

	// A rollback that has not finished is carried on with, even with nothing
	// left to undo, so that it can pass and Run take the journal again.
	last := s.Attempts[len(s.Attempts)-1]
	unfinished := last.Rollback && last.Outcome != OutcomePassed

	switch {
	case next.PointOfNoReturn != "":
		next.Rollback, next.Removed, next.Undeclared = RollbackIrreversible, nil, nil
	case len(next.Removed) > 0:
		next.Rollback, next.Undeclared = RollbackRemoved, nil
	case len(next.Undeclared) > 0:
		next.Rollback = RollbackUndeclared
	case len(steps) == 0 && !unfinished:
		next.Rollback = RollbackNothingToUndo
	}

	return next
}

// canUndo reports why a rollback of plan may not start against a journal
// that stands at prev, which has attempts, as [State.judgeRollback] says. It
// is decided before the attempt is recorded, because a rollback that was
// recorded and then refused would leave the journal with an unfinished
// rollback, which Run refuses.
func canUndo(prev *State, plan *Plan) error {
	spec := plan.Spec()
	next := prev.judgeRollback(&spec)

	switch next.Rollback {
	case RollbackIrreversible:
		_, at := prev.pointOfNoReturn(&spec)

		return &IrreversibleError{Path: next.PointOfNoReturn, Attempt: at.attempt, unplanned: at.unplanned}
	case RollbackRemoved:
		return fmt.Errorf("%w: %s ran and was then removed from the plan, and its Undo with it",
			ErrPlanChanged, strings.Join(next.Removed, ", "))
	case RollbackUndeclared:
		return &NoUndoError{Paths: next.Undeclared}
	case RollbackNothingToUndo:
		return ErrNothingToRollBack
	case RollbackUndoes, RollbackBusy:
	}

	return nil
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
