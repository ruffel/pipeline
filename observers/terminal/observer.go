// Package terminal renders a [pipeline] run in a terminal: a box when the
// run starts and finishes, and between them the plan as a tree, one line per
// event that matters to an operator. It writes lines and never rewrites the
// screen, so its output reads the same in a log, a pipe or a viewer that
// attached late with [pipeline.Follow].
//
//	╭──────────────────────────────────────╮
//	│           Pipeline: deploy           │
//	│      prechecks ➔ hosts ➔ finalise    │
//	╰──────────────────────────────────────╯
//	▶ prechecks — Read-only checks
//	│ ✓ health (1.8s)
//	│ ✓ disks · 3 passed (900ms)
//	✓ prechecks (2.7s)
//	▶ hosts
//	│ ▶ web1
//	│ ▶ web2
//	│ │ [web1/packages] │ Unpacking app-core (2.4) ...
//	│ │ [web2/packages] │ Unpacking app-core (2.4) ...
//	│ ✓ web1/packages (40s)
//	│ ✓ web1 (41s)
//	│ ✗ web2/packages — exit status 1 (38s)
//	│ ✗ web2 (38s)
//	✗ hosts (41s)
//
// Lines from below a parallel group interleave, so they all sit one level below
// it and name their element by its path below the group. Item results are rows
// under their step, and the step's line counts them. A step that names its
// targets before their results, with [pipeline.StepContext.NewItems], gets
// one line that says how many are pending, and each result's row then says
// how many of them are back; the step's line counts those that never got a
// result:
//
//	· deploy
//	│ ◌ 12 targets pending
//	│ ✓ web3 · 1 of 12 back
//	│ ✓ web1 · 2 of 12 back
//	…
//	│ ✓ web12 · 11 of 12 back
//	✗ deploy — pipeline: no result for web7 · 11 passed, 1 pending
//
// An attempt that resumes one that did not pass says so under its opening
// box, and what that one was in the middle of if it was interrupted:
//
//	↻ resuming after attempt 1, interrupted during hosts/web2/packages
//
// The closing box lists what failed, what a cancel cut short, and the warnings
// steps recorded, with [pipeline.StepContext.RecordWarning] or as items with
// status [pipeline.ItemWarned], so they aren't lost far above it. An item
// counts by its latest result. Warnings don't change the run's outcome:
//
//	╭──────────────────────────────────────╮
//	│ Pipeline passed                      │
//	│                                      │
//	│ 2 warnings:                          │
//	│   ! backup — snapshot is 40% larger  │
//	│   ! packages: web3 — held back       │
//	│                                      │
//	│ Total time: 1m12s                    │
//	╰──────────────────────────────────────╯
//
// An observer sees only the attempt it renders, so these are the warnings
// recorded in that attempt. [pipeline.State.Warnings] lists every warning
// that still stands, from earlier attempts as well. A run that
// [pipeline.WithStopAfter] stopped says after what, in place of the stop's
// error.
//
// An error shows its code, if it has one, in brackets after its message, and
// "(permanent)" if it was wrapped with [pipeline.Permanent], so its step
// wasn't tried again. Its details are left to tools that read them. A skip on
// a SkipWhen condition gives the condition's reason, and a rollback gives the
// reason a step marked NoUndo has nothing to undo:
//
//	⊘ health — condition: the deploy has started
//	✗ connect — ssh: handshake failed [SSH_AUTH_FAILED] (permanent)
//	⊘ edit not undone — no undo: archive's Undo restores /etc/app
//
// A viewer that replays a journal, or follows it from one attempt to the
// next, sees an attempt that never finished, because its runner crashed or
// was killed, closed as the next one starts: ↯ marks each step it was in the
// middle of, as [pipeline.AttemptState.InFlight] lists them, and a box headed
// "Pipeline interrupted" lists them again.
//
// If the latest attempt never finished, no next one comes to close it:
// [pipeline.Follow] returns [pipeline.ErrRunnerGone], unless KeepFollowing
// has it wait for one. [Observer.Interrupted] then closes it as the next
// would have:
//
//	view := terminal.New(os.Stdout)
//
//	_, err := pipeline.Follow(ctx, journal, pipeline.FollowOptions{}, view)
//	if errors.Is(err, pipeline.ErrRunnerGone) {
//		view.Interrupted()
//	}
//
// A viewer that replays a journal ending on such an attempt does the same.
//
// The observer writes as it is called. Wrap it in [pipeline.AsyncObserver] so
// a slow or lost terminal cannot hold up a run, unless gates are answered at
// the same terminal with a StdinApprover of the cli package: called directly, the
// observer shows a gate's prompt before the approver asks.
package terminal

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
	"github.com/ruffel/pipeline"
)

