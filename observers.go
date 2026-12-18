package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

// JSONObserver writes every event as one line of JSON in the journal's
// format, so the file it writes can be read like a journal.
//
// The first write error stops it; [JSONObserver.Err] reports it. Observers
// don't fail runs: the journal is the record.
type JSONObserver struct {
	mu  sync.Mutex
	enc *json.Encoder
	err error
}

// NewJSONObserver returns a JSONObserver writing to w.
func NewJSONObserver(w io.Writer) *JSONObserver {
	return &JSONObserver{enc: json.NewEncoder(w)}
}

// OnEvent implements [Observer].
func (o *JSONObserver) OnEvent(_ context.Context, e Event) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.err != nil {
		return
	}

	if err := o.enc.Encode(e); err != nil {
		o.err = fmt.Errorf("pipeline: json observer: %w", err)
	}
}

// Err returns the first write error, or nil.
func (o *JSONObserver) Err() error {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.err
}

// PlainObserver writes a run as indented plain text, one line per event that
// matters to a reader:
//
//	▶ upgrade
//	  ▶ prechecks
//	    ✓ ring (1.8s)
//	  ✓ prechecks (1.9s)
//	  ⊘ backup — done
//	    │ apply: E: dpkg was interrupted
//	  ✗ apply — exit status 1 (0.4s)
//	✗ upgrade failed (2.3s)
//
// An attempt that carries on from one that did not pass says which, and how
// that one ended: what it was in the middle of, if it was interrupted.
//
//	▶ upgrade
//	  ↻ resuming after attempt 1, interrupted during upgrade/apply
//	  ⊘ backup — earlier-attempt
//	  ✓ apply — recovered (0.2s)
//	✓ upgrade passed (0.3s)
//
// A rollback shows what it undid:
//
//	▶ upgrade (rollback)
//	  ⊘ apply not undone — no-undo
//	  ↶ backup undone (12s)
//	✓ upgrade rolled back (12.1s)
//
// Groups and the run show when they start and finish, steps when they
// finish. Output, messages, progress, items, custom events and retries are
// marked │ and named by their step's path below the plan, since steps in a
// parallel group interleave. Each line of a message of several lines is
// marked and named.
//
// The targets a step names with [StepContext.NewItems] are counted on one
// line, and each has a line of its own once its result is recorded. That a
// target answered, with [Items.Answered], is not shown:
//
//	▶ upgrade
//	    │ highstate: 3 targets pending
//	    │ highstate: node2 passed — 14 states
//	    │ highstate: node1 failed — 2 states failed
//	  ✗ highstate — node1: 2 states failed; pipeline: no result for node3 (2m4s)
//
// For the same reason, anything beneath a child of a parallel group is named
// by its path below that group, so the lines of two nodes upgraded side by
// side can be told apart:
//
//	▶ nodes
//	  ▶ node1
//	  ▶ node2
//	    ✓ node2/drain (2s)
//	    ✓ node1/drain (2.1s)
//
// An error shows on its element's line. An error of several lines, such as
// a joined error or a stopped run's, has its lines joined with "; ", so the
// element's line stays one line:
//
//	✗ upgrade cancelled — upgrade/apply: context deadline exceeded; pipeline: the run was stopped (2s)
//
// The run's last line is followed by the warnings its steps recorded, with
// [StepContext.RecordWarning] or as items with status [ItemWarned], if
// there are any, so they aren't lost far above it. An item counts by its
// latest result. They don't change the run's outcome:
//
//	✓ upgrade passed (2.3s)
//	! 2 warnings
//	  backup — the snapshot is larger than the last one
//	  packages: node3 — held back at 2.3
//
// An observer sees only the attempt it watches, so these are the warnings
// recorded in that attempt. [State.Warnings] lists every warning that still
// stands, from earlier attempts as well.
//
// Write errors are ignored.
type PlainObserver struct {
	mu           sync.Mutex
	w            io.Writer
	root         string
	rollback     bool
	descriptions map[string]string
	// names holds what to call each element that is not called by the last
	// segment of its path.
	names map[string]string
	// warnings holds the warnings recorded in this attempt, in the order
	// they were recorded.
	warnings warnings
}

// NewPlainObserver returns a PlainObserver writing to w.
func NewPlainObserver(w io.Writer) *PlainObserver {
	return &PlainObserver{w: w, descriptions: map[string]string{}, names: map[string]string{}}
}

