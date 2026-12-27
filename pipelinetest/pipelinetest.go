// Package pipelinetest helps test plans and steps built with pipeline: it runs
// one step on its own, and its Undo, checks that a step and its Undo survive
// a crash, simulates a crash at any point of a run, controls the clock,
// renders a journal compactly for assertions, and compares what an observer
// or a status view makes of a recorded journal with a golden file.
//
// [RunStep] tests one step without its plan. It runs the step as a real run
// would, Check before Run, and returns what the step recorded:
//
//	r := pipelinetest.RunStep(t, restartStep,
//		pipelinetest.Under("upgrade/nodes/node1"),
//		pipelinetest.Given("upgrade/backup", "archive", "/var/backup.tar"))
//	require.NoError(t, r.Err)
//	assert.Equal(t, []string{"restarting services on node1"}, r.Messages())
//
// The plan RunStep builds has a step only at the paths given to it, so
// loading a record of any other path fails with
// [pipeline.ErrUnknownPath]. To test
// the branch where an earlier step ran and recorded nothing, give its path
// with [Ran]: loading a record of it then reports no value and no error.
//
// [CheckIdempotent] checks the contract every step must keep: a crash at any
// point of its run, and a resume, still ends with the step passed. Give it a
// function that makes a fresh fake system, which checks its final state in a
// t.Cleanup, and one that builds the step on it:
//
//	pipelinetest.CheckIdempotent(t, func(t *testing.T) *fakeNode {
//		sys := newFakeNode()
//		t.Cleanup(func() { assert.True(t, sys.Upgraded()) })
//		return sys
//	}, func(sys *fakeNode) pipeline.StepNode {
//		return pipeline.Effect("packages", installStep(sys))
//	})
//
// [RunUndo] and [CheckUndoIdempotent] do the same for a step's Undo. RunUndo
// runs the step and rolls it back, and returns what the Undo did.
// CheckUndoIdempotent crashes the rollback after each event the Undo writes,
// and the run just as Run is called, and checks that a rollback after the
// restart still passes.
//
// A crash is simulated by [CrashAfter]: a journal that stops accepting
// writes right after a chosen event is stored. The run then stops at its next write, exactly as
// if the process had died there, and the test can inspect what the journal
// recorded, which is what a resumed run will read:
//
//	crash := pipelinetest.CrashAfter("upgrade/node1/packages", pipelinetest.Running)
//	_, err := pipeline.Run(ctx, plan, crash.Journal)
//	// errors.Is(err, pipelinetest.ErrCrashed), and crash.Crashed() is true.
//	state, _ := crash.Journal.State()
//	// state.Element("upgrade/node1/packages") is started, with RunCalled set.
//
//	crash.Restart()
//	_, err = pipeline.Run(ctx, plan, crash.Journal) // resumes
//
// Code that runs between the crash point and the run's next write still
// runs: a crash at [Running] lets Run do its work, but nothing after it is
// recorded. That is the moment between a step changing the system and the
// journal saying so, which is the hazard resume has to handle.
//
// It is a journal that stops, not a process that dies, and that sets what
// these crashes can show:
//
//   - The crash points are the run's writes to the journal. A step that
//     changes the system in several stages, with nothing written between
//     them, is crashed before the first and after the last, never between
//     two. To test those, have the step Record what it is about to do, or
//     make the fake system fail at that stage.
//   - The step's code is not cut off: it runs on to its next write, which
//     fails. Its deferred functions run, and so does whatever it started.
//   - The journal is in memory. Nothing here is about a file, a sync or a
//     disk: a test of those kills a child process working on a file journal.
//
// And a resumed run that passes has only passed. Whether it did its work
// once or twice is for the test to check, on the system's final state.
//
// # Time and traces
//
// A [FakeClock], given to a run with [pipeline.WithClock] or to RunStep with
// [WithRunOptions], moves only when the test advances it, so tries, timeouts
// and a step's own waits take no real time. [Trace] renders a journal's
// lifecycle events as short lines, for asserting the order a run took.
//
// # Golden files
//
// An observer or a status view is tested against journals recorded from
// real runs, checked in under testdata. [ReadJournal] reads one,
// [pipeline.SplitAttempts] splits its events by attempt, [Play] gives them to
// an observer as a run would, and [Golden] compares the text with
// testdata/<name>.golden:
//
//	events := pipelinetest.ReadJournal(t, "testdata/deploy.jsonl")
//
//	var out bytes.Buffer
//	for _, attempt := range pipeline.SplitAttempts(events) {
//		pipelinetest.Play(t, attempt, pipeline.NewPlainObserver(&out))
//	}
//	pipelinetest.Golden(t, "deploy-plain", out.Bytes())
//
//	st, err := pipeline.Replay(events)
//	require.NoError(t, err)
//	pipelinetest.Golden(t, "deploy-state", []byte(pipeline.DescribeState(st)))
//
// A golden file that differs fails the test with a line diff. Run the tests
// with PIPELINETEST_UPDATE=1, [UpdateEnv], to write what they got instead:
//
//	PIPELINETEST_UPDATE=1 go test ./...
//
// Reading a journal takes no lock, so these work on every platform; only
// recording one to a file needs a platform with file journals.
package pipelinetest

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/internal/clockhook"
	"github.com/ruffel/pipeline/internal/journalhook"
)

