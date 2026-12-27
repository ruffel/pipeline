package pipeline

import (
	"maps"
	"slices"
	"time"
)

// Kind says what an element of a plan is.
type Kind string

// The kinds of element.
const (
	// KindGroup holds other elements, run in order or in parallel.
	KindGroup Kind = "group"

	// KindEffect changes the system once. Once it has passed, later attempts
	// verify it with Check, or skip it.
	KindEffect Kind = "effect"

	// KindEnsure enforces a setting that can drift, so it is applied again on
	// every attempt that enters its group.
	KindEnsure Kind = "ensure"

	// KindObserve only reads the system, so it runs on every attempt that
	// enters its group.
	KindObserve Kind = "observe"

	// KindGate waits for approval. Once released, later attempts don't wait
	// again.
	KindGate Kind = "gate"
)

// FailurePolicy says what a group does when one of its children fails.
type FailurePolicy string

// The failure policies.
const (
	// FailureStop starts no more children and lets running ones finish. It is
	// the default.
	FailureStop FailurePolicy = "stop"

	// FailureCancel starts no more children and cancels running ones.
	FailureCancel FailurePolicy = "cancel"

	// FailureContinue runs every child, and fails the group at the end.
	FailureContinue FailurePolicy = "continue"
)

// Labels is a set of labels, such as {"region": "eu", "host": "web7"}. An element
// inherits its parents' labels, and its own value for a key wins.
type Labels map[string]string

// Element is a group or a step in a plan. Build one with [Group], [Effect],
// [Ensure], [Observe] or [Gate].
type Element interface {
	element()
}

// GroupNode is a group of elements, built with [Group]. Its methods return a
// modified copy.
type GroupNode struct {
	name        string
	description string
	labels      Labels
	parallel    bool
	limit       int
	// cancel and cont say which of CancelOnError and ContinueOnError was
	// called, so that NewPlan can refuse both: each would undo the other.
	cancel   bool
	cont     bool
	children []Element
	// drain makes the group one unit to a graceful stop.
	drain bool
	// order is where the order of the group's children is recorded, if a
	// step decides it.
	order *OrderSource

	// The failure handler, if any.
	cleanup *StepNode

	// skipWhen is the group's SkipWhen condition, if it has one.
	skipWhen *skipCondition
}

// Group returns a sequential group of the given elements.
func Group(name string, children ...Element) GroupNode {
	return GroupNode{
		name:     name,
		children: slices.Clone(children),
	}
}

// Parallel runs the group's children concurrently, at most limit at a time.
// A limit of zero means no limit. A child that is itself a group counts as one.
func (g GroupNode) Parallel(limit int) GroupNode {
	g.parallel = true
	g.limit = limit

	return g
}

// CancelOnError cancels running children when one fails, instead of letting
// them finish. It is for a [GroupNode.Parallel] group: in a sequential one
// nothing else is running when a child fails, so [NewPlan] refuses it there,
// as it would change nothing. NewPlan also refuses it with
// [GroupNode.ContinueOnError], which asks for the opposite. It may come
// before or after Parallel in the chain of calls.
func (g GroupNode) CancelOnError() GroupNode {
	g.cancel = true

	return g
}

// ContinueOnError runs every child even when some fail. The group fails at the
// end if any child failed. [NewPlan] refuses it with
// [GroupNode.CancelOnError], which asks for the opposite.
func (g GroupNode) ContinueOnError() GroupNode {
	g.cont = true

	return g
}

