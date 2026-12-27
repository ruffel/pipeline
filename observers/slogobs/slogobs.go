// Package slogobs writes a run to a [log/slog.Logger], one record an event.
//
// A step that uses a library which logs to a [log/slog.Logger] gives it
// [pipeline.StepContext.Logger], which goes the other way: from a logger
// into the run.
package slogobs

import (
	"context"
	"log/slog"
	"unicode/utf8"

	"github.com/ruffel/pipeline"
)

// DefaultValueLimit is how many bytes of a recorded value, of a custom
// event's data, or of an error's details an [Observer] logs before it
// cuts the rest.
const DefaultValueLimit = 300

// Options chooses what an [Observer] logs beyond the run's lifecycle.
// The zero value logs no output, no progress and no recorded values.
type Options struct {
	// Output logs each line a step writes, at [slog.LevelDebug]. A step that
	// runs a command can write a great deal.
	Output bool
	// Progress logs each progress report, at [slog.LevelDebug]. A step can
	// report progress many times a second.
	Progress bool
	// Values logs what a step recorded with Record, in a value event's
	// "value" attribute. It is off by default because recorded values are
	// not redacted: they are the step's own data, which [pipeline.WithRedactor] does
	// not see. Turn it on only where every recorded value may be logged.
	Values bool
	// ValueLimit is how many bytes of a recorded value, of a custom event's
	// data, or of an error's details are logged. Zero means [DefaultValueLimit]; less than
	// zero means no limit.
	ValueLimit int
}

// Observer writes each event as a record to a [*slog.Logger], for a
// program that already ships its logs somewhere.
//
// A record's time is the event's, not the time it is logged, so a record
// from [pipeline.Follow], or from behind a [pipeline.NewAsyncObserver], says when the event
// happened. Its message is the event's kind, such as "step.finished", except
// for a message, a warning and an output line: their message is the step's
// own text, and their kind is in a "kind" attribute.
//
// The levels:
//
//   - Error: a run, group or step that finished failed or cancelled, an undo
//     that failed, and a failed item.
//   - Warn: a run, group or gate that was stopped, a retry, a warning, a
//     warned item, a warn message and a change of plan.
//   - Debug: step.running, custom events, and output and progress where
//     [Options] turns them on.
//   - Info: everything else.
//
// The handler's own level decides what is written: the observer asks it
// before it builds a record.
//
// Every record has a "run" attribute, the attempt's ID, and a "path", the
// element's, if the event has one. The other attributes are the event's
// fields, under their names in the journal (JOURNAL.md, in the repository)
// written in snake_case, and are left out when the event has nothing to say
// in them, as the journal leaves them out:
//
//   - run.started: attempt, pid, host, forced, rollback, and the attempt it
//     resumes, if any, as resumes_run, resumes_attempt, resumes_rollback,
//     resumes_outcome, resumes_interrupted and resumes_in_flight.
//   - plan.changed: added, removed.
//   - group.started: order.
//   - run.finished, group.finished, step.finished, undo.finished: outcome,
//     reason, skip, ms (always there), and the error's; and on the
//     undo.finished of a step marked [pipeline.StepNode.NoUndo], no_undo, the reason
//     it was given.
//   - step.retry: try, and the error's.
//   - step.running: try.
//   - value: key, and value as JSON where [Options.Values] turns it on.
//   - item: item, item_status, message.
//   - targets: item_status, and targets, the ids. A step's targets are
//     named in one record, at Info, and each that answers has one, at Debug.
//   - progress: key, message, current and total (always there).
//   - output: kind, stream, continued.
//   - message, warning: kind, and a warning's try.
//   - custom: type, and data as JSON.
//   - gate.waiting: prompt, deadline.
//   - gate.released: by, who, uid, policy.
//   - stop.requested: mode, by, who, uid.
//
// An error, on whatever event has one, failed items included, is "error",
// its message; "error_kind", such as "timeout"; "error_stack", a panic's
// stack; "error_code", from an [pipeline.ErrorCoder]; "error_permanent", true for a
// [pipeline.PermanentError]; and "error_details", the [pipeline.ErrorDetailer]'s details as
// JSON, cut to [Options.ValueLimit] bytes as custom data is. Details
// are logged by default because they are recorded redacted, and the limit
// keeps a record small: they can be up to [pipeline.MaxErrorDetailsBytes].
//
// It never logs what redaction passes over: an attempt's plan, inputs and
// run data, an item's data, or a recorded value unless
// [Options.Values] says to. Messages, output, errors and custom data
// reach observers already redacted. Nor does it log a run.started's
// fingerprint, inputsDigest or inputsChanged: the first two only identify
// the plan and the inputs, for comparing attempts, and the JSON pointers of
// inputsChanged can hold the inputs' own data, such as a map's keys.
//
// Records are written on the goroutine that calls OnEvent: on the run's, as
// for every observer. Put the observer behind a [pipeline.NewAsyncObserver] if its
// handler can block, such as one that writes to a socket. An Observer
// keeps nothing between events, so one can serve several runs at once. An
// error from the handler is ignored: observers don't fail runs.
type Observer struct {
	logger *slog.Logger
	opts   Options
}

