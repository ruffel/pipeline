package pipeline

import (
	"errors"
	"fmt"
	"maps"
)

// skipCondition is the condition given to SkipWhen. It is held by pointer,
// so that NewPlan can tell a nil condition from none.
type skipCondition struct {
	fn func(*SkipContext) (string, bool)
}

// SkipWhen skips the step when fn says so, on any attempt. It is for a check
// that is right before the work starts and wrong once the work is under way,
// such as a precheck that every host of a fleet is healthy: after an attempt
// that took a host down and failed, that precheck would fail every resume.
//
// fn is called whenever the run reaches the step, before the step starts. If
// it returns true, the step finishes as skipped, with reason
// [ReasonCondition], after an info message that gives why, unless why is
// empty. The skip is not the step passing: [ElementState.Done] is left as it
// was, and the next attempt asks again. A panic in fn fails the step.
//
// Only an Observe step may have a condition: one that changes the system
// would be left undone with nothing to say so. [NewPlan] refuses a nil fn, and
// a condition on anything in a [GroupNode.DrainOnStop] group.
//
// The rules in full:
// https://github.com/ruffel/pipeline/blob/main/docs/reference.md#conditions-that-skip-a-check
func (s StepNode) SkipWhen(fn func(c *SkipContext) (why string, skip bool)) StepNode {
	s.skipWhen = &skipCondition{fn: fn}

	return s
}

// SkipWhen skips the group when fn says so, on any attempt, as
// [StepNode.SkipWhen] skips a step. Nothing beneath a group it skips starts
// or is recorded: its children keep what earlier attempts recorded of them.
//
// Only a group with nothing beneath it but Observe steps and groups of them
// may have a condition; failure handlers do not count. [NewPlan] refuses it on
// any other, on the plan's root, with a nil fn, and in or on a
// [GroupNode.DrainOnStop] group.
func (g GroupNode) SkipWhen(fn func(c *SkipContext) (why string, skip bool)) GroupNode {
	g.skipWhen = &skipCondition{fn: fn}

	return g
}

// SkipContext is what a SkipWhen condition reads to decide whether to skip
// its element: where earlier attempts got to, what steps have recorded, and
// the run's inputs. It writes nothing: a condition decides, and the step
// does the work. It reads a value a step recorded with [Record.Load], and
// the inputs with [InputsOf].
//
// A zero SkipContext belongs to no run: it reads nothing, and Load returns an
// error.
type SkipContext struct {
	r *runner
	n *node
}

// errNoRun is what loading a Record from a zero SkipContext returns.
var errNoRun = errors.New("pipeline: the SkipContext belongs to no run")

// Path returns the path of the element the condition is for.
func (c *SkipContext) Path() string {
	if c.n == nil {
		return ""
	}

	return c.n.path
}

// Labels returns the element's labels, including those it inherits.
func (c *SkipContext) Labels() Labels {
	if c.n == nil {
		return nil
	}

	return maps.Clone(c.n.labels)
}

// Attempt returns the attempt number, starting at 1.
func (c *SkipContext) Attempt() int {
	if c.r == nil {
		return 0
	}

	return c.r.attempt
}

// Prior returns where the group or step at path stood when this attempt
// started, as [StepContext.Prior] does. In a forced run, and on a first
// attempt, nothing has been reached.
func (c *SkipContext) Prior(path string) ElementState {
	if c.r == nil {
		return ElementState{Status: StatusNotReached}
	}

	return c.r.prior.Element(path)
}

// skipWhen asks n's condition whether to skip n, and records the skip if it
// does. It reports whether n is finished: skipped, or failed because the
// condition panicked. Either way n has not started.
func (r *runner) skipWhen(n *node) (bool, error) {
	var (
		why  string
		skip bool
	)

	err := safely(func() error {
		why, skip = n.skipWhen(&SkipContext{r: r, n: n})

		return nil
	})

	finished := EventStepFinished
	if n.kind == KindGroup {
		finished = EventGroupFinished
	}

	if err != nil {
		err = fmt.Errorf("pipeline: SkipWhen condition: %w", err)

		if ferr := r.emit(Event{Kind: finished, Path: n.path, Outcome: OutcomeFailed, Error: errorInfo(err)}); ferr != nil {
			return true, ferr
		}

		return true, &StepError{Path: n.path, Err: r.redact.err(err)}
	}

	if !skip {
		return false, nil
	}

	if why != "" {
		if err := r.emit(Event{Kind: EventMessage, Path: n.path, Level: LevelInfo, Message: why}); err != nil {
			return true, err
		}
	}

	return true, r.emit(Event{Kind: finished, Path: n.path, Outcome: OutcomeSkipped, Reason: ReasonCondition})
}

// skipWhen notes n's SkipWhen condition, if it has one, and reports one that
// n may not have. A DrainOnStop group reports its own.
func (b *builder) skipWhen(parent, n *node, c *skipCondition) {
	if c == nil {
		return
	}

	n.conditional, n.skipWhen = true, c.fn

	if c.fn == nil {
		b.failf(n.path, "SkipWhen needs a condition, not nil")
	}

	switch {
	case parent == nil:
		b.failf(n.path, "the plan's root may not be skipped on a condition")
	case n.kind == KindGroup && !n.readsOnly():
		b.failf(n.path, "only a group with nothing beneath it but Observe steps may be skipped on a condition")
	case n.kind != KindGroup && n.kind != KindObserve:
		b.failf(n.path, "only an Observe step may be skipped on a condition, not %s", n.kind)
	}
}
