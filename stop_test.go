package pipeline_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stopsWith returns a step that asks s to stop, then passes.
func stopsWith(s *pipeline.Stopper) pipeline.Step {
	return pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		s.Stop("alice")

		return nil
	})
}

func TestStop_ARunningStepFinishesAndNothingNewStarts(t *testing.T) {
	t.Parallel()

	var c calls

	stopper := pipeline.NewStopper()
	plan := mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("a", pipeline.StepFunc(func(ctx context.Context, s *pipeline.StepContext) error {
				c.add("a")

				return stopsWith(stopper).Run(ctx, s)
			})),
			pipeline.Effect("b", counted(&c, "b", nil)),
		),
		pipeline.Effect("c", counted(&c, "c", nil)),
	)

	j := pipeline.MemoryJournal()
	first := resumeOn(t, j, plan, pipeline.WithStopper(stopper))

	require.ErrorIs(t, first.err, pipeline.ErrStopped)
	assert.Equal(t, pipeline.ErrStopped, first.err, "nothing failed, so the stop is the whole error")
	assert.Equal(t, pipeline.OutcomeStopped, first.res.Outcome)
	assert.Equal(t, []string{
		"group.started p/g",
		"step.started p/g/a",
		"step.running p/g/a",
		"step.finished p/g/a passed",
		"group.finished p/g stopped",
	}, trace(first.events))

	// The request is recorded as it is made, while a still runs or just
	// after: before anything is kept from starting.
	got := trace(first.events, pipeline.EventStopRequested)
	assert.Less(t, slices.Index(got, "stop.requested p"), slices.Index(got, "group.finished p/g stopped"))
	assert.Greater(t, slices.Index(got, "stop.requested p"), slices.Index(got, "step.running p/g/a"))

	state, err := j.State()
	require.NoError(t, err)
	assert.Equal(t, pipeline.SituationResume, state.Next().Situation, "a stopped run is unfinished")
	assert.Equal(t, &pipeline.StopRequest{Mode: pipeline.StopGraceful, By: "stopper", Who: "alice"}, state.Attempts[0].Stop)
	assert.Equal(t, pipeline.OutcomeStopped, state.Attempts[0].Outcome)
	assert.Equal(t, pipeline.StatusStopped, state.Element("p/g").Status)
	assert.Equal(t, pipeline.StatusNotReached, state.Element("p/g/b").Status)
	assert.Equal(t, pipeline.StatusNotReached, state.Element("p/c").Status)

	// A resume does only what the stop left.
	second := resumeOn(t, j, plan)

	require.NoError(t, second.err)
	assert.Equal(t, []string{
		"group.started p/g",
		"step.finished p/g/a skipped/earlier-attempt",
		"step.started p/g/b",
		"step.running p/g/b",
		"step.finished p/g/b passed",
		"group.finished p/g passed",
		"step.started p/c",
		"step.running p/c",
		"step.finished p/c passed",
	}, trace(second.events, pipeline.EventStopRequested))
	assert.Equal(t, 1, c.get("a"))
	assert.Equal(t, 1, c.get("b"))
	assert.Equal(t, 1, c.get("c"))
}

// A step waiting to be tried again is not: it fails with its last error.
func TestStop_EndsAWaitBetweenTries(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	stopOnRetry := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventStepRetry {
			stopper.Stop("")
		}
	})

	start := time.Now()
	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("a", fail("boom")).Tries(5, time.Hour),
		pipeline.Effect("b", ok()),
	), pipeline.WithStopper(stopper), pipeline.WithObservers(stopOnRetry))

	assert.Less(t, time.Since(start), time.Minute, "the hour's wait was cut short")
	require.ErrorIs(t, out.err, pipeline.ErrStopped)
	require.ErrorContains(t, out.err, "p/a: boom")
	assert.Equal(t, pipeline.OutcomeStopped, out.res.Outcome)

	assert.Equal(t, []string{
		"step.started p/a",
		"step.running p/a",
		"step.retry p/a",
		"stop.requested p",
		"step.finished p/a failed",
	}, trace(out.events, pipeline.EventStepRetry, pipeline.EventStopRequested))

	a := out.state.Element("p/a")
	assert.Equal(t, pipeline.StatusFailed, a.Status)
	require.NotNil(t, a.Error)
	assert.Equal(t, "boom", a.Error.Message, "recorded with its last error")
}

