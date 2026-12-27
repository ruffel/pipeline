package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"sync"
	"time"

	"github.com/ruffel/pipeline/internal/clockhook"
	"github.com/ruffel/pipeline/internal/linesplit"
)

// Size limits on what a step writes, so the journal stays quick to replay.
const (
	// MaxRecordBytes caps the encoded values one step records in one attempt.
	// It is the step's allowance, not each key's: every Record counts, on
	// every try of the step, and a key recorded again is counted again.
	MaxRecordBytes = 64 << 10
	// MaxCustomBytes caps the encoded data of one custom event.
	MaxCustomBytes = 64 << 10
	// MaxItemDataBytes caps the encoded data of one item.
	MaxItemDataBytes = 4 << 10
	// MaxWarningBytes caps the warnings one step records in one attempt
	// with RecordWarning: the lengths of their messages, added up.
	MaxWarningBytes = 64 << 10
	// MaxOutputLine is the longest output line recorded as one event. Longer
	// lines are recorded in pieces, all but the first marked Continued.
	MaxOutputLine = 16 << 10
	// MaxRedactLine is the longest output line a redactor is shown whole.
	// With [WithRedactor] set, a line this long or longer is replaced by a
	// notice: split into pieces, a secret could straddle two of them and
	// slip past the redactor.
	MaxRedactLine = 1 << 20
	// MaxStepOutput caps the output one step records in one attempt. Each
	// line or piece counts its length plus one for its line break, so blank
	// lines count too. Lines past the cap are dropped and counted.
	MaxStepOutput = 16 << 20
)

// ErrSecretRecorded is matched by the error [StepContext.Record],
// [StepContext.RecordOnce], [StepContext.Item] and [StepContext.ItemWith]
// return when what they would store holds a secret: the value of an input
// [Secret], or a Secret itself. Nothing was recorded. The error names the
// key or item, with the secret masked.
//
// [StepContext.Custom], [StepContext.ItemWith] and [Items.AddWith] return
// one too, and send nothing, for data that holds the value of an input
// Secret where redaction does not reach it: in an object's key or a number.
// So does [Run], before it starts an attempt, for such data given with
// [WithRunData].
var ErrSecretRecorded = errors.New("pipeline: refused to record a secret")

// StepContext gives a running step access to the run: messages, progress,
// output, per-target results, recorded values and custom events. A run makes
// one for each step, shared by its Check and Run and all their tries.
//
// A StepContext stops working when its step returns. Later calls record
// nothing, and those that return an error return [ErrStepReturned]. A zero
// StepContext behaves as if its step had returned.
type StepContext struct {
	r *runner
	n *node

	// mu serialises the step's writes, and makes close wait for any in flight.
	mu       sync.Mutex
	closed   bool
	recorded int
	warned   int
	// tasks is when the step first reported progress on each task, by key.
	tasks map[string]time.Time

	// Output writers, created on first use, and the step's output so far.
	stdout, stderr *linesplit.Writer
	outBytes       int
	dropped        int
	// cut holds the streams whose current line lost a piece to the budget:
	// the rest of that line is dropped too, so no continuation is recorded
	// without the piece before it.
	cut map[string]bool

	// closing stops new writes once the step has returned; writes counts
	// those already admitted, which close waits for before flushing.
	closing bool
	writes  sync.WaitGroup

	// try is the context of the step's current try, bounded by its
	// timeout, while one runs. Sleep checks it as well as the context it
	// is given, which may be derived from it and learn late that it ended.
	try context.Context //nolint:containedctx // Read by Sleep; set and cleared around each try.
	// tryN is the step's current try, counted from 1, or its last once that
	// try has ended. It is 0 for an Undo, which has no tries.
	tryN int
}

// Path returns the step's path, such as "upgrade/node7/packages".
func (s *StepContext) Path() string {
	if s.n == nil {
		return ""
	}

	return s.n.path
}