// Observer renders a run in a terminal. See the package
// documentation for what it shows.
type Observer struct {
	mu sync.Mutex
	w  io.Writer
	p  Palette
	r  *lipgloss.Renderer

	// background settles, once, whether the terminal's background is dark,
	// which adaptive colors depend on. askBackground asks the terminal.
	background    sync.Once
	askBackground func(*lipgloss.Renderer) bool

	// The run being rendered, reset by each run.started.
	layout   layout
	rollback bool
	// attempting is whether an attempt has started and not finished. One
	// still unfinished when the next starts was interrupted.
	attempting bool
	steps      map[string]*stepState
	// inFlight is the steps and gates the attempt started and hasn't
	// finished, or in a rollback the steps whose Undo it started, in the
	// order it started them, as [pipeline.AttemptState.InFlight] has them.
	inFlight []string
	// stopAfter is the path of the element the attempt stopped after, as
	// [pipeline.WithStopAfter] asked, if it did.
	stopAfter string
	failures  []string
	// cancelled is the steps a cancel cut short, which didn't fail on
	// their own.
	cancelled []string
	// warnings is the warnings recorded in this attempt, in the order they
	// were recorded.
	warnings warningList
}

// warningList is the warnings recorded in an attempt, in the order they
// were recorded.
type warningList struct {
	// list holds the warnings in the order they were recorded. An item's
	// warning its next result replaced stays in it, marked gone, until
	// enough are gone to compact it.
	list []warning
	// items finds an item's warning in list by its step's path and the
	// item, so an item's result needs no search.
	items map[itemKey]int
	// gone counts the warnings in list that are marked gone.
	gone int
}

// warning is a warning a step recorded, or an item whose latest result is
// [pipeline.ItemWarned].
type warning struct {
	path, item, message string
	// try is the try that recorded a step's own warning, if the event says.
	try  int
	gone bool
}

type itemKey struct{ path, item string }

// stepState is what the observer keeps about a step, or a group, while it
// runs.
type stepState struct {
	// opened records that a line naming the element has been written, so
	// lines under it can follow.
	opened bool
	// items holds the latest status for each target the step reported on,
	// or named: a result, or pending until its result comes.
	items map[string]pipeline.ItemStatus
	// named is the targets a targets event named, and back how many of
	// them have their result, for the count on each result's row.
	named map[string]struct{}
	back  int
	// started records that the element has started, and not finished.
	started bool
	// why is a SkipWhen condition's reason for skipping the element, kept
	// for the line that says it was skipped.
	why string
}

// Option configures an [Observer].
type Option func(*Observer)

// WithPalette sets the colors and icons the observer uses, in place of
// [DefaultPalette].
func WithPalette(p Palette) Option {
	return func(o *Observer) { o.p = p }
}

// New returns an Observer writing to w. Colors are used only if w is a
// terminal that supports them.
func New(w io.Writer, opts ...Option) *Observer {
	o := &Observer{
		w:             w,
		p:             DefaultPalette(),
		r:             lipgloss.NewRenderer(w),
		askBackground: (*lipgloss.Renderer).HasDarkBackground,
		steps:         map[string]*stepState{},
	}

	for _, opt := range opts {
		opt(o)
	}

	o.settleBackground()

	return o
}

// OnEvent implements [pipeline.Observer].
func (o *Observer) OnEvent(_ context.Context, e pipeline.Event) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.warned(e)
	o.track(e)

	switch e.Kind {
	case pipeline.EventRunStarted, pipeline.EventPlanChanged:
		o.runStarted(e)
	case pipeline.EventRunFinished:
		o.runFinished(e)
	case pipeline.EventGroupStarted:
		// This is the group's line, so a message for the group goes under
		// it without another: the note that a stop is waiting for it.
		o.start(e.Path).opened = true
		o.line(e.Path, o.color("▶", o.p.Primary)+" "+o.layout.name(e.Path)+o.description(e.Path))
	case pipeline.EventGroupReset:
		o.line(e.Path, o.color("↺ "+o.layout.name(e.Path)+" reset", o.p.Warning)+
			o.muted(": a resume runs it again from the start"))
	case pipeline.EventStepStarted, pipeline.EventUndoStarted:
		o.stepStarted(e.Path)
	case pipeline.EventStepFinished, pipeline.EventGroupFinished:
		o.finished(e)
	case pipeline.EventUndoFinished:
		o.undoFinished(e)
	case pipeline.EventItem:
		o.item(e)
	case pipeline.EventTargets:
		o.targets(e)
	case pipeline.EventOutput:
		o.output(e)
	case pipeline.EventMessage, pipeline.EventWarning, pipeline.EventProgress, pipeline.EventCustom, pipeline.EventStepRetry:
		o.note(e)
	case pipeline.EventStopRequested:
		o.stopRequested(e)
	case pipeline.EventGateWaiting:
		o.step(e.Path).opened = true
		o.line(e.Path, o.color("⏸ "+o.layout.name(e.Path), o.p.Warning)+dash(e.Prompt)+o.muted(deadline(e.Deadline)))
	case pipeline.EventGateReleased:
		o.line(e.Path, o.color("▶", o.p.Primary)+" "+o.layout.name(e.Path)+" "+o.muted(released(e)))
	case pipeline.EventStepRunning, pipeline.EventValue:
		// Bookkeeping for resume and rollback; nothing for a reader.
	}
}

