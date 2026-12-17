package pipeline_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// skipWhenAlways is a condition that always skips, saying why.
func skipWhenAlways(why string) func(*pipeline.SkipContext) (string, bool) {
	return func(*pipeline.SkipContext) (string, bool) { return why, true }
}

// skipWhenNever is a condition that never skips.
func skipWhenNever(*pipeline.SkipContext) (string, bool) { return "", false }

// skipWhenCounted returns a step that counts the calls of its Run.
func skipWhenCounted(n *atomic.Int32) pipeline.Step {
	return pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		n.Add(1)

		return nil
	})
}

func TestSkipWhen_NewPlanAllowsObserveStepsAndGroupsOfThem(t *testing.T) {
	t.Parallel()

	_, err := pipeline.NewPlan("p",
		pipeline.Observe("look", ok()).SkipWhen(skipWhenNever),
		pipeline.Group("prechecks",
			pipeline.Observe("disk", ok()),
			pipeline.Group("ring", pipeline.Observe("health", ok()).SkipWhen(skipWhenNever)).
				Parallel(2).SkipWhen(skipWhenNever),
		).SkipWhen(skipWhenNever),
		pipeline.Group("empty").SkipWhen(skipWhenNever),
		// Elsewhere in a plan with a DrainOnStop group is no matter.
		pipeline.Group("unit", pipeline.Effect("work", ok()).Timeout(time.Minute)).DrainOnStop(),
	)
	require.NoError(t, err)
}

