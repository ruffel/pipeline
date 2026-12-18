package pipeline

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ruffel/pipeline/internal/clockhook"
)

// step runs a step's tries: Check, then Run if the work isn't done. A fresh
// step, a failure handler, runs whatever an earlier attempt did with it.
func (r *runner) step(ctx context.Context, n *node, fresh bool) error {
	prior := r.prior.Element(n.path)
	if fresh {
		prior = ElementState{Status: StatusNotReached}
	}

	// An Effect step an earlier attempt finished is trusted when it has no
	// Check to verify it with, or the run was told to trust the journal.
	// Ensure and Observe steps are never trusted.
	if n.kind == KindEffect && prior.Done && (r.trust || !n.hasCheck) {
		if err := r.emit(Event{
			Kind: EventStepFinished, Path: n.path, Outcome: OutcomeSkipped, Reason: ReasonEarlierAttempt,
		}); err != nil {
			return err
		}

		return r.applySkip(prior.Skip)
	}

	start := r.clock.Now()

	if err := r.emit(Event{Kind: EventStepStarted, Path: n.path}); err != nil {
		return err
	}

	sc := &StepContext{r: r, n: n}

	// An earlier attempt called Run and never finished the step: if Check
	// now finds the work done, that Run did it.
	interrupted := prior.RunCalled && !prior.Done

	outcome, reason, skip, err := r.tries(ctx, n, sc, interrupted)

	// A step verified as still done keeps the skip its Run gave.
	if outcome == OutcomeSkipped {
		skip = prior.Skip
	}

	if skip == SkipRun {
		// Set at once, so parallel siblings start nothing new.
		r.skipRun.Store(true)
	}

	// Close before step.finished: writes still in flight land first, and any
	// later ones are refused, so nothing follows the step's last event.
	sc.close()

	if err != nil && ctx.Err() != nil {
		r.markCut()
	}

	if ferr := r.emit(Event{
		Kind: EventStepFinished, Path: n.path, Outcome: outcome, Reason: reason, Skip: skip,
		Error: errorInfo(err), DurationMs: r.since(start),
	}); ferr != nil {
		return ferr
	}

	if err != nil {
		return &StepError{Path: n.path, Err: r.redact.err(err)}
	}

	return r.applySkip(skip)
}

// refuseSkip fails a step for a skip that it recorded before a later build
// made its group a DrainOnStop group, as a skip returned in one fails. The
// failure clears the skip, so the next attempt runs the step.
func (r *runner) refuseSkip(n *node, skip Skip) error {
	err := fmt.Errorf("pipeline: an earlier attempt's Run returned %s, and nothing may end %s, "+
		"a DrainOnStop group, early", skip, n.boundary.path)

	if ferr := r.emit(Event{
		Kind: EventStepFinished, Path: n.path, Outcome: OutcomeFailed, Error: errorInfo(err),
	}); ferr != nil {
		return ferr
	}

	return &StepError{Path: n.path, Err: err}
}

// skippedRun reports whether a step at or beneath n returned ErrSkipRun
// when its Run last finished.
func (r *runner) skippedRun(n *node) bool {
	if r.prior.Element(n.path).Skip == SkipRun {
		return true
	}

	return slices.ContainsFunc(n.children, r.skippedRun)
}

// applySkip turns a step's skip, from this attempt or replayed from an
// earlier one, into the error its group acts on.
func (r *runner) applySkip(skip Skip) error {
	switch skip {
	case SkipGroup:
		return ErrSkipGroup
	case SkipRun:
		r.skipRun.Store(true)

		return ErrSkipRun
	default:
		return nil
	}
}

// tries runs the step until it passes, is found done, signals, fails with a
// [Permanent] error, or runs out of tries. A signal from Run passes the step.
func (r *runner) tries(
	ctx context.Context, n *node, sc *StepContext, interrupted bool,
) (Outcome, Reason, Skip, error) {
	ranOnce := false

	for try := 1; ; try++ {
		done, err := r.try(ctx, n, sc, try, &ranOnce)

		if skip := skipOf(err); skip != "" {
			return OutcomePassed, "", skip, nil
		}

		switch {
		case err == nil && done && (ranOnce || interrupted):
			return OutcomePassed, ReasonRecovered, "", nil
		case err == nil && done:
			return OutcomeSkipped, ReasonDone, "", nil
		case err == nil:
			return OutcomePassed, "", "", nil
		case isPermanent(err) || r.lastTry(ctx, n, try):
			return OutcomeFailed, "", "", err
		}

		if eerr := r.emit(Event{Kind: EventStepRetry, Path: n.path, Try: try, Error: errorInfo(err)}); eerr != nil {
			return OutcomeFailed, "", "", eerr
		}

		if werr := r.backoff(ctx, n, err); werr != nil {
			return OutcomeFailed, "", "", werr
		}
	}
}

