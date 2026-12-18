package pipeline_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stop11SameAsJournal asserts that the Result's Stop is the one the journal
// records for the attempt, and returns it.
func stop11SameAsJournal(t *testing.T, out outcome) *pipeline.StopRequest {
	t.Helper()

	require.NotNil(t, out.res)
	require.NotEmpty(t, out.state.Attempts)
	assert.Equal(t, out.state.Attempts[len(out.state.Attempts)-1].Stop, out.res.Stop,
		"the Result says what the journal says")

	return out.res.Stop
}

// stop11Plan is p: a, b, c, with a's Run given.
func stop11Plan(t *testing.T, a pipeline.Step) *pipeline.Plan {
	t.Helper()

	return mustPlan(t,
		pipeline.Effect("a", a),
		pipeline.Effect("b", ok()),
		pipeline.Effect("c", ok()),
	)
}

func TestResultStop_NilWhenNothingAskedToStop(t *testing.T) {
	t.Parallel()

	t.Run("passed", func(t *testing.T) {
		t.Parallel()

		out := runPlan(t, t.Context(), stop11Plan(t, ok()), pipeline.WithStopper(pipeline.NewStopper()))

		require.NoError(t, out.err)
		assert.Nil(t, stop11SameAsJournal(t, out))
		assert.False(t, pipeline.StoppedAfter(out.res, out.err))
	})

	t.Run("failed", func(t *testing.T) {
		t.Parallel()

		out := runPlan(t, t.Context(), stop11Plan(t, fail("boom")))

		require.Error(t, out.err)
		assert.Equal(t, pipeline.OutcomeFailed, out.res.Outcome)
		assert.Nil(t, stop11SameAsJournal(t, out))
	})

	// A cancel of the run's context asks nothing of the run: nobody is
	// recorded as having asked.
	t.Run("context cancelled", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		out := runPlan(t, ctx, stop11Plan(t, pipeline.StepFunc(func(ctx context.Context, _ *pipeline.StepContext) error {
			cancel()
			<-ctx.Done()

			return ctx.Err()
		})))

		require.ErrorIs(t, out.err, context.Canceled)
		assert.Equal(t, pipeline.OutcomeCancelled, out.res.Outcome)
		assert.Nil(t, stop11SameAsJournal(t, out))
		assert.False(t, pipeline.StoppedAfter(out.res, out.err))
	})
}

func TestResultStop_AStopperStop(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	out := runPlan(t, t.Context(), stop11Plan(t, stopsWith(stopper)), pipeline.WithStopper(stopper))

	assert.Equal(t, pipeline.ErrStopped, out.err)
	assert.Equal(t, &pipeline.StopRequest{Mode: pipeline.StopGraceful, By: "stopper", Who: "alice"},
		stop11SameAsJournal(t, out))
	assert.True(t, pipeline.StoppedCleanly(out.res, out.err))
	assert.False(t, pipeline.StoppedAfter(out.res, out.err), "a Stopper's stop is not WithStopAfter's")
}

func TestResultStop_AStopperCancel(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	out := runPlan(t, t.Context(), stop11Plan(t, pipeline.StepFunc(func(ctx context.Context, _ *pipeline.StepContext) error {
		stopper.Stop("alice")
		stopper.Cancel("bob")
		<-ctx.Done()

		return ctx.Err()
	})), pipeline.WithStopper(stopper))

	require.ErrorIs(t, out.err, context.Canceled)
	assert.Equal(t, pipeline.OutcomeCancelled, out.res.Outcome)
	assert.Equal(t, &pipeline.StopRequest{Mode: pipeline.StopCancel, By: "stopper", Who: "bob"},
		stop11SameAsJournal(t, out), "a cancel outranks the stop asked for first")
	assert.False(t, pipeline.StoppedAfter(out.res, out.err))
}

// A stop asked for while the last step runs keeps nothing from happening,
// and the run passes, but the request is still what the journal records.
func TestResultStop_AStopTooLateToChangeAnything(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", stopsWith(stopper))), pipeline.WithStopper(stopper))

	require.NoError(t, out.err)
	assert.Equal(t, pipeline.OutcomePassed, out.res.Outcome)
	assert.Equal(t, &pipeline.StopRequest{Mode: pipeline.StopGraceful, By: "stopper", Who: "alice"},
		stop11SameAsJournal(t, out))
	assert.False(t, pipeline.StoppedAfter(out.res, out.err), "a run that passed did not stop")
}

func TestResultStop_WithStopAfter(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), stop11Plan(t, ok()), pipeline.WithStopAfter("a"))

	assert.Equal(t, pipeline.ErrStopped, out.err)
	assert.Equal(t, &pipeline.StopRequest{Mode: pipeline.StopGraceful, By: "stop-after", Who: "p/a"},
		stop11SameAsJournal(t, out))
	assert.True(t, pipeline.StoppedAfter(out.res, out.err))
}

