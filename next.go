package pipeline

// Situation is where a journal's latest attempt leaves it, as [State.Next]
// says: whether something is running, and if not, what an operator can do.
// It is what the last line of [DescribeState] says, as a value a status
// command can switch on to say which of its own commands to run.
//
// More situations may be added in a minor release, to tell apart what one
// of these covers today: a switch over a Situation needs a default case.
type Situation string

// The situations, in the order [State.Next] tells them apart.
const (
	// SituationNothingRun means the journal has no attempts.
	SituationNothingRun Situation = "nothing-run"
	// SituationDraining means the latest attempt is live and asked to stop
	// gracefully, and the stop is waiting for the [GroupNode.DrainOnStop]
	// groups in [Next.Draining] to end.
	SituationDraining Situation = "draining"
	// SituationStopping means the latest attempt, a run or a rollback, is
	// live and asked to stop or to cancel, and is waiting for nothing but
	// what is running to end. [AttemptState.Stop] says which was asked.
	SituationStopping Situation = "stopping"
	// SituationWaiting means the latest attempt is a live run waiting for
	// approval at the gates in [Next.Gates].
	SituationWaiting Situation = "waiting"
	// SituationRollingBack means the latest attempt is a live rollback.
	SituationRollingBack Situation = "rolling-back"
	// SituationRunning means the latest attempt is a live run, and none of
	// the above.
	SituationRunning Situation = "running"
	// SituationRolledBack means the latest attempt is a rollback that
	// passed: [Run] does again the work it undid. A step with no Undo that
	// is not marked [StepNode.NoUndo] was not undone, and keeps its outcome.
	SituationRolledBack Situation = "rolled-back"
	// SituationFinishRollback means the latest attempt is a rollback that
	// did not pass: it failed, was stopped or cancelled, or its runner died.
	// [Run] refuses the journal with [ErrRollbackUnfinished] until a
	// [Rollback] passes, and the next Rollback carries on where it ended.
	SituationFinishRollback Situation = "finish-rollback"
	// SituationFinished means the latest attempt is a run that passed:
	// there is nothing to do, and [Run] refuses the journal with
	// [ErrAlreadyComplete] unless given [Force].
	SituationFinished Situation = "finished"
	// SituationResume means the latest attempt is a run that did not pass:
	// it failed, was stopped or cancelled, or its runner died. [Run]
	// resumes it.
	SituationResume Situation = "resume"
)

// RollbackVerdict says whether [Rollback] would start on a journal as it
// stands, as [State.Next] says, and if not, why.
//
// More verdicts may be added in a minor release: a switch over a
// RollbackVerdict needs a default case.
type RollbackVerdict string

// The verdicts.
const (
	// RollbackUndoes means a Rollback would start: it would undo the steps
	// whose Run an attempt called and that no rollback has undone since, or
	// carry on with a rollback that has not finished.
	RollbackUndoes RollbackVerdict = "undoes"
	// RollbackBusy means the latest attempt is live: a Rollback is refused
	// with an error that matches [ErrJournalBusy] until it has ended.
	RollbackBusy RollbackVerdict = "busy"
	// RollbackNothingToUndo means a Rollback would reach no step, and
	// refuses with [ErrNothingToRollBack]: nothing has run, Check found
	// every step already done, or a rollback has undone them all.
	RollbackNothingToUndo RollbackVerdict = "nothing-to-undo"
	// RollbackIrreversible means a step that can't be undone has run, the
	// one in [Next.PointOfNoReturn], and a Rollback refuses with
	// [ErrIrreversible].
	RollbackIrreversible RollbackVerdict = "irreversible"
	// RollbackRemoved means steps that ran were then removed from the plan
	// with their Undo, those in [Next.Removed], and a Rollback refuses with
	// [ErrPlanChanged].
	RollbackRemoved RollbackVerdict = "removed-with-undo"
)

