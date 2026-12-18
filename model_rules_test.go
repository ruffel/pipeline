package pipeline_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rules10Counted returns a step that counts the calls of its Run and fails
// with err, or passes when err is nil.
func rules10Counted(n *atomic.Int32, err error) pipeline.Step {
	return pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		n.Add(1)

		return err
	})
}

// One rule says which group only reads, and it ignores failure handlers both
// where it decides that a group is never settled and where it decides that a
// group may have SkipWhen.
func TestModelRules_AGroupThatOnlyReadsMayBeSkippedThoughItHasAFailureHandler(t *testing.T) {
	t.Parallel()

	_, err := pipeline.NewPlan("p",
		pipeline.Group("checks", pipeline.Observe("look", ok())).
			OnFailure(pipeline.Effect("page", ok())).SkipWhen(skipWhenNever),
		pipeline.Group("prechecks",
			pipeline.Group("ring", pipeline.Observe("health", ok())).
				RecoverOnFailure(pipeline.Effect("restore", ok())),
		).SkipWhen(skipWhenNever),
	)
	require.NoError(t, err)
}

func TestModelRules_AGroupThatOnlyReadsRunsOnEveryAttemptThoughItHasAFailureHandler(t *testing.T) {
	t.Parallel()

	var looked, paged atomic.Int32

	plan := mustPlan(t,
		pipeline.Group("checks", pipeline.Observe("look", rules10Counted(&looked, nil))).
			OnFailure(pipeline.Effect("page", rules10Counted(&paged, nil))),
		pipeline.Effect("work", fail("not yet")),
	)

	j := pipeline.MemoryJournal()

	for range 3 {
		_, err := pipeline.Run(t.Context(), plan, j)
		require.Error(t, err)
	}

	// The group passed every time, and was not settled by it.
	assert.Equal(t, int32(3), looked.Load())
	assert.Zero(t, paged.Load())
}

// A group that a condition skips cannot fail, so its failure handler has
// nothing to handle and does not run.
func TestModelRules_ASkippedGroupDoesNotRunItsFailureHandler(t *testing.T) {
	t.Parallel()

	var looked, paged atomic.Int32

	plan := mustPlan(t,
		pipeline.Group("checks", pipeline.Observe("look", rules10Counted(&looked, errors.New("unhealthy")))).
			OnFailure(pipeline.Effect("page", rules10Counted(&paged, nil))).
			SkipWhen(func(c *pipeline.SkipContext) (string, bool) {
				return "the work has begun", c.Attempt() > 1
			}),
	)

	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), plan, j)
	require.Error(t, err)
	assert.Equal(t, int32(1), looked.Load())
	assert.Equal(t, int32(1), paged.Load(), "the group failed, so its handler ran")

	res, err := pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)
	assert.Equal(t, pipeline.OutcomePassed, res.Outcome)
	assert.Equal(t, int32(1), looked.Load())
	assert.Equal(t, int32(1), paged.Load(), "a skipped group cannot fail, so its handler does not run")

	state, err := j.State()
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"p/checks": "skipped/condition"}, statuses(state, "p/checks"))
}

// CancelOnError only changes a parallel group, and Parallel may come before
// or after it in the chain of calls.
func TestModelRules_CancelOnErrorIsForAParallelGroup(t *testing.T) {
	t.Parallel()

	plan, err := pipeline.NewPlan("p",
		pipeline.Group("before", pipeline.Effect("a", ok())).Parallel(2).CancelOnError(),
		pipeline.Group("after", pipeline.Effect("a", ok())).CancelOnError().Parallel(0),
	)
	require.NoError(t, err)

	for _, c := range plan.Spec().Children {
		assert.Equal(t, pipeline.FailureCancel, c.Failure, c.Path)
	}

	_, err = pipeline.NewPlan("p",
		pipeline.Group("nodes", pipeline.Effect("a", ok())).CancelOnError(),
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "p/nodes: CancelOnError is for a Parallel group")

	_, err = pipeline.NewPlanFromGroup(pipeline.Group("p", pipeline.Effect("a", ok())).CancelOnError())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "p: CancelOnError is for a Parallel group")
}

// CancelOnError and ContinueOnError ask for opposites, and NewPlan refuses
// the two together, in either order, rather than keep the last.
func TestModelRules_AGroupHasOneFailurePolicy(t *testing.T) {
	t.Parallel()

	for name, g := range map[string]pipeline.GroupNode{
		"cancel, then continue": pipeline.Group("g", pipeline.Effect("a", ok())).Parallel(2).
			CancelOnError().ContinueOnError(),
		"continue, then cancel": pipeline.Group("g", pipeline.Effect("a", ok())).Parallel(2).
			ContinueOnError().CancelOnError(),
		"sequential": pipeline.Group("g", pipeline.Effect("a", ok())).
			ContinueOnError().CancelOnError(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := pipeline.NewPlan("p", g)
			require.Error(t, err)
			assert.Equal(t, "p/g: a group has one failure policy, CancelOnError or ContinueOnError", err.Error())
		})
	}

	// Either one more than once is that one.
	plan, err := pipeline.NewPlan("p",
		pipeline.Group("g", pipeline.Effect("a", ok())).ContinueOnError().ContinueOnError(),
	)
	require.NoError(t, err)
	assert.Equal(t, pipeline.FailureContinue, plan.Spec().Children[0].Failure)
}
