package pipeline

import (
	"encoding/json"
	"slices"
	"time"
)

// SchemaVersion is the newest journal format this package reads and writes.
// Readers accept every version up to their own and refuse newer ones.
//
// Each attempt is written in the oldest version that says everything about
// it, so a journal that uses nothing newer stays readable by older releases:
//
//   - 1 is an attempt whose plan has no [GroupNode.DrainOnStop] group.
//   - 2 is an attempt whose plan has one. Its events are those of version
//     1. The number is there for programs built before the option existed:
//     they refuse the journal, where they would otherwise resume it with a
//     plan that a stop can cut short in the middle of such a group.
//   - 3 is an attempt whose plan has a [GroupNode.OrderFrom] group, or that
//     carries on in an order such a group has settled. The start of the
//     group carries the order its children run in. Programs built before
//     the option existed refuse the journal, where they would otherwise
//     resume the group in the plan's own order.
//   - 4 is a rollback with a step marked [StepNode.NoUndo] to reach. The
//     step's undo.finished carries [Event.NoUndo], and once the rollback
//     passes the step goes back to never started. Programs built before
//     that refuse the journal, where they would otherwise take the step as
//     still done, and a later run would skip it although another step's
//     Undo has taken its work back.
//
// Readers ignore event kinds and fields they don't know. So a new kind or
// field that only informs viewers, which an older reader can pass over
// without getting a run's state wrong, keeps the version. One that changes
// what [Replay] computes, or that an older writer must not carry on from
// without honouring, needs a new version, so that older programs refuse the
// journal instead of misreading it.
const SchemaVersion = schemaExpand

// The schema versions. An event with none set is written as the first.
const (
	schemaBase   = 1
	schemaDrain  = 2
	schemaOrder  = 3
	schemaNoUndo = 4
	// schemaExpand is an attempt whose plan has an Expand element: its
	// group.started carries the group it was built into.
	schemaExpand = 5
)

// EventKind says what an [Event] records.
type EventKind string

// The kinds of event. Lifecycle kinds are durable: the journal stores them
// before any observer sees them, and a run stops if it cannot. The rest are
// best-effort, and a crash can lose the last of them.
const (
	EventRunStarted  EventKind = "run.started"
	EventRunFinished EventKind = "run.finished"

	EventGroupStarted  EventKind = "group.started"
	EventGroupFinished EventKind = "group.finished"
	// EventGroupReset records a group's recovery handler starting: everything
	// in the group goes back to never started. See
	// [GroupNode.RecoverOnFailure].
	EventGroupReset EventKind = "group.reset"

	EventStepStarted EventKind = "step.started"
	// EventStepRunning records that Check found the work not done and Run is
	// about to be called: by each try that calls it, with the try's number.
	// Rollback uses it to tell which steps changed anything.
	EventStepRunning  EventKind = "step.running"
	EventStepFinished EventKind = "step.finished"

	// EventGateWaiting records a gate starting to wait, with its deadline.
	EventGateWaiting EventKind = "gate.waiting"
	// EventGateReleased records what released a gate: an approval, or its
	// timeout under the policy given. A gate a stop interrupts is not
	// released.
	EventGateReleased EventKind = "gate.released"

	// EventValue is a value recorded by a step with Record.
	EventValue EventKind = "value"
	// EventItem is a step's result for one target.
	EventItem EventKind = "item"
	// EventTargets declares targets of a step that have no result yet, as
	// [ItemPending], or marks them [ItemAnswered]: they have replied, and
	// their results are still to be recorded. See [StepContext.NewItems].
	EventTargets EventKind = "targets"
	// EventWarning is something a step recorded as wrong that did not fail
	// it, with RecordWarning. Unlike a message it is durable, and replayed
	// into the state.
	EventWarning EventKind = "warning"

	EventOutput   EventKind = "output"
	EventProgress EventKind = "progress"
	EventMessage  EventKind = "message"
	EventCustom   EventKind = "custom"
	// EventStepRetry records a failed try that will be retried.
	EventStepRetry EventKind = "step.retry"

	// EventPlanChanged records that the attempt was given a plan of a
	// different shape from the one before it, under [WithPlanChange]: the
	// paths it added and removed. It follows the attempt's run.started.
	EventPlanChanged EventKind = "plan.changed"

	// EventStopRequested records that the run was asked to stop.
	EventStopRequested EventKind = "stop.requested"

	// EventUndoStarted and EventUndoFinished record a rollback undoing a
	// step. See [Rollback].
	EventUndoStarted  EventKind = "undo.started"
	EventUndoFinished EventKind = "undo.finished"
)

