package pipeline

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// Items collects a step's results for the targets it fans out over, such as
// the hosts of a call made to each. It records each result as
// [StepContext.ItemWith] does, and keeps the errors the step is to return,
// so that a step carries on across all its targets and fails at the end if
// any of them did:
//
//	items := sc.NewItems()
//	for _, host := range hosts {
//		items.Add(host, upgrade(ctx, host), "upgraded")
//	}
//
//	return items.Err()
//
// A step whose targets take a while to answer, such as one call that runs
// on every node at once, can name them up front, so that whatever shows the
// run can draw each one as [ItemPending] before any result comes in, and
// mark each [ItemAnswered] as it replies:
//
//	items := sc.NewItems(nodes...)
//	for ret := range job.Returns(ctx) {
//		items.Answered(ret.Node)
//		items.Add(ret.Node, ret.Err(), ret.Summary())
//	}
//
//	return items.Err()
//
// What fails the step is what it returns, as ever: Items only gathers it.
// [Items.Err] holds a target's error from Add, prefixed with the target's
// id; an error matching [ErrNoResult] for the targets it named or marked
// answered that never got a result; and any error recording a result or a
// target returned, such as one matching [ErrSecretRecorded] for an id that
// holds an input secret, or a journal that can no longer be written. A
// target that is warned about or skipped is not an error: only a failure to
// record it is kept.
//
// Items is safe for concurrent use, so goroutines working on targets of
// their own can share one. Get one from [StepContext.NewItems]; the zero
// Items records nothing, and keeps [ErrStepReturned] for each result.
type Items struct {
	s *StepContext

	// order serialises results, so the errors are kept in the order the
	// results were recorded. It is held while observers see the event, so
	// Err takes only mu, which guards errs and targets and is never held
	// while an observer runs: an observer may call Err.
	order sync.Mutex
	mu    sync.Mutex
	errs  []error

	// targets holds where each target this Items has heard of stands, and
	// named the targets named or answered, in the order first heard of, for
	// Err.
	targets map[string]itemPhase
	named   []string
}

// itemPhase is where a target of an [Items] stands.
type itemPhase uint8

const (
	phasePending itemPhase = iota
	phaseAnswered
	phaseDone
)

// NewItems returns a new, empty [Items] that records the step's results for
// its targets. Each call returns a new one, keeping no errors from any
// other, so call it once and share what it returns: a step's next try
// starts afresh by calling it again.
//
// The ids, if any, are the targets the step is about to act on. They are
// recorded at once, all in one event, as [ItemPending], so that [State],
// [Follow] and observers have every target before any of them has a
// result. A target named again goes back to pending, whatever an earlier
// attempt recorded for it, so a step that skips the targets an earlier
// attempt finished, from [StepContext.PreviousItems], names only the rest.
// Naming targets is optional: a result can be recorded for a target that
// was never named.
//
// A named target that never gets a result, from Add, Warn or Skip, stays
// pending, or answered, in the journal: that is what happened to it.
// [Items.Err] returns an error for it, matching [ErrNoResult], so a step
// that returns Err fails if a target never replied. A step that returns
// nil all the same passes, as ever: the run does not act on items.
//
// An id that is empty or holds the value of an input [Secret] is not
// recorded, and the error saying so is kept for Err; the other ids are.
func (s *StepContext) NewItems(ids ...string) *Items {
	i := &Items{s: s}

	if len(ids) > 0 {
		i.declare(ids)
	}

	return i
}

// Add records the result for the target with this id: [ItemPassed] with msg
// if err is nil, and otherwise [ItemFailed], with the error's text as the
// message, and the error kept for [Items.Err] as "id: err", wrapped so that
// [errors.Is] and [errors.As] still find it.
//
// A failed item also records the error as a step's failure records it, in
// [ItemState.Error]: its kind, and the code and details of an [ErrorCoder]
// or [ErrorDetailer] it is or wraps.
func (i *Items) Add(id string, err error, msg string) {
	i.AddWith(id, err, msg, nil)
}

// AddWith is Add, with data of the step's own about the result, as
// [StepContext.ItemWith] keeps it.
func (i *Items) AddWith(id string, err error, msg string, data any) {
	if err == nil {
		i.record(id, ItemPassed, msg, data, nil)

		return
	}

	i.record(id, ItemFailed, err.Error(), data, err)
}

// Warn records that the target with this id passed with something wrong,
// which msg says: [ItemWarned]. It does not fail the step.
func (i *Items) Warn(id, msg string) {
	i.WarnWith(id, msg, nil)
}

// WarnWith is Warn, with data of the step's own about the result.
func (i *Items) WarnWith(id, msg string, data any) {
	i.record(id, ItemWarned, msg, data, nil)
}

