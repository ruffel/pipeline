package pipeline

import (
	"context"
	"fmt"
)

// emit stores e in the journal, then gives it to the observers. If the
// journal can't be written the run is cancelled, and every later emit
// returns the same error.
func (r *runner) emit(e Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.emitLocked(e)
}

// emitLocked is emit, with r.mu held.
//
// The start of a step or group that a stop keeps from starting is refused
// here, with ErrStopped, and not written: deciding under r.mu means no start
// is written once the stop has been, however late it was admitted. And the
// finished event of the element WithStopAfter named makes the stop here,
// before r.mu is released, so no other goroutine can see the element
// finished and the run not yet stopping.
func (r *runner) emitLocked(e Event) error {
	if r.fatal != nil {
		return r.fatal
	}

	if r.startRefused(e) {
		r.halt()

		return ErrStopped
	}

	redacted, err := r.noteDropped(r.redact.event(e))
	if err != nil {
		return err
	}

	redacted.Run, redacted.V = r.id, r.version
	if redacted.TS.IsZero() {
		redacted.TS = r.clock.Now().UTC()
	}

	stored, err := r.journal.append(redacted)
	if err != nil {
		r.fatal = err
		r.cancel(r.fatal)

		return r.fatal
	}

	if stored.Kind == EventStopRequested {
		r.noteRequested(stored)
	}

	stopAfter := r.stopsAfter(e)
	if stopAfter {
		r.stop.fire(StopRequest{Mode: StopGraceful, By: byStopAfter, Who: r.stopAfter.path})
	}

	r.deliver(stored)

	// The stop is written next, after any warning that delivering wrote.
	if stopAfter && r.fatal == nil {
		r.noteStopLocked()
	}

	// Delivering may have written warnings about panicking observers; if one
	// of those writes failed, the journal is broken and the caller must stop.
	return r.fatal
}

// noteDropped writes, before e, a warning for each part of e's error that
// was left out: its code or its details, which redaction may have dropped
// too. It returns e without the notes.
func (r *runner) noteDropped(e Event) (Event, error) {
	var notes []string

	e.Error, notes = e.Error.takeDropped()

	for _, note := range notes {
		if e.Kind == EventItem {
			note = fmt.Sprintf("item %q: %s", e.Item, note)
		}

		if err := r.emitLocked(Event{Kind: EventMessage, Level: LevelWarn, Path: e.Path, Message: note}); err != nil {
			return e, err
		}
	}

	return e, nil
}

// deliver hands e to every observer, dropping any that panic and recording
// a warning for each.
func (r *runner) deliver(e Event) {
	var panicked []string

	kept := make([]Observer, 0, len(r.observers))

	for _, o := range r.observers {
		if v := observe(r.obsCtx, o, e); v != nil {
			panicked = append(panicked, fmt.Sprintf("observer %T panicked and was removed: %v", o, v))

			continue
		}

		kept = append(kept, o)
	}

	r.observers = kept

	for _, msg := range panicked {
		_ = r.emitLocked(Event{Kind: EventMessage, Level: LevelWarn, Message: msg})
	}
}

// observe calls o and returns what it panicked with, if anything.
func observe(ctx context.Context, o Observer, e Event) any {
	var recovered any

	func() {
		defer func() { recovered = recover() }()

		o.OnEvent(ctx, e)
	}()

	return recovered
}