// Interrupted closes the attempt being rendered, which never finished
// because its runner crashed or was killed, as the start of the next would:
// ↯ marks each step it was in the middle of, and a box headed "Pipeline
// interrupted", or "Rollback interrupted", lists them, with what failed and
// the warnings recorded before it stopped. Call it when no more events will
// come, such as when [pipeline.Follow] returns [pipeline.ErrRunnerGone], or a
// replay of a journal ends with its latest attempt unfinished.
//
// It does nothing if no attempt is open: none has started, or the one
// rendered has finished or been closed already. So it is safe to call
// whatever Follow returned, and more than once.
//
// It is safe to call from any goroutine, as [Observer.OnEvent] is. Follow
// waits before it returns, up to its FlushTimeout, for a
// [pipeline.AsyncObserver] the observer is wrapped in to deliver what it
// was given, so the box comes after the last event.
func (o *Observer) Interrupted() {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.closeInterrupted()
}

// listed names what a change of plan added or removed, if anything.
func listed(what string, paths []string) string {
	if len(paths) == 0 {
		return ""
	}

	return "; " + what + " " + strings.Join(paths, ", ")
}

// runStarted takes in the run's plan and writes the opening box, or says
// that the plan has changed.
func (o *Observer) runStarted(e pipeline.Event) {
	// An attempt given a changed plan says so just after it starts.
	if e.Kind == pipeline.EventPlanChanged {
		o.line(e.Path, o.color("± the plan has changed", o.p.Warning)+
			o.muted(listed("added", e.Added)+listed("removed", e.Removed)))

		return
	}

	// The attempt before never finished: its runner crashed or was killed.
	o.closeInterrupted()

	o.layout = newLayout(e.Plan, e.Path)
	o.rollback = e.Rollback
	o.attempting = true
	o.steps = map[string]*stepState{}
	o.inFlight = nil
	o.stopAfter = ""
	o.failures = nil
	o.cancelled = nil
	o.warnings = warningList{}

	lines := []string{o.style().Bold(true).Render("Pipeline: " + e.Path)}

	if d := o.layout.descriptions[e.Path]; d != "" {
		lines = append(lines, o.muted(d))
	}

	var about []string

	if e.Rollback {
		about = append(about, "rollback")
	}

	if e.Attempt > 1 {
		about = append(about, fmt.Sprintf("attempt %d", e.Attempt))
	}

	if e.Forced {
		about = append(about, "forced")
	}

	if len(about) > 0 {
		lines = append(lines, o.muted(strings.Join(about, " · ")))
	}

	if len(o.layout.flow) > 0 {
		lines = append(lines, o.muted(strings.Join(o.layout.flow, " ➔ ")))
	}

	o.box(lipgloss.Center, lines)
	o.resumes(e)
}

// runFinished writes the closing box: the outcome, what failed, the
// warnings recorded, and how long the run took.
func (o *Observer) runFinished(e pipeline.Event) {
	o.attempting = false

	lines := []string{o.title(string(e.Outcome), o.outcomeColor(e.Outcome)), ""}

	// A stop the run made itself, as asked, is no error to report.
	stoppedAfter := e.Outcome == pipeline.OutcomeStopped && o.stopAfter != ""
	if stoppedAfter {
		lines = append(lines, o.color("Stopped after "+o.layout.below(o.stopAfter)+", as asked.", o.p.Warning), "")
	}

	lines = append(lines, o.outcomeLists()...)

	// Only the stop's own error is left out: one that holds anything more,
	// such as a group's failure no step line showed, is still reported.
	onlyTheStop := stoppedAfter && e.Error != nil && e.Error.Message == pipeline.ErrStopped.Error()

	if len(o.failures)+len(o.cancelled) == 0 && e.Error != nil && !onlyTheStop {
		lines = append(lines, o.color(e.Error.Message, o.p.Error), "")
	}

	entries := o.warningEntries()
	lines = append(lines, o.list(warnings(len(entries)), entries, "!", o.p.Warning)...)

	if e.Outcome == pipeline.OutcomeStopped || e.Outcome == pipeline.OutcomeCancelled {
		lines = append(lines, o.muted("Running it again resumes where it stopped."), "")
	}

	lines = append(lines, fmt.Sprintf("Total time: %s", time.Duration(e.DurationMs)*time.Millisecond))

	o.box(lipgloss.Left, lines)
}

// resumes writes, under the opening box, which attempt this one carries on
// from, and how that one ended: what it was in the middle of, if it was
// interrupted. A viewer that saw that attempt has had its closing box, but
// a runner that resumes it has seen nothing of it.
func (o *Observer) resumes(e pipeline.Event) {
	r := e.Resumes
	if r == nil {
		return
	}

	what := "resuming"

	switch {
	case e.Rollback && r.Rollback:
		what = "resuming the rollback"
	case e.Rollback:
		what = "rolling back"
	}

	var how string

	switch {
	case r.Interrupted && len(r.InFlight) > 0:
		in := make([]string, len(r.InFlight))
		for i, path := range r.InFlight {
			in[i] = o.layout.below(path)
		}

		how = "interrupted during " + strings.Join(in, ", ")
	case r.Interrupted:
		how = "interrupted"
	case r.Outcome == pipeline.OutcomeFailed:
		how = "which failed"
	default:
		how = "which was " + string(r.Outcome)
	}

	o.println(o.color("↻ "+what, o.p.Warning) + o.muted(fmt.Sprintf(" after attempt %d, %s", r.Attempt, how)))
}