func TestSkipWhen_NewPlanRefusesItWhereItCouldLeaveWorkUndone(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		elem pipeline.Element
		want string
	}{
		"an effect step": {
			pipeline.Effect("e", ok()).SkipWhen(skipWhenNever),
			"p/e: only an Observe step may be skipped on a condition, not effect",
		},
		"an ensure step": {
			pipeline.Ensure("e", ok()).SkipWhen(skipWhenNever),
			"p/e: only an Observe step may be skipped on a condition, not ensure",
		},
		"a nil condition": {
			pipeline.Observe("o", ok()).SkipWhen(nil),
			"p/o: SkipWhen needs a condition, not nil",
		},
		"a nil condition on a group": {
			pipeline.Group("g", pipeline.Observe("o", ok())).SkipWhen(nil),
			"p/g: SkipWhen needs a condition, not nil",
		},
		"a group with an effect step": {
			pipeline.Group("g", pipeline.Observe("o", ok()), pipeline.Effect("e", ok())).SkipWhen(skipWhenNever),
			"p/g: only a group with nothing beneath it but Observe steps",
		},
		"a group with an ensure step deep inside": {
			pipeline.Group("g", pipeline.Group("h", pipeline.Ensure("e", ok()))).SkipWhen(skipWhenNever),
			"p/g: only a group with nothing beneath it but Observe steps",
		},
		"a group with a gate": {
			pipeline.Group("g", pipeline.Gate("approve", pipeline.GateOptions{
				Approvers: []pipeline.Approver{approves("ops", "ada")},
			})).SkipWhen(skipWhenNever),
			"p/g: only a group with nothing beneath it but Observe steps",
		},
		"a group with a failure handler": {
			pipeline.Group("g", pipeline.Observe("o", ok())).
				OnFailure(pipeline.Effect("page", ok())).SkipWhen(skipWhenNever),
			"p/g: only a group with nothing beneath it but Observe steps, and no failure handler",
		},
		"a group around one with a recovery handler": {
			pipeline.Group("g", pipeline.Group("h", pipeline.Observe("o", ok())).
				RecoverOnFailure(pipeline.Effect("restore", ok()))).SkipWhen(skipWhenNever),
			"p/g: only a group with nothing beneath it but Observe steps, and no failure handler",
		},
		"a failure handler": {
			pipeline.Group("g", pipeline.Observe("o", ok())).
				OnFailure(pipeline.Effect("page", ok()).SkipWhen(skipWhenNever)),
			"p/g/page: only an Observe step may be skipped on a condition, not effect",
		},
		"an observe step in a DrainOnStop group": {
			pipeline.Group("unit",
				pipeline.Effect("work", ok()).Timeout(time.Minute),
				pipeline.Observe("verify", ok()).Timeout(time.Minute).SkipWhen(skipWhenNever),
			).DrainOnStop(),
			"p/unit/verify: nothing in a DrainOnStop group may be skipped on a condition",
		},
		"a group in a DrainOnStop group": {
			pipeline.Group("unit",
				pipeline.Effect("work", ok()).Timeout(time.Minute),
				pipeline.Group("checks", pipeline.Observe("verify", ok()).Timeout(time.Minute)).SkipWhen(skipWhenNever),
			).DrainOnStop(),
			"p/unit/checks: nothing in a DrainOnStop group may be skipped on a condition",
		},
		"a DrainOnStop group": {
			pipeline.Group("unit", pipeline.Observe("verify", ok()).Timeout(time.Minute)).
				DrainOnStop().SkipWhen(skipWhenNever),
			"p/unit: nothing in a DrainOnStop group may be skipped on a condition",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := pipeline.NewPlan("p", tt.elem)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestSkipWhen_NewPlanRefusesItOnTheRoot(t *testing.T) {
	t.Parallel()

	_, err := pipeline.NewPlanFromGroup(pipeline.Group("p", pipeline.Observe("o", ok())).SkipWhen(skipWhenNever))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "p: the plan's root may not be skipped on a condition")
}

func TestSkipWhen_SkipsAnObserveStepWithoutStartingIt(t *testing.T) {
	t.Parallel()

	var ran atomic.Int32

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Observe("ring", skipWhenCounted(&ran)).SkipWhen(skipWhenAlways("node7 is down for its upgrade")),
		pipeline.Effect("after", ok()),
	))

	require.NoError(t, out.err)
	assert.Equal(t, pipeline.OutcomePassed, out.res.Outcome)
	assert.Zero(t, ran.Load(), "a skipped step is not run")

	assert.Equal(t, []string{
		"message p/ring node7 is down for its upgrade",
		"step.finished p/ring skipped/condition",
		"step.started p/after",
		"step.running p/after",
		"step.finished p/after passed",
	}, trace(out.events, pipeline.EventMessage))

	for _, e := range out.events {
		if e.Kind == pipeline.EventMessage {
			assert.Equal(t, pipeline.LevelInfo, e.Level)
		}
	}

	el := out.state.Element("p/ring")
	assert.Equal(t, pipeline.StatusSkipped, el.Status)
	assert.Equal(t, pipeline.ReasonCondition, el.Reason)
	assert.False(t, el.Done, "a skip on a condition is not the step passing")
	assert.False(t, el.RunCalled)

	// Replayed from the journal's events, the state is the same.
	assert.Equal(t, el, replay(t, out.events...).Element("p/ring"))
}

func TestSkipWhen_SaysNothingWhenThereIsNoWhy(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Observe("ring", ok()).SkipWhen(skipWhenAlways("")),
	))

	require.NoError(t, out.err)
	assert.Equal(t, []string{"step.finished p/ring skipped/condition"}, trace(out.events, pipeline.EventMessage))
}

func TestSkipWhen_SkipsAGroupAsAUnit(t *testing.T) {
	t.Parallel()

	var ran atomic.Int32

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("prechecks",
			pipeline.Observe("disk", skipWhenCounted(&ran)),
			pipeline.Group("ring", pipeline.Observe("health", skipWhenCounted(&ran))),
		).Parallel(2).SkipWhen(skipWhenAlways("the upgrade has begun")),
		pipeline.Effect("after", ok()),
	))

	require.NoError(t, out.err)
	assert.Zero(t, ran.Load())

	// Like a settled group: its finish, and nothing of what is beneath it.
	assert.Equal(t, []string{
		"message p/prechecks the upgrade has begun",
		"group.finished p/prechecks skipped/condition",
		"step.started p/after",
		"step.running p/after",
		"step.finished p/after passed",
	}, trace(out.events, pipeline.EventMessage))

	assert.Equal(t, map[string]string{
		"p/prechecks":             "skipped/condition",
		"p/prechecks/disk":        "not-reached",
		"p/prechecks/ring/health": "not-reached",
	}, statuses(out.state, "p/prechecks", "p/prechecks/disk", "p/prechecks/ring/health"))
	assert.False(t, out.state.Element("p/prechecks").Done)
}

