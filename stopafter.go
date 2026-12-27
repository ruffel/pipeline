package pipeline

import (
	"errors"
	"fmt"
	"strings"
)

// ErrBadStopAfter is matched by the error [Run] returns when
// [WithStopAfter] names nothing it can stop after, and by the error
// [Rollback] returns when it is given the option at all. Either refuses
// before it writes anything, and returns a nil Result.
var ErrBadStopAfter = errors.New("pipeline: the run can't stop after that element")

// WithStopAfter stops the run once the element at path has passed or been
// skipped, as a graceful stop does. It is for running an operation in stages,
// such as a tool's "deploy --stop-after prechecks", and for tests that stop a
// run at each element in turn to prove that it resumes from there. A later
// Run, without the option, carries on.
//
// path names a step or a group, in full ("deploy/eu/web1") or from below
// the plan's root ("eu/web1"). [Run] refuses one that names no element or is
// ambiguous, and the root, a gate or a failure handler, with an error that
// matches [ErrBadStopAfter], before it writes anything. [Rollback] refuses the
// option.
//
// Nothing starts between the element finishing and the stop. The outcome is
// [OutcomeStopped], with an error that matches [ErrStopped], and
// [Result.StoppedAfter] tells this stop from any other. If the element fails,
// or the run never reaches it, the option changes nothing, and if nothing is
// left to do after it, the run passes.
//
// Given more than once, the last one counts. The rules in full:
// https://github.com/ruffel/pipeline/blob/main/docs/reference.md#stopping-after-an-element
func WithStopAfter(path string) Option {
	return func(c *config) {
		c.stopAfter = &path
	}
}

// stopAfterNode returns the element the run stops after, as WithStopAfter
// named it, or nil if it was not given. It refuses a path that names nothing
// the run can stop after, and the option for a rollback.
func stopAfterNode(plan *Plan, path *string, rollback bool) (*node, error) {
	switch {
	case path == nil:
		return nil, nil //nolint:nilnil // No option is no element, and no error.
	case rollback:
		return nil, fmt.Errorf("%w: Rollback does not stop after an element; a Stopper stops it", ErrBadStopAfter)
	}

	byPath := map[string]*node{}

	plan.root.walk(func(n *node) { byPath[n.path] = n })

	full, isFull := byPath[*path]
	below, isBelow := byPath[plan.root.path+"/"+*path]

	var n *node

	switch {
	case isFull && isBelow:
		return nil, fmt.Errorf("%w: %q is both %s and %s: give the full path", ErrBadStopAfter, *path, full.path, below.path)
	case isFull:
		n = full
	case isBelow:
		n = below
	default:
		return nil, fmt.Errorf("%w: the plan has no element at %q, in full or below %s", ErrBadStopAfter, *path, plan.root.path)
	}

	switch {
	case n == plan.root:
		return nil, fmt.Errorf("%w: %s is the plan's root, the whole run", ErrBadStopAfter, n.path)
	case n.kind == KindGate:
		return nil, fmt.Errorf("%w: %s is a gate, whose release is leave to carry on: "+
			"to stop before what it guards, stop after the element before it", ErrBadStopAfter, n.path)
	case n.handles != nil:
		return nil, fmt.Errorf("%w: %s is the failure handler of %s, which runs only when the group has failed",
			ErrBadStopAfter, n.path, n.handles.path)
	}

	return n, nil
}

// stopsAfter reports whether e, just written, is the end of the element
// WithStopAfter named, so that the run stops now: its finished event, or that
// of a group it is in, as passed or skipped. A run that a step is ending
// early as passed, by a skip given now or replayed from an earlier attempt,
// is left to end so.
func (r *runner) stopsAfter(e Event) bool {
	b := r.stopAfter

	switch {
	case b == nil, e.Kind != EventStepFinished && e.Kind != EventGroupFinished:
		return false
	case e.Path != b.path && !strings.HasPrefix(b.path, e.Path+"/"):
		return false
	case e.Outcome != OutcomePassed && e.Outcome != OutcomeSkipped:
		return false
	case e.Reason == ReasonRunSkipped || e.Skip == SkipRun || r.skipRun.Load():
		return false
	case e.Reason == ReasonEarlierAttempt || e.Reason == ReasonSettled:
		n := r.plan.nodes[e.Path]

		return n != nil && !r.skippedRun(n)
	default:
		return true
	}
}

// startRefused reports whether e is the start of a step or group that a
// graceful stop keeps from starting, as the run's own checks do before they
// start anything: one inside a DrainOnStop group carries on, and a failure
// handler is started only when its group's handling has decided so. Called
// with r.mu held, it is the last word, for a start admitted just before the
// stop was made. A Stopper's stop that nothing has acted on yet counts too.
func (r *runner) startRefused(e Event) bool {
	if e.Kind != EventStepStarted && e.Kind != EventGroupStarted {
		return false
	}

	if r.stopper != nil {
		select {
		case <-r.stopper.stopDone():
			r.stop.fire(r.stopperRequest())
		default:
		}
	}

	select {
	case <-r.stop.done:
	default:
		return false
	}

	// Whatever starts now starts after the stop, which is written first.
	r.noteStopLocked()

	n := r.plan.nodes[e.Path]

	return n != nil && n.handles == nil && (n.boundary == nil || n.boundary == n)
}

// StoppedCleanly reports whether a run or a rollback was stopped and nothing
// else went wrong: the outcome is [OutcomeStopped], and nothing that ran
// failed. It does not say who stopped it, which Stop does: a tool that stops
// after an element on request uses [Result.StoppedAfter], which is false for
// a stop made before the run got there. A tool uses StoppedCleanly to tell a
// clean stop from the rest, which all need someone to look:
//
//   - a stop that found a failure: a step in a parallel group, running beside
//     the one the run stopped after, that failed. Its error matches
//     ErrStopped too, joined with a [*StepError].
//   - a cancel, whose outcome is [OutcomeCancelled], though its error
//     matches ErrStopped too.
//   - a failure, a journal that could not be written, or a refusal.
//   - a run that passed.
//
// It is false for a nil Result, which is what [Run] returns when it refuses
// to start an attempt.
func (r *Result) StoppedCleanly() bool {
	return r != nil && r.clean
}

// StoppedAfter reports whether a run stopped where [WithStopAfter] asked,
// and nothing else went wrong: [Result.StoppedCleanly] is true, and the stop
// that ended the run is the one WithStopAfter made, as Stop says. A tool that
// stops after an element on request uses it to tell that stop, which went as
// asked, from every other stop, which left the run short of the element: one
// made by a [Stopper] (Ctrl-C under cli.HandleSignals), by another process with
// [RequestStop], or by a gate's [TimeoutStop].
//
// A graceful stop asked for before the run reached the element is the stop
// that ended it, and StoppedAfter is false. One asked for after it is not,
// and changes nothing. A cancel outranks any stop: a run asked to cancel
// while it stopped, as steps already running finished, is not stopped as
// asked, even if the cancel came too late to keep anything from happening.
func (r *Result) StoppedAfter() bool {
	return r.StoppedCleanly() && r.Stop != nil && r.Stop.By == byStopAfter
}
