package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
)

var (
	// ErrPlanChanged is returned by [Run] when the journal's attempts were
	// made with a plan of a different shape: its fingerprint differs. Start a
	// new journal for a new plan, or give [WithPlanChange] to carry on with
	// a changed one. Under that option an error matching ErrPlanChanged
	// names what could not be carried over.
	ErrPlanChanged = errors.New("pipeline: the plan has changed since the journal's last attempt")

	// ErrInputsChanged is returned by [Run] when the inputs differ from those
	// the journal's latest attempt recorded. The error names the fields that
	// differ, as JSON pointers. [WithNewInputs] accepts the change. Secrets
	// are not compared: they are never recorded.
	ErrInputsChanged = errors.New("pipeline: the inputs have changed since the journal's last attempt")

	// ErrAlreadyComplete is returned by [Run] when the journal's latest
	// attempt passed. [Force] runs the plan again regardless.
	ErrAlreadyComplete = errors.New("pipeline: the journal's latest attempt already passed")

	// ErrRollbackUnfinished is returned by [Run] when the journal's latest
	// attempt is a [Rollback] that did not pass. Run Rollback again to finish
	// it first.
	ErrRollbackUnfinished = errors.New("pipeline: the journal's rollback has not finished")

	// ErrNothingToRollBack is returned by [Rollback] when it would reach no
	// step: the journal has no attempts, or none of them called the Run of
	// an Effect or Ensure step that no rollback has undone since. A journal
	// whose rollback has passed and undid everything is one; a step that ran
	// with no Undo is still reached, and is not undone, so a journal with one
	// is not. Nothing was written to the journal.
	// A rollback that has not finished is never refused this way: Rollback
	// carries on with it, so that it can pass.
	ErrNothingToRollBack = errors.New("pipeline: there is nothing to roll back")

	// ErrNoJournal is matched by the error [Inspect], [ReadEvents] and
	// [Follow] return when there is no journal file at the path, by the error
	// [OpenExistingJournal] returns then, and by the error [RequestStop] and
	// [Approve] return then, with [ErrNotRunning].
	// The error matches [io/fs.ErrNotExist] too. A journal file that exists
	// and is empty, as [OpenJournal] leaves one, is no error: it has no
	// attempts yet.
	ErrNoJournal = errors.New("pipeline: no journal")

	// ErrIrreversible is matched by the error [Rollback] returns when an
	// attempt has called the Run of a step marked [StepNode.Irreversible],
	// whether or not the plan still marks it. The error is an
	// [*IrreversibleError], which names the step. Nothing was undone, and
	// nothing was written to the journal, so [Run] still resumes it.
	ErrIrreversible = errors.New("pipeline: an irreversible step has run")

	// ErrNoUndo is matched by the error [Rollback] returns under
	// [WithStrictUndo] when a step it would have to undo has no Undo, and is
	// not marked [StepNode.NoUndo]. The error is a [*NoUndoError], which
	// names every such step. Nothing was undone, and nothing was written to
	// the journal.
	ErrNoUndo = errors.New("pipeline: a step that ran has no Undo")

	// ErrStopped is matched by the error [Run] and [Rollback] return when
	// the attempt was stopped or cancelled before its work was done: by a
	// [Stopper], by [RequestStop], by [WithStopAfter], or by cancelling its
	// context. The attempt is unfinished, and a later one carries on from
	// it. The Result's Outcome says whether it was stopped or cancelled, and
	// [StoppedCleanly] whether it was stopped with no failure besides.
	ErrStopped = errors.New("pipeline: the run was stopped")

	// ErrStepReturned is returned by [StepContext] methods called after the
	// step has returned, for example from a goroutine it left running.
	ErrStepReturned = errors.New("pipeline: the step has returned")

	// ErrNoResult is matched by the error [Items.Err] returns for the
	// targets that were named with [StepContext.NewItems], or marked
	// [Items.Answered], and have no result: they are still [ItemPending]
	// or [ItemAnswered].
	ErrNoResult = errors.New("pipeline: a target has no result")

	// ErrUnknownPath is matched by the error [StepContext.Recorded] and
	// [SkipContext.Recorded] return for a path that is not a step of the
	// plan: a mistyped path, a group, or a step the plan no longer has. Only
	// a step records, so a value could never be there to read.
	ErrUnknownPath = errors.New("pipeline: no step in the plan has the path")

	// ErrSkipGroup, returned by a step's Run, ends the step's group early.
	// The step passes, its skip is recorded, and the group's children that
	// have not started are recorded as skipped. Siblings already running in
	// a parallel group finish. The group passes unless something failed.
	//
	// An error counts as a skip only when skipping is all it says: it is
	// ErrSkipGroup, or its Is method says so, or it wraps one error that is
	// a skip, such as fmt.Errorf("done: %w", ErrSkipGroup), or several that
	// all are, as [errors.Join] can. Of several, [ErrSkipRun] outranks
	// ErrSkipGroup. Any other error is a failure, even one that matches
	// ErrSkipGroup through [errors.Is]: a skip joined with a failure fails
	// the step, with the whole error.
	ErrSkipGroup = errors.New("pipeline: skip the rest of the group")

	// ErrSkipRun, returned by a step's Run, ends the run early, as passed.
	// The step passes, its skip is recorded, and every element that has
	// not started is recorded as skipped. Steps already running finish.
	//
	// An error counts as a skip only when skipping is all it says, by the
	// rule [ErrSkipGroup] gives: a skip joined with a failure fails the
	// step, with the whole error.
	ErrSkipRun = errors.New("pipeline: skip the rest of the run")
)