// Labels returns the step's labels, including those it inherits.
func (s *StepContext) Labels() Labels {
	if s.n == nil {
		return nil
	}

	return maps.Clone(s.n.labels)
}

// Attempt returns the attempt number, starting at 1.
func (s *StepContext) Attempt() int {
	if s.r == nil {
		return 0
	}

	return s.r.attempt
}

// Now returns the time on the run's [Clock]: the system clock's, unless the
// run was given another with [WithClock]. A step that times something, such
// as how long it has polled for, reads the time here, so that it agrees with
// its [StepNode.Timeout] and its [StepContext.Heartbeat], and a test's clock
// is the one it reads. It reads the run's clock after the step has returned
// too. A zero StepContext reads the system clock.
func (s *StepContext) Now() time.Time {
	return s.clock().Now()
}

// Sleep waits d on the run's [Clock], or until ctx is done, whichever comes
// first. It returns nil once d has passed, and ctx's cause,
// [context.Cause], if ctx is done first: a cancel's or a timeout's error,
// which matches [context.Canceled] or [context.DeadlineExceeded].
//
// A step that waits, such as between one look at something it polls and the
// next, waits here rather than with [time.Sleep] or [time.After], so that the
// wait and the step's [StepNode.Timeout] are timed on the same clock. Under a
// test's clock, such as pipelinetest.FakeClock, the wait ends once the clock
// has been moved on by d, and never before, so a test drives it without
// sleeping; and a timeout that falls due first ends ctx, and so the wait,
// first. Pass Sleep the context the step was given, or one made from it.
//
// A ctx that is done wins: one that is done when Sleep is called, or by the
// time d has passed, gives its cause, even if d has passed too. So a wait that
// ends with the step's timeout returns the timeout's error, never nil. A d of
// zero or less does not wait, and returns nil unless ctx is done.
//
// There is no Poll to go with it: how often to look, for how long, and what
// to report while waiting vary too much from one step to the next, and a loop
// around Sleep says each plainly. Sleep waits on the run's clock after the
// step has returned too, and on the system clock for a zero StepContext.
func (s *StepContext) Sleep(ctx context.Context, d time.Duration) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	if d <= 0 {
		return nil
	}

	clock := s.clock()
	due := clock.After(d)

	select {
	case <-ctx.Done():
		// Nothing will receive from due: a test's clock can forget it.
		if release := clockhook.Release; release != nil {
			release(clock, due)
		}

		return context.Cause(ctx)
	case <-due:
	}

	// ctx may have ended as d passed, as a timeout of the same length does
	// under a test's clock: it wins, whichever case select picked. A
	// context derived from the step's learns that its timeout passed only
	// once the context package's goroutine notices, so the step's own
	// context, which reads the clock, is checked too.
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	if t := s.tryContext(); t != nil && t.Err() != nil {
		return context.Cause(t) //nolint:contextcheck // The step's own try context, which ctx may be derived from.
	}

	return nil
}

// Info records an informational message. It is best-effort.
func (s *StepContext) Info(msg string) {
	_ = s.emit(Event{Kind: EventMessage, Level: LevelInfo, Message: msg})
}

// Warn records a warning. It is best-effort: a message for whoever is
// watching, which a crash can lose and the state does not keep. For a
// warning that anything is to act on, use RecordWarning.
func (s *StepContext) Warn(msg string) {
	_ = s.emit(Event{Kind: EventMessage, Level: LevelWarn, Message: msg})
}

