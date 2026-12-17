package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failsWith is a step that counts its Run calls and returns what fn gives
// for each, by its number from 1.
func failsWith(calls *atomic.Int32, fn func(call int32) error) pipeline.StepFunc {
	return func(context.Context, *pipeline.StepContext) error {
		return fn(calls.Add(1))
	}
}

// retries returns the try numbers of the step.retry events.
func retries(events []pipeline.Event) []int {
	var tries []int

	for _, e := range events {
		if e.Kind == pipeline.EventStepRetry {
			tries = append(tries, e.Try)
		}
	}

	return tries
}

// Tries(n, backoff) is n tries in all, not n retries, with backoff timed on
// the run's clock between each.
func TestTries_IsTheNumberOfTriesWithBackoffBetween(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(time.Unix(0, 0))

	var calls atomic.Int32

	plan := mustPlan(t, pipeline.Effect("a", failsWith(&calls, func(call int32) error {
		return fmt.Errorf("try %d", call)
	})).Tries(3, time.Hour))

	j := pipeline.MemoryJournal()
	done := make(chan error, 1)

	go func() {
		_, err := pipeline.Run(t.Context(), plan, j, pipeline.WithClock(clock))
		done <- err
	}()

	for want := int32(1); want < 3; want++ {
		require.Eventually(t, func() bool { return clock.Waiters() == 1 }, 5*time.Second, time.Millisecond,
			"waiting after try %d", want)
		assert.Equal(t, want, calls.Load(), "no try starts before the backoff has passed")

		clock.Advance(time.Hour)
	}

	require.EqualError(t, <-done, "p/a: try 3")
	assert.Equal(t, int32(3), calls.Load())

	events, err := j.Events()
	require.NoError(t, err)
	assert.Equal(t, []int{1, 2}, retries(events))
	assert.Contains(t, pipeline.Describe(plan), "a (effect, 3 tries, 1h0m0s apart)")
}

// Retry is the deprecated name of Tries, and does the same.
func TestRetry_IsTries(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	plan := mustPlan(t, pipeline.Effect("a", failsWith(&calls, func(int32) error {
		return errors.New("down")
	})).Retry(3, 0))

	out := runPlan(t, t.Context(), plan)

	require.Error(t, out.err)
	assert.Equal(t, int32(3), calls.Load())
	assert.Contains(t, pipeline.Describe(plan), "a (effect, 3 tries)")
}

// A permanent error is the step's last try, with tries left, and the step
// fails with the error it wraps.
func TestPermanent_StopsTheTries(t *testing.T) {
	t.Parallel()

	refused := errors.New("bad input")

	var calls atomic.Int32

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", failsWith(&calls, func(call int32) error {
		if call == 1 {
			return errors.New("flaky")
		}

		return pipeline.Permanent(refused)
	})).Tries(5, 0)))

	require.EqualError(t, out.err, "p/a: bad input", "the message is the wrapped error's own")
	require.ErrorIs(t, out.err, refused)

	var p *pipeline.PermanentError
	require.ErrorAs(t, out.err, &p)
	require.ErrorIs(t, p.Err, refused)

	assert.Equal(t, int32(2), calls.Load(), "a failure that is not permanent is tried again; one that is, is not")
	assert.Equal(t, []int{1}, retries(out.events))
	assert.Equal(t, pipeline.OutcomeFailed, out.res.Outcome)
	assert.Equal(t, "bad input", out.state.Element("p/a").Error.Message)
	assert.Equal(t, pipeline.ErrorPlain, out.state.Element("p/a").Error.Kind)
}

func TestPermanent_OfNilIsNil(t *testing.T) {
	t.Parallel()

	assert.NoError(t, pipeline.Permanent(nil))
}

// The wrapper counts wherever it is in the error: under fmt.Errorf's %w, or
// one of several joined.
func TestPermanent_CountsThroughWrapping(t *testing.T) {
	t.Parallel()

	refused := errors.New("refused")

	for name, wrap := range map[string]func(error) error{
		"wrapped": func(err error) error { return fmt.Errorf("deploy: %w", pipeline.Permanent(err)) },
		"joined":  func(err error) error { return errors.Join(errors.New("flaky"), pipeline.Permanent(err)) },
		"twice":   func(err error) error { return pipeline.Permanent(pipeline.Permanent(err)) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32

			out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", failsWith(&calls, func(int32) error {
				return wrap(refused)
			})).Tries(3, 0)))

			require.ErrorIs(t, out.err, refused)
			assert.Equal(t, int32(1), calls.Load())
		})
	}
}

type permanentCheck struct{ runs atomic.Int32 }

