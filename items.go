package pipeline

import (
	"errors"
	"fmt"
	"sync"
)

// Items collects a step's results for the targets it fans out over, such as
// the hosts of a call made to each. It records each result as
// [StepContext.ItemWith] does, and keeps the errors the step is to return,
// so that a step carries on across all its targets and fails at the end if
// any of them did:
//
//	items := sc.Items()
//	for _, host := range hosts {
//		items.Add(host, upgrade(ctx, host), "upgraded")
//	}
//
//	return items.Err()
//
// What fails the step is what it returns, as ever: Items only gathers it.
// [Items.Err] holds a target's error from Add, prefixed with the target's
// id, and any error recording a result returned, such as one matching
// [ErrSecretRecorded] for an id that holds an input secret, or a journal
// that can no longer be written. A target that is warned about or skipped
// is not an error: only a failure to record it is kept.
//
// Items is safe for concurrent use, so goroutines working on targets of
// their own can share one. Get one from [StepContext.Items]; the zero Items
// records nothing, and keeps [ErrStepReturned] for each result.
type Items struct {
	s *StepContext

	// order serialises results, so the errors are kept in the order the
	// results were recorded. It is held while observers see the event, so
	// Err takes only mu, which guards errs and is never held while an
	// observer runs: an observer may call Err.
	order sync.Mutex
	mu    sync.Mutex
	errs  []error
}

// Items returns a new, empty [Items] that records the step's results for
// its targets. Each call returns a new one, keeping no errors from any
// other, so a step's next try starts afresh if it calls Items again.
func (s *StepContext) Items() *Items {
	return &Items{s: s}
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

// Err returns the errors kept so far, joined with [errors.Join] in the
// order they were kept, or nil if there are none: what the step is to
// return once every target has had its result.
func (i *Items) Err() error {
	i.mu.Lock()
	defer i.mu.Unlock()

	return errors.Join(i.errs...)
}

// record records one result, with failed, if not nil, as its error, and
// keeps failed, prefixed with the id, and any error recording it returned.
func (i *Items) record(id string, status ItemStatus, msg string, data any, failed error) {
	i.order.Lock()
	defer i.order.Unlock()

	if failed != nil {
		i.keep(fmt.Errorf("%s: %w", id, failed))
	}

	s := i.s
	if s == nil {
		s = &StepContext{}
	}

	if err := s.item(id, status, msg, data, errorInfo(failed)); err != nil {
		i.keep(err)
	}
}

// keep adds err to the errors Err returns.
func (i *Items) keep(err error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	i.errs = append(i.errs, err)
}
