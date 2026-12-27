package pipeline_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func state(t *testing.T, j *pipeline.Journal) *pipeline.State {
	t.Helper()

	s, err := j.State()
	require.NoError(t, err)

	return s
}

// A cleanup handler runs when its group fails, inside the group, and leaves
// the group's record alone: a resume carries on from the failure.
func TestOnFailure_CleansUpAndResumeCarriesOn(t *testing.T) {
	t.Parallel()

	var c calls

	failing := true
	plan := mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("a", counted(&c, "a", nil)),
			pipeline.Effect("b", counted(&c, "b", &failing)),
		).OnFailure(pipeline.Effect("cleanup", counted(&c, "cleanup", nil))),
		pipeline.Effect("after", counted(&c, "after", nil)),
	)
	j := pipeline.MemoryJournal()

	first := resumeOn(t, j, plan)
	require.ErrorContains(t, first.err, "p/g/b: b failed")
	assert.Equal(t, []string{
		"group.started p/g",
		"step.started p/g/a",
		"step.running p/g/a",
		"step.finished p/g/a passed",
		"step.started p/g/b",
		"step.running p/g/b",
		"step.finished p/g/b failed",
		"step.started p/g/cleanup",
		"step.running p/g/cleanup",
		"step.finished p/g/cleanup passed",
		"group.finished p/g failed",
	}, trace(first.events))
	assert.Zero(t, c.get("after"), "the group still fails")

	failing = false
	second := resumeOn(t, j, plan)

	require.NoError(t, second.err)
	assert.Equal(t, 1, c.get("a"), "a is not redone")
	assert.Equal(t, 2, c.get("b"))
	assert.Equal(t, 1, c.get("cleanup"), "a group that passes is not cleaned up")
	assert.Equal(t, 1, c.get("after"))
}

// A cleanup handler runs every time its group fails, whatever it did before.
func TestOnFailure_RunsOnEveryFailure(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t,
		pipeline.Group("g", pipeline.Effect("b", fail("boom"))).
			OnFailure(pipeline.Effect("cleanup", counted(&c, "cleanup", nil))),
	)
	j := pipeline.MemoryJournal()

	require.Error(t, resumeOn(t, j, plan).err)
	require.Error(t, resumeOn(t, j, plan).err)
	assert.Equal(t, 2, c.get("cleanup"))
}

// A handler that fails is reported with its group's failure, and is not run
// again on resume: the next attempt carries on.
func TestFailureHandlers_AFailedHandlerIsNotOwed(t *testing.T) {
	t.Parallel()

	var c calls

	failing := true
	plan := mustPlan(t, pipeline.Group("g",
		pipeline.Effect("a", counted(&c, "a", nil)),
		pipeline.Effect("b", counted(&c, "b", &failing)),
	).OnFailure(pipeline.Effect("handler", fail("handler broke"))))
	j := pipeline.MemoryJournal()

	first := resumeOn(t, j, plan)
	require.ErrorContains(t, first.err, "p/g/b: b failed")
	require.ErrorContains(t, first.err, "p/g/handler: handler broke")

	failing = false
	second := resumeOn(t, j, plan)

	require.NoError(t, second.err)
	assert.NotContains(t, trace(second.events), "step.started p/g/handler")
	assert.Equal(t, 1, c.get("a"))
}

// A crash inside a handler leaves it unfinished, and it is not finished on
// resume: the run carries on.
func TestFailureHandlers_ACrashInsideOneIsNotOwed(t *testing.T) {
	t.Parallel()

	var c calls

	failing := true
	plan := mustPlan(t, pipeline.Group("g",
		pipeline.Effect("a", counted(&c, "a", nil)),
		pipeline.Effect("b", counted(&c, "b", &failing)),
	).OnFailure(pipeline.Effect("handler", counted(&c, "handler", nil))))
	crash := pipelinetest.CrashAfter("p/g/handler", pipelinetest.Running)

	_, err := pipeline.Run(t.Context(), plan, crash.Journal)
	require.ErrorIs(t, err, pipelinetest.ErrCrashed)
	assert.Equal(t, pipeline.StatusStarted, state(t, crash.Journal).Element("p/g/handler").Status)

	crash.Restart()

	failing = false

	require.NoError(t, resumeOn(t, crash.Journal, plan).err)
	assert.Equal(t, 1, c.get("handler"))
	assert.Equal(t, 1, c.get("a"))
}