func TestStop_AParallelGroupFinishesWhatIsRunningAndStartsNothingMore(t *testing.T) {
	t.Parallel()

	var (
		c       calls
		running sync.WaitGroup
	)

	stopper := pipeline.NewStopper()
	release := make(chan struct{})
	recorded := make(chan struct{})

	blocking := func(name string) pipeline.Step {
		return pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
			c.add(name)
			running.Done()
			<-release

			return nil
		})
	}

	running.Add(2)

	go func() {
		running.Wait()
		stopper.Stop("")
		<-recorded
		close(release)
	}()

	seen := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventStopRequested {
			close(recorded)
		}
	})

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("a", blocking("a")),
			pipeline.Effect("b", blocking("b")),
			pipeline.Effect("c", counted(&c, "c", nil)),
			pipeline.Effect("d", counted(&c, "d", nil)),
		).Parallel(2),
	), pipeline.WithStopper(stopper), pipeline.WithObservers(seen))

	assert.Equal(t, pipeline.ErrStopped, out.err)
	assert.Equal(t, pipeline.OutcomeStopped, out.res.Outcome)
	assert.Equal(t, pipeline.StatusPassed, out.state.Element("p/g/a").Status)
	assert.Equal(t, pipeline.StatusPassed, out.state.Element("p/g/b").Status)
	assert.Equal(t, pipeline.StatusNotReached, out.state.Element("p/g/c").Status)
	assert.Equal(t, pipeline.StatusNotReached, out.state.Element("p/g/d").Status)
	assert.Equal(t, pipeline.StatusStopped, out.state.Element("p/g").Status)
	assert.Zero(t, c.get("c")+c.get("d"))
}

func TestStop_BeforeTheRunStartsNothing(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	stopper.Stop("ops")

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", ok())), pipeline.WithStopper(stopper))

	assert.Equal(t, pipeline.ErrStopped, out.err)
	assert.Equal(t, pipeline.OutcomeStopped, out.res.Outcome)

	kinds := make([]pipeline.EventKind, 0, len(out.events))
	for _, e := range out.events {
		kinds = append(kinds, e.Kind)
	}

	assert.Equal(t, []pipeline.EventKind{
		pipeline.EventRunStarted, pipeline.EventStopRequested, pipeline.EventRunFinished,
	}, kinds)
	assert.Equal(t, "ops", out.events[1].Who)
}

// A stop that keeps nothing from happening changes nothing, but is still
// recorded.
func TestStop_AfterTheLastStepStartedChangesNothing(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("a", ok()),
		pipeline.Effect("last", stopsWith(stopper)),
	), pipeline.WithStopper(stopper))

	require.NoError(t, out.err)
	assert.Equal(t, pipeline.OutcomePassed, out.res.Outcome)
	assert.Equal(t, pipeline.SituationFinished, out.state.Next().Situation)
	assert.NotNil(t, out.state.Attempts[0].Stop, "the request is recorded all the same")
}

// A failure and a stop in one run: the stop decides the outcome, and Run
// returns both.
func TestStop_WithAFailureReturnsBoth(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	boom := errors.New("boom")

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("a", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
				stopper.Stop("")

				return boom
			})),
			pipeline.Effect("b", ok()),
		).ContinueOnError(),
		pipeline.Effect("c", ok()),
	), pipeline.WithStopper(stopper))

	require.ErrorIs(t, out.err, pipeline.ErrStopped)
	require.ErrorIs(t, out.err, boom)
	assert.Equal(t, pipeline.OutcomeStopped, out.res.Outcome)
	assert.Equal(t, pipeline.StatusFailed, out.state.Element("p/g").Status, "something in the group failed")
	assert.Equal(t, pipeline.StatusNotReached, out.state.Element("p/g/b").Status)
	assert.Equal(t, pipeline.StatusNotReached, out.state.Element("p/c").Status)
}