// closeInterrupted closes an attempt that never finished, if one is open:
// a line for each step it was in the middle of, and a box that lists them,
// with what failed and the warnings recorded before it stopped. A viewer
// that replays the journal, or follows it from one attempt to the next,
// sees this as the next attempt starts, or when [Observer.Interrupted] is
// called; the runner itself had no chance to write it.
func (o *Observer) closeInterrupted() {
	if !o.attempting {
		return
	}

	o.attempting = false

	entries := make([]string, 0, len(o.inFlight))

	for _, path := range o.inFlight {
		o.line(path, o.color("↯ "+o.layout.name(path)+" interrupted", o.p.Warning))

		entry := o.layout.below(path)
		if o.rollback {
			entry = "undo of " + entry
		}

		entries = append(entries, entry)
	}

	standing := o.warningEntries()
	lines := slices.Concat(
		[]string{o.title("interrupted", o.p.Warning), ""},
		o.list("Interrupted during:", entries, "↯", o.p.Warning),
		o.outcomeLists(),
		o.list(warnings(len(standing)), standing, "!", o.p.Warning),
	)

	// There is no total time: the attempt never said when it ended.
	o.box(lipgloss.Left, lines[:len(lines)-1])
}

// title is the closing box's first line, such as "Pipeline passed".
func (o *Observer) title(outcome string, c Color) string {
	what := "Pipeline"
	if o.rollback {
		what = "Rollback"
	}

	return o.style().Bold(true).Foreground(c.terminalColor()).Render(what + " " + outcome)
}

// outcomeLists is the closing box's lists of what failed and what a cancel
// cut short.
func (o *Observer) outcomeLists() []string {
	lines := o.list("Failed:", o.failures, o.p.ErrorIcon, o.p.Error)

	return append(lines, o.list("Cancelled:", o.cancelled, "■", o.p.Warning)...)
}

// track keeps the attempt's in-flight steps, as core's State does: a step
// or gate starting, or an Undo, adds its path, and its finishing takes it
// out.
func (o *Observer) track(e pipeline.Event) {
	switch e.Kind { //nolint:exhaustive // Only a step's start and finish count.
	case pipeline.EventStepStarted, pipeline.EventUndoStarted:
		if !slices.Contains(o.inFlight, e.Path) {
			o.inFlight = append(o.inFlight, e.Path)
		}
	case pipeline.EventStepFinished, pipeline.EventUndoFinished:
		o.inFlight = slices.DeleteFunc(o.inFlight, func(p string) bool { return p == e.Path })
	}
}

// warned applies an event to the warnings: it keeps a warning a step
// recorded, and an item's latest result, and drops those that no longer
// stand: a step's own from the tries before the one that calls its Run
// again, and those beneath a group that is reset. A run's
// start, which starts them afresh, clears them in runStarted.
//
// A journal written by a core before v0.11.0 neither numbers a warning's
// try nor has a step.running for any try but the first, so there every
// try's warnings stand, as its State has them.
//
// A step that a rollback undoes keeps what its Undo recorded, as in
// [pipeline.State.Warnings]: the undoing is what they are about. The
// rollback is an attempt of its own, and calls each step's Undo once, so
// the Undo recorded all the step has in it.
func (o *Observer) warned(e pipeline.Event) {
	// Only a step records a warning.
	if e.Path == "" {
		return
	}

	ws := &o.warnings

	switch e.Kind { //nolint:exhaustive // Only these change what stands.
	case pipeline.EventWarning:
		ws.list = append(ws.list, warning{path: e.Path, message: e.Message, try: e.Try})
	case pipeline.EventStepRunning:
		ws.drop(func(w warning) bool { return w.path == e.Path && w.item == "" && w.try < e.Try })
	case pipeline.EventTargets:
		// A target that is pending again has no result, warned or not. A
		// status this release doesn't know changes nothing, as in replay.
		if !awaited(e.ItemStatus) {
			return
		}

		for _, id := range e.Targets {
			ws.replaced(itemKey{e.Path, id})
		}

		if ws.gone > len(ws.list)/2 {
			ws.drop(nil)
		}
	case pipeline.EventItem:
		key := itemKey{e.Path, e.Item}
		ws.replaced(key)

		if e.ItemStatus == pipeline.ItemWarned {
			if ws.items == nil {
				ws.items = map[itemKey]int{}
			}

			ws.items[key] = len(ws.list)
			ws.list = append(ws.list, warning{path: e.Path, item: e.Item, message: e.Message})
		}

		if ws.gone > len(ws.list)/2 {
			ws.drop(nil)
		}
	case pipeline.EventGroupReset:
		ws.drop(func(w warning) bool { return strings.HasPrefix(w.path, e.Path+"/") })
	}
}