// lastTry reports whether a step whose try has just failed is not tried
// again: it is out of tries, or the run is ending.
//
// A DrainOnStop group is finished under a stop, not worked at. So a step in
// one is not tried again once a stop is pending, and it is the failure that
// ends the group, with tries left or without: the stop is not what kept
// anything from happening, and the run has failed. The same goes for a
// failure handler that a stop is waiting for, because such a group failed.
func (r *runner) lastTry(ctx context.Context, n *node, try int) bool {
	if try >= n.tries || ctx.Err() != nil || r.fatalErr() != nil {
		return true
	}

	return r.awaited(n) && r.stopping()
}

// awaited reports whether a stop waits for n: it is a step in a DrainOnStop
// group, or the failure handler of a group around one that has failed.
func (r *runner) awaited(n *node) bool {
	return n.boundary != nil || (n.handles != nil && r.failedDraining(n.handles))
}

// failedDraining reports whether a DrainOnStop group beneath n has failed in
// this attempt.
func (r *runner) failedDraining(n *node) bool {
	r.drainMu.Lock()
	defer r.drainMu.Unlock()

	for path := range r.drainFailed {
		if strings.HasPrefix(path, n.path+"/") {
			return true
		}
	}

	return false
}

// setPath adds path to set, making the set if it has none yet.
func setPath(set map[string]bool, path string) map[string]bool {
	if set == nil {
		set = map[string]bool{}
	}

	set[path] = true

	return set
}

// backoff waits before the step's next try. If a cancel or stop cuts the
// wait short, it returns what the step fails with: under a stop, its last
// error.
func (r *runner) backoff(ctx context.Context, n *node, err error) error {
	select {
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	case <-r.stopDone():
		if r.cancelled(ctx) {
			return errors.Join(err, ctx.Err())
		}

		r.noteStop()
		r.untried(n)

		return err
	case <-r.clock.After(n.backoff):
		// The stop may have come at the same moment, and select picks either
		// of two ready cases: never start another try after one.
		if r.stopping() {
			r.untried(n)

			return err
		}

		return nil
	}
}

// untried records that a stop kept n from being tried again, unless the
// stop waits for n. Then the step has failed as it would have with the stop
// already pending, when it is not tried again either: whether the stop came
// before the try failed or during the wait after it, the failure is what
// the run ends with, and the run has failed.
func (r *runner) untried(n *node) {
	if !r.awaited(n) {
		r.halt()
	}
}

// try runs one Check and, if the work isn't done, Run, within the step's
// timeout. It reports whether Check found the work done.
func (r *runner) try(ctx context.Context, n *node, sc *StepContext, try int, ranOnce *bool) (bool, error) {
	tctx, cancel := r.withTimeout(ctx, n.timeout)
	defer cancel()

	// Sleep reads it, so a context the step derives from tctx can't hide
	// the timeout from it: see StepContext.Sleep.
	sc.setTry(tctx, try)
	defer sc.clearTry()

	done, err := r.checkAndRun(tctx, n, sc, try, ranOnce)
	if late := returnedLate(ctx, tctx, n.timeout, err); late != nil {
		return false, late
	}

	// Ending the group early as passed is the one thing a DrainOnStop group
	// is there to rule out. A skip returned late has been dealt with above:
	// that try timed out or was cancelled.
	if n.boundary != nil && skipOf(err) != "" {
		return false, fmt.Errorf("pipeline: Run returned %q, and nothing may end %s, a DrainOnStop group, early",
			err.Error(), n.boundary.path)
	}

	return done, err
}

// withTimeout bounds ctx by a step's timeout, if it has one, timed on the
// run's clock. Cancel releases the timer.
//
// The system clock times it with [context.WithTimeout], so the step sees its
// deadline. Another clock, such as a test's fake, has its own idea of time,
// so the context it gives has no deadline of its own, and ends once the
// clock reads the timeout's end. Either way, a step that outlives its timeout finds its
// context's Err is [context.DeadlineExceeded].
func (r *runner) withTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return ctx, func() {}
	}

	if _, ok := r.clock.(systemClock); ok {
		return context.WithTimeout(ctx, timeout)
	}

	return clockTimeout(ctx, r.clock, timeout)
}

// clockCtx is a context that ends when its parent does, when its clock
// reads its deadline or later, or when it is cancelled, whichever comes
// first. Its Err is then its parent's error, [context.DeadlineExceeded] or
// [context.Canceled], and [context.Cause] gives its parent's cause,
// [context.DeadlineExceeded] or [context.Canceled], as for a context made
// by [context.WithTimeout].
//
// Its Err and Done read the clock, so a step that moves the clock past its
// timeout finds its context has ended at once, and so does the run when
// the step returns: a timeout is never missed because the goroutine
// waiting on the clock has yet to run.
//
// It wraps a context made by [context.WithCancelCause] from its parent,
// which gives its Value, its Deadline (its parent's) and its cause, and
// which it cancels with [context.DeadlineExceeded] when its time is up. Its
// Done is a channel of its own, closed once its Err is set, so a context
// derived from it learns that it ended through its Done channel and its
// Err, as the context package does for any context it did not make, and
// sees [context.DeadlineExceeded] rather than the inner context's
// [context.Canceled].
type clockCtx struct {
	context.Context //nolint:containedctx // The inner context, for Value, Deadline and the cause.

	cancel   context.CancelCauseFunc
	clock    Clock
	deadline time.Time
	done     chan struct{}

	mu  sync.Mutex
	err error
}