// A cancel that arrives with a stop is the stronger of the two.
func TestStop_ACancelOutranksAStop(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	ctx, cancel := context.WithCancel(t.Context())

	out := runPlan(t, ctx, mustPlan(t,
		pipeline.Effect("a", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
			stopper.Stop("")
			cancel()

			return nil
		})),
		pipeline.Effect("b", ok()),
	), pipeline.WithStopper(stopper))

	require.ErrorIs(t, out.err, context.Canceled)
	assert.Equal(t, pipeline.OutcomeCancelled, out.res.Outcome)
	require.ErrorIs(t, out.err, pipeline.ErrStopped, "a cancelled run is unfinished, as a stopped one is")
}

// readyClock's waits are over as soon as they begin, so a wait between tries
// is ready at the same moment as anything else.
type readyClock struct{}

func (readyClock) Now() time.Time { return time.Now() }

func (readyClock) After(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- time.Now()

	return ch
}

// No try starts after a stop, even when the wait before it is already over:
// a select between the two would pick either.
func TestStop_NoTryStartsAfterAStopEvenWhenTheWaitIsOver(t *testing.T) {
	t.Parallel()

	for range 100 {
		var tries atomic.Int32

		stopper := pipeline.NewStopper()

		out := runPlan(t, t.Context(), mustPlan(t,
			pipeline.Effect("a", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
				tries.Add(1)
				stopper.Stop("")

				return errors.New("boom")
			})).Tries(5, 0),
		), pipeline.WithStopper(stopper), pipeline.WithClock(readyClock{}))

		require.ErrorIs(t, out.err, pipeline.ErrStopped)
		require.Equal(t, int32(1), tries.Load(), "a try started after the stop")
	}
}

// A nested group the stop cut short has not failed: a parallel parent that
// cancels on failure must not cancel the siblings still running.
func TestStop_ANestedGroupCutShortDoesNotCancelParallelSiblings(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	started, release := make(chan struct{}), make(chan struct{})

	finishedG := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventGroupFinished && e.Path == "p/par/g" {
			close(release)
		}
	})

	// The stop waits for the sibling to start: a stop made first would rightly
	// keep the parent from starting it.
	stopOnceStarted := pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		<-started
		stopper.Stop("alice")

		return nil
	})

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("par",
			pipeline.Group("g",
				pipeline.Effect("a", stopOnceStarted),
				pipeline.Effect("b", ok()),
			),
			pipeline.Effect("sibling", pipeline.StepFunc(func(ctx context.Context, _ *pipeline.StepContext) error {
				close(started)
				<-release

				return ctx.Err()
			})),
		).Parallel(2).CancelOnError(),
	), pipeline.WithStopper(stopper), pipeline.WithObservers(finishedG))

	assert.Equal(t, pipeline.ErrStopped, out.err)
	assert.Equal(t, pipeline.StatusPassed, out.state.Element("p/par/sibling").Status)
	assert.Equal(t, pipeline.StatusStopped, out.state.Element("p/par/g").Status)
	assert.Equal(t, pipeline.StatusStopped, out.state.Element("p/par").Status)
}

// A Stopper's cancel cancels running steps, and is recorded with who asked.
func TestStopper_CancelCancelsTheRun(t *testing.T) {
	t.Parallel()

	for _, stopFirst := range []bool{false, true} {
		stopper := pipeline.NewStopper()
		cancelWhileRunning := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
			if e.Kind == pipeline.EventStepRunning {
				if stopFirst {
					stopper.Stop("bob")
				}

				stopper.Cancel("alice")
			}
		})

		var c calls

		out := runPlan(t, t.Context(), mustPlan(t,
			pipeline.Effect("wait", waitForCancel()),
			pipeline.Effect("after", counted(&c, "after", nil)),
		), pipeline.WithStopper(stopper), pipeline.WithObservers(cancelWhileRunning))

		require.ErrorIs(t, out.err, context.Canceled)
		assert.Equal(t, pipeline.OutcomeCancelled, out.res.Outcome)
		require.ErrorIs(t, out.err, pipeline.ErrStopped, "a cancelled run is unfinished, as a stopped one is")
		assert.Equal(t, &pipeline.StopRequest{
			Mode: pipeline.StopCancel, By: "stopper", Who: "alice",
		}, out.state.Attempts[0].Stop, "a cancel outranks a stop")
		assert.Equal(t, pipeline.ErrorCancelled, out.state.Element("p/wait").Error.Kind)
		assert.Zero(t, c.get("after"))
	}
}