// Durable reports whether events of this kind must be stored before the run
// moves on.
func (k EventKind) Durable() bool {
	switch k {
	case EventRunStarted, EventRunFinished, EventGroupStarted, EventGroupFinished, EventGroupReset,
		EventStepStarted, EventStepRunning, EventStepFinished, EventValue, EventItem, EventTargets, EventWarning,
		EventStopRequested, EventGateWaiting, EventGateReleased, EventUndoStarted, EventUndoFinished, EventPlanChanged:
		return true
	case EventOutput, EventProgress, EventMessage, EventCustom, EventStepRetry:
		return false
	default:
		return true
	}
}

// Outcome is how a run, group or step finished.
type Outcome string

// The outcomes.
const (
	OutcomePassed    Outcome = "passed"
	OutcomeSkipped   Outcome = "skipped"
	OutcomeFailed    Outcome = "failed"
	OutcomeStopped   Outcome = "stopped"
	OutcomeCancelled Outcome = "cancelled"
	// OutcomeUndone is a step a rollback undid.
	OutcomeUndone Outcome = "undone"
)

// Reason explains a skipped or recovered outcome.
type Reason string

// The reasons.
const (
	// ReasonDone means Check reported the work already done, and Run was not
	// called.
	ReasonDone Reason = "done"
	// ReasonEarlierAttempt means the step passed in an earlier attempt and was
	// trusted without checking.
	ReasonEarlierAttempt Reason = "earlier-attempt"
	// ReasonRecovered means Check found done the work of a Run that had been
	// interrupted or had failed.
	ReasonRecovered Reason = "recovered"
	// ReasonSettled means the group finished and passed in an earlier attempt.
	ReasonSettled Reason = "settled"
	// ReasonGroupSkipped means a step in the element's group returned
	// ErrSkipGroup before the element started.
	ReasonGroupSkipped Reason = "group-skipped"
	// ReasonRunSkipped means a step returned ErrSkipRun before the element
	// started.
	ReasonRunSkipped Reason = "run-skipped"
	// ReasonNoUndo means a rollback did not undo a step because the step
	// has no Undo. Unless the step is marked [StepNode.NoUndo], which its
	// undo.finished says in [Event.NoUndo], the step is left as it was.
	ReasonNoUndo Reason = "no-undo"
	// ReasonCondition means the element's SkipWhen condition skipped it
	// before it started. See [StepNode.SkipWhen].
	ReasonCondition Reason = "condition"
)

// Skip is the flow control a step's Run returned: [ErrSkipGroup] or
// [ErrSkipRun]. It is recorded on the step's step.finished event, so a
// resumed run can apply it again without running the step.
type Skip string

// The skips.
const (
	SkipGroup Skip = "skip-group"
	SkipRun   Skip = "skip-run"
)

// ErrorKind classifies an error recorded in an [Event].
type ErrorKind string

// The error kinds.
const (
	ErrorPlain     ErrorKind = "error"
	ErrorCancelled ErrorKind = "cancelled"
	ErrorTimeout   ErrorKind = "timeout"
	ErrorPanic     ErrorKind = "panic"
	// ErrorDeclined is a gate that timed out under [TimeoutDecline].
	ErrorDeclined ErrorKind = "declined"
)

// ErrorInfo is an error as data, the same in the journal, in observers and in
// viewers in other processes.
//
// Code and Details are the error's own, from an [ErrorCoder] and an
// [ErrorDetailer] it is or wraps. They are looked for separately, so an
// error can have one without the other, and a wrapper can add a code to an
// error that has details. Each is looked for as [errors.As] looks: the error
// itself first, then what it wraps, depth first, and the errors of an
// [errors.Join] in order. The first that gives one decides, so an error
// closer to the outside wins over one it wraps. An empty code or nil details
// count as none, and the search goes on; a code or details that can't be
// recorded, or an ErrorCode or ErrorDetails that panics, leave the failure
// recorded without one. The run then says why, in a [LevelWarn] message at
// the event's path just before it, such as "error code dropped: not a valid
// code (...)" or "error details dropped: would show an input secret". The
// message never holds the code or the details themselves.
//
// The search stops at a [*StepError]. A group's error and a run's join their
// failed steps', which record their codes and details on their own events:
// a group.finished or run.finished has a code, details or Permanent only
// from an error of its own, such as a group's failure to settle its order.
type ErrorInfo struct {
	Kind    ErrorKind `json:"kind"`
	Message string    `json:"message"`
	// Stack is the goroutine stack of a panic.
	Stack string `json:"stack,omitempty"`
	// Code is the error's own code, from an [ErrorCoder] it is or wraps.
	Code string `json:"code,omitempty"`
	// Details are the error's own details, as JSON, from an
	// [ErrorDetailer] it is or wraps, and empty if it has none.
	Details DetailsJSON `json:"details,omitempty"`
	// Permanent marks an error that is or wraps a [*PermanentError]: the
	// step was not tried again.
	Permanent bool `json:"permanent,omitempty"`

	// Why the error's code or details were left out, until the event is
	// written and a message says so.
	codeDropped, detailsDropped string
}