// clockTimeout returns a clockCtx that ends once clock has moved on by
// timeout, and a cancel that ends it, if it has not ended, and releases the
// clock's wait.
func clockTimeout(parent context.Context, clock Clock, timeout time.Duration) (context.Context, context.CancelFunc) {
	inner, cancel := context.WithCancelCause(parent)
	c := &clockCtx{
		Context:  inner,
		cancel:   cancel,
		clock:    clock,
		deadline: clock.Now().Add(timeout),
		done:     make(chan struct{}),
	}
	due := clock.After(timeout)

	go func() {
		select {
		case <-inner.Done():
			c.end(nil)
		case <-due:
			c.end(context.DeadlineExceeded)
		case <-c.done:
		}
	}()

	return c, func() {
		c.end(context.Canceled)
		cancel(context.Canceled)

		if release := clockhook.Release; release != nil {
			release(clock, due)
		}
	}
}

func (c *clockCtx) Done() <-chan struct{} {
	c.poll()

	return c.done
}

func (c *clockCtx) Err() error {
	c.poll()

	c.mu.Lock()
	defer c.mu.Unlock()

	return c.err
}

// poll ends c if its parent has ended or its clock reads its deadline, so
// that neither waits on the goroutine to be noticed.
func (c *clockCtx) poll() {
	c.mu.Lock()
	ended := c.err != nil
	c.mu.Unlock()

	switch {
	case ended:
	case c.Context.Err() != nil:
		c.end(nil)
	case !c.clock.Now().Before(c.deadline):
		c.end(context.DeadlineExceeded)
	}
}

// end ends c, unless it has ended already: with its parent's error if its
// parent has ended, and otherwise with err, cancelling the inner context
// with err as its cause. A nil err only takes its parent's.
func (c *clockCtx) end(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.err != nil {
		return
	}

	if perr := c.Context.Err(); perr != nil {
		err = perr
	} else if err == nil {
		return
	} else {
		c.cancel(err)
	}

	c.err = err
	close(c.done)
}

// returnedLate is what a try, or an Undo, fails with when it claimed to
// succeed after it was told to stop: it returned nil, or a skip, once ctx,
// the context of the run or of its group, was cancelled, or once tctx, its
// own, had passed its timeout. A step that watches its context returns the
// context's error instead, and fails with that; one that fails with an
// error of its own keeps it.
//
// The errors match what a step that stopped in time returns:
// [context.Canceled] after a cancel, [context.DeadlineExceeded] after a
// timeout.
func returnedLate(ctx, tctx context.Context, timeout time.Duration, err error) error {
	if err != nil && skipOf(err) == "" {
		return nil
	}

	if cerr := ctx.Err(); cerr != nil {
		// A cancel given a cause of its own keeps it within reach.
		if cause := context.Cause(ctx); !errors.Is(cause, cerr) {
			return fmt.Errorf("pipeline: returned after it was cancelled: %w: %w", cerr, cause)
		}

		return fmt.Errorf("pipeline: returned after it was cancelled: %w", cerr)
	}

	if errors.Is(tctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("pipeline: returned after its %s timeout had passed: %w", timeout, context.DeadlineExceeded)
	}

	return nil
}

// checkAndRun runs one Check and, if the work isn't done, Run. It sets
// ranOnce once it has called Run.
func (r *runner) checkAndRun(ctx context.Context, n *node, sc *StepContext, try int, ranOnce *bool) (bool, error) {
	if checker, ok := n.step.(Checker); ok {
		var done bool

		err := safely(func() error {
			var err error

			done, err = checker.Check(ctx, sc)

			return err
		})

		if skipOf(err) != "" {
			// Only Run may end its group or the run; from Check it is a bug.
			return false, fmt.Errorf("pipeline: Check returned %q; only Run may skip", err.Error())
		}

		if err != nil || done {
			return done, err
		}
	}

	// Check may have used up the try's time, or the run may have been
	// cancelled while it ran: never start Run then.
	if err := ctx.Err(); err != nil {
		return false, err
	}

	// Every try that calls Run says so, durably, with its number: replay
	// takes it that the step says afresh what is wrong, so what the tries
	// before recorded no longer stands.
	if err := r.emit(Event{Kind: EventStepRunning, Path: n.path, Try: try}); err != nil {
		return false, err
	}

	*ranOnce = true

	return false, safely(func() error { return n.step.Run(ctx, sc) })
}

// safely calls fn, turning a panic into a [PanicError].
func safely(fn func() error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = &PanicError{Value: v, Stack: string(debug.Stack())}
		}
	}()

	return fn()
}