// A Stopper cancelled before the run starts nothing.
func TestStopper_CancelledBeforeTheRun(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	stopper.Cancel("alice")

	var c calls

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("first", counted(&c, "first", nil)),
	), pipeline.WithStopper(stopper))

	require.ErrorIs(t, out.err, context.Canceled)
	assert.Equal(t, pipeline.OutcomeCancelled, out.res.Outcome)
	require.ErrorIs(t, out.err, pipeline.ErrStopped, "a cancelled run is unfinished, as a stopped one is")
	assert.Zero(t, c.get("first"))
	assert.Equal(t, pipeline.StopCancel, out.state.Attempts[0].Stop.Mode)
}

// A Stopper both stopped and cancelled before the run is cancelled: a
// cancel outranks a stop.
func TestStopper_StoppedAndCancelledBeforeTheRun(t *testing.T) {
	t.Parallel()

	for range 50 {
		stopper := pipeline.NewStopper()
		stopper.Stop("bob")
		stopper.Cancel("alice")

		var c calls

		out := runPlan(t, t.Context(), mustPlan(t,
			pipeline.Effect("first", counted(&c, "first", nil)),
		), pipeline.WithStopper(stopper))

		require.ErrorIs(t, out.err, context.Canceled)
		require.Equal(t, pipeline.OutcomeCancelled, out.res.Outcome)
		require.ErrorIs(t, out.err, pipeline.ErrStopped, "a cancelled run is unfinished, as a stopped one is")
		require.Zero(t, c.get("first"))
	}
}

// A parallel group asked to stop and cancel between two children starts no
// more, and is cut short by the cancel.
func TestStopper_StoppedAndCancelledInAParallelGroup(t *testing.T) {
	t.Parallel()

	for range 50 {
		stopper := pipeline.NewStopper()
		first := pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
			stopper.Cancel("alice")
			stopper.Stop("bob")

			return nil
		})

		var c calls

		out := runPlan(t, t.Context(), mustPlan(t,
			pipeline.Group("g",
				pipeline.Effect("first", first),
				pipeline.Effect("second", counted(&c, "second", nil)),
			).Parallel(1),
		), pipeline.WithStopper(stopper))

		require.ErrorIs(t, out.err, context.Canceled)
		require.Equal(t, pipeline.OutcomeCancelled, out.res.Outcome)
		require.ErrorIs(t, out.err, pipeline.ErrStopped, "a cancelled run is unfinished, as a stopped one is")
		require.Zero(t, c.get("second"))
		require.Equal(t, pipeline.StatusFailed, out.state.Element("p/g").Status, "cut short, not stopped")
	}
}

// A gate whose approval comes with a stop and a cancel, all from a Stopper,
// finishes cancelled.
func TestStopper_ACancelPendingAtAGateOutranksItsApproval(t *testing.T) {
	t.Parallel()

	for range 50 {
		stopper := pipeline.NewStopper()
		a := approver{name: "test", wait: func(context.Context, pipeline.GateInfo) (string, error) {
			// The cancel comes first, so it is pending however soon the stop
			// ends the wait.
			stopper.Cancel("alice")
			stopper.Stop("bob")

			return "carol", nil
		}}

		out := runPlan(t, t.Context(), mustPlan(t,
			pipeline.Gate("go", pipeline.GateOptions{Approvers: []pipeline.Approver{a}}),
			pipeline.Effect("after", ok()),
		), pipeline.WithStopper(stopper))

		require.ErrorIs(t, out.err, context.Canceled)
		require.Equal(t, pipeline.OutcomeCancelled, out.res.Outcome)
		require.ErrorIs(t, out.err, pipeline.ErrStopped, "a cancelled run is unfinished, as a stopped one is")
		require.Empty(t, kinds(out.events, pipeline.EventGateReleased))
	}
}

