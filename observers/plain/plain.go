// Package plain writes a run as indented plain text, for a terminal, a log
// file or a CI job.
package plain

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/internal/eventtext"
)

// Observer writes a run as indented plain text, one line per event that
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
// The targets a step names with [pipeline.StepContext.NewItems] are counted on one
// line, and each has a line of its own once its result is recorded:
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
// [pipeline.StepContext.RecordWarning] or as items with status [pipeline.ItemWarned], if
// there are any, so they aren't lost far above it, in the plan's order. An
// item counts by its latest result. They don't change the run's outcome:
//
//	✓ upgrade passed (2.3s)
//	! 2 warnings
//	  backup — the snapshot is larger than the last one
//	  packages: node3 — held back at 2.3
//
// An observer sees only the attempt it watches, so these are the warnings
// recorded in that attempt. [pipeline.State.Warnings] lists every warning that still
// stands, from earlier attempts as well.
//
// Write errors are ignored.
type Observer struct {
	mu           sync.Mutex
	w            io.Writer
	root         string
	rollback     bool
	descriptions map[string]string
	// names holds what to call each element that is not called by the last
	// segment of its path.
	names map[string]string
	// attempt is this attempt alone, replayed: it knows which of the
	// warnings recorded in it still stand.
	attempt *pipeline.State
}

// New returns an Observer writing to w.
func New(w io.Writer) *Observer {
	return &Observer{
		w: w, descriptions: map[string]string{}, names: map[string]string{}, attempt: &pipeline.State{},
	}
}

// OnEvent implements [pipeline.Observer].
func (o *Observer) OnEvent(_ context.Context, e pipeline.Event) {
	o.mu.Lock()
	defer o.mu.Unlock()

	indent := strings.Repeat("  ", strings.Count(e.Path, "/"))

	o.replay(e)

	switch e.Kind {
	case pipeline.EventRunStarted, pipeline.EventPlanChanged:
		o.started(e)
	case pipeline.EventRunFinished:
		o.printf("%s %s %s%s%s\n", mark(e.Outcome), e.Path, o.ended(e.Outcome), errorText(e.Error), elapsed(e.DurationMs))
		o.warned()
	case pipeline.EventGroupStarted:
		o.printf("%s▶ %s%s\n", indent, o.name(e.Path), o.description(e.Path))
	case pipeline.EventGroupReset:
		o.printf("%s↺ %s reset: a resume runs it again from the start\n", indent, o.name(e.Path))
	case pipeline.EventStepStarted, pipeline.EventUndoStarted:
		if d := o.description(e.Path); d != "" {
			o.printf("%s· %s%s\n", indent, o.name(e.Path), d)
		}
	case pipeline.EventUndoFinished:
		o.printf("%s%s %s %s%s%s%s\n", indent, mark(e.Outcome), o.name(e.Path), undoText(e.Outcome),
			reasonText(e.Reason), errorText(e.Error), elapsed(e.DurationMs))
	case pipeline.EventGroupFinished, pipeline.EventStepFinished:
		o.printf("%s%s %s%s%s%s\n", indent, mark(e.Outcome), o.name(e.Path), reasonText(e.Reason), errorText(e.Error), elapsed(e.DurationMs))
	case pipeline.EventOutput, pipeline.EventMessage, pipeline.EventWarning, pipeline.EventProgress, pipeline.EventItem, pipeline.EventCustom, pipeline.EventStepRetry:
		o.detail(indent, e.Path, detailText(e))
	case pipeline.EventTargets:
		// One line for the targets a step names, which can be many; their
		// results each have one. A reply is not shown: its result follows.
		if e.ItemStatus == pipeline.ItemPending {
			o.detail(indent, e.Path, eventtext.Count(len(e.Targets), "target")+" pending")
		}
	case pipeline.EventStopRequested:
		o.printf("%s\n", stopText(e))
	case pipeline.EventGateWaiting:
		o.printf("%s⏸ %s%s%s\n", indent, o.name(e.Path), dash(e.Prompt), deadline(e.Deadline))
	case pipeline.EventGateReleased:
		o.printf("%s▶ %s %s\n", indent, o.name(e.Path), releasedText(e))
	case pipeline.EventStepRunning, pipeline.EventValue:
		// Bookkeeping for resume and rollback; nothing for a reader.
	}
}

// replay adds an event to the attempt's state. An attempt is replayed on its
// own, so events are numbered afresh: what matters here is their order.
func (o *Observer) replay(e pipeline.Event) {
	if e.Kind == pipeline.EventRunStarted {
		o.attempt = &pipeline.State{}
	}

	e.V, e.Seq = pipeline.SchemaVersion, o.attempt.LastSeq+1

	_ = o.attempt.Apply(e)
}

// started writes a run's first line, and keeps what it needs of its plan.
func (o *Observer) started(e pipeline.Event) {
	if e.Kind == pipeline.EventPlanChanged {
		o.printf("  ± the plan has changed%s%s\n", listed("added", e.Added), listed("removed", e.Removed))

		return
	}

	o.root = e.Path
	o.rollback = e.Rollback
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
func resumesText(rollback bool, r *pipeline.ResumeInfo) string {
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
	case r.Outcome == pipeline.OutcomeFailed:
		how = "which failed"
	default:
		how = "which was " + string(r.Outcome)
	}

	return fmt.Sprintf("%s after attempt %d, %s", what, r.Attempt, how)
}