func TestSkipWhen_RunsTheElementWhenTheConditionSaysNo(t *testing.T) {
	t.Parallel()

	var ran atomic.Int32

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Observe("ring", skipWhenCounted(&ran)).SkipWhen(skipWhenNever),
		pipeline.Group("checks", pipeline.Observe("disk", skipWhenCounted(&ran))).SkipWhen(skipWhenNever),
	))

	require.NoError(t, out.err)
	assert.Equal(t, int32(2), ran.Load())
	assert.Equal(t, []string{
		"step.started p/ring",
		"step.running p/ring",
		"step.finished p/ring passed",
		"group.started p/checks",
		"step.started p/checks/disk",
		"step.running p/checks/disk",
		"step.finished p/checks/disk passed",
		"group.finished p/checks passed",
	}, trace(out.events))
}

// The condition reads what the run knows, and nothing it reads lets it write.
func TestSkipWhen_TheConditionReadsTheRun(t *testing.T) {
	t.Parallel()

	type inputs struct{ Cluster string }

	var (
		seen        bool
		path        string
		labels      pipeline.L
		attempt     int
		in          any
		prior       pipeline.ElementState
		value       string
		found       bool
		unknown     error
		undecodable error
	)

	plan := mustPlan(t,
		pipeline.EffectFunc("prepare", func(_ context.Context, sc *pipeline.StepContext) error {
			return sc.Record("agent", "stopped")
		}),
		pipeline.Group("checks",
			pipeline.Observe("ring", ok()).SkipWhen(func(c *pipeline.SkipContext) (string, bool) {
				seen = true
				path, labels, attempt, in = c.Path(), c.Labels(), c.Attempt(), c.Inputs()
				prior = c.Prior("p/prepare")
				found, _ = c.Recorded("p/prepare", "agent", &value)
				_, unknown = c.Recorded("p/nothing", "agent", &value)

				var number int

				_, undecodable = c.Recorded("p/prepare", "agent", &number)

				return "", false
			}).Labels(pipeline.L{"check": "ring"}),
		).Labels(pipeline.L{"dc": "DC2"}),
	)

	out := runPlan(t, t.Context(), plan, pipeline.WithInputs(inputs{Cluster: "east"}))
	require.NoError(t, out.err)
	require.True(t, seen)

	assert.Equal(t, "p/checks/ring", path)
	assert.Equal(t, pipeline.L{"dc": "DC2", "check": "ring"}, labels)
	assert.Equal(t, 1, attempt)
	assert.Equal(t, inputs{Cluster: "east"}, in)
	assert.Equal(t, pipeline.StatusNotReached, prior.Status, "Prior is where the attempt started")
	assert.True(t, found, "Recorded reads what this attempt has recorded")
	assert.Equal(t, "stopped", value)
	require.ErrorIs(t, unknown, pipeline.ErrUnknownPath)
	require.Error(t, undecodable)
}

func TestSkipWhen_AZeroSkipContextReadsNothing(t *testing.T) {
	t.Parallel()

	var c pipeline.SkipContext

	assert.Empty(t, c.Path())
	assert.Nil(t, c.Labels())
	assert.Zero(t, c.Attempt())
	assert.Nil(t, c.Inputs())
	assert.Equal(t, pipeline.StatusNotReached, c.Prior("p/a").Status)

	var v string

	found, err := c.Recorded("p/a", "k", &v)
	require.Error(t, err)
	assert.False(t, found)
}

// skipWhenCluster is a cluster whose ring is healthy only while every node is
// up. Upgrading a node takes it down, and the upgrade fails the first time.
type skipWhenCluster struct {
	down     atomic.Bool
	upgrades atomic.Int32
}

