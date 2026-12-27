package pipeline

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// Items records a step's results for the targets it fans out over, such as
// the hosts of a call made to each, and keeps the errors the step is to
// return, so that a step carries on across all its targets and fails at the
// end if any of them did:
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
// run can draw each one as [ItemPending] before any result comes in:
//
//	items := sc.NewItems(nodes...)
//	for ret := range job.Returns(ctx) {
//		items.Add(ret.Node, ret.Err(), ret.Summary())
//	}
//
//	return items.Err()
//
// Each result is durable: a later attempt reads it back with
// [Items.Previous], and a tool with [State.Items]. It is a record, and
// nothing acts on it. What fails the step is what it returns, as ever, and
// what a later attempt does about each target is the step's to decide. The
// latest result for a target replaces the one before.
//
// [Items.Err] holds the error of each target that failed, prefixed with the
// target's id; an error matching [ErrNoResult] for the targets it named that
// never got a result; and any error recording a result or a target returned,
// such as one matching [ErrSecretRecorded] for an id that holds an input
// secret, or a journal that can no longer be written. A target that is
// warned about or skipped is not an error: only a failure to record it is
// kept.
//
// An id is stored as it is, not redacted, so it must not be secret.
//
// Items is safe for concurrent use, so goroutines working on targets of
// their own can share one. Get one from [StepContext.NewItems]; the zero
// Items records nothing, and keeps [ErrStepReturned] for each result.
type Items struct {
	s *StepContext

	// order serialises results, so the errors are kept in the order the
	// results were recorded. It is held while observers see the event, so
	// Err takes only mu, which guards what follows and is never held while an
	// observer runs: an observer may call Err.
	order sync.Mutex
	mu    sync.Mutex
	errs  []error

	// named are the targets named, in order, and done those that have a
	// result.
	named []string
	done  map[string]bool
}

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
// attempt finished, from [Items.Previous], names only the rest: it calls
// NewItems with none to read them, and again with the targets it acts on.
// Naming targets is optional: a result can be recorded for a target that
// was never named.
//
// A named target that never gets a result stays pending in the journal: that
// is what happened to it. [Items.Err] returns an error for it, matching
// [ErrNoResult], so a step that returns Err fails if a target never replied.
// A step that returns nil all the same passes, as ever: the run does not act
// on items.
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

// Previous returns the results this step recorded for each target in earlier
// attempts, so a retry can skip the targets that already passed.
//
// A target an earlier attempt named with [StepContext.NewItems] and gave no
// result is [ItemPending]: that attempt was interrupted, or its step ended
// without the target's result. It does not say the target's work was done,
// so treat it as a target to act on again.
func (i *Items) Previous() map[string]ItemState {
	s := i.context()
	if s.r == nil {
		return map[string]ItemState{}
	}

	return s.r.prior.Items(s.n.path)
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
	if err == nil {
		i.record(id, ItemPassed, msg, nil, nil)

		return
	}

	i.record(id, ItemFailed, err.Error(), nil, err)
}

// Warn records that the target with this id passed with something wrong,
// which msg says: [ItemWarned]. It does not fail the step.
func (i *Items) Warn(id, msg string) {
	i.record(id, ItemWarned, msg, nil, nil)
}

// Skip records that the target with this id was left alone, and why:
// [ItemSkipped]. It does not fail the step.
func (i *Items) Skip(id, why string) {
	i.record(id, ItemSkipped, why, nil, nil)
}

// Record records a result with data of the step's own: small and structured,
// for whatever reads the journal to show or act on, such as the host a check
// ran against, or a fingerprint an operator is to verify. It saves putting
// such things in the id or the message, to be parsed out again.
//
// The status is a result: [ItemPassed], [ItemFailed], [ItemSkipped] or
// [ItemWarned]. [ItemPending] is not, and is refused: NewItems names a
// step's targets. A failure fails the step as one from Add does, with msg as
// its error; one that has an error to keep, with a code or details, is Add's
// to record.
//
// The data is encoded as JSON when Record is called, and kept with the item
// in [ItemState], until the target's next result replaces both. Nil is no
// data. The result is not recorded, and the error saying so is kept for
// [Items.Err], if the data can't be encoded or is larger than
// [MaxItemDataBytes]. Strings in it are redacted, as a message is. Data that
// holds the value of an input [Secret] where redaction does not reach, in an
// object's key or a number, is refused with an error matching
// [ErrSecretRecorded].
func (i *Items) Record(id string, status ItemStatus, msg string, data any) {
	i.record(id, status, msg, data, nil)
}

// Err returns the errors kept so far, joined with [errors.Join] in the
// order they were kept, or nil if there are none: what the step is to
// return once every target has had its result. Last comes one error, which
// matches [ErrNoResult], for the targets named with [StepContext.NewItems]
// that have no result yet.
func (i *Items) Err() error {
	i.mu.Lock()
	defer i.mu.Unlock()

	var missing []string

	for _, id := range i.named {
		if !i.done[id] {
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

	if err := s.emit(Event{Kind: EventTargets, ItemStatus: ItemPending, Targets: valid}); err != nil {
		i.keep(err)

		return
	}

	i.mu.Lock()
	defer i.mu.Unlock()

	i.named = valid
}

// record records one result, and keeps the target's error, if it failed, and
// any error recording it returned. cause is the error a target failed with,
// if there was one to record; without it, msg says why it failed.
func (i *Items) record(id string, status ItemStatus, msg string, data any, cause error) {
	i.order.Lock()
	defer i.order.Unlock()

	switch {
	case cause != nil:
		i.keep(fmt.Errorf("%s: %w", id, cause))
	case status == ItemFailed && msg == "":
		i.keep(fmt.Errorf("%s: failed", id))
	case status == ItemFailed:
		i.keep(fmt.Errorf("%s: %s", id, msg))
	}

	if err := i.context().item(id, status, msg, data, errorInfo(cause)); err != nil {
		i.keep(err)
	}

	i.mu.Lock()
	defer i.mu.Unlock()

	if i.done == nil {
		i.done = map[string]bool{}
	}

	// A target whose result couldn't be recorded has the error saying so:
	// it needs no other.
	i.done[id] = true
}

// context is the step's context, or, for the zero Items, one that records
// nothing.
func (i *Items) context() *StepContext {
	if i.s == nil {
		return &StepContext{}
	}

	return i.s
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