// A handler doesn't start once a stop or cancel has been requested, and
// not for a group that was only stopped.
func TestFailureHandlers_NotAfterAStopOrCancel(t *testing.T) {
	t.Parallel()

	handled := func(c *calls) pipeline.StepNode {
		return pipeline.Effect("handler", counted(c, "handler", nil))
	}

	t.Run("stop requested as the group fails", func(t *testing.T) {
		t.Parallel()

		var c calls

		stopper := pipeline.NewStopper()
		b := pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
			stopper.Stop("alice")

			return errors.New("boom")
		})

		out := runPlan(t, t.Context(), mustPlan(t,
			pipeline.Group("g", pipeline.Effect("b", b)).OnFailure(handled(&c)),
		), pipeline.WithStopper(stopper))

		require.ErrorIs(t, out.err, pipeline.ErrStopped)
		require.ErrorContains(t, out.err, "boom")
		assert.Zero(t, c.get("handler"))
		assert.NotContains(t, trace(out.events), "step.started p/g/handler", "the handler doesn't start")
		assert.Equal(t, pipeline.StatusFailed, out.state.Element("p/g").Status)
	})

	t.Run("cancel requested as the group fails", func(t *testing.T) {
		t.Parallel()

		var c calls

		ctx, cancel := context.WithCancel(t.Context())
		b := pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
			cancel()

			return errors.New("boom")
		})

		out := runPlan(t, ctx, mustPlan(t,
			pipeline.Group("g", pipeline.Effect("b", b)).OnFailure(handled(&c)),
		))

		require.ErrorContains(t, out.err, "boom")
		assert.Equal(t, pipeline.OutcomeCancelled, out.res.Outcome)
		require.ErrorIs(t, out.err, pipeline.ErrStopped, "a cancelled run is unfinished, as a stopped one is")
		assert.Zero(t, c.get("handler"))
		assert.NotContains(t, trace(out.events), "step.started p/g/handler", "the handler doesn't start")
	})

	t.Run("group only stopped", func(t *testing.T) {
		t.Parallel()

		var c calls

		stopper := pipeline.NewStopper()
		a := pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
			stopper.Stop("alice")

			return nil
		})

		out := runPlan(t, t.Context(), mustPlan(t,
			pipeline.Group("g", pipeline.Effect("a", a), pipeline.Effect("b", ok())).OnFailure(handled(&c)),
		), pipeline.WithStopper(stopper))

		assert.Equal(t, pipeline.ErrStopped, out.err)
		assert.Zero(t, c.get("handler"))
		assert.Equal(t, pipeline.StatusStopped, out.state.Element("p/g").Status)
	})
}

// A parallel group that cancels its running children on a failure still
// gives its handler a live context.
func TestFailureHandlers_RunAfterAGroupCancelledItsChildren(t *testing.T) {
	t.Parallel()

	var handlerErr error

	handler := pipeline.StepFunc(func(ctx context.Context, _ *pipeline.StepContext) error {
		handlerErr = ctx.Err()

		return nil
	})

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("boom", fail("boom")),
			pipeline.Effect("wait", waitForCancel()),
		).Parallel(0).CancelOnError().OnFailure(pipeline.Effect("handler", handler)),
	))

	require.ErrorContains(t, out.err, "boom")
	assert.Equal(t, pipeline.StatusPassed, out.state.Element("p/g/handler").Status)
	assert.NoError(t, handlerErr)
}