func (c *permanentCheck) Check(context.Context, *pipeline.StepContext) (bool, error) {
	return false, pipeline.Permanent(errors.New("no such host"))
}

func (c *permanentCheck) Run(context.Context, *pipeline.StepContext) error {
	c.runs.Add(1)

	return nil
}

// Check's errors are tried again as Run's are, so a permanent one from Check
// stops the tries too.
func TestPermanent_FromCheckStopsTheTries(t *testing.T) {
	t.Parallel()

	step := &permanentCheck{}
	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", step).Tries(3, 0)))

	require.EqualError(t, out.err, "p/a: no such host")
	assert.Empty(t, retries(out.events))
	assert.Zero(t, step.runs.Load())
}

// Permanent doesn't change what is a skip: a permanent skip is a skip, and a
// skip joined with a permanent failure is a failure, which is not tried again.
func TestPermanent_FollowsTheSkipRules(t *testing.T) {
	t.Parallel()

	t.Run("a permanent skip still skips", func(t *testing.T) {
		t.Parallel()

		out := runPlan(t, t.Context(), mustPlan(t,
			pipeline.Group("g",
				pipeline.Effect("a", signals(pipeline.Permanent(pipeline.ErrSkipGroup))).Tries(3, 0),
				pipeline.Effect("b", ok()),
			),
		))

		require.NoError(t, out.err)
		assert.Equal(t, pipeline.SkipGroup, out.state.Element("p/g/a").Skip)
		assert.Equal(t, pipeline.StatusSkipped, out.state.Element("p/g/b").Status)
	})

	t.Run("a skip joined with a permanent failure fails at once", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32

		out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", failsWith(&calls, func(int32) error {
			return errors.Join(pipeline.Permanent(errors.New("broken")), pipeline.ErrSkipRun)
		})).Tries(3, 0)))

		require.ErrorContains(t, out.err, "broken")
		assert.Equal(t, int32(1), calls.Load())
		assert.Equal(t, pipeline.OutcomeFailed, out.res.Outcome)
	})
}

// A try that times out is tried again, unless what it returned is permanent.
func TestPermanent_AfterATimeout(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(
		func(ctx context.Context, _ *pipeline.StepContext) error {
			if calls.Add(1) == 1 {
				<-ctx.Done()

				return ctx.Err()
			}

			<-ctx.Done()

			return pipeline.Permanent(ctx.Err())
		})).Timeout(5*time.Millisecond).Tries(5, 0)))

	require.ErrorIs(t, out.err, context.DeadlineExceeded)
	assert.Equal(t, int32(2), calls.Load())
	assert.Equal(t, pipeline.ErrorTimeout, out.state.Element("p/a").Error.Kind)
}

// Permanent ends one attempt's tries: it is not recorded, so the next
// attempt runs the step again.
func TestPermanent_ALaterAttemptRunsTheStepAgain(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	plan := mustPlan(t, pipeline.Effect("a", failsWith(&calls, func(call int32) error {
		if call == 1 {
			return pipeline.Permanent(errors.New("not yet"))
		}

		return nil
	})).Tries(3, 0))
	j := pipeline.MemoryJournal()

	first := resumeOn(t, j, plan)
	require.ErrorContains(t, first.err, "not yet")
	assert.Equal(t, int32(1), calls.Load())

	second := resumeOn(t, j, plan)
	require.NoError(t, second.err)
	assert.Equal(t, int32(2), calls.Load())
}

// A failure handler's tries end at a permanent error too.
func TestPermanent_InAFailureHandler(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g", pipeline.Effect("a", fail("down"))).
			RecoverOnFailure(pipeline.Effect("recover", failsWith(&calls, func(int32) error {
				return pipeline.Permanent(errors.New("cannot recover"))
			})).Tries(3, 0)),
	))

	require.ErrorContains(t, out.err, "cannot recover")
	assert.Equal(t, int32(1), calls.Load())
}

// The plain observer shows a permanent failure as any other: by the wrapped
// error's own message, and with no retry.
func TestPermanent_PlainObserverShowsTheError(t *testing.T) {
	t.Parallel()

	var buf strings.Builder

	_, err := pipeline.Run(t.Context(), mustPlan(t,
		pipeline.Effect("a", signals(pipeline.Permanent(errors.New("bad input")))).Tries(3, 0),
	), pipeline.MemoryJournal(), pipeline.WithObservers(pipeline.NewPlainObserver(&buf)))

	require.Error(t, err)
	assert.Contains(t, buf.String(), "bad input")
	assert.NotContains(t, buf.String(), "retrying")
}