// replaced marks the warning of the item at key, if it has one, gone: the
// item has something new recorded for it.
func (ws *warningList) replaced(key itemKey) {
	if i, ok := ws.items[key]; ok {
		ws.list[i].gone = true
		ws.gone++
		delete(ws.items, key)
	}
}

// drop removes the warnings marked gone, and those gone says no longer
// stand, if it is not nil, and finds the items' warnings again.
func (ws *warningList) drop(gone func(warning) bool) {
	ws.list = slices.DeleteFunc(ws.list, func(w warning) bool { return w.gone || gone != nil && gone(w) })
	ws.gone = 0
	clear(ws.items)

	for i, w := range ws.list {
		if w.item != "" {
			ws.items[itemKey{w.path, w.item}] = i
		}
	}
}

// standing returns the warnings that stand, in the order they were
// recorded.
func (ws *warningList) standing() []warning {
	if ws.gone > 0 {
		ws.drop(nil)
	}

	return ws.list
}

// warningEntries is the closing box's entries for the warnings recorded.
// A warned item's ID is kept on one line: an entry's lines after the first
// are its message's.
func (o *Observer) warningEntries() []string {
	standing := o.warnings.standing()
	entries := make([]string, 0, len(standing))

	for _, w := range standing {
		entry := o.layout.below(w.path)
		if w.item != "" {
			entry += ": " + oneLine(w.item)
		}

		entries = append(entries, entry+dash(w.message))
	}

	return entries
}

// oneLine joins the lines of s with "; ", leaving out empty ones, as the
// core's plain observer does.
func oneLine(s string) string {
	if !strings.Contains(s, "\n") {
		return s
	}

	var parts []string

	for l := range strings.Lines(s) {
		if l = strings.TrimSpace(l); l != "" {
			parts = append(parts, l)
		}
	}

	return strings.Join(parts, "; ")
}

// warnings is the heading of the closing box's warnings.
func warnings(n int) string {
	if n == 1 {
		return "1 warning:"
	}

	return fmt.Sprintf("%d warnings:", n)
}

// list is a heading and its entries for the closing box, or nothing if
// there are none. An entry's lines after the first are indented under it.
func (o *Observer) list(heading string, entries []string, icon string, c Color) []string {
	if len(entries) == 0 {
		return nil
	}

	out := []string{heading}

	for _, e := range entries {
		out = append(out, o.color("  "+icon+" "+strings.ReplaceAll(e, "\n", "\n    "), c))
	}

	return append(out, "")
}

// finished writes a step's or group's outcome. A skip on a SkipWhen
// condition gives the condition's reason, which held kept for it.
func (o *Observer) finished(e pipeline.Event) {
	reason := string(e.Reason)

	var items string

	if st := o.steps[e.Path]; st != nil {
		if st.why != "" {
			reason += ": " + oneLine(st.why)
		}

		items = o.muted(counts(st.items))
		delete(o.steps, e.Path)
	}

	text := o.mark(e.Outcome) + " " + o.layout.name(e.Path) + dash(reason) + o.errorText(e.Error) + items

	o.line(e.Path, text+o.elapsed(e.DurationMs))

	if e.Kind != pipeline.EventStepFinished || e.Outcome != pipeline.OutcomeFailed {
		return
	}

	if e.Error != nil && e.Error.Kind == pipeline.ErrorCancelled {
		// A cancel alone says nothing; one that ended a retry's backoff
		// keeps the try's error, which does.
		entry := o.layout.below(e.Path)
		if e.Error.Message != context.Canceled.Error() {
			entry += message(e.Error)
		}

		o.cancelled = append(o.cancelled, entry)
	} else {
		o.failures = append(o.failures, o.layout.below(e.Path)+message(e.Error))
	}
}

// undoFinished writes what a rollback did with a step.
func (o *Observer) undoFinished(e pipeline.Event) {
	var items string

	if st := o.steps[e.Path]; st != nil {
		items = o.muted(counts(st.items))
		delete(o.steps, e.Path)
	}

	var done string

	switch e.Outcome { //nolint:exhaustive // An undo is undone, skipped or failed.
	case pipeline.OutcomeUndone:
		done = "undone"
	case pipeline.OutcomeSkipped:
		done = "not undone"
	default:
		done = "undo failed"

		o.failures = append(o.failures, "undo of "+o.layout.below(e.Path)+message(e.Error))
	}

	// A step marked NoUndo says why it has nothing to undo, which its plan
	// gives, in place of the message held back for it.
	reason := string(e.Reason)
	if why := o.layout.noUndo[e.Path]; e.Reason == pipeline.ReasonNoUndo && why != "" {
		reason = noUndoPrefix + why
	}

	o.line(e.Path, o.mark(e.Outcome)+" "+o.layout.name(e.Path)+" "+done+dash(reason)+
		o.errorText(e.Error)+items+o.elapsed(e.DurationMs))
}

// noUndoPrefix begins the message a rollback writes for a step marked
// NoUndo, before the step's reason.
const noUndoPrefix = "no undo: "

