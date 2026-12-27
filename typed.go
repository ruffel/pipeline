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

// Record names a value that steps record, and its type, so that the key and
// the path are written once, where the value is declared, and not again in
// every Check, Run, Undo, status command and test that reads or writes it:
//
//	var archive = pipeline.Record[string]{Step: "upgrade/backup", Key: "archive"}
//
// A Record with a Step is owned by the step at that path. The owner stores
// it with Store or StoreOnce, and any step loads it with Load, as it would
// with [StepContext.Recorded]; a condition given to [StepNode.SkipWhen]
// reads it with FromSkipContext, and a tool reads it from a [State] with
// FromState. A Record with no Step is private: it is the value of whichever
// step uses it, at [StepContext.Path], as [StepContext.Load] is. It suits a
// value only one step reads, such as how far its Run got, and steps of one
// type that run at several paths, each with its own value.
//
// The value is encoded as JSON, as [StepContext.Record] encodes it, and
// decoded into a T. Everything Record says holds for Store: the value is
// stored before Store returns, counts towards [MaxRecordBytes], and must
// not be secret.
//
// A Record is a plain value, and declaring one checks nothing: a Step that
// is no step of the plan is found out when a step loads the Record, with
// an error matching [ErrUnknownPath], or stores it, with one matching
// [ErrNotOwner].
type Record[T any] struct {
	// Step is the path of the step that owns the value, such as
	// "upgrade/backup", or "" for a value private to each step that uses it.
	Step string
	// Key is the key the value is recorded under. It must not be empty.
	Key string
}

// path returns where the record is, for the step of sc.
func (r Record[T]) path(sc *StepContext) string {
	if r.Step == "" {
		return sc.Path()
	}

	return r.Step
}

// owned returns an error if the step of sc may not store r.
func (r Record[T]) owned(sc *StepContext) error {
	if r.Key == "" {
		return errors.New("pipeline: record key is empty")
	}

	// A zero StepContext has no path: let it refuse as it refuses anything.
	if r.Step == "" || sc.n == nil || r.Step == sc.Path() {
		return nil
	}

	return fmt.Errorf("%w: %q belongs to %s, not %s", ErrNotOwner, r.Key, r.Step, sc.Path())
}

// Load returns the latest value recorded for r, in this attempt or an
// earlier one, and reports whether there was one. It is
// [StepContext.Recorded] at r's Step, or [StepContext.Load] for a private
// Record: a Step that is no step of the plan is an error matching
// [ErrUnknownPath], and a value that does not decode into a T is an error.
// On an error, or with no value, it returns T's zero value.
func (r Record[T]) Load(sc *StepContext) (T, bool, error) {
	var v T

	if r.Key == "" {
		return v, false, errors.New("pipeline: record key is empty")
	}

	found, err := sc.Recorded(r.path(sc), r.Key, &v)
	if err != nil {
		var zero T

		return zero, found, err
	}

	return v, found, nil
}

// Store records v for r, as [StepContext.Record] does. It refuses, with an
// error matching [ErrNotOwner], a step that is not r's Step, and records
// nothing; a private Record is stored by any step, as its own.
func (r Record[T]) Store(sc *StepContext, v T) error {
	if err := r.owned(sc); err != nil {
		return err
	}

	return sc.Record(r.Key, v)
}

// StoreOnce records v for r unless the step already has a value for it, as
// [StepContext.RecordOnce] does, and reports whether it recorded. Like
// Store, it refuses a step that is not r's Step.
func (r Record[T]) StoreOnce(sc *StepContext, v T) (bool, error) {
	if err := r.owned(sc); err != nil {
		return false, err
	}

	return sc.RecordOnce(r.Key, v)
}

// FromSkipContext returns the latest value recorded for r, in this attempt or
// an earlier one, and reports whether there was one, for a condition given
// to [StepNode.SkipWhen] or [GroupNode.SkipWhen]. It is [SkipContext.Recorded]
// at r's Step: a Step that is no step of the plan is an error matching
// [ErrUnknownPath], and a value that does not decode into a T is an error.
// On an error, or with no value, it returns T's zero value.
//
// A private Record is the value of the step the condition is for, at
// [SkipContext.Path], as earlier attempts left it: the condition is asked
// before the step starts, so the step has recorded nothing yet in this
// attempt. A group records nothing, so a private Record read by a group's
// condition is an error matching [ErrUnknownPath].
func (r Record[T]) FromSkipContext(c *SkipContext) (T, bool, error) {
	var v T

	path := r.Step

	switch {
	case r.Key == "":
		return v, false, errors.New("pipeline: record key is empty")
	case path == "" && c.n != nil && c.n.kind == KindGroup:
		return v, false, fmt.Errorf("%w: record %q has no step, and %s is a group, which records nothing",
			ErrUnknownPath, r.Key, c.n.path)
	case path == "":
		path = c.Path()
	}

	found, err := c.Recorded(path, r.Key, &v)
	if err != nil {
		var zero T

		return zero, found, err
	}

	return v, found, nil
}

// FromState returns the latest value recorded for r in a replayed journal,
// such as the State from [Inspect], and reports whether there was one. It is
// for a status command or a test, which reads what steps recorded without
// being one.
//
// r must have a Step: a private Record has no one path to read. If the
// latest attempt's plan has no step at r's Step, and nothing was recorded
// there, it is an error matching [ErrUnknownPath], as it is for Load. A
// value that does not decode into a T is an error. On an error, or with no
// value, it returns T's zero value.
func (r Record[T]) FromState(s *State) (T, bool, error) {
	var v T

	switch {
	case r.Key == "":
		return v, false, errors.New("pipeline: record key is empty")
	case r.Step == "":
		return v, false, fmt.Errorf("pipeline: record %q has no step, so a state has no one path to read it from", r.Key)
	}

	raw, ok := s.Value(r.Step, r.Key)
	if !ok {
		if s.Plan != nil && !s.plansStep(r.Step) {
			return v, false, fmt.Errorf("%w: %s", ErrUnknownPath, r.Step)
		}

		return v, false, nil
	}

	if err := json.Unmarshal(raw, &v); err != nil {
		var zero T

		return zero, true, fmt.Errorf("pipeline: decode recorded %s %q: %w", r.Step, r.Key, err)
	}

	return v, true, nil
}

// plansStep reports whether the latest attempt's plan has a step at path.
func (s *State) plansStep(path string) bool {
	kind := s.kinds[path]

	return kind == KindEffect || kind == KindEnsure || kind == KindObserve
}

// InputsOf returns the inputs the run was given with [WithInputs], as a T,
// and reports whether they are one. It is sc.Inputs().(T), except that
// inputs given as a pointer to a T, as WithInputs(&in), are returned as the
// T it points to, a copy, so a step reads them in the same way whichever was
// given. It reports false if the run was given no inputs, or inputs of
// another type.
//
// Like [StepContext.Inputs], it returns the inputs themselves, not a copy
// decoded from the journal, so their Secret fields hold their values.
func InputsOf[T any](sc *StepContext) (T, bool) {
	switch in := sc.Inputs().(type) {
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
