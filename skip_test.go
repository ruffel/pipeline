package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// signals returns a step whose Run returns err.
func signals(err error) pipeline.Step {
	return pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return err })
}

// skippedRun returns the contiguous run of trace lines starting at the first
// skipped element.
func skippedRun(lines []string) []string {
	start := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "skipped/") })
	if start < 0 {
		return nil
	}

	end := start
	for end < len(lines) && strings.Contains(lines[end], "skipped/") {
		end++
	}

	return lines[start:end]
}

// statuses returns "status/reason" for each path.
func statuses(s *pipeline.State, paths ...string) map[string]string {
	out := map[string]string{}

	for _, p := range paths {
		el := s.Element(p)
		out[p] = string(el.Status)

		if el.Reason != "" {
			out[p] += "/" + string(el.Reason)
		}
	}

	return out
}

func TestSkipGroup_SkipsTheRestOfTheGroupOnly(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("a", ok()),
			pipeline.Effect("signal", signals(pipeline.ErrSkipGroup)),
			pipeline.Effect("c", ok()),
			pipeline.Group("inner", pipeline.Effect("d", ok())),
		),
		pipeline.Effect("after", ok()),
	))

	require.NoError(t, out.err)
	assert.Equal(t, pipeline.OutcomePassed, out.res.Outcome)
	assert.Equal(t, map[string]string{
		"p/g/a":       "passed",
		"p/g/signal":  "passed",
		"p/g/c":       "skipped/group-skipped",
		"p/g/inner":   "skipped/group-skipped",
		"p/g/inner/d": "skipped/group-skipped",
		"p/g":         "passed",
		"p/after":     "passed",
	}, statuses(out.state, "p/g/a", "p/g/signal", "p/g/c", "p/g/inner", "p/g/inner/d", "p/g", "p/after"))

	signalled := out.state.Element("p/g/signal")
	assert.Equal(t, pipeline.SkipGroup, signalled.Skip, "replay keeps the signal, for resume")
	assert.True(t, signalled.Done)
	assert.False(t, out.state.Element("p/g/c").Done, "skipped by a signal is not done")

	// A skipped group is recorded after its descendants, and nothing that was
	// skipped is recorded as started.
	assert.Equal(t, []string{
		"step.finished p/g/c skipped/group-skipped",
		"step.finished p/g/inner/d skipped/group-skipped",
		"group.finished p/g/inner skipped/group-skipped",
	}, skippedRun(trace(out.events)))
}

func TestSkipGroup_InANestedGroupLeavesItsParentRunning(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("outer",
			pipeline.Group("inner",
				pipeline.Effect("signal", signals(pipeline.ErrSkipGroup)),
				pipeline.Effect("skipped", ok()),
			),
			pipeline.Effect("next", ok()),
		),
	))

	require.NoError(t, out.err)
	assert.Equal(t, map[string]string{
		"p/outer/inner/skipped": "skipped/group-skipped",
		"p/outer/inner":         "passed",
		"p/outer/next":          "passed",
	}, statuses(out.state, "p/outer/inner/skipped", "p/outer/inner", "p/outer/next"))
}

func TestSkipRun_SkipsEverythingNotStartedAndPasses(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("first", ok()),
		pipeline.Group("outer",
			pipeline.Group("inner",
				pipeline.Effect("signal", signals(fmt.Errorf("already upgraded: %w", pipeline.ErrSkipRun))),
				pipeline.Effect("rest-of-inner", ok()),
			),
			pipeline.Effect("rest-of-outer", ok()),
		),
		pipeline.Group("later", pipeline.Effect("deep", ok())),
	))

	require.NoError(t, out.err)
	assert.Equal(t, pipeline.OutcomePassed, out.res.Outcome)
	assert.Equal(t, map[string]string{
		"p/first":                     "passed",
		"p/outer/inner/signal":        "passed",
		"p/outer/inner/rest-of-inner": "skipped/run-skipped",
		"p/outer/inner":               "passed",
		"p/outer/rest-of-outer":       "skipped/run-skipped",
		"p/outer":                     "passed",
		"p/later":                     "skipped/run-skipped",
		"p/later/deep":                "skipped/run-skipped",
	}, statuses(out.state, "p/first", "p/outer/inner/signal", "p/outer/inner/rest-of-inner", "p/outer/inner",
		"p/outer/rest-of-outer", "p/outer", "p/later", "p/later/deep"))
	assert.Equal(t, pipeline.SkipRun, out.state.Element("p/outer/inner/signal").Skip)
	assert.Equal(t, pipeline.SituationFinished, out.state.Next().Situation, "a run ended by ErrSkipRun counts as passed")
}