// OnFailure names a cleanup step: an Effect step run when the group fails,
// to put back what the group changed around its work, such as turning a
// service's monitoring back on. The group still fails, whatever the step
// does, and a later attempt resumes the group from where it failed.
//
// The step runs, at a path of its own under the group, only when the group
// fails: not when it is stopped, or once a stop or cancel has been requested.
// A group has one failure handler: a second call replaces the first.
//
// Because the group's record is left alone, a step of the group that the
// handler reverses is still recorded as passed. If that step is an Effect
// with no Check, a later attempt skips it: make it an Ensure step, or give it
// a Check.
//
// The rules in full, with those for a [GroupNode.DrainOnStop] group:
// https://github.com/ruffel/pipeline/blob/main/docs/reference.md#a-step-that-runs-when-a-group-fails
func (g GroupNode) OnFailure(step StepNode) GroupNode {
	g.cleanup = &step

	return g
}

// DrainOnStop makes the group one unit to a graceful stop: once the group
// has started, it runs on to its end, and the stop takes effect after it. It
// is for a sequence that must not be left half done while it is healthy, such
// as a host's stop, install, start and verify.
//
// Only a stop is put off. A step that fails, or a cancel, ends the group
// where it is, and so does the process dying: a step that fails once a stop is
// pending is not tried again. [Next.Draining] says which groups a stop is
// waiting for.
//
// So that a stop never waits for ever, the group, and every group in it, is
// sequential and stops at its first failure, every step in it has a
// [StepNode.Timeout], and so does the [GroupNode.OnFailure] step of any group
// around it. It holds no gate, failure handler, SkipWhen condition or other
// DrainOnStop group, and the plan's root may not drain. [NewPlan] reports a
// group that breaks these. A step in it that returns [ErrSkipGroup] or
// [ErrSkipRun] fails.
//
// The rules in full:
// https://github.com/ruffel/pipeline/blob/main/docs/reference.md#a-group-that-finishes-before-a-stop
func (g GroupNode) DrainOnStop() GroupNode {
	g.drain = true

	return g
}

// OrderSource says where the order of a [GroupNode.OrderFrom] group's
// children is recorded: the path of the step that records it, and the key it
// records it under.
type OrderSource struct {
	Path string `json:"path"`
	Key  string `json:"key"`
}

// OrderFrom runs the group's children in the order that an earlier step has
// recorded, for work whose order is only known during the run, such as the
// hosts of a region, with the one that holds a service's master last.
//
// order holds the names of the group's children, each of them once. If the
// step has recorded no such list, the group fails without starting.
//
// The order is read when the group first starts, and settled from then on: a
// later attempt resumes in it, whatever the step has recorded since, and
// [Rollback] undoes the steps in the reverse of it. [State.Order] returns it.
//
// The step has to have run by the time the group starts, so it comes before
// the group in the plan. [NewPlan] reports one that may not have, and a group
// that is parallel, or is the plan's root.
//
// The rules in full:
// https://github.com/ruffel/pipeline/blob/main/docs/reference.md#an-order-decided-during-the-run
func (g GroupNode) OrderFrom(order Record[[]string]) GroupNode {
	g.order = &OrderSource{Path: order.Step, Key: order.Key}

	return g
}

// Labels sets labels on the group. Its descendants inherit them.
func (g GroupNode) Labels(l Labels) GroupNode {
	g.labels = maps.Clone(l)

	return g
}

// Description sets a human-readable summary of the group.
func (g GroupNode) Description(d string) GroupNode {
	g.description = d

	return g
}

func (GroupNode) element() {}

// StepNode is a step in a plan, built with [Effect], [Ensure] or [Observe].
// Its methods return a modified copy.
type StepNode struct {
	name        string
	description string
	kind        Kind
	step        Step
	labels      Labels
	tries       int
	backoff     time.Duration
	timeout     time.Duration
	// irreversible marks a step whose effect can't be undone.
	irreversible bool
	// noUndo marks a step that has nothing of its own to undo, and
	// noUndoReason says why.
	noUndo       bool
	noUndoReason string
	// skipWhen is the step's SkipWhen condition, if it has one.
	skipWhen *skipCondition
}

// Effect returns a step that changes the system once. Once it has passed,
// later attempts check it with its Check, or skip it if it has none. Until
// then, every attempt that reaches it runs it.
func Effect(name string, step Step) StepNode {
	return newStepNode(name, KindEffect, step)
}