func (c *skipWhenCluster) plan(t *testing.T, skip func(*pipeline.SkipContext) (string, bool)) *pipeline.Plan {
	t.Helper()

	ring := pipeline.Group("prechecks",
		pipeline.ObserveFunc("ring", func(context.Context, *pipeline.StepContext) error {
			if c.down.Load() {
				return errors.New("node7 is down")
			}

			return nil
		}),
	)
	if skip != nil {
		ring = ring.SkipWhen(skip)
	}

	return mustPlan(t,
		ring,
		pipeline.Group("node7",
			pipeline.EffectFunc("stop", func(_ context.Context, sc *pipeline.StepContext) error {
				c.down.Store(true)

				return sc.Record("stopped", true)
			}),
			pipeline.EffectFunc("upgrade", func(context.Context, *pipeline.StepContext) error {
				if c.upgrades.Add(1) == 1 {
					return errors.New("mirror unreachable")
				}

				c.down.Store(false)

				return nil
			}),
		),
	)
}

// The case SkipWhen is for: an attempt takes a node down and fails, and the
// whole-cluster precheck would fail every resume, before the resume reaches
// the work that brings the node back.
func TestSkipWhen_LetsAResumeReachTheWorkPastAPrecheck(t *testing.T) {
	t.Parallel()

	begun := func(c *pipeline.SkipContext) (string, bool) {
		if c.Prior("p/node7").Status == pipeline.StatusNotReached {
			return "", false
		}

		return "the upgrade has begun: node7 may be down until it is finished", true
	}

	t.Run("without it, the resume can't get past the precheck", func(t *testing.T) {
		t.Parallel()

		c := &skipWhenCluster{}
		plan := c.plan(t, nil)
		j := pipeline.MemoryJournal()

		_, err := pipeline.Run(t.Context(), plan, j)
		require.ErrorContains(t, err, "mirror unreachable")

		_, err = pipeline.Run(t.Context(), plan, j)
		require.ErrorContains(t, err, "node7 is down")
		assert.Equal(t, int32(1), c.upgrades.Load(), "the resume never reached the upgrade")
	})

	t.Run("with it keyed on Prior, the resume finishes the work", func(t *testing.T) {
		t.Parallel()

		c := &skipWhenCluster{}
		plan := c.plan(t, begun)
		j := pipeline.MemoryJournal()
		rec := &recorder{}

		_, err := pipeline.Run(t.Context(), plan, j)
		require.ErrorContains(t, err, "mirror unreachable")

		res, err := pipeline.Run(t.Context(), plan, j, pipeline.WithObservers(rec))
		require.NoError(t, err)
		assert.Equal(t, pipeline.OutcomePassed, res.Outcome)
		assert.Contains(t, trace(rec.all()), "group.finished p/prechecks skipped/condition")
		assert.False(t, c.down.Load())

		st, err := j.State()
		require.NoError(t, err)
		assert.Equal(t, pipeline.ReasonCondition, st.Element("p/prechecks").Reason)
	})

	t.Run("with it keyed on a value an earlier attempt recorded", func(t *testing.T) {
		t.Parallel()

		stopped := func(c *pipeline.SkipContext) (string, bool) {
			var was bool

			found, err := c.Recorded("p/node7/stop", "stopped", &was)

			return "node7 was stopped", err == nil && found && was
		}

		c := &skipWhenCluster{}
		plan := c.plan(t, stopped)
		j := pipeline.MemoryJournal()

		_, err := pipeline.Run(t.Context(), plan, j)
		require.ErrorContains(t, err, "mirror unreachable")

		_, err = pipeline.Run(t.Context(), plan, j)
		require.NoError(t, err)
	})

	t.Run("added by a later build, it is no change to the plan", func(t *testing.T) {
		t.Parallel()

		c := &skipWhenCluster{}
		j := pipeline.MemoryJournal()

		_, err := pipeline.Run(t.Context(), c.plan(t, nil), j)
		require.ErrorContains(t, err, "mirror unreachable")

		_, err = pipeline.Run(t.Context(), c.plan(t, begun), j)
		require.NoError(t, err)
	})
}