// ResumeInfo is the attempt that a run.started's attempt carries on from: the
// one before it, which did not pass. A run resumes it, and a rollback undoes
// what it left, or finishes it if it was a rollback too. It is on the event,
// for an observer that sees only the new attempt, and is what [State] says of
// that attempt as the attempt began: [AttemptState.Outcome] and
// [AttemptState.InFlight]. Replay takes no notice of it, and a journal
// written before it existed replays the same.
type ResumeInfo struct {
	// Run and Attempt identify the attempt before.
	Run     string `json:"run"`
	Attempt int    `json:"attempt"`
	// Rollback marks an attempt made by [Rollback].
	Rollback bool `json:"rollback,omitempty"`
	// Outcome is how the attempt ended: [OutcomeFailed], [OutcomeStopped]
	// or [OutcomeCancelled]. It is empty if the attempt was interrupted.
	Outcome Outcome `json:"outcome,omitempty"`
	// Interrupted means the attempt never finished: its process died, or
	// could no longer write the journal, so it has no run.finished.
	Interrupted bool `json:"interrupted,omitempty"`
	// InFlight are the steps and gates an interrupted attempt had started
	// and not finished, by path, in the order it started them, and for a
	// rollback the steps whose Undo it had started: what it was in the
	// middle of when it stopped. An attempt that ended has none.
	InFlight []string `json:"inFlight,omitempty"`
}

// resumeInfo returns what an attempt made against a journal that stands at
// prev carries on from: the attempt before it, if that one did not pass. A
// forced attempt starts over, and carries on from nothing.
func resumeInfo(prev *State, forced bool) *ResumeInfo {
	n := len(prev.Attempts)
	if forced || n == 0 {
		return nil
	}

	last := prev.Attempts[n-1]
	if last.Outcome == OutcomePassed {
		return nil
	}

	return &ResumeInfo{
		Run: last.Run, Attempt: last.Attempt, Rollback: last.Rollback,
		Outcome: last.Outcome, Interrupted: last.Outcome == "", InFlight: slices.Clone(last.InFlight),
	}
}

// Level is the severity of a message event.
type Level string

// The message levels.
const (
	LevelInfo Level = "info"
	LevelWarn Level = "warn"
)

// ItemStatus is a step's result for one target, or, for a target that has
// none yet, [ItemPending] or [ItemAnswered].
type ItemStatus string

// The item statuses.
const (
	ItemPassed  ItemStatus = "passed"
	ItemFailed  ItemStatus = "failed"
	ItemSkipped ItemStatus = "skipped"
	// ItemWarned is a target that passed with something wrong, which the
	// item's message says. [State.Warnings] lists it.
	ItemWarned ItemStatus = "warned"

	// ItemPending is a target a step declared with [StepContext.NewItems],
	// and that has had no result since. It is not a result: a step records
	// none with [StepContext.Item], and only a targets event carries it.
	ItemPending ItemStatus = "pending"
	// ItemAnswered is a target that has replied, as [Items.Answered]
	// marks it, and whose result is not recorded yet. It is not a result
	// either.
	ItemAnswered ItemStatus = "answered"
)