// OnEvent implements [Observer].
func (o *PlainObserver) OnEvent(_ context.Context, e Event) {
	o.mu.Lock()
	defer o.mu.Unlock()

	indent := strings.Repeat("  ", strings.Count(e.Path, "/"))

	o.warnings.note(e)

	switch e.Kind {
	case EventRunStarted, EventPlanChanged:
		o.started(e)
	case EventRunFinished:
		o.printf("%s %s %s%s%s\n", mark(e.Outcome), e.Path, o.ended(e.Outcome), errorText(e.Error), elapsed(e.DurationMs))
		o.warned()
	case EventGroupStarted:
		o.printf("%s▶ %s%s\n", indent, o.name(e.Path), o.description(e.Path))
	case EventGroupReset:
		o.printf("%s↺ %s reset: a resume runs it again from the start\n", indent, o.name(e.Path))
	case EventStepStarted, EventUndoStarted:
		if d := o.description(e.Path); d != "" {
			o.printf("%s· %s%s\n", indent, o.name(e.Path), d)
		}
	case EventUndoFinished:
		o.printf("%s%s %s %s%s%s%s\n", indent, mark(e.Outcome), o.name(e.Path), undoText(e.Outcome),
			reasonText(e.Reason), errorText(e.Error), elapsed(e.DurationMs))
	case EventGroupFinished, EventStepFinished:
		o.printf("%s%s %s%s%s%s\n", indent, mark(e.Outcome), o.name(e.Path), reasonText(e.Reason), errorText(e.Error), elapsed(e.DurationMs))
	case EventOutput, EventMessage, EventWarning, EventProgress, EventItem, EventCustom, EventStepRetry:
		o.detail(indent, e.Path, detailText(e))
	case EventTargets:
		// One line for the targets a step names, which can be many; their
		// results each have one. A reply is not shown: its result follows.
		if e.ItemStatus == ItemPending {
			o.detail(indent, e.Path, count(len(e.Targets), "target")+" pending")
		}
	case EventStopRequested:
		o.printf("%s\n", stopText(e))
	case EventGateWaiting:
		o.printf("%s⏸ %s%s%s\n", indent, o.name(e.Path), dash(e.Prompt), deadline(e.Deadline))
	case EventGateReleased:
		o.printf("%s▶ %s %s\n", indent, o.name(e.Path), releasedText(e))
	case EventStepRunning, EventValue:
		// Bookkeeping for resume and rollback; nothing for a reader.
	}
}

// started writes a run's first line, and keeps what it needs of its plan.
func (o *PlainObserver) started(e Event) {
	if e.Kind == EventPlanChanged {
		o.printf("  ± the plan has changed%s%s\n", listed("added", e.Added), listed("removed", e.Removed))

		return
	}

	o.root = e.Path
	o.rollback = e.Rollback
	o.warnings = warnings{}
	o.capture(e.Plan)

	rollback := ""
	if e.Rollback {
		rollback = " (rollback)"
	}

	o.printf("▶ %s%s%s\n", e.Path, rollback, o.description(e.Path))

	if e.Resumes != nil {
		o.printf("  ↻ %s\n", resumesText(e.Rollback, e.Resumes))
	}
}

// resumesText says which attempt a run or rollback carries on from, and how
// that attempt ended: what it was in the middle of, if it was interrupted.
func resumesText(rollback bool, r *ResumeInfo) string {
	what := "resuming"

	switch {
	case rollback && r.Rollback:
		what = "resuming the rollback"
	case rollback:
		what = "rolling back"
	}

	var how string

	switch {
	case r.Interrupted && len(r.InFlight) > 0:
		how = "interrupted during " + strings.Join(r.InFlight, ", ")
	case r.Interrupted:
		how = "interrupted"
	case r.Outcome == OutcomeFailed:
		how = "which failed"
	default:
		how = "which was " + string(r.Outcome)
	}

	return fmt.Sprintf("%s after attempt %d, %s", what, r.Attempt, how)
}

// warned writes the warnings recorded in this attempt, after the run's last
// line, one line each.
func (o *PlainObserver) warned() {
	standing := o.warnings.standing()
	if len(standing) == 0 {
		return
	}

	o.printf("! %s\n", count(len(standing), "warning"))

	for _, w := range standing {
		path := strings.TrimPrefix(w.path, o.root+"/")
		if w.item != "" {
			path += ": " + oneLine(w.item)
		}

		o.printf("  %s%s\n", path, dash(oneLine(w.message)))
	}
}

