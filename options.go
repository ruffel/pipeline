package pipeline

import (
	"context"
	"time"
)

// Observer receives every event after the journal has stored it. Calls are
// serialised, in journal order, from the goroutine that wrote the event, so
// an observer that blocks stalls the run. Put one that can block for long,
// such as one writing to a socket or a pipe, behind a [NewAsyncObserver]. A
// view of the run on its own terminal is usually called directly, and has to
// be beside a [StdinApprover], so a gate's line is written before its
// question.
//
// A panic in OnEvent is recovered. That observer receives nothing more, and a
// warning is recorded.
//
// An observer that delivers events later, on a goroutine of its own, should
// also be a [Flusher].
type Observer interface {
	OnEvent(ctx context.Context, e Event)
}

// Flusher is an [Observer] that delivers events after OnEvent returns, such
// as an [AsyncObserver]. [Run] and [Rollback] call Flush on each such
// observer after the attempt's last event, and wait for it before they
// return, for up to the time [WithFlushTimeout] gives. [Follow] does the same
// before it returns.
//
// Flush waits until the events it was given have been delivered, or ctx is
// done. An observer that hands events to another observer which is itself a
// Flusher must flush that one too before it returns, as [AsyncObserver]
// does; Run flushes only the observers it was given. The observer must keep
// taking events afterwards: it may serve another run. Its error, and a
// panic, are ignored.
type Flusher interface {
	Flush(ctx context.Context) error
}

// DefaultFlushTimeout is how long [Run], [Rollback] and [Follow] wait in all
// for observers to flush. A healthy observer catches up far sooner; the
// limit is there so a stuck one cannot keep the run's result from its caller.
const DefaultFlushTimeout = 5 * time.Second

// ObserverFunc adapts a function to [Observer].
type ObserverFunc func(ctx context.Context, e Event)

// OnEvent implements [Observer] by calling f.
func (f ObserverFunc) OnEvent(ctx context.Context, e Event) {
	f(ctx, e)
}

// Clock tells the time and waits. The default is the system clock; tests can
// supply their own. A run's timeouts, backoffs and heartbeats are timed on
// it, and a step tells the time and waits on it with [StepContext.Now] and
// [StepContext.Sleep].
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

// Option configures [Run] and [Rollback]. A nil Option is ignored.
type Option func(*config)

type config struct {
	observers []Observer
	// data is what the attempt was given with WithRunData.
	data         any
	clock        Clock
	force        bool
	redact       func(string) string
	inputs       any
	newInputs    bool
	strictUndo   bool
	planChange   bool
	stopper      *Stopper
	controlPoll  time.Duration
	flushTimeout time.Duration

	// stopAfter is the path WithStopAfter was given, if it was.
	stopAfter *string

	// outputBudget is MaxStepOutput, except in tests.
	outputBudget int

	// workEnded, set only by tests, is called once the work has ended and the
	// watchers have stopped, before the run's last look for requests.
	workEnded func()
}

// newConfig returns the defaults with opts applied, leaving out nil ones.
func newConfig(opts []Option) config {
	cfg := config{clock: systemClock{}, outputBudget: MaxStepOutput}

	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}

	if cfg.controlPoll <= 0 {
		cfg.controlPoll = DefaultControlPoll
	}

	if cfg.flushTimeout == 0 {
		cfg.flushTimeout = DefaultFlushTimeout
	}

	return cfg
}

// WithObservers adds observers to the run. Nil observers are ignored. Before
// the attempt returns, it waits for those that are a [Flusher], such as an
// [AsyncObserver], to deliver what they were given.
func WithObservers(observers ...Observer) Option {
	return func(c *config) {
		for _, o := range observers {
			if o != nil {
				c.observers = append(c.observers, o)
			}
		}
	}
}

// WithFlushTimeout sets how long the attempt waits in all, after its last
// event, for observers that are a [Flusher] to catch up. Zero means
// [DefaultFlushTimeout]; less than zero means it does not wait. The wait
// does not end when the run's context is cancelled: a cancelled run's last
// events matter most.
func WithFlushTimeout(d time.Duration) Option {
	return func(c *config) {
		c.flushTimeout = d
	}
}

// MaxRunDataBytes caps the encoded data an attempt is given with
// [WithRunData].
const MaxRunDataBytes = 64 << 10

// WithRunData records v with the attempt: data about this attempt for
// whoever reads the journal, such as the layout of a cluster that a viewer
// draws before any step has reported. It is encoded as JSON and stored in
// the attempt's run.started event, and [AttemptState] returns it as Data.
//
// Unlike [WithInputs] it binds nothing. Each attempt has its own: a later
// one may be given other data, or none, and nothing compares the two. It is
// no part of the inputs or of the plan's fingerprint, and steps are not
// given it.
//
// [Run] returns an error, and starts no attempt, if v can't be encoded or is
// larger than [MaxRunDataBytes]. Strings in it are redacted, as a message
// is, and a [Secret] is recorded as null. Nil is no data. Run refuses, with
// an error matching [ErrSecretRecorded], data that holds the value of an
// input Secret where redaction does not reach, in an object's key or a
// number.
func WithRunData(v any) Option {
	return func(c *config) {
		c.data = v
	}
}

// Force runs the whole plan again, whatever the journal says: nothing is
// skipped because an earlier attempt did it, and a journal whose latest attempt
// passed is accepted. Check still decides whether each Run is needed, so an
// Effect step with no Check has its Run called again. Values recorded by
// earlier attempts stay readable. The attempt is recorded as forced, and later
// attempts resume from it alone: what was done before a forced attempt no
// longer counts, even if the forced attempt failed before redoing it.
func Force() Option {
	return func(c *config) {
		c.force = true
	}
}