// Ensure returns a step that enforces a setting which can drift between
// attempts. It is applied again on every attempt that enters its group. A
// group that has passed is not entered again, so an Ensure step inside one
// holds only until that group passes: put a setting that must hold for the
// whole run at the root of the plan. cli.Describe marks the difference.
func Ensure(name string, step Step) StepNode {
	return newStepNode(name, KindEnsure, step)
}

// Observe returns a step that only reads the system, such as a health check.
// It runs on every attempt that enters its group, and may not have Check or
// Undo.
func Observe(name string, step Step) StepNode {
	return newStepNode(name, KindObserve, step)
}

func newStepNode(name string, kind Kind, step Step) StepNode {
	return StepNode{name: name, kind: kind, step: step, tries: 1}
}

// Tries allows a step up to n tries within one attempt, waiting backoff
// between them: Tries(3, d) tries it at most three times, which is two
// retries. A try is Check followed by Run, and a step has one try unless
// given more. A try that fails with an error wrapped by [Permanent] is the
// last, whatever tries are left. Each attempt has its own tries: a resumed
// run tries the step again from the first.
func (s StepNode) Tries(n int, backoff time.Duration) StepNode {
	s.tries = n
	s.backoff = backoff

	return s
}

// Timeout bounds each try, and Undo, to d, by cancelling the context they
// are given. A step has to watch its context to be stopped: one that ignores
// it runs on. When it does return, the try has failed with a timeout,
// whatever it returns, because a step that took too long has not done what
// the plan allowed for. A step that returns after a cancel has failed in the
// same way. The timeout is timed on the run's [Clock].
func (s StepNode) Timeout(d time.Duration) StepNode {
	s.timeout = d

	return s
}

// Irreversible marks a step whose effect can't be undone, such as a schema
// change or a format: the point of no return. Once any attempt has called
// its Run, whether that Run passed, failed or was interrupted, [Rollback]
// refuses the journal with [ErrIrreversible], and undoes nothing, because
// undoing the steps around it would not put the system back where it
// started. [State.Next] says whether that point has been passed.
//
// Until the step runs, a rollback goes ahead as usual. Once it has, the
// journal says so for good: a later build that takes the marker off, or
// takes the step out of the plan, is still refused.
//
// An irreversible step may not have an Undo, and may not be an Observe step.
func (s StepNode) Irreversible() StepNode {
	s.irreversible = true

	return s
}

// NoUndo marks a step that has nothing of its own to undo, and says why:
// it leaves nothing behind, or another step's Undo takes its work back, such
// as an edit to files that an earlier step archived. [Rollback] refuses to
// reach a step that has no Undo and is not marked.
//
// A rollback records the step as skipped, with reason [ReasonNoUndo], after a
// message that gives the reason. Once the rollback passes, the step goes back
// to never started, as one undone does, so the next [Run] does it again.
//
// Where another step's Undo covers this one, that step's Run has to have been
// called, or its Undo is not: give it no Check that can skip it. And mark a
// step rather than give it an Undo that does nothing, which would record its
// work as gone before it is.
//
// [NewPlan] refuses an empty reason, and the marker on an Observe step, on a
// step that has an Undo, and on an [StepNode.Irreversible] step.
//
// The rules in full:
// https://github.com/ruffel/pipeline/blob/main/docs/reference.md#rollback-rules
func (s StepNode) NoUndo(reason string) StepNode {
	s.noUndo = true
	s.noUndoReason = reason

	return s
}

// Labels sets labels on the step.
func (s StepNode) Labels(l Labels) StepNode {
	s.labels = maps.Clone(l)

	return s
}

// Description sets a human-readable summary of the step.
func (s StepNode) Description(d string) StepNode {
	s.description = d

	return s
}

func (StepNode) element() {}