// Nested groups each handle their own failure, innermost first.
func TestFailureHandlers_Nested(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("outer",
			pipeline.Group("inner", pipeline.Effect("b", fail("boom"))).
				OnFailure(pipeline.Effect("undo", ok())),
		).OnFailure(pipeline.Effect("cleanup", ok())),
	))

	require.Error(t, out.err)
	assert.Equal(t, []string{
		"step.finished p/outer/inner/undo passed",
		"group.finished p/outer/inner failed",
		"step.finished p/outer/cleanup passed",
		"group.finished p/outer failed",
	}, slicesFilter(trace(out.events), func(l string) bool {
		return strings.HasPrefix(l, "group.finished") ||
			strings.HasPrefix(l, "step.finished p/outer/inner/undo") || strings.HasPrefix(l, "step.finished p/outer/cleanup")
	}))
}

func slicesFilter(lines []string, keep func(string) bool) []string {
	var out []string

	for _, l := range lines {
		if keep(l) {
			out = append(out, l)
		}
	}

	return out
}

func TestFailureHandlers_PlanValidation(t *testing.T) {
	t.Parallel()

	_, err := pipeline.NewPlan("p",
		pipeline.Group("kind", pipeline.Effect("a", ok())).OnFailure(pipeline.Ensure("x", ok())),
		pipeline.Group("clash", pipeline.Effect("a", ok())).OnFailure(pipeline.Effect("a", ok())),
		pipeline.Group("nil", pipeline.Effect("a", ok())).OnFailure(pipeline.Effect("x", nil)),
		pipeline.Group("name", pipeline.Effect("a", ok())).OnFailure(pipeline.Effect("bad name", ok())),
	)

	require.Error(t, err)
	require.ErrorContains(t, err, "p/kind/x: a failure handler must be an effect step, not ensure")
	require.ErrorContains(t, err, "p/clash/a: a failure handler may not share its name")
	require.ErrorContains(t, err, "p/nil/x: step is nil")
	require.ErrorContains(t, err, "p/name/bad name:")
}

func TestFailureHandlers_SpecDescribeAndFingerprint(t *testing.T) {
	t.Parallel()

	plain := mustPlan(t, pipeline.Group("node", pipeline.Effect("apply", ok())))
	handled := mustPlan(t, pipeline.Group("node", pipeline.Effect("apply", ok())).
		OnFailure(pipeline.Effect("cleanup", ok()).Description("Turn alerts back on")))

	assert.NotEqual(t, plain.Fingerprint(), handled.Fingerprint())

	spec := handled.Spec().Children[0]
	require.NotNil(t, spec.OnFailure)
	assert.Equal(t, "p/node/cleanup", spec.OnFailure.Path)
	assert.Equal(t, pipeline.KindEffect, spec.OnFailure.Kind)
	assert.False(t, spec.Recovers)
	assert.Len(t, spec.Children, 1, "the handler is not one of the children")

	assert.Equal(t, `p
└── node
    ├── apply (effect)
    └── cleanup (effect, cleans up on failure) — Turn alerts back on
`, cli.Describe(handled.Spec()))

	// A plan recorded before v0.12 can say that the handler reset its group.
	spec.Recovers = true
	assert.Contains(t, cli.Describe(spec), "└── cleanup (effect, recovers the group on failure)")
}

