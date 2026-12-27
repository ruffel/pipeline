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

// WithStopAfter stops the run once the element at path has finished as
// passed or skipped, as a graceful stop does. It is for staged execution, a
// tool's "upgrade --stop-after prechecks" that leaves the operator to look at
// what was done before a later Run carries on, and for tests that stop a run
// at each element in turn to prove that it resumes from there.
//
// path names a step or a group, in full ("upgrade/dc1/node1") or from below
// the plan's root ("dc1/node1"). [Run] refuses a path that names no element,
// or names one in full and another from below the root, and one that names
// the root, a gate, or a group's failure handler. A gate's release is leave
// to carry on, so stopping straight after it asks for two things at once:
// to stop before what a gate guards, name the element before the gate. Run
// refuses before it writes anything, with an error that matches
// [ErrBadStopAfter], and a nil Result. [Rollback] refuses the option in the
// same way: it undoes everything it reaches, and a [Stopper] stops it.
//
// The run makes the stop itself, as the element finishes and before its
// group goes on: nothing starts in between, and nothing hangs on an
// observer seeing the element finish in time and asking a Stopper. The
// element's finished event is followed by an [EventStopRequested] whose By
// is "stop-after" and whose Who is the element's full path, so [State] and
// [DescribeState] say why the attempt stopped. From there it is a graceful
// stop like any other: nothing new starts, a sibling in a parallel group
// included; siblings already running finish; a [GroupNode.DrainOnStop]
// group that has started runs to its end first; and the run's outcome is
// [OutcomeStopped], with an error that matches [ErrStopped].
// [StoppedCleanly] tells such a stop from one that also found a failure, and
// [StoppedAfter] from one that something else made before the run reached
// the element: a [Stopper], [RequestStop], or a gate's [TimeoutStop]. A
// later Run, without the option, carries on from where it stopped.
//
// What counts as finishing:
//
//   - A step or group that passes, including a step whose Run returned
//     [ErrSkipGroup].
//   - One skipped because an earlier attempt finished it: an Effect step
//     skipped as done, or a group skipped as settled. A group settled with
//     the element inside it counts too. So a Run given the same path again
//     stops at the same place, and does nothing past it.
//   - One skipped because a step before it ended its group early.
//
// Anything else leaves the run as it would have been. If the element fails,
// the run fails as it would have without the option. If the run never
// reaches it, as after a failure, the option does nothing; nor does it if a
// step's [ErrSkipRun], the element's own included, ends the run early as
// passed. And if nothing is left to do after the element, the run passes.
//
// Given more than once, the last one counts.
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
// else went wrong: res and err are what [Run] or [Rollback] returned, the
// outcome is [OutcomeStopped], and err is [ErrStopped] alone. It does not
// say who stopped it, which the Result's Stop does: a tool that stops after
// an element on request uses [StoppedAfter], which is false for a stop made
// before the run got there. A tool uses StoppedCleanly to tell a clean stop
// from the rest, which all need someone to look:
//
//   - a stop that found a failure: a step in a parallel group, running beside
//     the one the run stopped after, that failed. Its error matches
//     ErrStopped too, joined with a [*StepError].
//   - a cancel, whose outcome is [OutcomeCancelled], though its error
//     matches ErrStopped too.
//   - a failure, a journal that could not be written, or a refusal.
//   - a run that passed, which err == nil already says.
//
// Pass err as it was returned: wrapping it hides that it was ErrStopped
// alone. A [WithRedactor] wrapper on it is looked through.
func StoppedCleanly(res *Result, err error) bool {
	if res == nil || res.Outcome != OutcomeStopped {
		return false
	}

	if red, ok := err.(*redactedError); ok { //nolint:errorlint // Only the wrapper Run itself puts on.
		err = red.err
	}

	return err != nil && onlyStopped(err)
}

// StoppedAfter reports whether a run stopped where [WithStopAfter] asked,
// and nothing else went wrong: [StoppedCleanly] is true, and the stop that
// ended the run is the one WithStopAfter made, as the Result's Stop says.
// A tool that stops after an element on request uses it to tell that stop,
// which went as asked, from every other stop, which left the run short of
// the element: one made by a [Stopper] (Ctrl-C under [HandleSignals]), by
// another process with [RequestStop], or by a gate's [TimeoutStop].
//
// A graceful stop asked for before the run reached the element is the stop
// that ended it, and StoppedAfter is false. One asked for after it is not,
// and changes nothing. A cancel outranks any stop: a run asked to cancel
// while it stopped, as steps already running finished, is not stopped as
// asked, even if the cancel came too late to keep anything from happening.
// Pass err as it was returned, as for StoppedCleanly.
func StoppedAfter(res *Result, err error) bool {
	return StoppedCleanly(res, err) && res.Stop != nil && res.Stop.By == byStopAfter
}