// Skip records that the target with this id was left alone, and why:
// [ItemSkipped]. It does not fail the step.
func (i *Items) Skip(id, why string) {
	i.SkipWith(id, why, nil)
}

// SkipWith is Skip, with data of the step's own about the result.
func (i *Items) SkipWith(id, why string, data any) {
	i.record(id, ItemSkipped, why, data, nil)
}

// Answered marks the target with this id as having replied, with its
// result still to be recorded: [ItemAnswered]. It is for a step whose
// targets reply some time before it has made sense of what they said, so a
// view can show how many have come back. It records nothing for a target
// that already has its result from this Items, or is already answered, so
// a reply and its result may race. A result recorded later replaces it.
func (i *Items) Answered(id string) {
	i.order.Lock()
	defer i.order.Unlock()

	i.mu.Lock()
	phase, known := i.targets[id]
	i.mu.Unlock()

	if known && phase != phasePending {
		return
	}

	s := i.context()

	if err := s.checkItemID(id); err != nil {
		i.keep(err)

		return
	}

	if err := s.targets(ItemAnswered, []string{id}); err != nil {
		i.keep(err)

		return
	}

	i.mark(id, phaseAnswered)
}

// Err returns the errors kept so far, joined with [errors.Join] in the
// order they were kept, or nil if there are none: what the step is to
// return once every target has had its result. Last comes one error, which
// matches [ErrNoResult], for the targets named with [StepContext.NewItems]
// or marked [Items.Answered] that have no result yet.
func (i *Items) Err() error {
	i.mu.Lock()
	defer i.mu.Unlock()

	var missing []string

	for _, id := range i.named {
		if i.targets[id] != phaseDone {
			missing = append(missing, id)
		}
	}

	if len(missing) == 0 {
		return errors.Join(i.errs...)
	}

	return errors.Join(append(slices.Clip(i.errs), &noResultError{ids: missing})...)
}

// declare records ids as the targets the step is about to act on.
func (i *Items) declare(ids []string) {
	i.order.Lock()
	defer i.order.Unlock()

	s := i.context()
	seen := make(map[string]bool, len(ids))
	valid := make([]string, 0, len(ids))

	for _, id := range ids {
		if seen[id] {
			continue
		}

		seen[id] = true

		if err := s.checkItemID(id); err != nil {
			i.keep(err)

			continue
		}

		valid = append(valid, id)
	}

	if len(valid) == 0 {
		return
	}

	if err := s.targets(ItemPending, valid); err != nil {
		i.keep(err)

		return
	}

	for _, id := range valid {
		i.mark(id, phasePending)
	}
}

// record records one result, with failed, if not nil, as its error, and
// keeps failed, prefixed with the id, and any error recording it returned.
func (i *Items) record(id string, status ItemStatus, msg string, data any, failed error) {
	i.order.Lock()
	defer i.order.Unlock()

	if failed != nil {
		i.keep(fmt.Errorf("%s: %w", id, failed))
	}

	if err := i.context().item(id, status, msg, data, errorInfo(failed)); err != nil {
		i.keep(err)
	}

	// A target whose result couldn't be recorded has the error saying so:
	// it needs no other.
	i.mark(id, phaseDone)
}

// context is the step's context, or, for the zero Items, one that records
// nothing.
func (i *Items) context() *StepContext {
	if i.s == nil {
		return &StepContext{}
	}

	return i.s
}

// mark notes where the target with this id now stands.
func (i *Items) mark(id string, phase itemPhase) {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.targets == nil {
		i.targets = map[string]itemPhase{}
	}

	if _, known := i.targets[id]; !known && phase != phaseDone {
		i.named = append(i.named, id)
	}

	i.targets[id] = phase
}

// keep adds err to the errors Err returns.
func (i *Items) keep(err error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	i.errs = append(i.errs, err)
}

// noResultError is the error [Items.Err] returns for the targets that have
// no result. It names the first few of them.
type noResultError struct{ ids []string }

// noResultShown is how many targets a noResultError names.
const noResultShown = 10

func (e *noResultError) Error() string {
	if len(e.ids) == 1 {
		return "pipeline: no result for " + e.ids[0]
	}

	shown := e.ids[:min(len(e.ids), noResultShown)]

	more := ""
	if len(e.ids) > len(shown) {
		more = fmt.Sprintf(" and %d more", len(e.ids)-len(shown))
	}

	return fmt.Sprintf("pipeline: no result for %d targets: %s%s", len(e.ids), strings.Join(shown, ", "), more)
}

func (e *noResultError) Is(target error) bool { return target == ErrNoResult }