// New returns an Observer writing to logger, as opts say. A
// nil logger writes to [slog.Default], as it is at each event.
func New(logger *slog.Logger, opts Options) *Observer {
	if opts.ValueLimit == 0 {
		opts.ValueLimit = DefaultValueLimit
	}

	return &Observer{logger: logger, opts: opts}
}

// OnEvent implements [pipeline.Observer].
func (o *Observer) OnEvent(ctx context.Context, e pipeline.Event) {
	if !o.wanted(e.Kind) {
		return
	}

	logger := o.logger
	if logger == nil {
		logger = slog.Default()
	}

	h := logger.Handler()
	level := slogLevel(e)

	if !h.Enabled(ctx, level) {
		return
	}

	r := slog.NewRecord(e.TS, level, slogMessage(e), 0)
	r.AddAttrs(o.attrs(e)...)

	_ = h.Handle(ctx, r)
}

// wanted reports whether events of kind k are logged at all.
func (o *Observer) wanted(k pipeline.EventKind) bool {
	switch k { //nolint:exhaustive // Only these are left out.
	case pipeline.EventOutput:
		return o.opts.Output
	case pipeline.EventProgress:
		return o.opts.Progress
	default:
		return true
	}
}

// slogLevel is the level of e's record.
func slogLevel(e pipeline.Event) slog.Level {
	switch e.Kind {
	case pipeline.EventRunFinished, pipeline.EventGroupFinished, pipeline.EventStepFinished, pipeline.EventUndoFinished:
		return slogOutcomeLevel(e.Outcome)
	case pipeline.EventItem:
		return slogItemLevel(e.ItemStatus)
	case pipeline.EventTargets:
		return slog.LevelInfo
	case pipeline.EventMessage:
		if e.Level == pipeline.LevelWarn {
			return slog.LevelWarn
		}

		return slog.LevelInfo
	case pipeline.EventStepRetry, pipeline.EventWarning, pipeline.EventPlanChanged:
		return slog.LevelWarn
	case pipeline.EventStepRunning, pipeline.EventOutput, pipeline.EventProgress, pipeline.EventCustom:
		return slog.LevelDebug
	case pipeline.EventRunStarted, pipeline.EventGroupStarted, pipeline.EventGroupReset, pipeline.EventStepStarted, pipeline.EventGateWaiting,
		pipeline.EventGateReleased, pipeline.EventValue, pipeline.EventStopRequested, pipeline.EventUndoStarted:
		return slog.LevelInfo
	default:
		return slog.LevelInfo
	}
}

// slogOutcomeLevel is the level of an element finishing with o.
func slogOutcomeLevel(o pipeline.Outcome) slog.Level {
	switch o {
	case pipeline.OutcomeFailed, pipeline.OutcomeCancelled:
		return slog.LevelError
	case pipeline.OutcomeStopped:
		return slog.LevelWarn
	case pipeline.OutcomePassed, pipeline.OutcomeSkipped, pipeline.OutcomeUndone:
		return slog.LevelInfo
	default:
		return slog.LevelInfo
	}
}

// slogItemLevel is the level of an item with status s.
func slogItemLevel(s pipeline.ItemStatus) slog.Level {
	switch s {
	case pipeline.ItemFailed:
		return slog.LevelError
	case pipeline.ItemWarned:
		return slog.LevelWarn
	case pipeline.ItemPassed, pipeline.ItemSkipped, pipeline.ItemPending:
		return slog.LevelInfo
	default:
		return slog.LevelInfo
	}
}

// slogMessage is the message of e's record: the step's own text for a
// message, a warning and an output line, and otherwise the event's kind.
func slogMessage(e pipeline.Event) string {
	switch e.Kind { //nolint:exhaustive // The rest are named by their kind.
	case pipeline.EventMessage, pipeline.EventWarning:
		return e.Message
	case pipeline.EventOutput:
		return e.Line
	default:
		return string(e.Kind)
	}
}