// RecordWarning records that something is wrong which does not fail the
// step, such as a task after the main work that could not be done. It is
// durable, where Warn is best-effort: it is stored before RecordWarning
// returns, and [State.Warnings] lists it, so a tool can tell a run that
// passed from one that passed with warnings.
//
// It is a record, and the run takes no notice of it: the step passes or
// fails by what its Run returns, and the run's outcome is the same either
// way. A step's warnings stand until its Run is called again, by a later
// try or a later attempt, which then says afresh what is wrong: what a try
// that failed recorded no longer stands once the next try calls Run. What
// that try's Check recorded before it stands with what its Run then
// records. They are forgotten with the step's other records: when a
// rollback undoes the step, a recovery step resets its group, or a forced
// attempt starts over. What an Undo records is about the
// undoing, and stands once it passes, its warned items too, until the step
// runs again. A warning about one target of many is an item with status
// [ItemWarned].
//
// It returns an error, and records nothing, if the message is empty or
// would take the step past [MaxWarningBytes] in this attempt.
func (s *StepContext) RecordWarning(msg string) error {
	if msg == "" {
		return errors.New("pipeline: warning is empty")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.r == nil {
		return ErrStepReturned
	}

	if s.warned+len(msg) > MaxWarningBytes {
		return fmt.Errorf("pipeline: the step's recorded warnings would exceed %d bytes", MaxWarningBytes)
	}

	if err := s.emitLocked(Event{Kind: EventWarning, Message: msg, Try: s.tryN}); err != nil {
		return err
	}

	s.warned += len(msg)

	return nil
}

// Progress reports progress on the task named key. A total of zero means the
// total is unknown. It is best-effort, and viewers keep only the latest value
// for each key.
//
// Every report says when the step first reported on the task, in this
// attempt, so a viewer that joins late can say how long the task has run
// from the one report it sees. A step that does one thing after another
// gives each its own key.
func (s *StepContext) Progress(key, msg string, current, total int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.r == nil {
		return
	}

	started, reported := s.tasks[key]
	if !reported {
		if s.tasks == nil {
			s.tasks = map[string]time.Time{}
		}

		started = s.r.clock.Now().UTC()
		s.tasks[key] = started
	}

	_ = s.emitLocked(Event{
		Kind: EventProgress, Key: key, Message: msg, Current: current, Total: total, Started: started,
	})
}

// Item records the step's result for one target, such as one host of a call
// that fans out over many. It is durable: a later attempt reads it back with
// PreviousItems.
//
// It is a record, and nothing acts on it. The run does not know which
// targets a step has, so one that is never reported is not missed, even one
// the step named with [StepContext.NewItems]. A failed item does not fail
// the step, which passes or fails by what its Run returns. And what a later
// attempt does about each target is the step's to decide, from
// PreviousItems. The latest result for a target replaces the one before.
//
// The status is a result: [ItemPassed], [ItemFailed], [ItemSkipped] or
// [ItemWarned]. [ItemPending] and [ItemAnswered] are not, and Item refuses
// them: NewItems names a step's targets, and [Items.Answered] marks one.
//
// A target that passed with something wrong is [ItemWarned], with the
// message saying what. [State.Warnings] lists such items.
//
// The id is stored as it is, not redacted. Item returns an error matching
// [ErrSecretRecorded], and records nothing, if the id holds the value of an
// input [Secret]: one that the run would mask in a message.
func (s *StepContext) Item(id string, status ItemStatus, msg string) error {
	return s.ItemWith(id, status, msg, nil)
}

// ItemWith is Item, with data of the step's own about the result: small and
// structured, for whatever reads the journal to show or act on, such as the
// host a check ran against, or a fingerprint an operator is to verify. It
// saves putting such things in the id or the message, to be parsed out
// again.
//
// The data is encoded as JSON when ItemWith is called, and kept with the
// item in [ItemState], until the target's next result replaces both. Nil is
// no data. ItemWith returns an error, and records nothing, if the data
// can't be encoded or is larger than [MaxItemDataBytes]. Strings in it are
// redacted, as a message is. Like Item, it refuses an id that holds the
// value of an input [Secret], and it refuses data that holds one where
// redaction does not reach, in an object's key or a number, with an error
// matching [ErrSecretRecorded].
func (s *StepContext) ItemWith(id string, status ItemStatus, msg string, data any) error {
	return s.item(id, status, msg, data, nil)
}

// PreviousItems returns the results this step recorded for each target in
// earlier attempts, so a retry can skip the targets that already passed.
//
// A target an earlier attempt named with [StepContext.NewItems] and gave no
// result is [ItemPending] or [ItemAnswered]: that attempt was interrupted,
// or its step ended without the target's result. Neither says the target's
// work was done, so treat it as a target to act on again.
func (s *StepContext) PreviousItems() map[string]ItemState {
	if s.r == nil {
		return map[string]ItemState{}
	}

	return s.r.prior.Items(s.n.path)
}

// Inputs returns the value the run was given with [WithInputs], or nil. It
// is the value itself, not a decoded copy, so its Secret fields hold their
// values.
func (s *StepContext) Inputs() any {
	if s.r == nil {
		return nil
	}

	return s.r.inputs.live
}

// Prior returns where the group or step at path stood when this attempt
// started: whether an earlier attempt reached it, finished it, or called its
// Run. It does not change during the attempt. It is for steps that bring the
// system in line with how far an earlier attempt got, such as restoring a
// setting on the nodes that are already finished. In a forced run, and on a
// first attempt, nothing has been reached.
func (s *StepContext) Prior(path string) ElementState {
	if s.r == nil {
		return ElementState{Status: StatusNotReached}
	}

	return s.r.prior.Element(path)
}

// Record stores a small value, durably, before it returns: a later step, a
// later attempt or a rollback can read it with Recorded, even if this step
// never finishes. The value is encoded as JSON, and must not be secret: it
// is stored as it is, not redacted.
//
// It returns an error, and records nothing, if the value can't be encoded or
// would take the step past [MaxRecordBytes] in this attempt. Nothing is cut
// short to fit: record where a large result is kept, not the result.
//
// It also refuses, with an error matching [ErrSecretRecorded], a key or
// value that holds the value of an input [Secret], one that the run would
// mask in a message, however JSON escapes it. And it refuses a value that
// holds a Secret anywhere, set or not: a Secret encodes as null, so it would
// come back empty. A secret the run does not know of, such as a password a
// step generates, is not caught.
func (s *StepContext) Record(key string, value any) error {
	_, err := s.record(key, value, false)

	return err
}

// RecordOnce records value under key, as Record does, unless the step
// already has a value under it: one recorded earlier in this attempt, or by
// an earlier attempt and not forgotten since. It reports whether it
// recorded. The check and the record are one step, so if several goroutines
// of a step call it with one key, exactly one of them records. It refuses
// what Record refuses, even under a key that already has a value.
//
// It is for a value that has to be the first one seen, such as what a
// setting was before the step changed it. A later attempt finds the setting
// already changed, and must not record that as what was there before.
//
// A value that is not recorded takes nothing from the step's allowance. One
// that is recorded lasts as every recorded value does: through a forced
// attempt, and until a rollback undoes the step or a recovery step resets
// its group, after which RecordOnce records again.
//
// It goes by what the journal holds now. A reset forgets every value
// beneath its group, the recovery step's own from an earlier attempt among
// them, so a recovery step that runs again records again, though Recorded
// still reads it what the attempt started with.
func (s *StepContext) RecordOnce(key string, value any) (bool, error) {
	return s.record(key, value, true)
}

// Recorded decodes into v, as JSON, the latest value recorded under path and
// key, by the step at path, in this attempt or an earlier one. It reports
// whether there was one, and returns an error if v can't hold it. A path
// that is not a step of the plan is an error matching [ErrUnknownPath], so a
// mistyped path fails the step instead of reading as nothing recorded yet.
// [StepContext.Load] reads the step's own values.
func (s *StepContext) Recorded(path, key string, v any) (bool, error) {
	s.mu.Lock()
	returned := s.closed || s.r == nil
	s.mu.Unlock()

	if returned {
		return false, ErrStepReturned
	}

	if !s.r.plan.steps[path] {
		return false, fmt.Errorf("%w: %s", ErrUnknownPath, path)
	}

	raw, ok := s.r.recorded.recalled(path, key)
	if !ok {
		return false, nil
	}

	if err := json.Unmarshal(raw, v); err != nil {
		return true, fmt.Errorf("pipeline: decode recorded %s %q: %w", path, key, err)
	}

	return true, nil
}

// Load decodes into v, as JSON, the latest value this step recorded under
// key, in this attempt or an earlier one, and reports whether there was one.
// It returns an error if v can't hold the value. It is
// Recorded(s.Path(), key, v): a step that records how far it got loads that
// on its next attempt, and its Undo loads what it has to undo.
func (s *StepContext) Load(key string, v any) (bool, error) {
	return s.Recorded(s.Path(), key, v)
}

// Custom records a domain-specific event of type typ, such as
// "deploy.endpoint-ready", for observers that know how to render it. It is
// best-effort: anything resume or rollback needs belongs in Record or Item.
//
// The data is encoded as JSON when Custom is called, and observers receive it
// as [json.RawMessage]. Custom returns an error, and records nothing, if the
// data can't be encoded or is larger than [MaxCustomBytes]. Strings in it
// are redacted, as a message is. An input [Secret]'s value where redaction
// does not reach, in an object's key or a number, is refused instead, with
// an error matching [ErrSecretRecorded].
func (s *StepContext) Custom(typ string, data any) error {
	if err := validateName(typ); err != nil {
		return fmt.Errorf("pipeline: custom event type: %w", err)
	}

	raw, err := encodeEmbeddable(data)
	if err != nil {
		return fmt.Errorf("pipeline: custom event %q: %w", typ, err)
	}

	if len(raw) > MaxCustomBytes {
		return fmt.Errorf("pipeline: custom event %q: data is %d bytes, over the %d limit", typ, len(raw), MaxCustomBytes)
	}

	if s.r != nil && s.r.redact.keepsJSON(raw) {
		return fmt.Errorf("%w: custom event %q holds an input secret in a key or number", ErrSecretRecorded, typ)
	}

	return s.emit(Event{Kind: EventCustom, Type: typ, Data: raw})
}

// Stdout returns a writer for the step's standard output, such as a
// subprocess's: cmd.Stdout = s.Stdout(). Each line is recorded as an output
// event, best-effort. A line ends at "\n", "\r\n" or a lone "\r", so progress
// that redraws a line is recorded once per update. What is left without a
// line break is recorded when the step returns. Writes after that fail with
// [ErrStepReturned].
func (s *StepContext) Stdout() io.Writer {
	return s.writer(&s.stdout, "stdout")
}

// Stderr is [StepContext.Stdout] for standard error.
func (s *StepContext) Stderr() io.Writer {
	return s.writer(&s.stderr, "stderr")
}

// setTry records the step's current try, and its context.
func (s *StepContext) setTry(ctx context.Context, try int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.try, s.tryN = ctx, try
}

// clearTry forgets the context of a try that has ended.
func (s *StepContext) clearTry() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.try = nil
}