// ErrCrashed is the error every write fails with after a simulated crash.
var ErrCrashed = errors.New("pipelinetest: simulated crash")

// Point is a moment in a step's life at which to crash: just after one of
// its events is stored.
type Point string

// The points every step passes through. Running is reached only if Check
// found the work not done.
const (
	// Started is just after step.started: Check has not run.
	Started Point = "step.started"
	// Running is just after step.running: Run is about to be called.
	Running Point = "step.running"
	// Finished is just after step.finished: the outcome is recorded.
	Finished Point = "step.finished"
	// GroupFinished is just after a group's group.finished. Use it with the
	// group's path.
	GroupFinished Point = "group.finished"
)

// The points a gate passes through, besides a step's.
const (
	// GateWaiting is just after gate.waiting: the gate is waiting for
	// approval.
	GateWaiting Point = "gate.waiting"
	// GateReleased is just after gate.released: the gate is released, and
	// has not finished.
	GateReleased Point = "gate.released"
)

// The points a rollback passes through for each step with an Undo.
const (
	// UndoStarted is just after undo.started: Undo is about to be called.
	UndoStarted Point = "undo.started"
	// UndoFinished is just after undo.finished: the undo's outcome is
	// recorded.
	UndoFinished Point = "undo.finished"
)

// Value is the point just after the step records key with Record.
func Value(key string) Point {
	return Point("value:" + key)
}

// Item is the point just after the step records its result for target id.
func Item(id string) Point {
	return Point("item:" + id)
}

// Crash is a memory journal that crashes at a chosen point.
type Crash struct {
	// Journal is the journal to run against, and to inspect afterwards.
	Journal *pipeline.Journal

	crashed  atomic.Bool
	disarmed atomic.Bool
}

// CrashAfter returns a memory journal that crashes just after the step at
// path reaches point: that event is stored, and every later write fails
// with [ErrCrashed].
func CrashAfter(path string, point Point) *Crash {
	c := &Crash{}

	c.Journal = hooked(pipeline.MemoryJournal(), func(e pipeline.Event) error {
		if c.crashed.Load() {
			return ErrCrashed
		}

		if !c.disarmed.Load() && e.Path == path && matches(e, point) {
			c.crashed.Store(true)
		}

		return nil
	})

	return c
}

// hooked installs hook on j: see the internal journalhook package.
func hooked(j *pipeline.Journal, hook func(pipeline.Event) error) *pipeline.Journal {
	journalhook.Set(j, hook)

	return j
}

// Crashed reports whether the crash point was reached.
func (c *Crash) Crashed() bool {
	return c.crashed.Load()
}