func TestSkipGroup_InAParallelGroupSkipsQueuedChildren(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Group("g",
		pipeline.Effect("signal", signals(pipeline.ErrSkipGroup)),
		pipeline.Effect("b", ok()),
		pipeline.Effect("c", ok()),
	).Parallel(1)))

	require.NoError(t, out.err)
	assert.Equal(t, map[string]string{
		"p/g/b": "skipped/group-skipped",
		"p/g/c": "skipped/group-skipped",
		"p/g":   "passed",
	}, statuses(out.state, "p/g/b", "p/g/c", "p/g"))
}

func TestSkipRun_LetsRunningParallelSiblingsFinish(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("slow", pipeline.StepFunc(func(ctx context.Context, _ *pipeline.StepContext) error {
				<-release

				return ctx.Err()
			})),
			pipeline.Effect("signal", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
				defer close(release)

				return pipeline.ErrSkipRun
			})),
		).Parallel(0),
		pipeline.Effect("after", ok()),
	))

	require.NoError(t, out.err)
	assert.Equal(t, map[string]string{
		"p/g/slow": "passed",
		"p/after":  "skipped/run-skipped",
	}, statuses(out.state, "p/g/slow", "p/after"))
}

func TestSkip_FailuresStillFailTheGroup(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Group("g",
		pipeline.Effect("broken", fail("boom")),
		pipeline.Effect("signal", signals(pipeline.ErrSkipGroup)),
		pipeline.Effect("skipped", ok()),
	).ContinueOnError()))

	require.ErrorContains(t, out.err, "p/g/broken: boom")
	assert.Equal(t, map[string]string{
		"p/g/skipped": "skipped/group-skipped",
		"p/g":         "failed",
	}, statuses(out.state, "p/g/skipped", "p/g"))
}

func TestSkip_SignalsAreNotRetried(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(
		func(context.Context, *pipeline.StepContext) error {
			calls.Add(1)

			return pipeline.ErrSkipGroup
		})).Tries(3, time.Millisecond)))

	require.NoError(t, out.err)
	assert.Equal(t, int32(1), calls.Load())
}

type signallingCheck struct{}

func (signallingCheck) Check(context.Context, *pipeline.StepContext) (bool, error) {
	return false, pipeline.ErrSkipRun
}

func (signallingCheck) Run(context.Context, *pipeline.StepContext) error { return nil }

func TestSkip_CheckMayNotSignal(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("a", signallingCheck{}),
		pipeline.Effect("b", ok()),
	))

	require.ErrorContains(t, out.err, "only Run may skip")
	require.NotErrorIs(t, out.err, pipeline.ErrSkipRun, "the signal is not passed on")
	assert.Equal(t, pipeline.StatusFailed, out.state.Element("p/a").Status)
	assert.Equal(t, pipeline.StatusNotReached, out.state.Element("p/b").Status)
}

// A run-wide skip signalled after an earlier failure in a continuing group
// still marks everything not started as run-skipped. The failure stands.
func TestSkipRun_AfterAFailureInAContinuingGroup(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("outer",
			pipeline.Group("inner",
				pipeline.Effect("broken", fail("boom")),
				pipeline.Effect("signal", signals(pipeline.ErrSkipRun)),
			).ContinueOnError(),
			pipeline.Effect("next", ok()),
		),
		pipeline.Effect("after", ok()),
	))

	require.ErrorContains(t, out.err, "p/outer/inner/broken: boom")
	assert.Equal(t, map[string]string{
		"p/outer/inner": "failed",
		"p/outer/next":  "skipped/run-skipped",
		"p/after":       "skipped/run-skipped",
	}, statuses(out.state, "p/outer/inner", "p/outer/next", "p/after"))
}

