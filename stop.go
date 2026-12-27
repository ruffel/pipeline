package pipeline

import (
	"context"
	"fmt"
	"sync"
)

// StopMode says how a run was asked to stop.
type StopMode string

// The stop modes.
const (
	// StopGraceful lets running steps finish and starts nothing new.
	StopGraceful StopMode = "graceful"
	// StopCancel cancels running steps, as cancelling the run's context
	// does.
	StopCancel StopMode = "cancel"
)

// Stopper asks a run to stop gracefully: no new step starts, steps already
// running finish and are recorded, and the run finishes with outcome
// [OutcomeStopped]. Give it to [Run] with [WithStopper].
//
// A step waiting between tries is not tried again: it is recorded as failed
// with its last error. Parallel steps still queued are not started. A stop
// that comes after the work has ended changes nothing.
//
// A [GroupNode.DrainOnStop] group that has started is the exception: the
// rest of it still starts, and the stop takes effect when the group ends.
// If it ends in failure, the failure handlers of the groups around it run
// first.
//
// It can also cancel the run, as [RequestStop] with [StopCancel] does from
// another process.
//
// A stopped run is unfinished, and a later Run resumes it. A Stopper stays
// stopped: use a new one for each run. The zero Stopper is ready to use. It
// is safe for concurrent use.
type Stopper struct {
	// made makes done and cancelled on first use, so the zero Stopper works.
	made sync.Once

	once sync.Once
	done chan struct{}

	cancelOnce sync.Once
	cancelled  chan struct{}

	mu        sync.Mutex
	who       string
	cancelWho string
}

// NewStopper returns a Stopper that has not been stopped.
func NewStopper() *Stopper {
	return &Stopper{}
}

// Stop asks the run to stop. who says who or what asked, such as an
// operator's name or "SIGTERM"; it is recorded in the journal. Only the
// first call counts.
func (s *Stopper) Stop(who string) {
	s.ready()
	s.once.Do(func() {
		s.mu.Lock()
		s.who = who
		s.mu.Unlock()

		close(s.done)
	})
}

// Cancel asks the run to cancel: running steps' contexts are cancelled, as
// cancelling the run's context does, and the run finishes with outcome
// [OutcomeCancelled]. Unlike cancelling the context, who asked is recorded
// in the journal. A cancel outranks a graceful stop, whether or not Stop was
// called first. Only the first call counts.
func (s *Stopper) Cancel(who string) {
	s.ready()
	s.cancelOnce.Do(func() {
		s.mu.Lock()
		s.cancelWho = who
		s.mu.Unlock()

		close(s.cancelled)
	})
}

// ready makes the Stopper's channels, once.
func (s *Stopper) ready() {
	s.made.Do(func() {
		s.done = make(chan struct{})
		s.cancelled = make(chan struct{})
	})
}

// stopDone returns a channel closed when Stop is first called.
func (s *Stopper) stopDone() <-chan struct{} {
	s.ready()

	return s.done
}

// cancelDone returns a channel closed when Cancel is first called.
func (s *Stopper) cancelDone() <-chan struct{} {
	s.ready()

	return s.cancelled
}

func (s *Stopper) requester() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.who
}

func (s *Stopper) cancelRequester() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.cancelWho
}

// WithStopper lets s stop the run gracefully. See [Stopper].
func WithStopper(s *Stopper) Option {
	return func(c *config) {
		c.stopper = s
	}
}

// StopRequest is a stop asked of a run.
type StopRequest struct {
	Mode StopMode
	// By is how the request was made: "stopper" for a [Stopper], "control"
	// for [RequestStop] and [Journal.RequestStop], "timeout" for a gate's [TimeoutStop], "stop-after"
	// for [WithStopAfter].
	By string
	// Who is who or what asked, as they said: for a gate's timeout, its
	// path, and for WithStopAfter, the full path of the element the run
	// stopped after.
	Who string
	// UID is the user that owned a [RequestStop] request's file. It is nil
	// for a request made in the run's own process.
	UID *int
}

// How a stop was requested, or a gate released, other than by an approver:
// what [StopRequest].By and an [Event]'s By say.
const (
	byStopper   = "stopper"
	byControl   = "control"
	byTimeout   = "timeout"
	byStopAfter = "stop-after"
)

// stopSignal is a run's graceful stop, or its cancel: the first request wins,
// and is readable once done is closed.
type stopSignal struct {
	once sync.Once
	done chan struct{}
	req  StopRequest
	// written is closed once the journal has a stop of the signal's mode.
	written chan struct{}
}

func newStopSignal() *stopSignal {
	return &stopSignal{done: make(chan struct{}), written: make(chan struct{})}
}

// fire asks for the stop. Only the first request counts.
func (s *stopSignal) fire(req StopRequest) {
	s.once.Do(func() {
		s.req = req
		close(s.done)
	})
}

// stopping reports whether the run has been asked to stop, and records the
// request the first time it is seen.
func (r *runner) stopping() bool {
	if r.stopper != nil {
		select {
		case <-r.stopper.stopDone():
			r.stop.fire(r.stopperRequest())
		default:
		}
	}

	select {
	case <-r.stop.done:
		r.noteStop()

		return true
	default:
		return false
	}
}

