package pipeline

import "context"

// Step is the work of one element of a plan.
//
// Run must be idempotent: after a crash part-way through it, it may be called
// again on a system it has already partly changed.
//
// Run should return when ctx is done. That is how a timeout and a cancel
// reach it: nothing else can stop a step, and one that ignores ctx runs on.
// A try that returns after its timeout, or after a cancel, has failed,
// whatever it returns.
//
// Returning is all that a cancel asks of a step. Work the step started
// somewhere else, such as a job on another machine, carries on unless the
// step stops it, and the journal then says that the step failed, not that
// the work has ended. A step that starts such work records how to find it
// before starting it, so that a later attempt's Check can ask after it.
type Step interface {
	Run(ctx context.Context, s *StepContext) error
}

// Checker is implemented by steps that can tell whether their work is already
// done. Check runs before every Run and must not change the system. An error
// from Check fails the step, exactly like an error from Run.
//
// Check is not a check of Run's work. Nothing calls it after a Run that
// returned nil: the step has passed, whatever it left behind. A step that
// must be verified once its work is done verifies it at the end of its own
// Run, or is followed by an Observe step that does.
//
// Returning false sends the step on to Run, so return it only when Run is
// the answer to what Check found: the work is not done, and doing it now is
// safe. When Check can't tell, because the system can't be reached, or it
// finds something Run should not be let loose on, such as work half done by
// other means, it returns an error. The step then fails with nothing
// changed.
type Checker interface {
	Check(ctx context.Context, s *StepContext) (bool, error)
}

// Undoer is implemented by steps whose work can be reversed. Undo must be
// idempotent, and must cope with a Run that was interrupted part-way.
type Undoer interface {
	Undo(ctx context.Context, s *StepContext) error
}

// StepFunc adapts a function to [Step], for steps that need neither Check nor
// Undo.
type StepFunc func(ctx context.Context, s *StepContext) error

// Run implements [Step] by calling f.
func (f StepFunc) Run(ctx context.Context, s *StepContext) error {
	return f(ctx, s)
}

// StepFuncs builds a step from functions, for a step that is easier to write
// as closures than as a type with methods. Run is required. Check and Undo
// are optional: the step has a Check only if Check is set, and an Undo only
// if Undo is set, so a nil field is the same as a type without that method.
//
// A StepFuncs is not a step itself. Its [StepFuncs.Step] method returns one.
type StepFuncs struct {
	// Run does the step's work, as [Step.Run] does.
	Run func(ctx context.Context, s *StepContext) error
	// Check, if set, reports whether the work is already done, as
	// [Checker.Check] does.
	Check func(ctx context.Context, s *StepContext) (bool, error)
	// Undo, if set, reverses the work, as [Undoer.Undo] does.
	Undo func(ctx context.Context, s *StepContext) error
}

// Step returns the step that f describes. It implements [Checker] only if
// f.Check is set, and [Undoer] only if f.Undo is set, so [Describe], a run
// and a rollback see exactly the functions given.
//
// A step whose Run is nil is refused by [NewPlan], with the element's path,
// rather than failing when it runs.
func (f StepFuncs) Step() Step {
	base := funcStep{f}

	switch {
	case f.Check != nil && f.Undo != nil:
		return funcCheckUndoStep{base}
	case f.Check != nil:
		return funcCheckStep{base}
	case f.Undo != nil:
		return funcUndoStep{base}
	default:
		return base
	}
}

// Wrap returns a step whose Run is run, called with inner's Run as next. It
// is for a step that adds something around another, such as logging, a
// metric or a lock, and decides when, and whether, to call next.
//
// The step has a Check if and only if inner has one, and an Undo if and only
// if inner has one, and they are inner's own: run wraps Run alone. That keeps
// what the plan finds on the step the same as if inner had been given to it,
// which a wrapper type of your own does only if it forwards both methods.
//
// A nil inner or a nil run is refused by [NewPlan], and so is a wrapper
// around a step that NewPlan would refuse, such as a [StepFuncs] with no Run.
func Wrap(inner Step, run func(ctx context.Context, s *StepContext, next StepFunc) error) Step {
	if isNilValue(inner) {
		return nil
	}

	f := StepFuncs{}

	// A wrapper around a step that can't run can't run either: leaving its
	// Run unset has NewPlan refuse it, through any number of wrappers.
	if v, ok := inner.(validator); ok && v.invalid() != "" {
		run = nil
	}

	if run != nil {
		f.Run = func(ctx context.Context, s *StepContext) error {
			return run(ctx, s, inner.Run)
		}
	}

	if c, ok := inner.(Checker); ok {
		f.Check = c.Check
	}

	if u, ok := inner.(Undoer); ok {
		f.Undo = u.Undo
	}

	return f.Step()
}

// validator is implemented by steps that can tell, when the plan is built,
// that they can't run.
type validator interface {
	// invalid returns what is wrong with the step, or "" if nothing is.
	invalid() string
}

// funcStep is a [StepFuncs] step with neither Check nor Undo. The others
// embed it for its Run.
type funcStep struct{ f StepFuncs }

func (s funcStep) Run(ctx context.Context, sc *StepContext) error {
	return s.f.Run(ctx, sc)
}

func (s funcStep) invalid() string {
	if s.f.Run == nil {
		return "step has no Run function"
	}

	return ""
}

// funcCheckStep is a [StepFuncs] step with a Check.
type funcCheckStep struct{ funcStep }

func (s funcCheckStep) Check(ctx context.Context, sc *StepContext) (bool, error) {
	return s.f.Check(ctx, sc)
}

// funcUndoStep is a [StepFuncs] step with an Undo.
type funcUndoStep struct{ funcStep }

func (s funcUndoStep) Undo(ctx context.Context, sc *StepContext) error {
	return s.f.Undo(ctx, sc)
}

// funcCheckUndoStep is a [StepFuncs] step with a Check and an Undo.
type funcCheckUndoStep struct{ funcStep }

func (s funcCheckUndoStep) Check(ctx context.Context, sc *StepContext) (bool, error) {
	return s.f.Check(ctx, sc)
}

func (s funcCheckUndoStep) Undo(ctx context.Context, sc *StepContext) error {
	return s.f.Undo(ctx, sc)
}