// note writes a message, recorded warning, progress report, custom event
// or retry under its step, unless it is held for the step's last line.
func (o *Observer) note(e pipeline.Event) {
	if !o.held(e) {
		o.detail(e.Path, o.detailText(e), false)
	}
}

// held reports whether a message is held back for the line that ends its
// element, which says the same: a SkipWhen condition's reason, which comes
// before the element has started, and a rollback's note that a step marked
// NoUndo has nothing to undo. Each is written just before that line.
func (o *Observer) held(e pipeline.Event) bool {
	if e.Kind != pipeline.EventMessage || e.Level != pipeline.LevelInfo || e.Path == "" {
		return false
	}

	if why := o.layout.noUndo[e.Path]; o.rollback && why != "" {
		return e.Message == noUndoPrefix+why
	}

	// Nothing else messages an element that has not started.
	if !o.layout.conditional[e.Path] || o.rollback {
		return false
	}

	st := o.step(e.Path)
	if st.started {
		return false
	}

	st.why = e.Message

	return true
}

// item writes a step's result for one target as a row under the step. A
// target the step named says how many of those it named are back.
func (o *Observer) item(e pipeline.Event) {
	st := o.step(e.Path)
	st.set(e.Item, e.ItemStatus)

	var back string
	if _, named := st.named[e.Item]; named {
		back = o.muted(fmt.Sprintf(" · %d of %d back", st.back, len(st.named)))
	}

	var icon string

	// An item event carries a result: pending comes only in a targets event.
	// A status that a newer core adds gets the default.
	switch e.ItemStatus {
	case pipeline.ItemPassed:
		icon = o.color(o.p.SuccessIcon, o.p.Success)
	case pipeline.ItemFailed:
		icon = o.color(o.p.ErrorIcon, o.p.Error)
	case pipeline.ItemSkipped:
		icon = o.muted(o.p.SkipIcon)
	case pipeline.ItemWarned:
		icon = o.color("!", o.p.Warning)
	case pipeline.ItemPending:
		icon = o.muted(pendingIcon)
	default:
		icon = o.muted("?")
	}

	// The ID is kept on one line, so it can't be taken for its message's
	// lines, which are written one per line under the step. A failed item's
	// message is its error's, whose code follows it.
	o.detail(e.Path, icon+" "+oneLine(e.Item)+back+dash(e.Message)+errorMarks(e.Error), false)
}

// pendingIcon marks targets that have no result yet.
const pendingIcon = "◌"

// itemAnswered is what v0.11 and earlier could mark a target that had replied,
// and had no result yet. It counts as pending, as in replay.
const itemAnswered pipeline.ItemStatus = "answered"

// awaited reports whether a targets event with status s leaves its targets
// waiting for a result.
func awaited(s pipeline.ItemStatus) bool {
	return s == pipeline.ItemPending || s == itemAnswered
}

// namedShown is how many targets the line for a targets event names; past
// it, the line only counts them.
const namedShown = 5

// targets takes in targets a step named, which have no result yet, whatever
// they had: each gets its own row once its result comes. A step that names
// hundreds of targets would bury the tree in a row for each, twice over, so
// naming them writes one line, which counts them and names them only if there
// are few: the rows of the results count how many are back, and the step's
// last line how many never got a result. A status this release doesn't know
// changes nothing, as in replay.
func (o *Observer) targets(e pipeline.Event) {
	if !awaited(e.ItemStatus) {
		return
	}

	st := o.step(e.Path)
	if st.named == nil {
		st.named = map[string]struct{}{}
	}

	for _, id := range e.Targets {
		if _, named := st.named[id]; !named {
			st.named[id] = struct{}{}

			// A result recorded before the target was named is back.
			if was, known := st.items[id]; known && was != pipeline.ItemPending {
				st.back++
			}
		}

		st.set(id, pipeline.ItemPending)
	}

	// A reply gets no line: its result follows.
	if len(e.Targets) == 0 || e.ItemStatus == itemAnswered {
		return
	}

	text := fmt.Sprintf("%d targets pending", len(e.Targets))
	if len(e.Targets) == 1 {
		text = "1 target pending"
	}

	if len(e.Targets) <= namedShown {
		ids := make([]string, len(e.Targets))
		for i, id := range e.Targets {
			ids[i] = oneLine(id)
		}

		text += ": " + strings.Join(ids, ", ")
	}

	o.detail(e.Path, o.muted(pendingIcon+" "+text), false)
}

// set records status as the latest for the target id, and keeps count of
// the named targets that are back.
func (st *stepState) set(id string, status pipeline.ItemStatus) {
	if st.items == nil {
		st.items = map[string]pipeline.ItemStatus{}
	}

	if _, named := st.named[id]; named {
		was, known := st.items[id]
		if known && was != pipeline.ItemPending {
			st.back--
		}

		if status != pipeline.ItemPending {
			st.back++
		}
	}

	st.items[id] = status
}

// output writes a line a step printed: as it is in a sequential group, so it
// can be copied, and named in a parallel one. Standard error is colored.
func (o *Observer) output(e pipeline.Event) {
	stderr := e.Stream == "stderr"

	text := o.color(e.Line, o.p.Output)
	if stderr {
		text = o.color(e.Line, o.p.Warning)
	}

	o.detail(e.Path, text, stderr)
}