// tryContext returns the context of the step's current try, if one runs.
func (s *StepContext) tryContext() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.try
}

// clock is the run's clock, or the system clock for a zero StepContext.
func (s *StepContext) clock() Clock {
	if s.r == nil {
		return systemClock{}
	}

	return s.r.clock
}

// item is ItemWith, recording failed, if not nil, as the item's error.
func (s *StepContext) item(id string, status ItemStatus, msg string, data any, failed *ErrorInfo) error {
	if err := s.checkItemID(id); err != nil {
		return err
	}

	switch status {
	case ItemPassed, ItemFailed, ItemSkipped, ItemWarned:
	case ItemPending, ItemAnswered:
		return fmt.Errorf("pipeline: item %q: %s is not a result: name the targets with NewItems, "+
			"and mark one with Items.Answered", id, status)
	default:
		return fmt.Errorf("pipeline: unknown item status %q", status)
	}

	var raw json.RawMessage

	if data != nil {
		var err error

		if raw, err = encodeEmbeddable(data); err != nil {
			return fmt.Errorf("pipeline: item %q: %w", id, err)
		}

		if len(raw) > MaxItemDataBytes {
			return fmt.Errorf("pipeline: item %q: data is %d bytes, over the %d limit", id, len(raw), MaxItemDataBytes)
		}

		if s.r != nil && s.r.redact.keepsJSON(raw) {
			return fmt.Errorf("%w: item %q has data that holds an input secret in a key or number", ErrSecretRecorded, id)
		}
	}

	return s.emit(Event{Kind: EventItem, Item: id, ItemStatus: status, Message: msg, Data: raw, Error: failed})
}

