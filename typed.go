package pipeline

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrNotOwner is matched by the error [Record.Store] and [Record.StoreOnce]
// return when the step storing is not the one the Record names. Only the
// step at a Record's path stores it; other steps read it. Nothing was
// recorded.
var ErrNotOwner = errors.New("pipeline: only the record's step stores it")

// Record names a value that a step records, and its type, so that the key and
// the path are written once, where the value is declared, and not again in
// every Check, Run, Undo, status command and test that reads or writes it:
//
//	var archive = pipeline.Record[string]{Step: "upgrade/backup", Key: "archive"}
//
// A recorded value is small and durable: a later step, a later attempt or a
// rollback can read it, even if the step that stored it never finishes.
//
// A Record with a Step is owned by the step at that path. The owner stores
// it with Store or StoreOnce, and anything loads it with Load: another step,
// a condition given to [StepNode.SkipWhen], or a tool with a [State]. A
// Record with no Step is private: it is the value of whichever step uses it.
// It suits a value only one step reads, such as how far its Run got, and
// steps of one type that run at several paths, each with its own value.
//
// The value is encoded as JSON, and decoded into a T. It must not be secret:
// it is stored as it is, not redacted.
//
// A Record is a plain value, and declaring one checks nothing: a Step that
// is no step of the plan is found out when the Record is loaded, with an
// error matching [ErrUnknownPath], or stored, with one matching
// [ErrNotOwner].
type Record[T any] struct {
	// Step is the path of the step that owns the value, such as
	// "upgrade/backup", or "" for a value private to each step that uses it.
	Step string
	// Key is the key the value is recorded under. It must not be empty.
	Key string
}

// RecordReader is what [Record.Load] reads from: a [*StepContext], a
// [*SkipContext] or a [*State], or a type that embeds one. No other type
// implements it.
type RecordReader interface {
	// loadRecord decodes into v the value recorded under key by step, or, if
	// that is "", by the reader's own, and reports whether there was one.
	loadRecord(step, key string, v any) (bool, error)
}

// RecordWriter is what [Record.Store] stores for: a [*StepContext], or a type
// that embeds one. No other type implements it.
type RecordWriter interface {
	// storeRecord records value under key. It refuses if owner is not "" and
	// is another step, and does nothing if once is set and the step already
	// has a value there. It reports whether it recorded.
	storeRecord(owner, key string, value any, once bool) (bool, error)
}

// Load returns the latest value recorded for r, in this attempt or an
// earlier one, and reports whether there was one. It returns the same value
// wherever it is read from: a step's Check, Run or Undo, a condition given
// to [StepNode.SkipWhen] or [GroupNode.SkipWhen], or a State, such as the
// one from [Inspect].
//
// If r's Step is no step of the plan, it is an error matching
// [ErrUnknownPath], so a mistyped path fails instead of reading as nothing
// recorded yet. A value that does not decode into a T is an error. On an
// error, or with no value, Load returns T's zero value.
//
// A private Record is read from the step that is asking. A condition's is
// what earlier attempts of its step left: it is asked before the step
// starts. A group and a State have no value of their own, so a private
// Record read from either is an error.
func (r Record[T]) Load(from RecordReader) (T, bool, error) {
	var v, zero T

	if r.Key == "" {
		return zero, false, errNoRecordKey
	}

	found, err := from.loadRecord(r.Step, r.Key, &v)
	if err != nil {
		return zero, found, err
	}

	return v, found, nil
}

// Store records v for r, durably, before it returns.
//
// It returns an error, and records nothing, if v can't be encoded or would
// take the step past [MaxRecordBytes] in this attempt. Nothing is cut short
// to fit: record where a large result is kept, not the result. If r has a
// Step, any other step's Store is refused, with an error matching
// [ErrNotOwner].
//
// It also refuses, with an error matching [ErrSecretRecorded], a key or
// value that holds the value of an input [Secret], one that the run would
// mask in a message, however JSON escapes it. And it refuses a value that
// holds a Secret anywhere, set or not: a Secret encodes as null, so it would
// come back empty. A secret the run does not know of, such as a password a
// step generates, is not caught.
func (r Record[T]) Store(sc RecordWriter, v T) error {
	_, err := sc.storeRecord(r.Step, r.Key, v, false)

	return err
}