// Restart simulates the process starting again after the crash: the journal
// accepts writes once more, and the crash point is disarmed. Run against the
// same journal then resumes.
func (c *Crash) Restart() {
	c.disarmed.Store(true)
	c.crashed.Store(false)
}

func matches(e pipeline.Event, p Point) bool {
	switch {
	case strings.HasPrefix(string(p), "value:"):
		return e.Kind == pipeline.EventValue && e.Key == strings.TrimPrefix(string(p), "value:")
	case strings.HasPrefix(string(p), "item:"):
		return e.Kind == pipeline.EventItem && e.Item == strings.TrimPrefix(string(p), "item:")
	default:
		return string(e.Kind) == string(p)
	}
}

// FakeClock is a [pipeline.Clock] that only moves when told to. Waits
// between tries, gate timeouts, step timeouts and a step's own waits with
// [pipeline.StepContext.Sleep] are timed on it, so a test advances past them
// instead of sleeping. [pipeline.StepContext.Now] reads it.
//
// A step timed on a FakeClock finds its context ends, with
// [context.DeadlineExceeded], once the clock has been advanced past its
// timeout, and not before, however long it really takes. Its context has no
// deadline of its own, since the clock's time is not the real one.
type FakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []waiter
}

type waiter struct {
	at time.Time
	ch chan time.Time
}

// NewFakeClock returns a FakeClock set to start.
func NewFakeClock(start time.Time) *FakeClock {
	return &FakeClock{now: start}
}

// Now implements [pipeline.Clock].
func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

// After implements [pipeline.Clock]. The channel receives once the clock has
// been advanced by d; at once if d is zero or less.
func (c *FakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	ch := make(chan time.Time, 1)

	if d <= 0 {
		ch <- c.now

		return ch
	}

	c.waiters = append(c.waiters, waiter{at: c.now.Add(d), ch: ch})

	return ch
}

// Advance moves the clock on by d, firing every wait that falls due.
func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)

	kept := c.waiters[:0]

	for _, w := range c.waiters {
		if w.at.After(c.now) {
			kept = append(kept, w)

			continue
		}

		w.ch <- c.now
	}

	c.waiters = kept
}

// Waiters returns how many waits have not fallen due, so a test can tell
// when a step has started its backoff, or a Sleep. A step with a timeout has
// a wait for it while each try, or its Undo, runs.
func (c *FakeClock) Waiters() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return len(c.waiters)
}

// release forgets the wait that returned ch, if it has not fallen due.
func (c *FakeClock) release(ch <-chan time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.waiters = slices.DeleteFunc(c.waiters, func(w waiter) bool { return w.ch == ch })
}

// A step's timeout is a wait the run gives up once the try ends: see the
// internal clockhook package.
func init() { //nolint:gochecknoinits // The only way to reach a FakeClock without exporting the hook.
	clockhook.Release = func(clock any, ch <-chan time.Time) {
		if c, ok := clock.(*FakeClock); ok {
			c.release(ch)
		}
	}
}

// Trace renders a journal's lifecycle events as "kind path [outcome[/reason]]"
// lines, for comparing sequences in tests. Events of kinds listed in also
// are included too.
func Trace(events []pipeline.Event, also ...pipeline.EventKind) []string {
	want := map[pipeline.EventKind]bool{
		pipeline.EventRunStarted: true, pipeline.EventRunFinished: true,
		pipeline.EventGroupStarted: true, pipeline.EventGroupFinished: true,
		pipeline.EventStepStarted: true, pipeline.EventStepRunning: true, pipeline.EventStepFinished: true,
	}
	for _, k := range also {
		want[k] = true
	}

	out := make([]string, 0, len(events))

	for _, e := range events {
		if !want[e.Kind] {
			continue
		}

		line := string(e.Kind) + " " + e.Path

		if e.Outcome != "" {
			line += " " + string(e.Outcome)

			if e.Reason != "" {
				line += "/" + string(e.Reason)
			}
		}

		out = append(out, line)
	}

	return out
}