// skipOf returns the skip err asks for, if skipping is all it says: err is
// [ErrSkipRun] or [ErrSkipGroup], wraps an error that is a skip, or wraps
// several that all are. Of several, one that skips the run outranks one
// that skips the group. Any other error, nil included, is no skip, even if
// errors.Is finds a sentinel within it.
func skipOf(err error) Skip {
	switch {
	case err == nil:
		return ""
	case isItself(err, ErrSkipRun):
		return SkipRun
	case isItself(err, ErrSkipGroup):
		return SkipGroup
	}

	switch u := err.(type) { //nolint:errorlint // Each layer is looked at in turn, unlike errors.As.
	case interface{ Unwrap() error }:
		return skipOf(u.Unwrap())
	case interface{ Unwrap() []error }:
		return skipOfAll(u.Unwrap())
	default:
		return ""
	}
}

// skipOfAll returns the skip that errs ask for together: none unless each
// error that is not nil is a skip, and SkipRun if any of them is.
func skipOfAll(errs []error) Skip {
	var skip Skip

	for _, err := range errs {
		if err == nil {
			continue
		}

		switch skipOf(err) {
		case "":
			return ""
		case SkipRun:
			skip = SkipRun
		case SkipGroup:
			if skip == "" {
				skip = SkipGroup
			}
		}
	}

	return skip
}

// isItself reports whether err itself is target, as errors.Is decides for
// one error without unwrapping it: it is target, or has an Is method that
// says so.
func isItself(err, target error) bool {
	if err == target { //nolint:errorlint // Only err itself, not what it wraps.
		return true
	}

	x, ok := err.(interface{ Is(target error) bool })

	return ok && x.Is(target)
}

// noJournal returns the error for a journal file that is not there, given
// the error that found it missing, which names the path: it matches
// [ErrNoJournal] and, through err, [io/fs.ErrNotExist]. Any other error is
// returned as it is.
func noJournal(err error) error {
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return fmt.Errorf("%w: %w", ErrNoJournal, err)
}

// Permanent wraps err, from a step's Check or Run, to say that trying again
// will not help, such as for bad input or a refused permission. The step is
// not tried again, whatever tries [StepNode.Tries] has left, and fails with
// err as any failure does: its group fails, failure handlers run, and the
// journal and observers show err's own message. Permanent(nil) is nil.
//
// The wrapper is found with [errors.As], through further wrapping such as
// fmt.Errorf("deploy: %w", Permanent(err)) or [errors.Join], and
// [errors.Is] and errors.As find err through it.
//
// Permanent ends only this attempt's tries. The failure's [ErrorInfo] is
// marked Permanent, for a viewer to show, but nothing else is recorded: a
// later attempt, as [Run] makes when it resumes, runs the step again as
// usual.
// Nor does it change what is a skip: Permanent([ErrSkipGroup]) still ends
// the group as passed, and a skip joined with a permanent error fails, as a
// skip joined with any failure does.
func Permanent(err error) error {
	if err == nil {
		return nil
	}

	return &PermanentError{Err: err}
}