// Next is what comes next for a journal, as [State.Next] says.
type Next struct {
	// Situation is where the latest attempt leaves the journal.
	Situation Situation
	// Rollback says whether a [Rollback] would start, and if not, why.
	Rollback RollbackVerdict
	// PointOfNoReturn is the path of the first step that keeps a Rollback
	// from going back, or "" if there is none: one marked
	// [StepNode.Irreversible] whose Run an attempt has called. It is set
	// while an attempt is live too, when Rollback is [RollbackBusy], so a
	// status command can say that there is no way back before the attempt
	// has ended. Nothing clears it: not a later plan that drops the marker
	// or the step.
	PointOfNoReturn string
	// Removed are the steps that ran and that a change of plan removed with
	// their Undo, by path, when Rollback is [RollbackRemoved].
	Removed []string
	// Gates are the gates waiting for approval, when Situation is
	// [SituationWaiting], in plan order, each without its children. A tool
	// that approves gates can pick the gate when only one is waiting, and
	// list them when a parallel group has several.
	Gates []NodeSpec
	// Draining are the paths of the [GroupNode.DrainOnStop] groups the stop
	// is waiting for, when Situation is [SituationDraining], in plan order.
	// The stop takes effect when they end.
	Draining []string
}

// Next says what comes next for the journal: whether an attempt is running,
// and if not, what an operator can do, and whether a [Rollback] would start.
// It is what the last line of [DescribeState] says, which is written from
// it, so the two cannot disagree. Like that line, it depends only on the
// latest attempt.
//
// An attempt with no outcome is running only if a process holds the journal,
// as [State.Live] says: a state from [Inspect], [ReadEvents] or [Follow]. One
// whose runner has gone was interrupted, and is resumed, or for a rollback
// carried on with, like one that failed: its gates are waiting for nothing,
// and nothing is finishing its groups. A running attempt that was asked to
// stop is [SituationDraining] or [SituationStopping], whatever else it is
// doing.
//
// It can't say what depends on the caller: [Run] and [Rollback] also refuse
// a plan of another shape or other inputs, and Rollback under
// [WithStrictUndo] a step with no Undo. A nil State has nothing run.
func (s *State) Next() Next {
	if s == nil || len(s.Attempts) == 0 {
		return Next{Situation: SituationNothingRun, Rollback: RollbackNothingToUndo}
	}

	last := s.Attempts[len(s.Attempts)-1]

	if last.Outcome == "" && s.Live {
		return s.liveNext(last)
	}

	next := Next{Situation: SituationResume}
	next.PointOfNoReturn, _, _ = s.pointOfNoReturn(s.Plan)

	switch {
	case last.Rollback && last.Outcome == OutcomePassed:
		next.Situation = SituationRolledBack
	case last.Rollback:
		next.Situation = SituationFinishRollback
	case last.Outcome == OutcomePassed:
		next.Situation = SituationFinished
	}

	s.judgeRollback(&next, last)

	return next
}

// liveNext says what the latest attempt is doing, while its runner holds
// the journal.
func (s *State) liveNext(last AttemptState) Next {
	next := Next{Situation: SituationRunning, Rollback: RollbackBusy}
	next.PointOfNoReturn, _, _ = s.pointOfNoReturn(s.Plan)

	switch {
	case last.Stop != nil:
		next.Situation = SituationStopping

		if draining := s.draining(); len(draining) > 0 {
			next.Situation, next.Draining = SituationDraining, draining
		}
	case last.Rollback:
		next.Situation = SituationRollingBack
	default:
		if gates := s.waitingGates(); len(gates) > 0 {
			next.Situation, next.Gates = SituationWaiting, gates
		}
	}

	return next
}

// judgeRollback says whether a Rollback would start on the journal, whose
// latest attempt has ended, deciding as [canUndo] does with the latest
// attempt's plan.
func (s *State) judgeRollback(next *Next, last AttemptState) {
	switch gone := removedWithUndo(s); {
	case next.PointOfNoReturn != "":
		next.Rollback = RollbackIrreversible
	case len(gone) > 0:
		next.Rollback, next.Removed = RollbackRemoved, gone
	case last.Rollback && last.Outcome != OutcomePassed, ranSince(s):
		// A rollback that has not finished is carried on with, even with
		// nothing left to undo.
		next.Rollback = RollbackUndoes
	default:
		next.Rollback = RollbackNothingToUndo
	}
}