// In a bounded parallel group, a signal that arrives after a failure has
// stopped admission still marks the queued children skipped.
func TestSkipGroup_SignalAfterAFailureStoppedAdmission(t *testing.T) {
	t.Parallel()

	// The failure waits for the step that signals to have started: one that
	// came first would keep that step from starting at all, and nothing
	// would signal.
	signalling, failed := make(chan struct{}), make(chan struct{})

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Group("g",
		pipeline.Effect("broken", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
			defer close(failed)

			<-signalling

			return errors.New("boom")
		})),
		pipeline.Effect("signal", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
			close(signalling)
			<-failed

			return pipeline.ErrSkipGroup
		})),
		pipeline.Effect("queued-1", ok()),
		pipeline.Effect("queued-2", ok()),
	).Parallel(2)))

	require.ErrorContains(t, out.err, "p/g/broken: boom")
	assert.Equal(t, map[string]string{
		"p/g/queued-1": "skipped/group-skipped",
		"p/g/queued-2": "skipped/group-skipped",
		"p/g":          "failed",
	}, statuses(out.state, "p/g/queued-1", "p/g/queued-2", "p/g"))
}

// Replay keeps a step's signal through later skips, so resume can apply it;
// it changes only when Run finishes again.
func TestReplay_KeepsTheSignalThroughLaterSkips(t *testing.T) {
	t.Parallel()

	signalled := pipeline.Event{
		Kind: pipeline.EventStepFinished, Run: "r1", Path: "p/a",
		Outcome: pipeline.OutcomePassed, Skip: pipeline.SkipGroup,
	}

	s := replay(t,
		runStarted("r1", 1), started("r1", "p/a"), signalled,
		runStarted("r2", 2), finished("r2", "p/a", pipeline.OutcomeSkipped, pipeline.ReasonEarlierAttempt),
		runStarted("r3", 3), finished("r3", "p/a", pipeline.OutcomeSkipped, pipeline.ReasonRunSkipped),
	)
	assert.Equal(t, pipeline.SkipGroup, s.Element("p/a").Skip)

	s = replay(t,
		runStarted("r1", 1), started("r1", "p/a"), signalled,
		runStarted("r2", 2), started("r2", "p/a"), finished("r2", "p/a", pipeline.OutcomePassed, ""),
	)
	assert.Empty(t, s.Element("p/a").Skip, "Run finished again without signalling")
}

// joinedSkip is what a step returns when its own work failed and it also
// asked to skip: the failure must not be lost.
func joinedSkip(failure, skip error) error {
	return fmt.Errorf("cleanup failed: %w", errors.Join(failure, skip))
}

func TestSkip_JoinedWithAFailureFailsTheStepAndTheRun(t *testing.T) {
	t.Parallel()

	for name, skip := range map[string]error{"ErrSkipGroup": pipeline.ErrSkipGroup, "ErrSkipRun": pipeline.ErrSkipRun} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			failure := errors.New("real failure")

			out := runPlan(t, t.Context(), mustPlan(t,
				pipeline.Group("g",
					pipeline.Effect("signal", signals(joinedSkip(failure, skip))),
					pipeline.Effect("next", ok()),
				),
				pipeline.Effect("after", ok()),
			))

			require.ErrorIs(t, out.err, failure)
			require.ErrorContains(t, out.err, "p/g/signal: cleanup failed: real failure")
			assert.Equal(t, pipeline.OutcomeFailed, out.res.Outcome)
			assert.Empty(t, out.state.Element("p/g/signal").Skip, "no skip is recorded")
			assert.Contains(t, out.state.Element("p/g/signal").Error.Message, "real failure")
			assert.Equal(t, []string{
				"group.started p/g",
				"step.started p/g/signal",
				"step.running p/g/signal",
				"step.finished p/g/signal failed",
				"group.finished p/g failed",
			}, trace(out.events))
		})
	}
}