// warnings is what an observer keeps of the warnings recorded in the attempt
// it watches, in the order they were recorded, as [State] keeps them: a
// step's warnings, and its items whose latest result is [ItemWarned].
type warnings struct {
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

type warning struct {
	path, item, message string
	// try is the try that recorded a step's own warning, if the event says.
	try  int
	gone bool
}

type itemKey struct{ path, item string }

// note applies an event to the warnings: it keeps a warning a step
// recorded, and an item's latest result, and drops those that no longer
// stand: a step's own from the tries before the one that calls its Run
// again, and those beneath a group its recovery handler resets.
//
// A step that a rollback undoes keeps what its Undo recorded, as in
// [State.Warnings]: the undoing is what they are about. The rollback is an
// attempt of its own, and calls each step's Undo once, so the Undo recorded
// all the step has in it.
func (ws *warnings) note(e Event) {
	// Only a step records a warning.
	if e.Path == "" {
		return
	}

	switch e.Kind { //nolint:exhaustive // Only these change what stands.
	case EventWarning:
		ws.list = append(ws.list, warning{path: e.Path, message: e.Message, try: e.Try})
	case EventStepRunning:
		ws.drop(func(w warning) bool { return w.path == e.Path && w.item == "" && w.try < e.Try })
	case EventTargets:
		// A target that is pending or answered again has no result, warned
		// or not. A status this release doesn't know changes nothing, as
		// in replay.
		if e.ItemStatus != ItemPending && e.ItemStatus != ItemAnswered {
			return
		}

		for _, id := range e.Targets {
			ws.replaced(itemKey{e.Path, id})
		}

		if ws.gone > len(ws.list)/2 {
			ws.drop(nil)
		}
	case EventItem:
		key := itemKey{e.Path, e.Item}
		ws.replaced(key)

		if e.ItemStatus == ItemWarned {
			if ws.items == nil {
				ws.items = map[itemKey]int{}
			}

			ws.items[key] = len(ws.list)
			ws.list = append(ws.list, warning{path: e.Path, item: e.Item, message: e.Message})
		}

		if ws.gone > len(ws.list)/2 {
			ws.drop(nil)
		}
	case EventGroupReset:
		ws.drop(func(w warning) bool { return strings.HasPrefix(w.path, e.Path+"/") })
	}
}

// replaced marks the warning of the item at key, if it has one, gone: the
// item has something new recorded for it.
func (ws *warnings) replaced(key itemKey) {
	if i, ok := ws.items[key]; ok {
		ws.list[i].gone = true
		ws.gone++
		delete(ws.items, key)
	}
}

// drop removes the warnings marked gone, and those gone says no longer
// stand, if it is not nil, and finds the items' warnings again.
func (ws *warnings) drop(gone func(warning) bool) {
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
func (ws *warnings) standing() []warning {
	if ws.gone > 0 {
		ws.drop(nil)
	}

	return ws.list
}

// count says how many of something there are, such as "1 warning" or
// "2 warnings".
func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}

	return fmt.Sprintf("%d %ss", n, what)
}

// listed names what a change of plan added or removed, if anything.
func listed(what string, paths []string) string {
	if len(paths) == 0 {
		return ""
	}

	return "; " + what + " " + strings.Join(paths, ", ")
}

// deadline says when a gate times out, if it does.
func deadline(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return " (waiting until " + t.Format(time.RFC3339) + ")"
}

// stopText says that the run was asked to stop, by whom, and how.
func stopText(e Event) string {
	by := ""

	switch {
	case e.By == byStopAfter:
		by = " after " + e.Who
	case e.Who != "":
		by = " by " + e.Who
	}

	if e.Mode == StopCancel {
		return "■ cancel requested" + by + "; running steps are cancelled"
	}

	return "■ stop requested" + by + "; running steps will finish"
}

// releasedText says what released a gate.
func releasedText(e Event) string {
	if e.Policy != "" {
		return fmt.Sprintf("timed out: %s", e.Policy)
	}

	if e.Who != "" {
		return fmt.Sprintf("approved by %s (%s)", e.Who, e.By)
	}

	return "approved (" + e.By + ")"
}

// detailText is what a step's output, message, progress, item, custom event
// or retry shows.
func detailText(e Event) string {
	switch e.Kind { //nolint:exhaustive // Only the kinds shown under a step.
	case EventMessage:
		return fmt.Sprintf("[%s] %s", strings.ToUpper(string(e.Level)), e.Message)
	case EventWarning:
		return "[WARN] " + e.Message
	case EventProgress:
		if e.Total > 0 {
			return fmt.Sprintf("%s (%d/%d)", e.Message, e.Current, e.Total)
		}

		return e.Message
	case EventItem:
		// The ID is kept on one line, so it can't be taken for its
		// message's lines, which are written one per line.
		return fmt.Sprintf("%s %s%s", oneLine(e.Item), e.ItemStatus, dash(e.Message))
	case EventCustom:
		return fmt.Sprintf("[%s] %s", e.Type, e.Data)
	case EventStepRetry:
		return fmt.Sprintf("try %d failed%s, retrying", e.Try, errorText(e.Error))
	default:
		return e.Line
	}
}