// byStopAfter is the By of the stop a run makes itself, after the element
// that core's WithStopAfter names, whose path is the Who. Core documents
// the value but does not export it.
const byStopAfter = "stop-after"

// stopRequested says that the run was asked to stop, by whom, and how.
func (o *Observer) stopRequested(e pipeline.Event) {
	by := ""

	switch {
	case e.By == byStopAfter:
		by = " after " + e.Who
		o.stopAfter = e.Who
	case e.Who != "":
		by = " by " + e.Who
	}

	text := "■ stop requested" + by + "; running steps will finish"
	if e.Mode == pipeline.StopCancel {
		text = "■ cancel requested" + by + "; running steps are cancelled"
	}

	o.println(o.color(text, o.p.Warning))
}

// detailText is what a message, recorded warning, progress report, custom
// event or retry shows under its step.
func (o *Observer) detailText(e pipeline.Event) string {
	switch e.Kind { //nolint:exhaustive // Only the kinds shown under a step.
	case pipeline.EventWarning:
		return "[" + o.color("WARN", o.p.Warning) + "] " + e.Message
	case pipeline.EventMessage:
		if e.Level == pipeline.LevelWarn {
			return "[" + o.color("WARN", o.p.Warning) + "] " + e.Message
		}

		return "[" + o.color("INFO", o.p.Info) + "] " + e.Message
	case pipeline.EventProgress:
		if e.Total > 0 {
			return o.muted("◷") + " " + e.Message + o.muted(fmt.Sprintf(" (%d/%d)", e.Current, e.Total))
		}

		return o.muted("◷") + " " + e.Message
	case pipeline.EventStepRetry:
		return o.color(fmt.Sprintf("↻ try %d failed%s; retrying", e.Try, message(e.Error)), o.p.Warning)
	default:
		return o.muted(fmt.Sprintf("[%s] %s", e.Type, e.Data))
	}
}

// detail writes text under the element at path, one line per line of text.
// In a sequential group the element's own line comes first, written now if
// it hasn't been; in a parallel group every line is prefixed with the
// element's name. Text with no path, or the root's, belongs to the run.
func (o *Observer) detail(path, text string, stderr bool) {
	prefix := o.guides(o.layout.indent(path) + 1)

	if width, parallel := o.layout.parallel(path); parallel {
		pipe := o.muted("│")
		if stderr {
			pipe = o.color("┃", o.p.Error)
		}

		prefix += o.muted(fmt.Sprintf("[%-*s]", width, o.layout.name(path))) + " " + pipe + " "
	} else if path != "" && path != o.layout.root && !o.step(path).opened {
		o.open(path)
	}

	for l := range strings.SplitSeq(text, "\n") {
		o.println(prefix + l)
	}
}

// stepStarted records that the step at path has started, or its Undo has,
// and writes its line if it has a description to show.
func (o *Observer) stepStarted(path string) {
	o.start(path)

	if o.layout.descriptions[path] != "" {
		o.open(path)
	}
}

// start records that the element at path has started.
func (o *Observer) start(path string) *stepState {
	st := o.step(path)
	st.started = true

	return st
}

// open writes the line that names a step before anything under it.
func (o *Observer) open(path string) {
	o.step(path).opened = true
	o.line(path, o.muted("·")+" "+o.layout.name(path)+o.description(path))
}

// step returns what the observer keeps about the step at path.
func (o *Observer) step(path string) *stepState {
	st := o.steps[path]
	if st == nil {
		st = &stepState{}
		o.steps[path] = st
	}

	return st
}

// line writes a line for the element at path, under its parent. Lines after
// the first, such as those of a joined error, hang below it in the tree.
// They need no name: one event's lines are written together.
func (o *Observer) line(path, text string) {
	guides := o.guides(o.layout.indent(path))

	first, rest, more := strings.Cut(text, "\n")
	o.println(guides + first)

	if more {
		for l := range strings.SplitSeq(rest, "\n") {
			o.println(guides + "  " + l)
		}
	}
}

// guides draws the tree's lines for n levels.
func (o *Observer) guides(n int) string {
	if n <= 0 {
		return ""
	}

	return o.muted(strings.Repeat("│ ", n))
}

// settleBackground settles, once, whether the terminal's background is dark,
// which adaptive colors depend on.
//
// lipgloss finds out by asking the terminal: it writes a query and waits for
// the answer on stdin. [New] settles it at once, before a run starts, so the
// answer can't reach a StdinApprover reading stdin at a gate, even when the
// observer draws late, as it does behind an [pipeline.AsyncObserver].
//
// Without colors, as when w is not a terminal or NO_COLOR is set, nothing is
// asked: lipgloss would ask for an adaptive color all the same, though the
// answer changes nothing. Nor is anything asked when every color of the
// palette is the same on either background.
func (o *Observer) settleBackground() {
	o.background.Do(func() {
		dark := true // What lipgloss assumes when the terminal doesn't say.
		if o.r.ColorProfile() != termenv.Ascii && o.p.adaptive() {
			dark = o.askBackground(o.r)
		}

		o.r.SetHasDarkBackground(dark)
	})
}