// A stop made before the run reaches the element WithStopAfter named is the
// one that ends the run, and the run is not where it was asked to stop.
func TestResultStop_AStopBeforeTheElementIsNotStoppedAfter(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	out := runPlan(t, t.Context(), stop11Plan(t, stopsWith(stopper)),
		pipeline.WithStopper(stopper), pipeline.WithStopAfter("b"))

	assert.Equal(t, pipeline.ErrStopped, out.err)
	assert.True(t, pipeline.StoppedCleanly(out.res, out.err), "a clean stop")
	assert.Equal(t, "stopper", stop11SameAsJournal(t, out).By)
	assert.False(t, pipeline.StoppedAfter(out.res, out.err), "but not after b")
	assert.Equal(t, pipeline.StatusNotReached, out.state.Element("p/b").Status)
}

// A stop asked for once the run has stopped after the element changes
// nothing: the first stop counts.
func TestResultStop_AStopAfterTheElementChangesNothing(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	stopOnStop := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventStopRequested {
			stopper.Stop("alice")
		}
	})

	out := runPlan(t, t.Context(), stop11Plan(t, ok()),
		pipeline.WithStopper(stopper), pipeline.WithStopAfter("a"), pipeline.WithObservers(stopOnStop))

	assert.Equal(t, pipeline.ErrStopped, out.err)
	assert.Equal(t, "stop-after", stop11SameAsJournal(t, out).By)
	assert.True(t, pipeline.StoppedAfter(out.res, out.err))
}

// A stop after the element, with a failure beside it, is no clean stop.
func TestResultStop_StoppedAfterWithAFailureBesideIt(t *testing.T) {
	t.Parallel()

	var c calls

	seen, stopped := stopAfterSeen()
	bStarted := make(chan struct{})

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("a", stopAfterWaits(&c, "a", nil, bStarted, nil)),
			pipeline.Group("node",
				pipeline.Effect("b", stopAfterWaits(&c, "b", bStarted, stopped, errors.New("boom"))),
				pipeline.Effect("c", ok()),
			).ContinueOnError(),
		).Parallel(0),
	), pipeline.WithStopAfter("g/a"), pipeline.WithObservers(seen))

	require.ErrorIs(t, out.err, pipeline.ErrStopped)
	assert.Equal(t, pipeline.OutcomeStopped, out.res.Outcome)
	assert.Equal(t, "stop-after", stop11SameAsJournal(t, out).By)
	assert.False(t, pipeline.StoppedAfter(out.res, out.err), "b failed")
}

func TestResultStop_AGateTimeout(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t,
		pipeline.Effect("a", ok()),
		pipeline.Gate("go", pipeline.GateOptions{
			Approvers: []pipeline.Approver{never(nil)}, Timeout: time.Hour, OnTimeout: pipeline.TimeoutStop,
		}),
		pipeline.Effect("after", ok()),
	)

	// The gate's timeout stops the run before it reaches the element it was
	// asked to stop after.
	out := runPlan(t, t.Context(), plan, pipeline.WithClock(readyClock{}), pipeline.WithStopAfter("after"))

	assert.Equal(t, pipeline.ErrStopped, out.err)
	assert.Equal(t, &pipeline.StopRequest{Mode: pipeline.StopGraceful, By: "timeout", Who: "p/go"},
		stop11SameAsJournal(t, out))
	assert.True(t, pipeline.StoppedCleanly(out.res, out.err))
	assert.False(t, pipeline.StoppedAfter(out.res, out.err), "the run never reached after")
}

func TestResultStop_ARollback(t *testing.T) {
	t.Parallel()

	var c calls

	stopper := pipeline.NewStopper()
	plan := mustPlan(t,
		pipeline.Effect("a", undoable{c: &c, name: "a"}),
		pipeline.Effect("b", undoable{c: &c, name: "b", undo: func(context.Context, *pipeline.StepContext) error {
			stopper.Stop("alice")

			return nil
		}}),
	)
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)

	out := resumeRollback(t, j, plan, pipeline.WithStopper(stopper))
	assert.Equal(t, pipeline.ErrStopped, out.err)
	assert.Equal(t, &pipeline.StopRequest{Mode: pipeline.StopGraceful, By: "stopper", Who: "alice"}, out.res.Stop)

	state, err := j.State()
	require.NoError(t, err)
	assert.Equal(t, state.Attempts[len(state.Attempts)-1].Stop, out.res.Stop)
	assert.True(t, pipeline.StoppedCleanly(out.res, out.err))
	assert.False(t, pipeline.StoppedAfter(out.res, out.err), "a rollback never stops after an element")

	again := resumeRollback(t, j, plan)
	require.NoError(t, again.err)
	assert.Nil(t, again.res.Stop)
}

func TestStoppedAfter_NilResult(t *testing.T) {
	t.Parallel()

	assert.False(t, pipeline.StoppedAfter(nil, pipeline.ErrStopped))
	assert.False(t, pipeline.StoppedAfter(&pipeline.Result{
		Outcome: pipeline.OutcomeStopped,
	}, pipeline.ErrStopped), "no stop recorded")
	assert.True(t, pipeline.StoppedAfter(&pipeline.Result{
		Outcome: pipeline.OutcomeStopped,
		Stop:    &pipeline.StopRequest{Mode: pipeline.StopGraceful, By: "stop-after", Who: "p/a"},
	}, pipeline.ErrStopped))
}