// detail writes text under a step, named by the step's path below the plan,
// one line per line of text: a line of its own would name no step.
func (o *PlainObserver) detail(indent, path, text string) {
	prefix := indent + "  │ "
	if step := strings.TrimPrefix(path, o.root+"/"); step != "" && step != o.root {
		prefix += step + ": "
	}

	for l := range strings.SplitSeq(text, "\n") {
		o.printf("%s%s\n", prefix, l)
	}
}

func (o *PlainObserver) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(o.w, format, args...)
}

// ended says how an attempt ended. A rollback that passed has run nothing:
// it has rolled the plan back.
func (o *PlainObserver) ended(outcome Outcome) string {
	switch {
	case !o.rollback:
		return string(outcome)
	case outcome == OutcomePassed:
		return "rolled back"
	default:
		return "rollback " + string(outcome)
	}
}

// capture keeps the plan's descriptions, by path, and the names of the
// elements beneath a parallel group's children.
func (o *PlainObserver) capture(spec *NodeSpec) {
	clear(o.descriptions)
	clear(o.names)

	// within is the path of the outermost parallel group around n, if any.
	var walk func(n NodeSpec, within string)

	walk = func(n NodeSpec, within string) {
		if n.Description != "" {
			o.descriptions[n.Path] = n.Description
		}

		// A parallel group's own children are told apart by their names.
		// What is beneath them is not: two of them can hold a step of the
		// same name, and their lines interleave.
		if below := strings.TrimPrefix(n.Path, within+"/"); within != "" && strings.Contains(below, "/") {
			o.names[n.Path] = below
		}

		if within == "" && n.Parallel {
			within = n.Path
		}

		for _, c := range n.Children {
			walk(c, within)
		}

		if n.OnFailure != nil {
			walk(*n.OnFailure, within)
		}
	}

	if spec != nil {
		walk(*spec, "")
	}
}

// name returns what to call the element at path: its path below the parallel
// group it is inside, if another element there could share its name, and
// otherwise the last segment of its path.
func (o *PlainObserver) name(path string) string {
	if n, ok := o.names[path]; ok {
		return n
	}

	return name(path)
}

func (o *PlainObserver) description(path string) string {
	return dash(o.descriptions[path])
}

func mark(o Outcome) string {
	switch o {
	case OutcomePassed:
		return "✓"
	case OutcomeSkipped:
		return "⊘"
	case OutcomeStopped:
		return "■"
	case OutcomeFailed, OutcomeCancelled:
		return "✗"
	case OutcomeUndone:
		return "↶"
	default:
		return "?"
	}
}

// undoText says what a rollback did with a step.
func undoText(o Outcome) string {
	switch o { //nolint:exhaustive // An undo is undone, skipped or failed.
	case OutcomeUndone:
		return "undone"
	case OutcomeSkipped:
		return "not undone"
	default:
		return "undo failed"
	}
}

// name returns the last segment of a path.
func name(path string) string {
	return path[strings.LastIndexByte(path, '/')+1:]
}

func dash(s string) string {
	if s == "" {
		return ""
	}

	return " — " + s
}

func reasonText(r Reason) string {
	return dash(string(r))
}

// errorText is what an element's line shows of its error, on that line.
// Only the display changes: the journal keeps the message as it is.
func errorText(e *ErrorInfo) string {
	if e == nil {
		return ""
	}

	return dash(errorLine(e))
}

// errorLine is an error's message on one line, with its code, if it has
// one, after it in brackets.
func errorLine(e *ErrorInfo) string {
	if e.Code == "" {
		return oneLine(e.Message)
	}

	return oneLine(e.Message) + " [" + e.Code + "]"
}

// oneLine joins the lines of s with "; ", leaving out empty ones. A joined
// error has a line per error, and a stopped run's error is joined with
// [ErrStopped].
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

func elapsed(ms int64) string {
	if ms <= 0 {
		return ""
	}

	return fmt.Sprintf(" (%s)", time.Duration(ms)*time.Millisecond)
}
