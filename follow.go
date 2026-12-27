package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"
)

// ErrRunnerGone is returned by [Follow] when the journal's latest attempt,
// or with [FollowOptions.Next] the attempt it follows, never finished and its
// runner is gone: it crashed or was killed. The run can be resumed.
var ErrRunnerGone = errors.New("pipeline: the run did not finish, and its runner is gone")

// errFollowDone ends a read once the attempt Follow was asked to follow
// has finished.
var errFollowDone = errors.New("pipeline: follow: the attempt has finished")

// DefaultFollowPoll is how often [Follow] looks for new events.
const DefaultFollowPoll = 250 * time.Millisecond

// History says which of the events already in the journal [Follow] replays
// before it follows new ones.
type History int

// The history choices.
const (
	// HistoryAll replays every event.
	HistoryAll History = iota
	// HistoryLifecycle replays only lifecycle events: runs, groups, steps,
	// values, items and recorded warnings. A viewer attaching late gets the
	// plan and where everything stands, without hours of old output.
	// [FollowOptions.HistoryInclude] adds other kinds to it.
	HistoryLifecycle
)

// FollowOptions configures [Follow].
type FollowOptions struct {
	// After skips events up to and including this sequence number. A viewer
	// that has a [State] follows on from its LastSeq. With Next, it says
	// where to look for the attempt to follow: one before an attempt's
	// [AttemptState.Seq] to follow that attempt from its start.
	After int64
	// History chooses what is replayed of the events already in the journal
	// when Follow is called. Events written later are always delivered.
	History History
	// HistoryInclude lists kinds that [HistoryLifecycle] replays as well,
	// such as [EventCustom] and [EventStepRetry] for a viewer that shows
	// custom events or counts retries. Old events of the best-effort kinds
	// it does not list are still passed over without being decoded. Listing
	// [EventOutput] replays all the old output, decoding every line of it.
	// It is ignored with [HistoryAll], which replays every kind, and has no
	// effect on events written after Follow is called.
	HistoryInclude []EventKind
	// KeepFollowing makes Follow wait for further attempts instead of
	// returning when the run has ended, or its runner has gone. It then
	// returns only when its context is done. It can't be used with Next.
	KeepFollowing bool
	// Next makes Follow follow one attempt to its end, instead of the
	// journal's latest: the first to start after After, whose run.started
	// is the first with a sequence number greater than After. A rollback is
	// an attempt like any other. An attempt that started before it is passed
	// over, even one that never finished. With After zero, it is the
	// journal's first attempt.
	//
	// It is for a launcher that starts a run in another process and follows
	// it: it reads the journal's LastSeq with [Inspect] before it starts the
	// run, zero when there is no journal yet, and passes it as After. Follow
	// then follows the attempt that run writes, whatever its run ID. Without
	// Next, Follow could find the attempt before, which has finished, and
	// return before the new one had started.
	//
	// It is for a viewer that attaches to an attempt already started too,
	// such as the one running: it passes the attempt's [AttemptState.Seq]
	// less one, from [Inspect], as After. The attempt's run.started is then
	// the first after After, so the viewer gets the attempt from its start,
	// plan and all, and nothing of the attempts before it; with
	// [HistoryLifecycle], without its old output. Without Next, Follow can't
	// do that: from After zero it replays every attempt before, and from the
	// journal's LastSeq it leaves out the attempt's run.started, and with it
	// the plan.
	//
	// Follow waits for the attempt to start, and for the journal to appear,
	// however long that takes. It returns once it has read the attempt's
	// run.finished, and reads no further: the attempt is the last of the
	// returned state's Attempts, whatever came after it. The observers are
	// given that attempt's events alone, as its runner's observers were, and
	// nothing of an earlier attempt, even what it wrote after After. History
	// applies to them as to any, so a viewer that attaches late still gets
	// the attempt's earlier events, or their lifecycle; After leaves none of
	// them out, as they all come after it. The state counts every event, of
	// every attempt, up to where Follow stopped.
	//
	// Follow can't tell an attempt yet to start from one that never will: a
	// run refused before it starts, by [ErrJournalBusy] or [ErrPlanChanged]
	// say, writes nothing. Bound the wait with ctx. A launcher that has seen
	// the run's process exit can end it if [Inspect] shows no more attempts
	// than before the run was started: one that ended has written all it
	// will, and Follow returns of itself once it has read it. Nor can Follow
	// tell who started an attempt: it follows the first after After,
	// whichever process wrote it.
	//
	// It can't be used with KeepFollowing.
	Next bool
	// Poll is how often to look for new events. Zero means
	// [DefaultFollowPoll].
	Poll time.Duration
	// FlushTimeout is how long Follow waits in all, before it returns, for
	// observers that are a [Flusher] to catch up. Zero means
	// [DefaultFlushTimeout]; less than zero means it does not wait.
	FlushTimeout time.Duration
}