// attrs returns the attributes of e's record.
func (o *Observer) attrs(e pipeline.Event) []slog.Attr {
	a := slogAttrs{slog.String("run", e.Run)}
	a.str("path", e.Path)

	switch e.Kind {
	case pipeline.EventRunStarted:
		a = append(a, slog.Int("attempt", e.Attempt), slog.Int("pid", e.PID))
		a.str("host", e.Host)
		a.flag("forced", e.Forced)
		a.flag("rollback", e.Rollback)
		a.resumes(e.Resumes)
	case pipeline.EventPlanChanged:
		a.list("added", e.Added)
		a.list("removed", e.Removed)
	case pipeline.EventGroupStarted:
		a.list("order", e.Order)
	case pipeline.EventRunFinished, pipeline.EventGroupFinished, pipeline.EventStepFinished, pipeline.EventUndoFinished:
		a.str("outcome", string(e.Outcome))
		a.str("reason", string(e.Reason))
		a.str("skip", string(e.Skip))
		a.str("no_undo", e.NoUndo)
		a = append(a, slog.Int64("ms", e.DurationMs))
	case pipeline.EventStepRetry, pipeline.EventStepRunning:
		// A retry always has one. A step.running written before v0.11.0
		// has none.
		a.num("try", e.Try)
	case pipeline.EventValue:
		a.str("key", e.Key)

		if o.opts.Values {
			a.str("value", slogCut(string(e.Value), o.opts.ValueLimit))
		}
	case pipeline.EventItem:
		a.str("item", e.Item)
		a.str("item_status", string(e.ItemStatus))
		a.str("message", e.Message)
	case pipeline.EventTargets:
		a.str("item_status", string(e.ItemStatus))
		a.list("targets", e.Targets)
	case pipeline.EventProgress:
		a.str("key", e.Key)
		a.str("message", e.Message)
		a = append(a, slog.Int("current", e.Current), slog.Int("total", e.Total))

		if !e.Started.IsZero() {
			a = append(a, slog.Time("started", e.Started))
		}
	case pipeline.EventOutput, pipeline.EventMessage, pipeline.EventWarning:
		a.text(e)
		a.num("try", e.Try) // Only a warning has one.
	case pipeline.EventCustom:
		a.str("type", e.Type)
		a.str("data", slogCut(string(e.Data), o.opts.ValueLimit))
	case pipeline.EventGateWaiting, pipeline.EventGateReleased, pipeline.EventStopRequested:
		a.gate(e)
	case pipeline.EventGroupReset, pipeline.EventStepStarted, pipeline.EventUndoStarted:
	}

	a.err(e.Error, o.opts.ValueLimit)

	return a
}

// slogAttrs collects a record's attributes, leaving out those with nothing
// in them.
type slogAttrs []slog.Attr

func (a *slogAttrs) str(key, v string) {
	if v != "" {
		*a = append(*a, slog.String(key, v))
	}
}

func (a *slogAttrs) num(key string, v int) {
	if v != 0 {
		*a = append(*a, slog.Int(key, v))
	}
}

func (a *slogAttrs) flag(key string, v bool) {
	if v {
		*a = append(*a, slog.Bool(key, v))
	}
}

func (a *slogAttrs) list(key string, v []string) {
	if len(v) > 0 {
		*a = append(*a, slog.Any(key, v))
	}
}

// text adds the kind of an event whose message is its text, and an output
// line's stream.
func (a *slogAttrs) text(e pipeline.Event) {
	*a = append(*a, slog.String("kind", string(e.Kind)))
	a.str("stream", e.Stream)
	a.flag("continued", e.Continued)
}

// resumes adds the attempt that a run.started's attempt carries on from, if
// any.
func (a *slogAttrs) resumes(r *pipeline.ResumeInfo) {
	if r == nil {
		return
	}

	*a = append(*a, slog.String("resumes_run", r.Run), slog.Int("resumes_attempt", r.Attempt))
	a.flag("resumes_rollback", r.Rollback)
	a.str("resumes_outcome", string(r.Outcome))
	a.flag("resumes_interrupted", r.Interrupted)
	a.list("resumes_in_flight", r.InFlight)
}

// gate adds what a gate waits for and what released it, and who asked a
// run to stop.
func (a *slogAttrs) gate(e pipeline.Event) {
	a.str("prompt", e.Prompt)

	if !e.Deadline.IsZero() {
		*a = append(*a, slog.Time("deadline", e.Deadline))
	}

	a.str("mode", string(e.Mode))
	a.str("by", e.By)
	a.str("who", e.Who)

	if e.UID != nil {
		*a = append(*a, slog.Int("uid", *e.UID))
	}

	a.str("policy", string(e.Policy))
}

// err adds an error's attributes, with its details cut to limit bytes.
func (a *slogAttrs) err(e *pipeline.ErrorInfo, limit int) {
	if e == nil {
		return
	}

	*a = append(*a, slog.String("error", e.Message))
	a.str("error_kind", string(e.Kind))
	a.str("error_stack", e.Stack)
	a.str("error_code", e.Code)
	a.flag("error_permanent", e.Permanent)
	a.str("error_details", slogCut(string(e.Details), limit))
}

// slogCut returns s cut to at most limit bytes, without splitting a
// character, and marked with "…" if anything was cut. A limit below zero
// keeps all of s.
func slogCut(s string, limit int) string {
	if limit < 0 || len(s) <= limit {
		return s
	}

	n := limit
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}

	return s[:n] + "…"
}
