package pipeline

import (
	"context"
)

// Follow delivers the events in j to the observers, then keeps delivering new
// ones as an attempt writes them, as the function [Follow] does for a journal
// named by its path. It is for the program that is running the attempt, such
// as a server that streams it to browsers: call it on a goroutine of its own
// for each viewer. It follows a [MemoryJournal] too.
//
// It takes the same options, and returns the same state. It differs in this:
//
//   - It does not poll, and ignores Poll: it is woken as each event is
//     written. Any number of followers can be slow without holding up the run,
//     or each other.
//   - Where Follow asks whether a process holds the journal, it asks whether
//     an attempt is in progress on j. So it returns once the latest attempt
//     has ended, or at once if none has started, though j stays open. To be
//     sure of an attempt that is about to start on another goroutine, set
//     Next, with After the LastSeq of [Journal.State].
//   - It returns [ErrRunnerGone] when the latest attempt never finished and
//     none is in progress: an earlier process crashed, or the journal could
//     not be written.
//   - It returns [ErrJournalClosed] if j is closed while KeepFollowing or
//     Next waits for another attempt.
//
// The observers are given an event once j has recorded it, as the run's own
// are, but for the attempt's run.finished: they are given that once the
// attempt is over, and its Run or Rollback about to return, so whoever sees it
// can start the next attempt. Don't call Follow from one of the run's own
// observers, which the run waits for.
func (j *Journal) Follow(ctx context.Context, opts FollowOptions, observers ...Observer) (*State, error) {
	if err := j.usable(); err != nil {
		return newState(), err
	}

	return follow(ctx, &ownSource{storeReader: j.store.reader(), journal: j}, opts, observers)
}

// ownSource follows a journal that this process has open.
type ownSource struct {
	storeReader

	journal *Journal
}

func (o *ownSource) next(fn func(line []byte) error) error {
	o.end()

	return o.storeReader.next(fn)
}

// missing is nil: the journal was there to open.
func (*ownSource) missing() error { return nil }

func (o *ownSource) end() int64 {
	o.journal.mu.Lock()
	defer o.journal.mu.Unlock()

	o.catchUp()

	return o.storeReader.end()
}

func (o *ownSource) live() bool {
	o.journal.mu.Lock()
	defer o.journal.mu.Unlock()

	return o.journal.liveLocked()
}

// over waits until the attempt with that run ID has ended. If another has
// written to the journal since, it has. An event of its own after its
// run.finished, such as the warning that an observer panicked on that, says
// nothing.
func (o *ownSource) over(ctx context.Context, run string) error {
	for {
		o.journal.mu.Lock()
		over := !o.journal.busy.Load() || o.journal.run != run
		changed := o.journal.changedLocked()
		o.journal.mu.Unlock()

		if over {
			return nil
		}

		if err := waitFor(ctx, changed); err != nil {
			return err
		}
	}
}

func (o *ownSource) watch() func(context.Context) error {
	o.journal.mu.Lock()
	defer o.journal.mu.Unlock()

	if o.journal.closed {
		return func(context.Context) error { return ErrJournalClosed }
	}

	changed := o.journal.changedLocked()

	return func(ctx context.Context) error { return waitFor(ctx, changed) }
}

func waitFor(ctx context.Context, changed <-chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-changed:
		return nil
	}
}
