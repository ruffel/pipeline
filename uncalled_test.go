package pipeline_test

import (
	"context"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type runs struct{}

func (runs) Run(context.Context, *pipeline.StepContext) error { return nil }

type otherCheck struct{ runs }

func (otherCheck) Check(context.Context) (bool, error) { return true, nil }

type otherUndo struct{ runs }

func (otherUndo) Undo(context.Context) error { return nil }

type pointerCheck struct{ runs }

func (*pointerCheck) Check(context.Context, *pipeline.StepContext) (bool, error) { return true, nil }

type pointerUndo struct{ runs }

func (*pointerUndo) Undo(context.Context, *pipeline.StepContext) error { return nil }

// A step whose Check or Undo nothing would call is refused, rather than run
// as if it had none.
func TestNewPlan_AMethodNothingWouldCall(t *testing.T) {
	t.Parallel()

	const (
		check = "nothing would call the step's Check, which is a func(context.Context) (bool, error): " +
			"make it a func(context.Context, *pipeline.StepContext) (bool, error), or give it another name"
		undo = "nothing would call the step's Undo, which is a func(context.Context) error: " +
			"make it a func(context.Context, *pipeline.StepContext) error, or give it another name"
	)

	for name, tc := range map[string]struct {
		step pipeline.Step
		want string
	}{
		"a Check of another signature":  {otherCheck{}, check},
		"an Undo of another signature":  {otherUndo{}, undo},
		"through a pointer":             {&otherCheck{}, check},
		"wrapped twice":                 {pipeline.WrapWith(pipeline.WrapWith(otherUndo{}, pipeline.StepHooks{}), pipeline.StepHooks{}), undo},
		"a Check that only the pointer": {pointerCheck{}, "nothing would call the step's Check, which only a *pipeline_test.pointerCheck has: give the step as a pointer"},
		"an Undo that only the pointer": {pointerUndo{}, "nothing would call the step's Undo, which only a *pipeline_test.pointerUndo has: give the step as a pointer"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			for _, node := range []pipeline.StepNode{pipeline.Effect("apply", tc.step), pipeline.Ensure("apply", tc.step)} {
				_, err := pipeline.NewPlan("deploy", node)
				require.ErrorContains(t, err, "deploy/apply: "+tc.want)
			}

			// An Observe step may have neither, so the method is its own.
			_, err := pipeline.NewPlan("deploy", pipeline.Observe("apply", tc.step))
			require.NoError(t, err)
		})
	}

	_, err := pipeline.NewPlan("deploy", pipeline.Effect("check", &pointerCheck{}), pipeline.Effect("undo", &pointerUndo{}))
	require.NoError(t, err)

	// A failure handler is a step like any other.
	_, err = pipeline.NewPlan("deploy", pipeline.Group("web1", pipeline.Effect("apply", runs{})).
		OnFailure(pipeline.Effect("restore", otherCheck{})))
	require.ErrorContains(t, err, check)
}

// A wrapper around such a step still runs, where the step is an Observe one.
func TestWrapWith_AStepWithAMethodOfItsOwn(t *testing.T) {
	t.Parallel()

	res := pipelinetest.RunStep(t, pipeline.Observe("healthy", pipeline.WrapWith(otherCheck{}, pipeline.StepHooks{})))
	assert.NoError(t, res.Err)
}