// Follow delivers the events in the journal file named by journal to the
// observers, then keeps delivering new ones as a run writes them, like tail -f.
// It reads without locking, so it works from any process and cannot disturb the
// run. Observers get exactly the events the runner's own observers got.
//
// It returns the journal replayed as far as it read it: what [Inspect] would
// have returned at that moment. A viewer that exits with the run's status
// reads the latest attempt's outcome from it, without reading the journal
// again. Every event counts towards it, whatever After and History leave out
// of what the observers are given. The state is returned with every error
// below too, as far as the journal could be read, and is never nil.
//
// Its error is:
//
//   - nil, when it has delivered the end of the latest attempt and no process
//     holds the journal. A journal file with no attempts, or none yet, counts.
//     With Next set, as soon as it has read the end of the attempt it
//     follows.
//   - an error that matches [ErrNoJournal] and [io/fs.ErrNotExist], when
//     there has been no journal file at the path while Follow looked, and no
//     process holds one there.
//   - [ErrRunnerGone], when the latest attempt never finished and no process
//     holds the journal. Everything written has been delivered. With Next
//     set, when the attempt it follows has started and never finished, and
//     no process holds the journal or another attempt has started since:
//     everything that attempt wrote has been delivered.
//   - the context's error, when ctx is done.
//   - an error, at once, when Next and KeepFollowing are both set.
//   - [ErrJournalCorrupt], for a journal that is damaged, or
//     [ErrJournalTooNew], for one a newer release wrote.
//
// With KeepFollowing set, the first three cases wait for another attempt
// instead: a viewer started before the run waits for its journal to appear.
// With Next set, Follow waits in the first two until the attempt it follows
// has started.
//
// A panic in an observer ends Follow with an error. Before it returns,
// Follow waits for observers that are a [Flusher], such as an
// [AsyncObserver], to deliver what they were given, even when ctx is done.
func Follow(ctx context.Context, journal string, opts FollowOptions, observers ...Observer) (*State, error) {
	return follow(ctx, &pathSource{journalReader: journalReader{path: journal}, poll: opts.Poll, locked: journalLocked}, opts, observers)
}

// follow is what [Follow] does with the journal that src reads.
func follow(ctx context.Context, src followSource, opts FollowOptions, observers []Observer) (*State, error) {
	if opts.Next && opts.KeepFollowing {
		// One attempt has one end: there is nothing to keep following.
		return newState(), errors.New("pipeline: follow: FollowOptions.Next and KeepFollowing can't be used together")
	}

	f := &follower{src: src, opts: opts, observers: observers, state: newState()}

	err := f.run(ctx)
	if errors.Is(err, errFollowDone) {
		err = nil
	}

	timeout := opts.FlushTimeout
	if timeout == 0 {
		timeout = DefaultFlushTimeout
	}

	flushObservers(ctx, observers, timeout)

	f.state.LastSeq = f.seq
	f.state.Live = src.live()

	return f.state, err
}