// checkItemID returns an error if id can't be recorded as an item's: it is
// empty, or holds the value of an input secret.
func (s *StepContext) checkItemID(id string) error {
	if id == "" {
		return errors.New("pipeline: item id is empty")
	}

	if s.r != nil && s.r.redact.holds(id) {
		return fmt.Errorf("%w: item %q holds an input secret", ErrSecretRecorded, s.r.redact.text(id))
	}

	return nil
}

// targets records that the targets with these ids, already checked, are
// pending or answered.
func (s *StepContext) targets(status ItemStatus, ids []string) error {
	return s.emit(Event{Kind: EventTargets, ItemStatus: status, Targets: ids})
}

// record stores value under key, and reports whether it did. If once is
// set, it stores nothing when the step already has a value under key.
func (s *StepContext) record(key string, value any, once bool) (bool, error) {
	if key == "" {
		return false, errors.New("pipeline: record key is empty")
	}

	if s.r != nil && s.r.redact.holds(key) {
		return false, fmt.Errorf("%w: record key %q holds an input secret", ErrSecretRecorded, s.r.redact.text(key))
	}

	// A Secret encodes as null, so it would come back empty.
	if holdsSecretType(value) {
		return false, fmt.Errorf("%w: record %q holds a Secret, which is never stored", ErrSecretRecorded, key)
	}

	raw, err := encodeEmbeddable(value)
	if err != nil {
		return false, fmt.Errorf("pipeline: record %q: %w", key, err)
	}

	if s.r != nil && s.r.redact.holdsJSON(raw) {
		return false, fmt.Errorf("%w: record %q holds an input secret", ErrSecretRecorded, key)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.r == nil {
		return false, ErrStepReturned
	}

	if once && s.r.recorded.holds(s.n.path, key) {
		return false, nil
	}

	if s.recorded+len(raw) > MaxRecordBytes {
		return false, fmt.Errorf("pipeline: record %q: the step's recorded values would exceed %d bytes", key, MaxRecordBytes)
	}

	if err := s.emitLocked(Event{Kind: EventValue, Key: key, Value: raw}); err != nil {
		return false, err
	}

	s.recorded += len(raw)
	s.r.recorded.remember(s.n.path, key, raw)

	return true, nil
}

func (s *StepContext) writer(w **linesplit.Writer, stream string) io.Writer {
	s.mu.Lock()
	defer s.mu.Unlock()

	if *w == nil {
		// A redactor has to see each line whole, so with one set the writer
		// holds lines up to MaxRedactLine and output splits them afterwards.
		limit := MaxOutputLine
		if s.r != nil && s.r.redact.active() {
			limit = MaxRedactLine
		}

		*w = linesplit.NewWriter(limit, func(l linesplit.Line) { s.output(stream, l) })
	}

	return &stepWriter{s: s, w: *w}
}

// output records one line from a writer. It is called with the writer's lock
// held, and takes the context's.
func (s *StepContext) output(stream string, l linesplit.Line) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.r == nil {
		return
	}

	for _, piece := range s.pieces(l) {
		s.recordOutput(stream, piece)
	}
}

