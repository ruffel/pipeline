package pipeline

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// skipCondition is the condition given to SkipWhen. It is held by pointer,
// so that NewPlan can tell a nil condition from none.
type skipCondition struct {
	fn func(*SkipContext) (string, bool)
}

// SkipWhen skips the step when fn says so, on any attempt. It is for a check
// that is right before the work starts and wrong once the work is under way,
// such as a precheck that every node of a cluster is healthy. After an
// attempt that took a node down and failed, that precheck fails every
// resume, and no resume can reach the work that would bring the node back.
//
// fn is called whenever the run reaches the step, before the step starts,
// on every attempt. It is given a [SkipContext]: where earlier attempts got
// to, what steps have recorded, and the run's inputs, to read and not to
// change. If it returns false, the step runs as usual. If it returns true,
// the step does not start: it finishes as skipped, with reason
// [ReasonCondition], after an info message that gives why, unless why is
// empty. A panic in fn fails the step without starting it, with a
// [PanicError], as a panic in Run fails it.
//
// The skip says nothing about the system, so it is not the step passing:
// [ElementState.Done] is left as it was, as it is for a step that its group
// skipped. Its Status is [StatusSkipped], and its Reason ReasonCondition.
//
// Only an Observe step may have a condition: one that changes the system
// would be left undone with nothing to say so. [NewPlan] refuses SkipWhen on
// an Effect or Ensure step, with a nil fn, and on anything in a
// [GroupNode.DrainOnStop] group, which nothing may cut short once it has
// started.
//
// The condition is code, and no part of the plan's shape: adding or removing
// it does not change [Plan.Fingerprint]. [Describe] marks the step
// "conditional", and the journal's plan marks it with [NodeSpec.SkipWhen].
func (s StepNode) SkipWhen(fn func(c *SkipContext) (why string, skip bool)) StepNode {
	s.skipWhen = &skipCondition{fn: fn}

	return s
}

// SkipWhen skips the group when fn says so, on any attempt, as
// [StepNode.SkipWhen] skips a step. fn is called whenever the run reaches the
// group, before it starts. A group it skips finishes as skipped, with reason
// [ReasonCondition], and nothing beneath it starts or is recorded, as for a
// group settled in an earlier attempt: its children keep what earlier
// attempts recorded of them.
//
// Only a group with nothing beneath it but Observe steps and groups of them
// may have a condition: [NewPlan] refuses it on a group with an Effect or
// Ensure step or a gate anywhere beneath it, and on one with a failure
// handler, its own or a group's beneath it, because a handler is an Effect
// step. Such a group is never settled, so it runs on every attempt that
// reaches it, and a condition is what keeps it from doing so. NewPlan also
// refuses it on the plan's root, with a nil fn, and in or on a
// [GroupNode.DrainOnStop] group.
func (g GroupNode) SkipWhen(fn func(c *SkipContext) (why string, skip bool)) GroupNode {
	g.skipWhen = &skipCondition{fn: fn}

	return g
}

// SkipContext is what a SkipWhen condition reads to decide whether to skip
// its element: where earlier attempts got to, what steps have recorded, and
// the run's inputs. It writes nothing: a condition decides, and the step
// does the work. A condition reads a [Record] with [Record.FromSkipContext].
//
// A zero SkipContext belongs to no run: it reads nothing, and Recorded
// returns an error.
type SkipContext struct {
	r *runner
	n *node
}

// errNoRun is what a zero SkipContext's Recorded returns.
var errNoRun = errors.New("pipeline: the SkipContext belongs to no run")

// Path returns the path of the element the condition is for.
func (c *SkipContext) Path() string {
	if c.n == nil {
		return ""
	}

	return c.n.path
}

// Labels returns the element's labels, including those it inherits.
func (c *SkipContext) Labels() L {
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

// Inputs returns the value the run was given with [WithInputs], or nil, as
// [StepContext.Inputs] does.
func (c *SkipContext) Inputs() any {
	if c.r == nil {
		return nil
	}

	return c.r.inputs.live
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

// Recorded decodes into v, as JSON, the latest value recorded under path and
// key, by the step at path, in this attempt or an earlier one, as
// [StepContext.Recorded] does. It reports whether there was one, and returns
// an error if v can't hold it. A path that is not a step of the plan is an
// error matching [ErrUnknownPath].
func (c *SkipContext) Recorded(path, key string, v any) (bool, error) {
	if c.r == nil {
		return false, errNoRun
	}

	if !c.r.plan.steps[path] {
		return false, fmt.Errorf("%w: %s", ErrUnknownPath, path)
	}

	raw, ok := c.r.recorded.recalled(path, key)
	if !ok {
		return false, nil
	}

	if err := json.Unmarshal(raw, v); err != nil {
		return true, fmt.Errorf("pipeline: decode recorded %s %q: %w", path, key, err)
	}

	return true, nil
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
		b.failf(n.path, "only a group with nothing beneath it but Observe steps, "+
			"and no failure handler, may be skipped on a condition")
	case n.kind != KindGroup && n.kind != KindObserve:
		b.failf(n.path, "only an Observe step may be skipped on a condition, not %s", n.kind)
	}
}

// readsOnly reports whether n only reads the system: it is an Observe step,
// or a group with nothing beneath it but Observe steps and no failure
// handler, its own or a group's beneath it.
func (n *node) readsOnly() bool {
	switch n.kind { //nolint:exhaustive // Every other kind changes the system or waits.
	case KindObserve:
		return true
	case KindGroup:
		return n.handler == nil && !slices.ContainsFunc(n.children, func(c *node) bool { return !c.readsOnly() })
	default:
		return false
	}
}
