package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stopAfterRunner is a runner for plan, between its events, that stops
// after the element at path.
func stopAfterRunner(t *testing.T, plan *Plan, path string) (*runner, *Journal) {
	t.Helper()

	boundary, err := stopAfterNode(plan, &path, false)
	require.NoError(t, err)

	j := MemoryJournal()

	return &runner{
		plan: plan, journal: j, clock: systemClock{}, id: "run", cancel: func(error) {},
		prior: &State{}, prev: &State{}, stop: newStopSignal(), stopAfter: boundary,
	}, j
}

// stopAfterKinds is what j holds, as kind and path.
func stopAfterKinds(t *testing.T, j *Journal) []string {
	t.Helper()

	events, err := j.Events()
	require.NoError(t, err)

	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, string(e.Kind)+" "+e.Path)
	}

	return out
}

// A sibling running beside the element writes its next start at whatever
// moment it gets there. Once the element's finished event is in the
// journal, the stop is already made, and the start is refused: no gap is
// left between the two in which work past the element could begin.
func TestStopAfter_TheFinishAndTheStopAreOneStep(t *testing.T) {
	t.Parallel()

	none := func(context.Context, *StepContext) error { return nil }

	plan, err := NewPlan("p",
		Group("par",
			Effect("a", StepFunc(none)),
			Group("node", Effect("x", StepFunc(none)), Effect("y", StepFunc(none))),
		).Parallel(0),
	)
	require.NoError(t, err)

	r, j := stopAfterRunner(t, plan, "par/a")

	require.NoError(t, r.emit(Event{Kind: EventStepStarted, Path: "p/par/node/x"}))
	require.NoError(t, r.emit(Event{Kind: EventStepFinished, Path: "p/par/a", Outcome: OutcomePassed}))

	assert.True(t, r.stopping(), "the stop is made with the element's finished event")

	// The sibling group's next step, admitted a moment before.
	err = r.emit(Event{Kind: EventStepStarted, Path: "p/par/node/y"})
	require.ErrorIs(t, err, ErrStopped)

	// A step already running still finishes.
	require.NoError(t, r.emit(Event{Kind: EventStepFinished, Path: "p/par/node/x", Outcome: OutcomePassed}))

	assert.Equal(t, []string{
		"step.started p/par/node/x",
		"step.finished p/par/a",
		"stop.requested p",
		"step.finished p/par/node/x",
	}, stopAfterKinds(t, j))
	assert.True(t, r.halted.Load(), "the stop kept y from starting")
}

// Under any graceful stop, a start is refused as the run's own checks would
// refuse it: a group's and a step's, but not one inside a DrainOnStop group
// that has started, nor a failure handler's.
func TestStop_AStartIsRefusedAsTheChecksWould(t *testing.T) {
	t.Parallel()

	none := func(context.Context, *StepContext) error { return nil }
	bounded := func(name string) StepNode { return Effect(name, StepFunc(none)).Timeout(time.Minute) }

	plan, err := NewPlan("p",
		Group("unit", bounded("a"), bounded("b")).DrainOnStop(),
		Group("g", Effect("c", StepFunc(none))).OnFailure(Effect("tidy", StepFunc(none))),
		Effect("d", StepFunc(none)),
	)
	require.NoError(t, err)

	stopper := NewStopper()
	r := &runner{
		plan: plan, journal: MemoryJournal(), clock: systemClock{}, id: "run", cancel: func(error) {},
		prior: &State{}, prev: &State{}, stop: newStopSignal(), stopper: stopper,
	}

	require.NoError(t, r.emit(Event{Kind: EventGroupStarted, Path: "p/unit"}))

	// A Stopper's stop counts at once, before anything has acted on it.
	stopper.Stop("alice")

	require.NoError(t, r.emit(Event{Kind: EventStepStarted, Path: "p/unit/b"}), "the unit runs on")
	require.NoError(t, r.emit(Event{Kind: EventStepStarted, Path: "p/g/tidy"}), "the handler was decided on")
	require.ErrorIs(t, r.emit(Event{Kind: EventGroupStarted, Path: "p/g"}), ErrStopped)
	require.ErrorIs(t, r.emit(Event{Kind: EventStepStarted, Path: "p/d"}), ErrStopped)

	assert.Equal(t, []string{
		"group.started p/unit",
		"stop.requested p",
		"step.started p/unit/b",
		"step.started p/g/tidy",
	}, stopAfterKinds(t, r.journal))
	assert.True(t, r.halted.Load())
}