// A step waiting to be tried again when a Stopper cancels and stops is
// cancelled: a cancel outranks a stop.
func TestStopper_ACancelPendingBetweenTriesOutranksAStop(t *testing.T) {
	t.Parallel()

	for range 50 {
		stopper := pipeline.NewStopper()
		cancelOnRetry := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
			if e.Kind == pipeline.EventStepRetry {
				stopper.Cancel("alice")
				stopper.Stop("bob")
			}
		})

		out := runPlan(t, t.Context(), mustPlan(t,
			pipeline.Effect("a", fail("boom")).Tries(5, time.Hour),
		), pipeline.WithStopper(stopper), pipeline.WithObservers(cancelOnRetry))

		require.ErrorIs(t, out.err, context.Canceled)
		require.Equal(t, pipeline.OutcomeCancelled, out.res.Outcome)
		require.ErrorIs(t, out.err, pipeline.ErrStopped, "a cancelled run is unfinished, as a stopped one is")
		require.Equal(t, pipeline.ErrorCancelled, out.state.Element("p/a").Error.Kind)
	}
}

// Every way of cancelling a run, or a rollback, ends it unfinished, as a
// stop does: the error matches ErrStopped, and still the context's error,
// and the outcome says it was a cancel.
func TestCancel_MatchesErrStopped(t *testing.T) {
	t.Parallel()

	cancelling := map[string]func(t *testing.T, j *pipeline.Journal, plan *pipeline.Plan, do attemptFunc) (*pipeline.Result, error){
		"the context": func(t *testing.T, j *pipeline.Journal, plan *pipeline.Plan, do attemptFunc) (*pipeline.Result, error) {
			t.Helper()

			ctx, cancel := context.WithCancel(t.Context())

			return do(ctx, plan, j, pipeline.WithObservers(onRunning(cancel)))
		},
		"a Stopper": func(t *testing.T, j *pipeline.Journal, plan *pipeline.Plan, do attemptFunc) (*pipeline.Result, error) {
			t.Helper()

			s := pipeline.NewStopper()

			return do(t.Context(), plan, j, pipeline.WithStopper(s),
				pipeline.WithObservers(onRunning(func() { s.Cancel("alice") })))
		},
	}

	for name, cancelWith := range cancelling {
		t.Run("run, by "+name, func(t *testing.T) {
			t.Parallel()

			plan := mustPlan(t, pipeline.Effect("wait", waitForCancel()))

			res, err := cancelWith(t, pipeline.MemoryJournal(), plan, pipeline.Run)

			require.ErrorIs(t, err, pipeline.ErrStopped)
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, pipeline.OutcomeCancelled, res.Outcome)
		})

		t.Run("rollback, by "+name, func(t *testing.T) {
			t.Parallel()

			var c calls

			plan := mustPlan(t,
				pipeline.Effect("a", undoable{c: &c, name: "a"}),
				pipeline.Effect("b", undoable{c: &c, name: "b", undo: func(ctx context.Context, _ *pipeline.StepContext) error {
					<-ctx.Done()

					return ctx.Err()
				}}),
			)
			j := pipeline.MemoryJournal()

			require.NoError(t, resumeOn(t, j, plan).err)

			res, err := cancelWith(t, j, plan, pipeline.Rollback)

			require.ErrorIs(t, err, pipeline.ErrStopped)
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, pipeline.OutcomeCancelled, res.Outcome)
			assert.Zero(t, c.get("undo a"))
		})
	}
}

type attemptFunc func(context.Context, *pipeline.Plan, *pipeline.Journal, ...pipeline.Option) (*pipeline.Result, error)

// onRunning calls fn when a step's Run is about to be called, or a rollback
// starts an undo.
func onRunning(fn func()) pipeline.Observer {
	var once sync.Once

	return pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventStepRunning || e.Kind == pipeline.EventUndoStarted {
			once.Do(fn)
		}
	})
}