// Event is one line of the journal, and what observers receive. Which fields
// are set depends on Kind: JOURNAL.md, in the repository, lists them for each
// kind, with the values they take.
type Event struct {
	V    int       `json:"v"`
	Seq  int64     `json:"seq"`
	TS   time.Time `json:"ts"`
	Kind EventKind `json:"kind"`
	// Run identifies the attempt that wrote the event.
	Run  string `json:"run,omitempty"`
	Path string `json:"path,omitempty"`

	// run.started.
	Attempt     int       `json:"attempt,omitempty"`
	Plan        *NodeSpec `json:"plan,omitempty"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	// Inputs is what the attempt was given with WithInputs, with every
	// Secret left out. InputsDigest identifies it: a hash of Inputs without
	// its null and empty members.
	Inputs       json.RawMessage `json:"inputs,omitempty"`
	InputsDigest string          `json:"inputsDigest,omitempty"`
	// InputsChanged are the JSON pointers of the inputs that differ from the
	// attempt before, when a resume accepted a change. The values are in
	// Inputs, here and on that attempt's run.started.
	InputsChanged []string `json:"inputsChanged,omitempty"`
	// Forced marks an attempt made with Force.
	Forced bool `json:"forced,omitempty"`
	// Rollback marks an attempt made by [Rollback].
	Rollback bool `json:"rollback,omitempty"`
	// Resumes is the attempt before this one, when that one did not pass:
	// how it ended, and what it was in the middle of if it was interrupted.
	// It is nil on a first attempt, after one that passed, and on a forced
	// attempt, which starts over. See [ResumeInfo].
	Resumes *ResumeInfo `json:"resumes,omitempty"`
	// PID and Host say which process wrote the run.
	PID  int    `json:"pid,omitempty"`
	Host string `json:"host,omitempty"`

	// plan.changed: the paths the attempt's plan has that the one before it
	// did not, and the paths it no longer has, each in plan order.
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`

	// group.started: the names of the group's children in the order they
	// run in, for a group made with OrderFrom.
	Order []string `json:"order,omitempty"`
	// Expanded is the group an Expand element was built into, on its
	// group.started, and ExpandValue the recorded value it was built from.
	Expanded    *NodeSpec       `json:"expanded,omitempty"`
	ExpandValue json.RawMessage `json:"expandValue,omitempty"`

	// *.finished and step.retry. Error is on a failed item too, when it was
	// recorded with Items.Add or Items.AddWith. Try is on step.running and
	// a step's warning too: the try that called Run, or that recorded the
	// warning.
	Outcome    Outcome    `json:"outcome,omitempty"`
	Reason     Reason     `json:"reason,omitempty"`
	Skip       Skip       `json:"skip,omitempty"`
	Error      *ErrorInfo `json:"error,omitempty"`
	DurationMs int64      `json:"ms,omitempty"`
	Try        int        `json:"try,omitempty"`
	// NoUndo is on the undo.finished of a step marked [StepNode.NoUndo]:
	// the reason it was given. Another step's Undo takes the step's work
	// back, so once the rollback passes, the step goes back to never
	// started, as one undone does.
	NoUndo string `json:"noUndo,omitempty"`

	// value and progress.
	Key   string          `json:"key,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`

	// item, targets, message and progress.
	// Item and ItemStatus are an item event's target and its result.
	// Targets are a targets event's, and ItemStatus is then what they are:
	// ItemPending or ItemAnswered.
	Item       string     `json:"item,omitempty"`
	ItemStatus ItemStatus `json:"itemStatus,omitempty"`
	Targets    []string   `json:"targets,omitempty"`
	Level      Level      `json:"level,omitempty"`
	Message    string     `json:"message,omitempty"`
	Current    int        `json:"current,omitempty"`
	Total      int        `json:"total,omitempty"`
	// Started is when the step first reported progress on the task named
	// Key: every progress event of the task carries it.
	Started time.Time `json:"started,omitzero"`

	// output. Continued marks every piece of a split long line but the first.
	Stream    string `json:"stream,omitempty"`
	Line      string `json:"line,omitempty"`
	Continued bool   `json:"continued,omitempty"`

	// custom, and an item recorded with ItemWith: the step's own data. On
	// run.started, what the attempt was given with WithRunData.
	Type string          `json:"type,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`

	// gate.waiting: what the gate asks, and when it times out, if it does.
	Prompt   string    `json:"prompt,omitempty"`
	Deadline time.Time `json:"deadline,omitzero"`
	// gate.released: the timeout policy applied, if it timed out. By and Who
	// below say what released it otherwise.
	Policy TimeoutPolicy `json:"policy,omitempty"`

	// stop.requested and gate.released: how the run was asked to stop, how,
	// and by whom. UID is the user that owned a control file's request.
	Mode StopMode `json:"mode,omitempty"`
	By   string   `json:"by,omitempty"`
	Who  string   `json:"who,omitempty"`
	UID  *int     `json:"uid,omitempty"`
}
