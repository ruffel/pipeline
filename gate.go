package pipeline

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"sync"
	"time"
)

// ErrGateDeclined is the error a gate fails with when it times out under
// [TimeoutDecline].
var ErrGateDeclined = errors.New("pipeline: the gate timed out and was declined")

// TimeoutPolicy says what a gate does when it times out.
type TimeoutPolicy string

// The timeout policies.
const (
	// TimeoutContinue releases the gate, as if it were approved.
	TimeoutContinue TimeoutPolicy = "continue"
	// TimeoutDecline fails the gate with [ErrGateDeclined]. A later attempt
	// waits again.
	TimeoutDecline TimeoutPolicy = "decline"
	// TimeoutStop stops the run gracefully, as a [Stopper] does. The gate is
	// not released, and a later attempt waits again.
	TimeoutStop TimeoutPolicy = "stop"
)

// GateOptions configures a [Gate].
type GateOptions struct {
	// Prompt says what is being approved, such as "Upgrade datacenter DC2?".
	Prompt string
	// Approvers can each release the gate; the first to approve wins. A gate
	// needs none: [Journal.Approve] can always release it, from the program
	// running it, and so can [Approve], from any other, on a file journal.
	//
	// An approver that can no longer answer withdraws. If every one has, the
	// gate goes on waiting to be approved, for its Timeout, or for the run to
	// be stopped or cancelled.
	//
	// Once the gate is released, the run waits up to a second for every
	// approver still waiting to stop, before it goes on: see [Approver].
	Approvers []Approver
	// Timeout bounds the wait. Zero means the gate waits until it is
	// approved, or the run is stopped or cancelled.
	Timeout time.Duration
	// OnTimeout says what happens when the wait times out. It is required
	// with a Timeout, and not allowed without one.
	OnTimeout TimeoutPolicy
}

// Approver answers a gate. Wait blocks until the approver approves, and
// returns who approved. It returns an error when it can no longer answer, as
// a reader of a lost terminal would: it withdraws, and the gate goes on
// waiting. A panic in Wait or Name withdraws too.
//
// ctx is done when the gate is released some other way, or the run stops or
// is cancelled. Wait must then return promptly; what it returns is ignored.
// The run waits for it, up to a second, before it goes on, so nothing an
// approver does, such as reading a terminal, overlaps what follows the
// gate, or what the program does once [Run] returns. An approver still in
// Wait after that is left to return on its own, and the run goes on with a
// warning that names it.
//
// The cli package has two: its StdinApprover asks at a terminal, and its
// LineApprover on any reader and writer.
type Approver interface {
	// Name identifies the approver, such as "stdin". It is recorded as what
	// released the gate. Don't use "control" or "timeout", which the journal
	// uses for [Approve] and [Journal.Approve], and for a gate's timeout.
	Name() string
	Wait(ctx context.Context, gate GateInfo) (who string, err error)
}

// GateInfo is what an [Approver] is asked to approve.
type GateInfo struct {
	Path   string
	Prompt string
	// Deadline is when the gate times out, or zero if it does not.
	Deadline time.Time
}

// GateNode is a gate in a plan, built with [Gate]. Its methods return a
// modified copy.
type GateNode struct {
	name        string
	description string
	labels      Labels
	opts        GateOptions
}

// Gate returns a step that waits for approval before the run goes on, from
// one of opts.Approvers, from [Journal.Approve] in the program running it,
// from [Approve] in any other (on a file journal), or from its timeout
// policy. With no Approvers and no Timeout it waits until one of those two
// approves it, or the run is stopped or cancelled.
//
// The journal records the gate waiting, with its deadline, and what released
// it. A gate released in an earlier attempt doesn't wait again. One that a
// stop interrupted, or a crash, waits again on resume, with its timeout
// started afresh: a run never goes on by itself sooner than its timeout
// after it starts waiting.
//
// Once the gate is released, by whatever means, the run goes on only when
// every approver it asked has stopped waiting, or a second has passed: see
// [Approver].
func Gate(name string, opts GateOptions) GateNode {
	opts.Approvers = slices.Clone(opts.Approvers)

	return GateNode{name: name, opts: opts}
}