// followSource is a journal being followed: a file that any process may be
// writing, or the journal of an attempt in this one.
type followSource interface {
	// next calls fn with each line after the last one read, as
	// [journalReader.next] does. A journal that does not exist yet has none,
	// and missing says why, until one does.
	next(fn func(line []byte) error) error
	missing() error
	// position is where the line being read starts, and end where the journal
	// ends now, on a scale of the source's own.
	position() int64
	end() int64
	// live reports whether whoever writes the journal still may: the process
	// that holds the file, or the attempt in progress in this one.
	live() bool
	// over waits, for an attempt whose run.finished has the sequence number
	// seq, until the attempt has let go of the journal, if the source can
	// tell.
	over(ctx context.Context, seq int64) error
	// watch returns a function that waits until the journal may have
	// something new since watch was called, and fails if it never will.
	watch() (wait func(ctx context.Context) error)
}

// pathSource follows a journal file named by its path, by looking at it every
// so often.
type pathSource struct {
	journalReader

	poll time.Duration
	// locked reports whether a process holds the journal at a path.
	locked func(path string) bool
	// absent is the error that found no journal file at the path, as long as
	// none has been found there.
	absent error
}

func (p *pathSource) next(fn func(line []byte) error) error {
	err := p.journalReader.next(fn)

	if errors.Is(err, os.ErrNotExist) {
		if p.offset == 0 {
			p.absent = err
		}

		return nil
	}

	if err == nil {
		p.absent = nil
	}

	return err
}

func (p *pathSource) missing() error { return p.absent }

func (p *pathSource) position() int64 { return p.offset }

func (p *pathSource) end() int64 {
	info, err := os.Stat(p.path)
	if err != nil {
		return 0
	}

	return info.Size()
}

func (p *pathSource) live() bool { return p.locked(p.path) }

func (*pathSource) over(context.Context, int64) error { return nil }

func (p *pathSource) watch() func(context.Context) error {
	return func(ctx context.Context) error {
		poll := p.poll
		if poll <= 0 {
			poll = DefaultFollowPoll
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
			return nil
		}
	}
}

// follower is one Follow call's progress through the journal.
type follower struct {
	src       followSource
	opts      FollowOptions
	observers []Observer

	// history is where the journal ended when Follow began. Events that
	// start before it are history; the History option applies to those only.
	history int64
	// seq is the last sequence number read; open is whether the latest
	// attempt has started and not finished.
	seq  int64
	open bool
	// started is whether the attempt that opts.Next follows has started,
	// and runID is its run ID once it has.
	started bool
	runID   string
	// state is the journal replayed so far.
	state *State
}

func (f *follower) run(ctx context.Context) error {
	f.history = f.src.end()

	for {
		wait := f.src.watch()

		if err := f.read(ctx); err != nil {
			return err
		}

		next, err := f.afterRead(ctx)

		switch {
		case err != nil:
			return err
		case next == followAgain:
			continue
		case next == followEnd && f.open:
			return ErrRunnerGone
		case next == followEnd && f.src.missing() != nil:
			return noJournal(f.src.missing())
		case next == followEnd:
			return nil
		}

		if err := wait(ctx); err != nil {
			return err
		}
	}
}

// What to do after a read has reached the end of the journal.
const (
	followWait  = iota // wait a poll interval, then read again
	followAgain        // read again at once
	followEnd          // nothing more will come
)

// afterRead decides what follows a read that reached the end of the journal.
func (f *follower) afterRead(ctx context.Context) (int, error) {
	// The attempt asked for may not have started yet, whoever holds the
	// journal: its runner may not have taken it.
	if f.opts.Next && !f.started {
		return followWait, nil
	}

	if f.src.live() {
		return followWait, nil
	}

	// Nobody held the journal at that moment. Read once more before
	// deciding: the runner may have written its last events and closed
	// between the read and the check.
	before := f.seq

	if err := f.read(ctx); err != nil {
		return followWait, err
	}

	switch {
	case f.seq != before:
		// Something was written in between, perhaps by a new runner that now
		// holds the journal. Look again from the top.
		return followAgain, nil
	case f.opts.KeepFollowing:
		return followWait, nil
	default:
		return followEnd, nil
	}
}