func TestSkipWhen_APanicInTheConditionFailsTheElement(t *testing.T) {
	t.Parallel()

	panics := func(*pipeline.SkipContext) (string, bool) { panic("boom") }

	for name, elem := range map[string]pipeline.Element{
		"a step":  pipeline.Observe("check", ok()).SkipWhen(panics),
		"a group": pipeline.Group("check", pipeline.Observe("ring", ok())).SkipWhen(panics),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out := runPlan(t, t.Context(), mustPlan(t, elem, pipeline.Effect("after", ok())))

			require.Error(t, out.err)
			assert.Equal(t, pipeline.OutcomeFailed, out.res.Outcome)

			var pe *pipeline.PanicError
			require.ErrorAs(t, out.err, &pe)
			assert.Equal(t, "boom", pe.Value)

			var se *pipeline.StepError
			require.ErrorAs(t, out.err, &se)
			assert.Equal(t, "p/check", se.Path)

			// It failed without starting, and nothing after it started.
			lines := trace(out.events)
			require.Len(t, lines, 1)
			assert.Contains(t, lines[0], "finished p/check failed")

			el := out.state.Element("p/check")
			assert.Equal(t, pipeline.StatusFailed, el.Status)
			require.NotNil(t, el.Error)
			assert.Equal(t, pipeline.ErrorPanic, el.Error.Kind)
			assert.NotEmpty(t, el.Error.Stack)
		})
	}
}

// Each attempt asks again: a condition that skips on one attempt may let the
// element run on the next.
func TestSkipWhen_IsAskedOnEveryAttempt(t *testing.T) {
	t.Parallel()

	var asked, ran atomic.Int32

	plan := mustPlan(t,
		pipeline.Observe("ring", skipWhenCounted(&ran)).SkipWhen(func(c *pipeline.SkipContext) (string, bool) {
			asked.Add(1)

			return "", c.Attempt() == 1
		}),
		pipeline.Effect("work", fail("not yet")),
	)

	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), plan, j)
	require.Error(t, err)
	assert.Zero(t, ran.Load())

	_, err = pipeline.Run(t.Context(), plan, j)
	require.Error(t, err)
	assert.Equal(t, int32(2), asked.Load())
	assert.Equal(t, int32(1), ran.Load())
}

func TestSkipWhen_DescribeMarksItAndTheFingerprintIgnoresIt(t *testing.T) {
	t.Parallel()

	elems := func(skip bool) []pipeline.Element {
		ring := pipeline.Observe("ring", ok())
		checks := pipeline.Group("checks", pipeline.Observe("disk", ok())).Parallel(2)

		if skip {
			ring, checks = ring.SkipWhen(skipWhenNever), checks.SkipWhen(skipWhenNever)
		}

		return []pipeline.Element{ring, checks, pipeline.Effect("work", ok())}
	}

	plan := namedPlan(t, "p", elems(true)...)

	want := `p
├── ring (observe, conditional)
├── checks (parallel, limit 2, conditional)
│   └── disk (observe)
└── work (effect)
`
	assert.Equal(t, want, pipeline.Describe(plan))
	assert.Equal(t, want, pipeline.DescribeSpec(plan.Spec()))

	spec := plan.Spec()
	assert.True(t, spec.Children[0].SkipWhen)
	assert.True(t, spec.Children[1].SkipWhen)
	assert.False(t, spec.Children[1].Children[0].SkipWhen)
	assert.False(t, spec.Children[2].SkipWhen)

	assert.Equal(t, namedPlan(t, "p", elems(false)...).Fingerprint(), plan.Fingerprint())
}

func TestSkipWhen_DescribeStateShowsTheReason(t *testing.T) {
	t.Parallel()

	st := shownState(t, func(int) *pipeline.Plan {
		return namedPlan(t, "p",
			pipeline.Group("checks", pipeline.Observe("ring", ok())).SkipWhen(skipWhenAlways("begun")),
			pipeline.Effect("work", ok()),
		)
	}, runIt())

	assert.Contains(t, pipeline.DescribeState(st), "skipped      ├── checks  (condition)\n")
}