// Labels sets labels on the gate.
func (g GateNode) Labels(l Labels) GateNode {
	g.labels = maps.Clone(l)

	return g
}

// Description sets a human-readable summary of the gate.
func (g GateNode) Description(d string) GateNode {
	g.description = d

	return g
}

func (GateNode) element() {}

// gateSettings is a validated gate's options.
type gateSettings struct {
	prompt    string
	approvers []Approver
	timeout   time.Duration
	onTimeout TimeoutPolicy
}

// How a gate wait ended.
type gateEnd int

const (
	gateApproved gateEnd = iota
	gateTimedOut
	gateStopped
	gateCancelled
)

// gateRelease is how a gate's wait ended, and by whom if it was approved.
type gateRelease struct {
	end gateEnd
	by  string
	who string
	uid *int
}

// answer is an approver's answer: who approved, or why it withdrew.
type answer struct {
	i    int // Which of the gate's approvers it is.
	name string
	who  string
	err  error
}

// gate waits for a gate to be released, and records how.
func (r *runner) gate(ctx context.Context, n *node) error {
	if r.prior.Element(n.path).Done {
		return r.emit(Event{
			Kind: EventStepFinished, Path: n.path, Outcome: OutcomeSkipped, Reason: ReasonEarlierAttempt,
		})
	}

	start := r.clock.Now()

	if err := r.emit(Event{Kind: EventStepStarted, Path: n.path}); err != nil {
		return err
	}

	open := r.openGate(n.path)
	defer r.closeGate(n.path, open)

	g := n.gate
	info := GateInfo{Path: n.path, Prompt: g.prompt}

	var timeout <-chan time.Time

	if g.timeout > 0 {
		info.Deadline = r.clock.Now().Add(g.timeout).UTC()
		// The wait is timed on the clock's own timer, which for the system
		// clock is monotonic: a change of wall-clock time doesn't release it.
		timeout = r.clock.After(g.timeout)
	}

	if err := r.emit(Event{
		Kind: EventGateWaiting, Path: n.path, Prompt: g.prompt, Deadline: info.Deadline,
	}); err != nil {
		return err
	}

	rel, err := r.await(ctx, n, info, open.approvals, timeout)
	if err != nil {
		return err
	}

	return r.released(ctx, n, open, r.prevailing(ctx, rel), start)
}

// prevailing is how the wait ended once anything else already pending is
// counted. The wait takes whichever of its cases is ready first, at random
// if several are, but a cancel outranks a stop, and either outranks a
// release.
func (r *runner) prevailing(ctx context.Context, rel gateRelease) gateRelease {
	switch {
	case r.cancelled(ctx):
		return gateRelease{end: gateCancelled}
	case rel.end != gateStopped && r.stopping():
		return gateRelease{end: gateStopped}
	default:
		return rel
	}
}

// approverGrace is how long a gate, once released, waits in all for the
// Wait of every approver it asked to return. An approver that takes longer
// is left to finish on its own, and the run goes on with a warning.
//
// It is timed on the system clock, not the run's [Clock]: it bounds how long
// a run can hang on an approver that ignores its context, which is real time
// whatever clock the run is given. A test clock that is never advanced would
// make the bound never end, and the wait would count among its waiters.
const approverGrace = time.Second