// PermanentError is an error that keeps a step from being tried again: see
// [Permanent].
type PermanentError struct {
	Err error
}

// Error implements error. It is Err's own message.
func (e *PermanentError) Error() string {
	return e.Err.Error()
}

// Unwrap returns Err.
func (e *PermanentError) Unwrap() error {
	return e.Err
}

// isPermanent reports whether err, or an error it wraps, is a
// [PermanentError].
func isPermanent(err error) bool {
	var p *PermanentError

	return errors.As(err, &p)
}

// PanicError is a panic recovered from a step's Check, Run or Undo, or from
// a [StepNode.SkipWhen] or [GroupNode.SkipWhen] condition.
type PanicError struct {
	Value any
	// Stack is the panicking goroutine's stack. It is kept out of Error, and
	// recorded separately in the journal.
	Stack string
}

// Error implements error.
func (e *PanicError) Error() string {
	return fmt.Sprintf("panic: %v", e.Value)
}

// StepError is a failed step's error, with the step's path. The error
// returned by [Run] joins one for each failed step. A group that fails
// without starting, for want of an order to run in, is reported in one too,
// with the group's path: see [GroupNode.OrderFrom]. So is a step or group
// whose SkipWhen condition panicked, with its path, wrapping the
// [PanicError]: see [StepNode.SkipWhen] and [GroupNode.SkipWhen].
type StepError struct {
	Path string
	Err  error
}

// Error implements error.
func (e *StepError) Error() string {
	return e.Path + ": " + e.Err.Error()
}

// Unwrap returns the step's own error.
func (e *StepError) Unwrap() error {
	return e.Err
}

// IrreversibleError is why [Rollback] refused a journal: a step that can't
// be undone has run. It matches [ErrIrreversible].
type IrreversibleError struct {
	// Path is the first step, in plan order, whose Run was called while it
	// was irreversible, and Attempt the first attempt that called it then.
	// The plan given to Rollback may no longer mark the step, or have it at
	// all: what counts is what it was when it ran. For a step that only ran
	// before a plan marked it, Attempt is the first that called it.
	Path    string
	Attempt int

	// unplanned means the journal does not say what the step was when it
	// ran, so Rollback takes it to have been irreversible.
	unplanned bool
}

// Error implements error.
func (e *IrreversibleError) Error() string {
	if e.unplanned {
		return fmt.Sprintf("%v, or may have: attempt %d ran %s, and the journal has no plan for that attempt "+
			"that names it: rollback is refused", ErrIrreversible, e.Attempt, e.Path)
	}

	return fmt.Sprintf("%v: %s, in attempt %d: rollback is no longer possible", ErrIrreversible, e.Path, e.Attempt)
}

// Unwrap returns [ErrIrreversible].
func (e *IrreversibleError) Unwrap() error {
	return ErrIrreversible
}

// NoUndoError is why a [Rollback] under [WithStrictUndo] refused a journal.
// It matches [ErrNoUndo].
type NoUndoError struct {
	// Paths are the steps whose Run was called and that have no Undo, and
	// are not marked [StepNode.NoUndo], in the order a rollback would have
	// reached them.
	Paths []string
}

// Error implements error.
func (e *NoUndoError) Error() string {
	return fmt.Sprintf("%v: %s", ErrNoUndo, strings.Join(e.Paths, ", "))
}

// Unwrap returns [ErrNoUndo].
func (e *NoUndoError) Unwrap() error {
	return ErrNoUndo
}

// errorInfo turns an error into the data recorded in the journal.
func errorInfo(err error) *ErrorInfo {
	if err == nil {
		return nil
	}

	info := &ErrorInfo{Kind: ErrorPlain, Message: err.Error()}

	var p *PanicError

	switch {
	case errors.As(err, &p):
		info.Kind, info.Stack = ErrorPanic, p.Stack
	case errors.Is(err, context.DeadlineExceeded):
		info.Kind = ErrorTimeout
	case errors.Is(err, context.Canceled):
		info.Kind = ErrorCancelled
	case errors.Is(err, ErrGateDeclined):
		info.Kind = ErrorDeclined
	}

	errorExtras(info, err)

	return info
}