// read delivers the complete events written since the last read. It returns
// the context's error as soon as the context is done, leaving the rest
// unread, and stops at the end of the attempt opts.Next follows.
func (f *follower) read(ctx context.Context) error {
	if err := f.src.next(func(line []byte) error { return f.line(ctx, line) }); err != nil {
		return err
	}

	return ctx.Err()
}

// line takes in one line of the journal, unless it is old output passed
// over. The source's position is still where the line starts.
func (f *follower) line(ctx context.Context, line []byte) error {
	if err := ctx.Err(); err != nil {
		return halt(err)
	}

	if f.passOver(line) {
		return nil
	}

	e, err := decodeEvent(line)
	if err != nil {
		return err
	}

	if e.Seq <= f.seq {
		return fmt.Errorf("sequence number %d follows %d", e.Seq, f.seq)
	}

	return f.take(ctx, e)
}

// take counts an event towards the state, and delivers it if the options
// say to. The source's position is still where the event's line starts.
func (f *follower) take(ctx context.Context, e Event) error {
	if e.Kind == EventRunFinished {
		if err := f.src.over(ctx, e.Seq); err != nil {
			return halt(err)
		}
	}

	target := f.target(e)

	// One runner holds the journal at a time, and Follow stops at the end
	// of the attempt it follows: another attempt's event after its start
	// means its runner let go of the journal without finishing it. The
	// state ends with the attempt, as the read does.
	if f.started && !target {
		return halt(ErrRunnerGone)
	}

	f.seq = e.Seq

	f.state.apply(e)

	switch e.Kind { //nolint:exhaustive // Only these two say whether an attempt is open.
	case EventRunStarted:
		f.open = true
	case EventRunFinished:
		f.open = false
	}

	old := f.src.position() < f.history
	other := f.opts.Next && !target

	if !other && e.Seq > f.opts.After && (!old || !f.skipsOld(e.Kind)) {
		if err := f.deliver(ctx, e); err != nil {
			return err
		}
	}

	if target && e.Kind == EventRunFinished {
		return halt(errFollowDone)
	}

	return nil
}

// target reports whether e is of the attempt that opts.Next follows: the
// first to start after After.
func (f *follower) target(e Event) bool {
	if f.opts.Next && !f.started && e.Kind == EventRunStarted && e.Seq > f.opts.After {
		f.started, f.runID = true, e.Run
	}

	return f.started && e.Run == f.runID
}

// passOver reports whether line is old output that the viewer asked to skip,
// and if so takes its place in the sequence without decoding it. Anything
// unusual about the line is left to the decoder to report. The source's
// position is still where the line starts.
func (f *follower) passOver(line []byte) bool {
	if f.opts.History != HistoryLifecycle || f.src.position() >= f.history {
		return false
	}

	env, ok := peekEvent(line)
	if !ok || !env.chatter || !f.skipsOld(env.kind) || env.v > SchemaVersion || env.seq <= f.seq {
		return false
	}

	f.seq = env.seq

	return true
}

// skipsOld reports whether the History options leave events of a kind out of
// the history.
func (f *follower) skipsOld(kind EventKind) bool {
	return f.opts.History == HistoryLifecycle && !kind.Durable() && !slices.Contains(f.opts.HistoryInclude, kind)
}

func (f *follower) deliver(ctx context.Context, e Event) error {
	for _, o := range f.observers {
		if v := observe(ctx, o, e); v != nil {
			// An observer's panic is not damage to the journal.
			return halt(&observerPanicError{observer: o, value: v})
		}
	}

	return nil
}

// observerPanicError is a panic recovered from an observer during Follow.
type observerPanicError struct {
	observer Observer
	value    any
}

func (e *observerPanicError) Error() string {
	return fmt.Sprintf("pipeline: follow: observer %T panicked: %v", e.observer, e.value)
}