// style returns a new style, once the terminal's background is settled.
func (o *Observer) style() lipgloss.Style {
	o.settleBackground()

	return o.r.NewStyle()
}

const boxWidth = 72

func (o *Observer) box(align lipgloss.Position, lines []string) {
	inner := o.style().Width(boxWidth - 2).Align(align)
	for i, l := range lines {
		lines[i] = inner.Render(l)
	}

	border := o.style().BorderStyle(lipgloss.RoundedBorder()).BorderForeground(o.p.Primary.terminalColor()).
		Width(boxWidth).Padding(0, 1)

	o.println(border.Render(lipgloss.JoinVertical(lipgloss.Left, lines...)))
}

func (o *Observer) println(s string) {
	_, _ = fmt.Fprintln(o.w, s)
}

// color colors each line of s on its own, so the lines can be written with
// a prefix each, and lipgloss doesn't pad them to one width.
func (o *Observer) color(s string, c Color) string {
	style := o.style().Foreground(c.terminalColor())

	ls := strings.Split(s, "\n")
	for i, l := range ls {
		ls[i] = style.Render(l)
	}

	return strings.Join(ls, "\n")
}

func (o *Observer) muted(s string) string {
	if s == "" {
		return ""
	}

	return o.color(s, o.p.Muted)
}

func (o *Observer) description(path string) string {
	return o.muted(dash(o.layout.descriptions[path]))
}

func (o *Observer) errorText(e *pipeline.ErrorInfo) string {
	if e == nil {
		return ""
	}

	return o.color(dash(errorLine(e)), o.p.Error)
}

func (o *Observer) elapsed(ms int64) string {
	if ms <= 0 {
		return ""
	}

	return o.muted(fmt.Sprintf(" (%s)", time.Duration(ms)*time.Millisecond))
}

func (o *Observer) mark(out pipeline.Outcome) string {
	switch out {
	case pipeline.OutcomePassed:
		return o.color(o.p.SuccessIcon, o.p.Success)
	case pipeline.OutcomeSkipped:
		return o.muted(o.p.SkipIcon)
	case pipeline.OutcomeStopped:
		return o.color("■", o.p.Warning)
	case pipeline.OutcomeFailed, pipeline.OutcomeCancelled:
		return o.color(o.p.ErrorIcon, o.p.Error)
	case pipeline.OutcomeUndone:
		return o.color("↶", o.p.Info)
	default:
		return o.muted("?")
	}
}

func (o *Observer) outcomeColor(out pipeline.Outcome) Color {
	switch out { //nolint:exhaustive // Runs pass, stop, or fail.
	case pipeline.OutcomePassed:
		return o.p.Success
	case pipeline.OutcomeStopped:
		return o.p.Warning
	default:
		return o.p.Error
	}
}

// counts sums up a step's item results, such as " · 3 passed, 1 failed",
// and the targets it named that have none.
func counts(items map[string]pipeline.ItemStatus) string {
	if len(items) == 0 {
		return ""
	}

	n := map[pipeline.ItemStatus]int{}
	for _, s := range items {
		n[s]++
	}

	var parts []string

	for _, s := range []pipeline.ItemStatus{
		pipeline.ItemPassed, pipeline.ItemWarned, pipeline.ItemFailed, pipeline.ItemSkipped,
		pipeline.ItemPending,
	} {
		if n[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n[s], s))
		}
	}

	return " · " + strings.Join(parts, ", ")
}

// released says what released a gate.
func released(e pipeline.Event) string {
	switch {
	case e.Policy != "":
		return "timed out: " + string(e.Policy)
	case e.Who != "":
		return fmt.Sprintf("approved by %s (%s)", e.Who, e.By)
	default:
		return "approved (" + e.By + ")"
	}
}

// deadline says when a gate times out, if it does.
func deadline(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return " (waiting until " + t.Format(time.RFC3339) + ")"
}

func message(e *pipeline.ErrorInfo) string {
	if e == nil {
		return ""
	}

	return dash(errorLine(e))
}

// errorLine is an error's message, followed by its marks.
func errorLine(e *pipeline.ErrorInfo) string {
	return e.Message + errorMarks(e)
}

// errorMarks is what an error says besides its message: its code, if it
// has one, in brackets, as core's plain observer and DescribeState show it,
// and "(permanent)" if it was wrapped with [pipeline.Permanent], which is
// why its step wasn't tried again. Its details are left to tools that read
// them: they are JSON of the error's own, up to 4 KiB, for a program to act
// on, and would bury the tree.
func errorMarks(e *pipeline.ErrorInfo) string {
	if e == nil {
		return ""
	}

	var marks string

	if e.Code != "" {
		marks += " [" + e.Code + "]"
	}

	if e.Permanent {
		marks += " (permanent)"
	}

	return marks
}

func dash(s string) string {
	if s == "" {
		return ""
	}

	return " — " + s
}