// cancelled reports whether ctx is done. It first acts on a cancel, from a
// Stopper or [Journal.RequestStop], that the watcher hasn't acted on yet, so a cancel asked at the same time
// as a stop always outranks it: check this before [runner.stopping].
func (r *runner) cancelled(ctx context.Context) bool {
	if closed(r.cancelAsked.done) {
		r.cancelRequested(r.cancelAsked.req)
	}

	if r.stopper != nil {
		select {
		case <-r.stopper.cancelDone():
			r.cancelRequested(r.stopperCancel())
		default:
		}
	}

	return ctx.Err() != nil
}

// stopDone is closed when the run is asked to stop gracefully. A Stopper's
// request reaches it through watchStop.
func (r *runner) stopDone() <-chan struct{} {
	return r.stop.done
}

func (r *runner) stopperRequest() StopRequest {
	return StopRequest{Mode: StopGraceful, By: byStopper, Who: r.stopper.requester()}
}

func (r *runner) stopperCancel() StopRequest {
	return StopRequest{Mode: StopCancel, By: byStopper, Who: r.stopper.cancelRequester()}
}

// noteStop records the graceful stop request, once. Call it only once the
// stop has been asked for. A journal failure here is seen by the run's next
// write.
func (r *runner) noteStop() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.noteStopLocked()
}

// noteStopLocked is noteStop, with r.mu held.
func (r *runner) noteStopLocked() {
	if r.stopNoted {
		return
	}

	r.stopNoted = true

	if err := r.emitLocked(stopEvent(r.plan.root.path, r.stop.req)); err == nil {
		close(r.stop.written)
	}
}

// noteRequested keeps the stop request e records, as [State] reads it: a
// cancel outranks a graceful stop, whichever came first. Call it with r.mu
// held.
func (r *runner) noteRequested(e Event) {
	if r.requested == nil || r.requested.Mode != StopCancel {
		r.requested = &StopRequest{Mode: e.Mode, By: e.By, Who: e.Who, UID: e.UID}
	}
}

// cancelRequested records a request to cancel the run, once, and cancels it.
func (r *runner) cancelRequested(req StopRequest) {
	r.cancelNoted.Do(func() {
		if err := r.emit(stopEvent(r.plan.root.path, req)); err == nil {
			close(r.cancelAsked.written)
		}

		cause := "pipeline: cancel requested"
		if req.Who != "" {
			cause += " by " + req.Who
		}

		r.cancel(fmt.Errorf("%s: %w", cause, context.Canceled))
	})
}

func stopEvent(path string, req StopRequest) Event {
	return Event{Kind: EventStopRequested, Path: path, Mode: req.Mode, By: req.By, Who: req.Who, UID: req.UID}
}

// watchStop records a stop request as soon as it is made, so viewers learn
// of it while steps are still running, and acts on a cancel asked for in this
// process, until done is closed.
func (r *runner) watchStop(done <-chan struct{}) {
	var stopper, cancelled <-chan struct{}
	if r.stopper != nil {
		stopper, cancelled = r.stopper.stopDone(), r.stopper.cancelDone()
	}

	stopped, asked := r.stop.done, r.cancelAsked.done

	for stopper != nil || stopped != nil || cancelled != nil || asked != nil {
		select {
		case <-stopper:
			r.stop.fire(r.stopperRequest())

			stopper = nil
		case <-stopped:
			r.noteStop()

			stopped = nil
		case <-cancelled:
			r.cancelRequested(r.stopperCancel())

			cancelled = nil
		case <-asked:
			r.cancelRequested(r.cancelAsked.req)

			asked = nil
		case <-done:
			return
		}
	}
}

// noteDrain says, once for each DrainOnStop group, that the group is
// carrying on past a stop, so that whoever is following the run knows why
// steps still start after the request. It is a message, and best-effort:
// [Next.Draining] is what a status command reads.
func (r *runner) noteDrain(boundary *node) {
	r.drainMu.Lock()
	said := r.draining[boundary.path]
	r.draining = setPath(r.draining, boundary.path)
	r.drainMu.Unlock()

	if said {
		return
	}

	_ = r.emit(Event{
		Kind: EventMessage, Path: boundary.path, Level: LevelInfo,
		Message: "a stop was requested: this group finishes first",
	})
}

// halt records that a stop kept something from happening: a step from
// starting, or a step from being tried again.
func (r *runner) halt() {
	r.halted.Store(true)
}

// onlyStopped reports whether err is nothing but [ErrStopped]: the stop kept
// something from starting, and nothing failed.
func onlyStopped(err error) bool {
	if err == ErrStopped { //nolint:errorlint // The sentinel itself: anything wrapping it carries more.
		return true
	}

	joined, ok := err.(interface{ Unwrap() []error })
	if !ok || len(joined.Unwrap()) == 0 {
		return false
	}

	for _, e := range joined.Unwrap() {
		if !onlyStopped(e) {
			return false
		}
	}

	return true
}