// pieces returns what to record for a line from a writer. With no redactor
// that is the line itself, already cut to MaxOutputLine. With one, the line
// arrives whole: it is redacted and then cut, so a secret that would have
// straddled a cut is seen in one piece. A line too long to arrive whole is
// replaced by a notice, because it cannot be redacted safely.
func (s *StepContext) pieces(l linesplit.Line) []linesplit.Line {
	if !s.r.redact.active() {
		return []linesplit.Line{l}
	}

	switch {
	case l.Continued:
		// The rest of a line that was already replaced.
		return nil
	case len(l.Text) >= MaxRedactLine:
		return []linesplit.Line{{Text: fmt.Sprintf(
			"[output line of %d bytes or more hidden: too long to redact]", MaxRedactLine)}}
	}

	chunks := linesplit.Chunks(s.r.redact.text(l.Text), MaxOutputLine)
	out := make([]linesplit.Line, len(chunks))

	for i, c := range chunks {
		out[i] = linesplit.Line{Text: c, Warn: i == 1, Continued: i > 0}
	}

	return out
}

// recordOutput records one line or piece, within the step's output budget.
// The caller holds s.mu.
func (s *StepContext) recordOutput(stream string, l linesplit.Line) {
	// Each line or piece also costs one byte for its line break, so a flood
	// of blank lines is bounded too.
	cost := len(l.Text) + 1

	if !l.Continued {
		delete(s.cut, stream)
	}

	if s.cut[stream] || s.outBytes+cost > s.r.budget {
		if s.dropped == 0 {
			_ = s.emitLocked(Event{Kind: EventMessage, Level: LevelWarn, Message: fmt.Sprintf(
				"output past %d bytes is dropped", s.r.budget)})
		}

		if s.cut == nil {
			s.cut = map[string]bool{}
		}

		s.cut[stream] = true
		s.dropped++

		return
	}

	s.outBytes += cost

	if l.Warn {
		_ = s.emitLocked(Event{Kind: EventMessage, Level: LevelWarn, Message: fmt.Sprintf(
			"output line longer than %d bytes was split into pieces", MaxOutputLine)})
	}

	_ = s.emitLocked(Event{Kind: EventOutput, Stream: stream, Line: l.Text, Continued: l.Continued})
}