func TestSkip_JoinedWithAFailureIsRetried(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(
		func(context.Context, *pipeline.StepContext) error {
			calls.Add(1)

			return joinedSkip(errors.New("real failure"), pipeline.ErrSkipRun)
		})).Tries(2, time.Millisecond)))

	require.ErrorContains(t, out.err, "real failure")
	assert.Equal(t, int32(2), calls.Load())
}

func TestSkip_JoinedWithAFailureInAParallelGroupFailsIt(t *testing.T) {
	t.Parallel()

	for name, skip := range map[string]error{"ErrSkipGroup": pipeline.ErrSkipGroup, "ErrSkipRun": pipeline.ErrSkipRun} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			failure := errors.New("real failure")

			out := runPlan(t, t.Context(), mustPlan(t,
				pipeline.Group("g",
					pipeline.Effect("signal", signals(joinedSkip(failure, skip))),
					pipeline.Effect("queued", ok()),
				).Parallel(1),
				pipeline.Effect("after", ok()),
			))

			require.ErrorIs(t, out.err, failure)
			assert.Equal(t, pipeline.OutcomeFailed, out.res.Outcome)
			assert.Equal(t, []string{
				"group.started p/g",
				"step.started p/g/signal",
				"step.running p/g/signal",
				"step.finished p/g/signal failed",
				"group.finished p/g failed",
			}, trace(out.events), "nothing is recorded as skipped")
		})
	}
}

func TestSkip_WrappedOnceOrTwiceStillSkips(t *testing.T) {
	t.Parallel()

	for name, skip := range map[string]error{
		"one wrap":   fmt.Errorf("nothing to do: %w", pipeline.ErrSkipGroup),
		"two wraps":  fmt.Errorf("outer: %w", fmt.Errorf("nothing to do: %w", pipeline.ErrSkipGroup)),
		"joined":     errors.Join(pipeline.ErrSkipGroup, fmt.Errorf("again: %w", pipeline.ErrSkipGroup)),
		"two verbs":  fmt.Errorf("%w and %w", pipeline.ErrSkipGroup, pipeline.ErrSkipGroup),
		"wrapped in": fmt.Errorf("done: %w", errors.Join(pipeline.ErrSkipGroup)),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out := runPlan(t, t.Context(), mustPlan(t,
				pipeline.Group("g",
					pipeline.Effect("signal", signals(skip)),
					pipeline.Effect("skipped", ok()),
				),
				pipeline.Effect("after", ok()),
			))

			require.NoError(t, out.err)
			assert.Equal(t, pipeline.SkipGroup, out.state.Element("p/g/signal").Skip)
			assert.Equal(t, []string{
				"group.started p/g",
				"step.started p/g/signal",
				"step.running p/g/signal",
				"step.finished p/g/signal passed",
				"step.finished p/g/skipped skipped/group-skipped",
				"group.finished p/g passed",
				"step.started p/after",
				"step.running p/after",
				"step.finished p/after passed",
			}, trace(out.events))
		})
	}
}

func TestSkip_JoinedGroupAndRunSkipsTheRun(t *testing.T) {
	t.Parallel()

	for name, parallel := range map[string]bool{"sequential": false, "parallel": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			g := pipeline.Group("g",
				pipeline.Effect("signal", signals(errors.Join(pipeline.ErrSkipGroup, pipeline.ErrSkipRun))),
				pipeline.Effect("skipped", ok()),
			)
			if parallel {
				g = g.Parallel(1)
			}

			out := runPlan(t, t.Context(), mustPlan(t, g, pipeline.Effect("after", ok())))

			require.NoError(t, out.err)
			assert.Equal(t, pipeline.OutcomePassed, out.res.Outcome)
			assert.Equal(t, pipeline.SkipRun, out.state.Element("p/g/signal").Skip)
			assert.Equal(t, []string{
				"group.started p/g",
				"step.started p/g/signal",
				"step.running p/g/signal",
				"step.finished p/g/signal passed",
				"step.finished p/g/skipped skipped/run-skipped",
				"group.finished p/g passed",
				"step.finished p/after skipped/run-skipped",
			}, trace(out.events))
		})
	}
}