// WithInputs records v as the run's inputs: the answers, flags, defaults and
// discovery results the plan was built from. It is encoded as JSON and
// stored with the attempt, so a later resume can read it back with
// [DecodeInputsOf] and build the same plan without asking again.
//
// Fields of type [Secret] are never stored, and the values of those secrets
// are masked wherever they appear in what steps write.
//
// A resume must be given the same inputs: if they differ from the latest
// attempt's, [Run] returns [ErrInputsChanged] unless [WithNewInputs] is
// given. Secrets are not part of the comparison, and nor is the difference
// between a field that is null, empty, or left out.
func WithInputs(v any) Option {
	return func(c *config) {
		c.inputs = v
	}
}

// WithNewInputs lets a resume go ahead with inputs that differ from the
// latest attempt's, whatever has used them. The new inputs are recorded
// with the new attempt, and so are the fields that changed: see
// [AttemptState.InputsChanged].
//
// Work already done under the old inputs is not done again for the new ones.
// So a tool that lets an operator correct an input decides first whether it
// is too late to, from [Journal.State]: what the latest attempt was given,
// with [DecodeInputsOf], and which steps have run, with [State.Element].
// Nothing can come between that and the attempt, because a journal is held
// from the time it is opened until it is closed.
func WithNewInputs() Option {
	return func(c *config) {
		c.newInputs = true
	}
}

// WithPlanChange lets [Run] and [Rollback] go ahead with a plan whose shape
// differs from the one the journal's latest attempt used, instead of
// refusing it with [ErrPlanChanged]. It is for a fixed build of a tool
// resuming the operation the broken build left unfinished.
//
// Elements are matched by path, which is their identity:
//
//   - An element in both plans keeps its record. If its kind differs, the
//     attempt is refused with an error that matches ErrPlanChanged and names
//     it: what a passed outcome means depends on the kind.
//   - An element only in the new plan has never started. If it is inside a
//     group that had settled, the group is no longer settled, so a resume
//     enters it and runs the new element. The group's other steps are
//     treated as on any resume.
//   - An element only in the old plan keeps its record, and the values it
//     recorded stay readable. It is listed in [State.Removed]. A later plan
//     that puts it back carries on from that record, so it must have the
//     kind it had.
//
// A step that moved to another path is one removed and one added.
//
// A group that has settled an order, as a [GroupNode.OrderFrom] group does,
// must still have the children the order names, whether or not the plan
// still has the option. An attempt whose plan adds one, or no longer has
// one, is refused with an error that matches ErrPlanChanged and names the
// group.
//
// A rollback can't undo a removed step, because its Undo went with it. If
// such a step ran and had an Undo, Rollback refuses with an error that
// matches ErrPlanChanged and names it.
//
// The attempt records the new plan, and a [EventPlanChanged] event listing
// what was added and removed. Later attempts compare with the new plan, so
// they need no option unless the plan changes again. A journal whose latest
// attempt passed is still complete: adding a step does not reopen it.
func WithPlanChange() Option {
	return func(c *config) {
		c.planChange = true
	}
}

// WithStrictUndo makes [Rollback] refuse a journal, before it undoes
// anything, if a step it would reach has no Undo. Without it, such a step is
// recorded as skipped with [ReasonNoUndo] and the rollback can still pass,
// leaving that step's work in place. The error matches [ErrNoUndo] and names
// every such step. A step marked [StepNode.NoUndo], whose work another
// step's Undo takes back, is not refused: it is recorded as skipped, and
// goes back to never started once the rollback passes, as without the
// option. [Run] ignores the option.
func WithStrictUndo() Option {
	return func(c *config) {
		c.strictUndo = true
	}
}

// WithRedactor sets a function that removes secrets from text. It is applied to
// every message, output line, error message and panic stack, and to every
// string inside the data of a custom event, an item or [WithRunData], before
// the event is written to the journal or given to an observer. So secrets a
// step prints never reach either.
//
// Every error [Run] returns carries a redacted message too, and still
// unwraps to the original error.
//
// Output is redacted a line at a time, before a long line is split into
// pieces. A line of [MaxRedactLine] bytes or more is replaced by a notice.
//
// Names, paths, labels, item IDs and recorded values are not redacted: they
// must simply never be secret. The function is not used to check them:
// [StepContext.Record] and [StepContext.Item] refuse only the values of
// input secrets, which the run knows.
//
// The function is given text as it is written. A secret in another form,
// such as URL-encoded or escaped inside a JSON string, is caught only if
// the function looks for that form too. In the data of an event it is given
// each string decoded, but not the keys of objects, which are kept as they
// are. Data that holds an input secret's value in a key or a number is
// refused, as a recorded value is.
//
// The function is called from several goroutines, and must be safe for
// that. If it panics, the text it was given is replaced whole.
func WithRedactor(fn func(string) string) Option {
	return func(c *config) {
		c.redact = fn
	}
}

// WithClock replaces the system clock, for tests.
func WithClock(clock Clock) Option {
	return func(c *config) {
		if clock != nil {
			c.clock = clock
		}
	}
}

type systemClock struct{}

func (systemClock) Now() time.Time {
	return time.Now()
}

func (systemClock) After(d time.Duration) <-chan time.Time {
	return time.After(d)
}