// A plan's root can have a failure handler, for when the run fails.
func TestNewPlanFromGroup_ARootHandler(t *testing.T) {
	t.Parallel()

	t.Run("cleanup", func(t *testing.T) {
		t.Parallel()

		var c calls

		plan, err := pipeline.NewPlanFromGroup(pipeline.Group("upgrade",
			pipeline.Effect("a", counted(&c, "a", nil)),
			pipeline.Effect("b", fail("boom")),
		).OnFailure(pipeline.Effect("repair-on", counted(&c, "repair-on", nil))))
		require.NoError(t, err)

		out := runPlan(t, t.Context(), plan)

		require.ErrorContains(t, out.err, "upgrade/b: boom")
		assert.Equal(t, pipeline.OutcomeFailed, out.res.Outcome)
		assert.Equal(t, []string{
			"step.finished upgrade/b failed",
			"step.started upgrade/repair-on",
			"step.running upgrade/repair-on",
			"step.finished upgrade/repair-on passed",
		}, trace(out.events)[5:])
		assert.Equal(t, 1, c.get("repair-on"))
		assert.True(t, out.state.Element("upgrade/a").Done, "cleanup leaves the record alone")
	})

	t.Run("passing run", func(t *testing.T) {
		t.Parallel()

		var c calls

		plan, err := pipeline.NewPlanFromGroup(pipeline.Group("upgrade", pipeline.Effect("a", ok())).
			OnFailure(pipeline.Effect("cleanup", counted(&c, "cleanup", nil))))
		require.NoError(t, err)

		require.NoError(t, runPlan(t, t.Context(), plan).err)
		assert.Zero(t, c.get("cleanup"))
	})
}

// The root group's other settings apply to the whole run.
func TestNewPlanFromGroup_RootSettings(t *testing.T) {
	t.Parallel()

	labels := make(chan pipeline.Labels, 2)
	step := pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		labels <- sc.Labels()

		return nil
	})

	plan, err := pipeline.NewPlanFromGroup(pipeline.Group("upgrade",
		pipeline.Effect("a", step),
		pipeline.Effect("b", step),
	).Parallel(2).ContinueOnError().Labels(pipeline.Labels{"cluster": "c1"}).Description("Upgrade the cluster"))
	require.NoError(t, err)

	assert.Equal(t, `upgrade (parallel, limit 2, continue on error) — Upgrade the cluster
├── a (effect)
└── b (effect)
`, cli.Describe(plan.Spec()))

	require.NoError(t, runPlan(t, t.Context(), plan).err)
	assert.Equal(t, pipeline.Labels{"cluster": "c1"}, <-labels)

	_, err = pipeline.NewPlanFromGroup(pipeline.Group("bad name", pipeline.Effect("a", nil)))
	require.ErrorContains(t, err, "bad name:")
	require.ErrorContains(t, err, "bad name/a: step is nil")
}

// A step moved between a group's children and its failure handler
// changes the plan's shape.
func TestFailureHandlers_ChangeTheFingerprint(t *testing.T) {
	t.Parallel()

	child := mustPlan(t, pipeline.Group("g", pipeline.Effect("a", ok()), pipeline.Effect("h", ok())))
	cleanup := mustPlan(t, pipeline.Group("g", pipeline.Effect("a", ok())).OnFailure(pipeline.Effect("h", ok())))

	assert.NotEqual(t, child.Fingerprint(), cleanup.Fingerprint())
}

// A handler's failure is recorded on its group, as the group returns it.
func TestFailureHandlers_AFailedHandlerIsRecordedOnItsGroup(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g", pipeline.Effect("b", fail("boom"))).
			OnFailure(pipeline.Effect("cleanup", fail("cleanup broke"))),
	))

	require.Error(t, out.err)

	g := out.state.Element("p/g")
	require.NotNil(t, g.Error)
	assert.Contains(t, g.Error.Message, "p/g/b: boom")
	assert.Contains(t, g.Error.Message, "p/g/cleanup: cleanup broke")
}

// A plan without failure handlers keeps the fingerprint it always had: the
// kind and path of every element, in plan order.
func TestFingerprint_UnchangedWithoutHandlers(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t,
		pipeline.Group("g", pipeline.Effect("a", ok()), pipeline.Observe("b", ok())),
		pipeline.Gate("go", pipeline.GateOptions{}),
	)

	sum := sha256.Sum256([]byte("group p\ngroup p/g\neffect p/g/a\nobserve p/g/b\ngate p/go\n"))
	assert.Equal(t, "sha256:"+hex.EncodeToString(sum[:]), plan.Fingerprint())
}