// await waits for the first of: an approval, the timeout, a stop or a
// cancel. Approvers that withdraw are recorded, and the wait goes on.
//
// Once the wait has ended, the approvers still waiting are told to stop, and
// await waits up to [approverGrace] in all for their Waits to return, so none
// is still at work, as a cli.LineApprover reading its input would be, once the
// run goes on. One that hasn't returned by then is named in a warning.
func (r *runner) await(
	ctx context.Context, n *node, info GateInfo, approvals <-chan controlRequest, timeout <-chan time.Time,
) (gateRelease, error) {
	actx, stopApprovers := context.WithCancel(ctx)
	defer stopApprovers()

	asked := askAll(actx, n.gate.approvers, info)

	rel, err := r.wait(ctx, n, asked, approvals, timeout)

	stopApprovers()

	// A timeout that stops the run asks for the stop now, not once the
	// approvers have stopped: until it does, a group may start more steps.
	if err == nil && rel.end == gateTimedOut && n.gate.onTimeout == TimeoutStop &&
		r.prevailing(ctx, rel).end == gateTimedOut {
		r.stop.fire(StopRequest{Mode: StopGraceful, By: byTimeout, Who: n.path})
		r.noteStop()
	}

	for _, name := range asked.settle(approverGrace) {
		if err != nil {
			break
		}

		err = r.emit(Event{
			Kind: EventMessage, Path: n.path, Level: LevelWarn,
			Message: fmt.Sprintf("approver %s did not stop within %v", name, approverGrace),
		})
	}

	return rel, err
}

// wait is await's wait for the gate to be released.
func (r *runner) wait(
	ctx context.Context, n *node, asked *asking, approvals <-chan controlRequest, timeout <-chan time.Time,
) (gateRelease, error) {
	for {
		select {
		case req := <-approvals:
			return gateRelease{end: gateApproved, by: byControl, who: req.Who, uid: req.uid}, nil
		case a := <-asked.answers:
			asked.answered(a)

			if a.err == nil {
				return gateRelease{end: gateApproved, by: a.name, who: a.who}, nil
			}

			if err := r.emit(Event{
				Kind: EventMessage, Path: n.path, Level: LevelWarn,
				Message: fmt.Sprintf("approver %s withdrew: %v", a.name, a.err),
			}); err != nil {
				return gateRelease{}, err
			}
		case <-timeout:
			return gateRelease{end: gateTimedOut}, nil
		case <-r.stopDone():
			return gateRelease{end: gateStopped}, nil
		case <-ctx.Done():
			return gateRelease{end: gateCancelled}, nil
		}
	}
}

// asking is a gate's approvers being asked.
type asking struct {
	answers chan answer

	mu      sync.Mutex
	names   []string // Each approver's name, once its Name has returned.
	pending []bool   // Which approvers have yet to answer.
}

// askAll asks each of approvers, each on a goroutine of its own.
func askAll(ctx context.Context, approvers []Approver, info GateInfo) *asking {
	s := &asking{
		answers: make(chan answer, len(approvers)),
		names:   make([]string, len(approvers)),
		pending: make([]bool, len(approvers)),
	}

	for i, a := range approvers {
		s.names[i] = fmt.Sprintf("%T", a)
		s.pending[i] = true

		go s.ask(ctx, i, a, info)
	}

	return s
}

// answered notes that an approver has answered.
func (s *asking) answered(a answer) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.pending[a.i] = false
}

// settle waits up to grace for every approver yet to answer to do so, and
// returns the names of those that haven't. Their goroutines are left
// running: each ends once its Wait returns, as its answer has room on the
// channel, whether or not anything is still reading it.
func (s *asking) settle(grace time.Duration) []string {
	left := 0

	s.mu.Lock()

	for _, p := range s.pending {
		if p {
			left++
		}
	}

	s.mu.Unlock()

	if left == 0 {
		return nil
	}

	timer := time.NewTimer(grace)
	defer timer.Stop()

	for ; left > 0; left-- {
		select {
		case a := <-s.answers:
			s.answered(a)
		case <-timer.C:
			return s.stuck()
		}
	}

	return nil
}

// stuck returns the names of the approvers yet to answer.
func (s *asking) stuck() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	var names []string

	for i, p := range s.pending {
		if p {
			names = append(names, s.names[i])
		}
	}

	return names
}