// stepWriter refuses writes once its step has returned. A write it admits is
// always recorded: the step's close waits for it before flushing.
type stepWriter struct {
	s *StepContext
	w *linesplit.Writer
}

func (sw *stepWriter) Write(p []byte) (int, error) {
	s := sw.s

	s.mu.Lock()

	if s.closing || s.closed || s.r == nil {
		s.mu.Unlock()

		return 0, ErrStepReturned
	}

	s.writes.Add(1)
	s.mu.Unlock()

	defer s.writes.Done()

	return sw.w.Write(p)
}

func (s *StepContext) emit(e Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.emitLocked(e)
}

func (s *StepContext) emitLocked(e Event) error {
	if s.closed || s.r == nil {
		return ErrStepReturned
	}

	e.Path = s.n.path

	return s.r.emit(e)
}

// close stops new output writes, waits for those already admitted, records
// what is left in the writers, and then makes the context inert.
func (s *StepContext) close() {
	s.mu.Lock()
	s.closing = true
	writers := []*linesplit.Writer{s.stdout, s.stderr}
	s.mu.Unlock()

	// Admitted writes record their lines through output, which takes s.mu,
	// so wait and flush without holding it.
	s.writes.Wait()

	for _, w := range writers {
		if w != nil {
			w.Flush()
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.dropped > 0 && !s.closed && s.r != nil {
		_ = s.emitLocked(Event{Kind: EventMessage, Level: LevelWarn, Message: fmt.Sprintf(
			"dropped %d output lines past the step's %d-byte budget", s.dropped, s.r.budget)})
	}

	s.closed = true
}

// encodeEmbeddable encodes v as JSON, and checks it still parses one level
// deeper, as it is inside an event: a value at the JSON depth limit encodes on
// its own but not within the event.
func encodeEmbeddable(v any) (json.RawMessage, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}

	if !json.Valid(append(append([]byte{'['}, raw...), ']')) {
		return nil, errors.New("value nests too deeply to embed")
	}

	return raw, nil
}
