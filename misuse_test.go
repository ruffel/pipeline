package pipeline_test

import (
	"context"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// attempts returns the two ways to make an attempt, for tests that hold for
// both.
func attempts() map[string]func(context.Context, *pipeline.Plan, *pipeline.Journal, ...pipeline.Option) (*pipeline.Result, error) {
	return map[string]func(context.Context, *pipeline.Plan, *pipeline.Journal, ...pipeline.Option) (*pipeline.Result, error){
		"run":      pipeline.Run,
		"rollback": pipeline.Rollback,
	}
}

func TestRun_RefusesANilPlan(t *testing.T) {
	t.Parallel()

	// The plan an invalid name leaves, if NewPlan's error is ignored.
	plan, err := pipeline.NewPlan("")
	require.Error(t, err)
	require.Nil(t, plan)

	for name, attempt := range attempts() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			j := pipeline.MemoryJournal()

			res, err := attempt(t.Context(), plan, j)
			require.EqualError(t, err, "pipeline: plan is nil")
			assert.Nil(t, res)

			events, err := j.Events()
			require.NoError(t, err)
			assert.Empty(t, events, "nothing is written")
		})
	}
}

func TestRun_RefusesAZeroPlan(t *testing.T) {
	t.Parallel()

	for name, attempt := range attempts() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			res, err := attempt(t.Context(), &pipeline.Plan{}, pipeline.MemoryJournal())
			require.EqualError(t, err, "pipeline: plan was not made by NewPlan or NewPlanFromGroup")
			assert.Nil(t, res)
		})
	}
}

func TestRun_RefusesANilJournal(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		t.Error("a step ran without a journal")

		return nil
	})))

	for name, attempt := range attempts() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			res, err := attempt(t.Context(), plan, nil)
			require.EqualError(t, err, "pipeline: journal is nil")
			assert.Nil(t, res)
		})
	}
}

func TestRun_RefusesAZeroJournal(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		t.Error("a step ran without a journal")

		return nil
	})))

	for name, attempt := range attempts() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			res, err := attempt(t.Context(), plan, &pipeline.Journal{})
			require.EqualError(t, err, "pipeline: journal was not made by OpenJournal or MemoryJournal")
			assert.Nil(t, res)
		})
	}
}

func TestJournal_ZeroValueReturnsErrors(t *testing.T) {
	t.Parallel()

	var j pipeline.Journal

	events, err := j.Events()
	require.EqualError(t, err, "pipeline: journal was not made by OpenJournal or MemoryJournal")
	assert.Nil(t, events)

	state, err := j.State()
	require.EqualError(t, err, "pipeline: journal was not made by OpenJournal or MemoryJournal")
	assert.Nil(t, state)

	require.NoError(t, j.Close(), "there is nothing to close")
}

func TestRun_IgnoresNilOptions(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t, pipeline.Effect("a", counted(&c, "a", nil)))

	for name, attempt := range attempts() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			j := pipeline.MemoryJournal()
			if name == "rollback" {
				_, err := pipeline.Run(t.Context(), plan, j)
				require.NoError(t, err)
			}

			res, err := attempt(t.Context(), plan, j, nil, pipeline.WithRunData(map[string]string{"op": "1"}), nil)
			require.NoError(t, err)
			assert.Equal(t, pipeline.OutcomePassed, res.Outcome)

			state, err := j.State()
			require.NoError(t, err)
			assert.JSONEq(t, `{"op":"1"}`, string(state.Attempts[len(state.Attempts)-1].Data), "the other options still apply")
		})
	}
}

func TestStopper_ZeroValueStops(t *testing.T) {
	t.Parallel()

	var (
		c       calls
		stopper pipeline.Stopper
	)

	select {
	case <-stopper.Done():
		t.Fatal("a zero Stopper is not stopped")
	default:
	}

	plan := mustPlan(t,
		pipeline.Effect("a", stopsWith(&stopper)),
		pipeline.Effect("b", counted(&c, "b", nil)),
	)

	j := pipeline.MemoryJournal()
	res, err := pipeline.Run(t.Context(), plan, j, pipeline.WithStopper(&stopper))

	require.ErrorIs(t, err, pipeline.ErrStopped)
	assert.Equal(t, pipeline.OutcomeStopped, res.Outcome)
	assert.Zero(t, c.get("b"), "nothing starts after the stop")

	select {
	case <-stopper.Done():
	default:
		t.Fatal("Done is closed once Stop is called")
	}

	state, err := j.State()
	require.NoError(t, err)
	assert.Equal(t, &pipeline.StopRequest{Mode: pipeline.StopGraceful, By: "stopper", Who: "alice"}, state.Attempts[0].Stop)
}

func TestStopper_ZeroValueCancels(t *testing.T) {
	t.Parallel()

	var stopper pipeline.Stopper

	plan := mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(func(ctx context.Context, _ *pipeline.StepContext) error {
		stopper.Cancel("bob")
		<-ctx.Done()

		return ctx.Err()
	})))

	res, err := pipeline.Run(t.Context(), plan, pipeline.MemoryJournal(), pipeline.WithStopper(&stopper))

	require.ErrorIs(t, err, pipeline.ErrStopped)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, pipeline.OutcomeCancelled, res.Outcome)
}

func TestDescribe_NilPlanIsEmpty(t *testing.T) {
	t.Parallel()

	assert.Empty(t, pipeline.Describe(nil))
	assert.Empty(t, pipeline.Describe(&pipeline.Plan{}))
}