// ask asks the i'th approver, a, and sends its answer, recovering a panic
// as a withdrawal. An approver whose Name panics is named by its type.
func (s *asking) ask(ctx context.Context, i int, a Approver, info GateInfo) {
	ans := answer{i: i, name: fmt.Sprintf("%T", a)}

	defer func() {
		if v := recover(); v != nil {
			ans.who, ans.err = "", &PanicError{Value: v, Stack: string(debug.Stack())}
		}

		s.answers <- ans
	}()

	ans.name = a.Name()

	s.mu.Lock()
	s.names[i] = ans.name
	s.mu.Unlock()

	ans.who, ans.err = a.Wait(ctx, info)
}

// released records how the gate's wait ended, and returns what its group
// acts on.
func (r *runner) released(ctx context.Context, n *node, open *openGate, rel gateRelease, start time.Time) error {
	finished := Event{Kind: EventStepFinished, Path: n.path, Outcome: OutcomePassed}

	var err error

	switch {
	case rel.end == gateApproved:
		if eerr := r.emit(Event{
			Kind: EventGateReleased, Path: n.path, By: rel.by, Who: rel.who, UID: rel.uid,
		}); eerr != nil {
			return eerr
		}

		open.end(true)
	case rel.end == gateTimedOut && n.gate.onTimeout == TimeoutStop:
		// The gate stays unreleased: the run stops before it, as if asked.
		// await has already asked, so this only makes sure of it.
		r.stop.fire(StopRequest{Mode: StopGraceful, By: byTimeout, Who: n.path})
		r.noteStop()

		fallthrough
	case rel.end == gateStopped:
		// The request is recorded before the gate finishes, as it is before
		// anything else a stop keeps from happening.
		r.noteStop()
		r.halt()

		finished.Outcome, err = OutcomeStopped, ErrStopped
	case rel.end == gateTimedOut:
		if eerr := r.emit(Event{
			Kind: EventGateReleased, Path: n.path, By: byTimeout, Policy: n.gate.onTimeout,
		}); eerr != nil {
			return eerr
		}

		if n.gate.onTimeout == TimeoutDecline {
			finished.Outcome, err = OutcomeFailed, ErrGateDeclined
		}
	default:
		r.markCut()

		finished.Outcome, err = OutcomeFailed, context.Cause(ctx)
	}

	finished.Error, finished.DurationMs = errorInfo(err), r.since(start)

	if eerr := r.emit(finished); eerr != nil {
		return eerr
	}

	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrStopped):
		return ErrStopped
	default:
		return &StepError{Path: n.path, Err: r.redact.err(err)}
	}
}

// openGate is a gate that is waiting.
type openGate struct {
	// approvals is where approvals arrive that no Approver gave.
	approvals chan controlRequest

	// ended is closed once the gate is through waiting, and approved then
	// says whether an approval released it.
	once     sync.Once
	ended    chan struct{}
	approved bool
}

// end says that the gate is through waiting. Only the first call counts.
func (g *openGate) end(approved bool) {
	g.once.Do(func() {
		g.approved = approved
		close(g.ended)
	})
}

// openGate makes the gate at path ready to be approved.
func (r *runner) openGate(path string) *openGate {
	r.gatesMu.Lock()
	defer r.gatesMu.Unlock()

	g := &openGate{approvals: make(chan controlRequest, 1), ended: make(chan struct{})}
	r.gates[path] = g

	return g
}

// closeGate makes the gate at path take no more approvals. Unless one
// released it, whoever is waiting for theirs to learns that it did not.
func (r *runner) closeGate(path string, g *openGate) {
	r.gatesMu.Lock()
	defer r.gatesMu.Unlock()

	delete(r.gates, path)
	g.end(false)
}

// approveGate hands an approval to the gate it is for, and returns the gate,
// or nil if it is not waiting. One that has an approval already takes no
// other.
func (r *runner) approveGate(req controlRequest) *openGate {
	r.gatesMu.Lock()
	defer r.gatesMu.Unlock()

	g := r.gates[req.Gate]
	if g == nil {
		return nil
	}

	select {
	case g.approvals <- req:
	default:
	}

	return g
}