// StoreOnce records v for r, as Store does, unless the step already has a
// value for it: one recorded earlier in this attempt, or by an earlier
// attempt and not forgotten since. It reports whether it recorded. The check
// and the record are one step, so if several goroutines of a step store one
// Record, exactly one of them records. It refuses what Store refuses, even
// when there is already a value.
//
// It is for a value that has to be the first one seen, such as what a
// setting was before the step changed it. A later attempt finds the setting
// already changed, and must not record that as what was there before.
//
// A value that is not recorded takes nothing from the step's allowance. One
// that is recorded lasts as every recorded value does: through a forced
// attempt, and until a rollback undoes the step or a recovery step resets
// its group, after which StoreOnce records again.
//
// It goes by what the journal holds now. A reset forgets every value
// beneath its group, the recovery step's own from an earlier attempt among
// them, so a recovery step that runs again records again, though Load still
// reads it what the attempt started with.
func (r Record[T]) StoreOnce(sc RecordWriter, v T) (bool, error) {
	return sc.storeRecord(r.Step, r.Key, v, true)
}

var errNoRecordKey = errors.New("pipeline: record key is empty")

func (s *StepContext) loadRecord(step, key string, v any) (bool, error) {
	s.mu.Lock()
	returned := s.closed || s.r == nil
	s.mu.Unlock()

	if returned {
		return false, ErrStepReturned
	}

	if step == "" {
		step = s.n.path
	}

	return s.r.loadRecord(step, key, v)
}

func (c *SkipContext) loadRecord(step, key string, v any) (bool, error) {
	switch {
	case c.r == nil:
		return false, errNoRun
	case step == "" && c.n.kind == KindGroup:
		return false, fmt.Errorf("%w: record %q has no step, and %s is a group, which records nothing",
			ErrUnknownPath, key, c.n.path)
	case step == "":
		step = c.n.path
	}

	return c.r.loadRecord(step, key, v)
}

func (r *runner) loadRecord(step, key string, v any) (bool, error) {
	if !r.plan.steps[step] {
		return false, fmt.Errorf("%w: %s", ErrUnknownPath, step)
	}

	raw, ok := r.recorded.recalled(step, key)
	if !ok {
		return false, nil
	}

	return true, decodeRecord(raw, step, key, v)
}

func (s *State) loadRecord(step, key string, v any) (bool, error) {
	if step == "" {
		return false, fmt.Errorf("pipeline: record %q has no step, so a state has no one path to read it from", key)
	}

	raw, ok := s.Value(step, key)

	switch {
	case ok:
		return true, decodeRecord(raw, step, key, v)
	case s.Plan != nil && !s.plansStep(step):
		return false, fmt.Errorf("%w: %s", ErrUnknownPath, step)
	default:
		return false, nil
	}
}

func decodeRecord(raw json.RawMessage, step, key string, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("pipeline: decode recorded %s %q: %w", step, key, err)
	}

	return nil
}

// plansStep reports whether the latest attempt's plan has a step at path.
func (s *State) plansStep(path string) bool {
	kind := s.kinds[path]

	return kind == KindEffect || kind == KindEnsure || kind == KindObserve
}

// InputsReader is what [InputsOf] reads from: a [*StepContext] or a
// [*SkipContext], or a type that embeds one. No other type implements it.
type InputsReader interface {
	// liveInputs returns the value WithInputs was given, or nil.
	liveInputs() any
}

// InputsOf returns the inputs the run was given with [WithInputs], as a T,
// and reports whether they are one. Inputs given as a pointer to a T, as
// WithInputs(&in), are returned as the T it points to, a copy, so a step
// reads them in the same way whichever was given. It reports false if the
// run was given no inputs, or inputs of another type.
//
// It returns the inputs themselves, not a copy decoded from the journal, so
// their [Secret] fields hold their values.
func InputsOf[T any](from InputsReader) (T, bool) {
	switch in := from.liveInputs().(type) {
	case *T:
		if in != nil {
			return *in, true
		}
	case T:
		return in, true
	}

	var zero T

	return zero, false
}

func (s *StepContext) liveInputs() any {
	if s.r == nil {
		return nil
	}

	return s.r.inputs.live
}

func (c *SkipContext) liveInputs() any {
	if c.r == nil {
		return nil
	}

	return c.r.inputs.live
}

// DecodeInputsOf decodes the inputs the latest attempt recorded into a T, and
// reports whether there were any. A tool resuming a run calls it on the
// state from [Inspect] to get back the answers the plan was built from,
// instead of asking again. Every [Secret] comes back empty and has to be
// supplied again. On an error, or with no inputs, it returns T's zero value.
func DecodeInputsOf[T any](s *State) (T, bool, error) {
	var v, zero T

	if len(s.Inputs) == 0 {
		return zero, false, nil
	}

	if err := json.Unmarshal(s.Inputs, &v); err != nil {
		return zero, true, fmt.Errorf("pipeline: decode inputs: %w", err)
	}

	return v, true, nil
}