func TestSkip_AFailureHandlerThatJoinsASkipWithAFailureFails(t *testing.T) {
	t.Parallel()

	failure := errors.New("cleanup broke")

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("broken", fail("boom")),
		).OnFailure(pipeline.Effect("cleanup", signals(joinedSkip(failure, pipeline.ErrSkipGroup)))),
	))

	require.ErrorContains(t, out.err, "p/g/broken: boom")
	require.ErrorIs(t, out.err, failure)
	assert.Equal(t, pipeline.StatusFailed, out.state.Element("p/g/cleanup").Status)
	assert.Equal(t, []string{
		"group.started p/g",
		"step.started p/g/broken",
		"step.running p/g/broken",
		"step.finished p/g/broken failed",
		"step.started p/g/cleanup",
		"step.running p/g/cleanup",
		"step.finished p/g/cleanup failed",
		"group.finished p/g failed",
	}, trace(out.events))
}

type joinedSkipCheck struct{ err error }

func (c joinedSkipCheck) Check(context.Context, *pipeline.StepContext) (bool, error) {
	return false, c.err
}

func (joinedSkipCheck) Run(context.Context, *pipeline.StepContext) error { return nil }

func TestSkip_ACheckThatJoinsASkipWithAFailureFailsWithIt(t *testing.T) {
	t.Parallel()

	failure := errors.New("check broke")

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("a", joinedSkipCheck{err: joinedSkip(failure, pipeline.ErrSkipRun)}),
		pipeline.Effect("b", ok()),
	))

	require.ErrorIs(t, out.err, failure)
	require.ErrorContains(t, out.err, "p/a: cleanup failed: check broke")
	assert.Equal(t, pipeline.StatusFailed, out.state.Element("p/a").Status)
	assert.Equal(t, pipeline.StatusNotReached, out.state.Element("p/b").Status)
}

// A DrainOnStop group refuses a skip, but a failure joined with one is a
// failure like any other, and keeps its own error.
func TestSkip_JoinedWithAFailureInADrainOnStopGroupFailsWithIt(t *testing.T) {
	t.Parallel()

	failure := errors.New("real failure")

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("signal", signals(joinedSkip(failure, pipeline.ErrSkipGroup))).Timeout(time.Minute),
			pipeline.Effect("next", ok()).Timeout(time.Minute),
		).DrainOnStop(),
	))

	require.ErrorIs(t, out.err, failure)
	require.ErrorContains(t, out.err, "p/g/signal: cleanup failed: real failure")
	assert.NotContains(t, out.err.Error(), "DrainOnStop")
	assert.Equal(t, []string{
		"group.started p/g",
		"step.started p/g/signal",
		"step.running p/g/signal",
		"step.finished p/g/signal failed",
		"group.finished p/g failed",
	}, trace(out.events))
}

// alreadyDoneError is an error type that says it is ErrSkipRun through an Is
// method, as errors.Is allows.
type alreadyDoneError struct{}

func (alreadyDoneError) Error() string { return "already done" }

func (alreadyDoneError) Is(target error) bool { return target == pipeline.ErrSkipRun }

func TestSkip_AnErrorWhoseIsMethodSaysSoSkips(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("signal", signals(alreadyDoneError{})),
		pipeline.Effect("after", ok()),
	))

	require.NoError(t, out.err)
	assert.Equal(t, pipeline.SkipRun, out.state.Element("p/signal").Skip)
	assert.Equal(t, "skipped/run-skipped", statuses(out.state, "p/after")["p/after"])
}