// warned writes the warnings recorded in this attempt, after the run's last
// line, one line each.
func (o *Observer) warned() {
	standing := o.attempt.Warnings()
	if len(standing) == 0 {
		return
	}

	o.printf("! %s\n", eventtext.Count(len(standing), "warning"))

	for _, w := range standing {
		path := strings.TrimPrefix(w.Path, o.root+"/")
		if w.Item != "" {
			path += ": " + eventtext.OneLine(w.Item)
		}

		o.printf("  %s%s\n", path, dash(eventtext.OneLine(w.Message)))
	}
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
func stopText(e pipeline.Event) string {
	by := ""

	switch {
	case e.By == eventtext.ByStopAfter:
		by = " after " + e.Who
	case e.Who != "":
		by = " by " + e.Who
	}

	if e.Mode == pipeline.StopCancel {
		return "■ cancel requested" + by + "; running steps are cancelled"
	}

	return "■ stop requested" + by + "; running steps will finish"
}

// releasedText says what released a gate.
func releasedText(e pipeline.Event) string {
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
func detailText(e pipeline.Event) string {
	switch e.Kind { //nolint:exhaustive // Only the kinds shown under a step.
	case pipeline.EventMessage:
		return fmt.Sprintf("[%s] %s", strings.ToUpper(string(e.Level)), e.Message)
	case pipeline.EventWarning:
		return "[WARN] " + e.Message
	case pipeline.EventProgress:
		if e.Total > 0 {
			return fmt.Sprintf("%s (%d/%d)", e.Message, e.Current, e.Total)
		}

		return e.Message
	case pipeline.EventItem:
		// The ID is kept on one line, so it can't be taken for its
		// message's lines, which are written one per line.
		return fmt.Sprintf("%s %s%s", eventtext.OneLine(e.Item), e.ItemStatus, dash(e.Message))
	case pipeline.EventCustom:
		return fmt.Sprintf("[%s] %s", e.Type, e.Data)
	case pipeline.EventStepRetry:
		return fmt.Sprintf("try %d failed%s, retrying", e.Try, errorText(e.Error))
	default:
		return e.Line
	}
}

// detail writes text under a step, named by the step's path below the plan,
// one line per line of text: a line of its own would name no step.
func (o *Observer) detail(indent, path, text string) {
	prefix := indent + "  │ "
	if step := strings.TrimPrefix(path, o.root+"/"); step != "" && step != o.root {
		prefix += step + ": "
	}

	for l := range strings.SplitSeq(text, "\n") {
		o.printf("%s%s\n", prefix, l)
	}
}

func (o *Observer) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(o.w, format, args...)
}

// ended says how an attempt ended. A rollback that passed has run nothing:
// it has rolled the plan back.
func (o *Observer) ended(outcome pipeline.Outcome) string {
	switch {
	case !o.rollback:
		return string(outcome)
	case outcome == pipeline.OutcomePassed:
		return "rolled back"
	default:
		return "rollback " + string(outcome)
	}
}

// capture keeps the plan's descriptions, by path, and the names of the
// elements beneath a parallel group's children.
func (o *Observer) capture(spec *pipeline.NodeSpec) {
	clear(o.descriptions)
	clear(o.names)

	// within is the path of the outermost parallel group around n, if any.
	var walk func(n pipeline.NodeSpec, within string)

	walk = func(n pipeline.NodeSpec, within string) {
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
func (o *Observer) name(path string) string {
	if n, ok := o.names[path]; ok {
		return n
	}

	return name(path)
}

func (o *Observer) description(path string) string {
	return dash(o.descriptions[path])
}

func mark(o pipeline.Outcome) string {
	switch o {
	case pipeline.OutcomePassed:
		return "✓"
	case pipeline.OutcomeSkipped:
		return "⊘"
	case pipeline.OutcomeStopped:
		return "■"
	case pipeline.OutcomeFailed, pipeline.OutcomeCancelled:
		return "✗"
	case pipeline.OutcomeUndone:
		return "↶"
	default:
		return "?"
	}
}

// undoText says what a rollback did with a step.
func undoText(o pipeline.Outcome) string {
	switch o { //nolint:exhaustive // An undo is undone, skipped or failed.
	case pipeline.OutcomeUndone:
		return "undone"
	case pipeline.OutcomeSkipped:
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

func reasonText(r pipeline.Reason) string {
	return dash(string(r))
}

// errorText is what an element's line shows of its error, on that line.
// Only the display changes: the journal keeps the message as it is.
func errorText(e *pipeline.ErrorInfo) string {
	if e == nil {
		return ""
	}

	return dash(eventtext.Error(e))
}

func elapsed(ms int64) string {
	if ms <= 0 {
		return ""
	}

	return fmt.Sprintf(" (%s)", time.Duration(ms)*time.Millisecond)
}
