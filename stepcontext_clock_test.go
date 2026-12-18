package pipeline_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// clock10Start is where the tests' fake clocks start.
var clock10Start = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC) //nolint:gochecknoglobals // A constant time.

// clock10Run runs a plan of one step, "wait", in the background, under ctx
// and on clock, with timeout if it is more than zero. The step sleeps d,
// sends what Sleep returned on the first channel returned, then returns it.
// Run's error is sent on the second.
func clock10Run(
	ctx context.Context, t *testing.T, clock *pipelinetest.FakeClock, d, timeout time.Duration,
) (<-chan error, <-chan error) {
	t.Helper()

	sleptCh := make(chan error, 1)
	ranCh := make(chan error, 1)

	node := pipeline.Effect("wait", pipeline.StepFunc(func(ctx context.Context, sc *pipeline.StepContext) error {
		err := sc.Sleep(ctx, d)
		sleptCh <- err

		return err
	}))
	if timeout > 0 {
		node = node.Timeout(timeout)
	}

	plan, err := pipeline.NewPlan("p", node)
	require.NoError(t, err)

	go func() {
		_, err := pipeline.Run(ctx, plan, pipeline.MemoryJournal(), pipeline.WithClock(clock))
		ranCh <- err
	}()

	return sleptCh, ranCh
}

// clock10Waiters waits until clock has n waits that have not fallen due.
func clock10Waiters(t *testing.T, clock *pipelinetest.FakeClock, n int) {
	t.Helper()

	require.Eventually(t, func() bool { return clock.Waiters() == n }, 5*time.Second, time.Millisecond)
}

// clock10NotYet fails the test if ch receives within a short real wait.
func clock10NotYet(t *testing.T, ch <-chan error) {
	t.Helper()

	select {
	case err := <-ch:
		t.Fatalf("returned early: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
}

func TestStepContext_NowReadsTheRunsClock(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(clock10Start)

	var before, after time.Time

	r := pipelinetest.RunStep(t, pipeline.Effect("now", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		before = sc.Now()

		clock.Advance(time.Hour)

		after = sc.Now()

		return nil
	})), pipelinetest.WithRunOptions(pipeline.WithClock(clock)))

	require.NoError(t, r.Err)
	assert.Equal(t, clock10Start, before)
	assert.Equal(t, clock10Start.Add(time.Hour), after)
}

func TestStepContext_SleepWaitsOnTheRunsClock(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(clock10Start)
	began := time.Now()
	slept, ran := clock10Run(t.Context(), t, clock, 10*time.Minute, 0)

	// The sleep is the clock's one wait: a minute short of it, the step is
	// still sleeping.
	clock10Waiters(t, clock, 1)
	clock.Advance(9 * time.Minute)
	clock10NotYet(t, slept)

	clock.Advance(time.Minute)

	require.NoError(t, <-slept)
	require.NoError(t, <-ran)
	assert.Zero(t, clock.Waiters())
	assert.Less(t, time.Since(began), 5*time.Second)
}

func TestStepContext_SleepReturnsTheCauseOfACancel(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(clock10Start)
	errClock10 := errors.New("clock10: called off")
	ctx, cancel := context.WithCancelCause(t.Context())
	slept, ran := clock10Run(ctx, t, clock, time.Hour, 0)

	clock10Waiters(t, clock, 1)
	cancel(errClock10)

	require.ErrorIs(t, <-slept, errClock10)
	require.Error(t, <-ran)
	// The sleep's wait is forgotten, and the clock never moved.
	assert.Zero(t, clock.Waiters())
	assert.Equal(t, clock10Start, clock.Now())
}

func TestStepContext_SleepEndsWithAShorterTimeout(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(clock10Start)
	slept, ran := clock10Run(t.Context(), t, clock, 2*time.Hour, time.Hour)

	// The timeout's wait and the sleep's.
	clock10Waiters(t, clock, 2)
	clock.Advance(59 * time.Minute)
	clock10NotYet(t, slept)

	clock.Advance(time.Minute)

	require.ErrorIs(t, <-slept, context.DeadlineExceeded)
	require.ErrorIs(t, <-ran, context.DeadlineExceeded)
	assert.Zero(t, clock.Waiters())
}

// A sleep that ends as the timeout does could see either fall due first:
// the timeout wins, every time.
func TestStepContext_SleepAsLongAsTheTimeoutTimesOut(t *testing.T) {
	t.Parallel()

	for range 20 {
		clock := pipelinetest.NewFakeClock(clock10Start)
		slept, ran := clock10Run(t.Context(), t, clock, time.Hour, time.Hour)

		clock10Waiters(t, clock, 2)
		clock.Advance(time.Hour)

		require.ErrorIs(t, <-slept, context.DeadlineExceeded)
		require.ErrorIs(t, <-ran, context.DeadlineExceeded)
	}
}

func TestStepContext_SleepShorterThanTheTimeoutPasses(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(clock10Start)
	slept, ran := clock10Run(t.Context(), t, clock, 30*time.Minute, time.Hour)

	clock10Waiters(t, clock, 2)
	clock.Advance(30 * time.Minute)

	require.NoError(t, <-slept)
	require.NoError(t, <-ran)
	// The timeout's wait is released once the try ends.
	assert.Zero(t, clock.Waiters())
}

func TestStepContext_SleepOfNothingDoesNotWait(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(clock10Start)

	var zero, negative, cancelled error

	r := pipelinetest.RunStep(t, pipeline.Effect("now", pipeline.StepFunc(func(ctx context.Context, sc *pipeline.StepContext) error {
		zero = sc.Sleep(ctx, 0)
		negative = sc.Sleep(ctx, -time.Second)

		done, cancel := context.WithCancel(ctx)
		cancel()

		cancelled = sc.Sleep(done, 0)

		return nil
	})), pipelinetest.WithRunOptions(pipeline.WithClock(clock)))

	require.NoError(t, r.Err)
	require.NoError(t, zero)
	require.NoError(t, negative)
	require.ErrorIs(t, cancelled, context.Canceled)
	assert.Zero(t, clock.Waiters())
}

func TestStepContext_SleepOnADoneContextReturnsAtOnce(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(clock10Start)
	errClock10 := errors.New("clock10: already over")

	var slept error

	r := pipelinetest.RunStep(t, pipeline.Effect("now", pipeline.StepFunc(func(ctx context.Context, sc *pipeline.StepContext) error {
		done, cancel := context.WithCancelCause(ctx)
		cancel(errClock10)

		slept = sc.Sleep(done, time.Hour)

		return nil
	})), pipelinetest.WithRunOptions(pipeline.WithClock(clock)))

	require.NoError(t, r.Err)
	require.ErrorIs(t, slept, errClock10)
	assert.Zero(t, clock.Waiters())
}

// A zero StepContext belongs to no run, and so is on the system clock.
func TestStepContext_ZeroIsOnTheSystemClock(t *testing.T) {
	t.Parallel()

	var sc pipeline.StepContext

	before := time.Now()
	now := sc.Now()

	assert.False(t, now.Before(before))
	assert.False(t, now.After(time.Now()))

	require.NoError(t, sc.Sleep(t.Context(), 0))
	require.NoError(t, sc.Sleep(t.Context(), time.Millisecond))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.ErrorIs(t, sc.Sleep(ctx, time.Hour), context.Canceled)
}

// On the system clock, a timeout ends a sleep as it does on a test's.
func TestStepContext_SleepOnTheSystemClockEndsWithTheTimeout(t *testing.T) {
	t.Parallel()

	var slept error

	r := pipelinetest.RunStep(t, pipeline.Effect("wait", pipeline.StepFunc(func(ctx context.Context, sc *pipeline.StepContext) error {
		slept = sc.Sleep(ctx, time.Hour)

		return slept
	})).Timeout(20*time.Millisecond))

	require.ErrorIs(t, r.Err, context.DeadlineExceeded)
	require.ErrorIs(t, slept, context.DeadlineExceeded)
}

// A context the step derives from its own learns that the step's timeout
// passed only once the context package's goroutine notices, which may be
// after Sleep's wait falls due. Sleep still reports the timeout.
func TestStepContext_SleepOnADerivedContextReportsTheTimeout(t *testing.T) {
	t.Parallel()

	for range 50 {
		clock := pipelinetest.NewFakeClock(clock10Start)
		slept := make(chan error, 1)

		node := pipeline.Effect("wait", pipeline.StepFunc(func(ctx context.Context, sc *pipeline.StepContext) error {
			derived, cancel := context.WithCancel(ctx)
			defer cancel()

			err := sc.Sleep(derived, 90*time.Minute)
			slept <- err

			return err
		})).Timeout(time.Hour)

		plan, err := pipeline.NewPlan("p", node)
		require.NoError(t, err)

		ran := make(chan error, 1)

		go func() {
			_, err := pipeline.Run(t.Context(), plan, pipeline.MemoryJournal(), pipeline.WithClock(clock))
			ran <- err
		}()

		clock10Waiters(t, clock, 2)
		clock.Advance(2 * time.Hour)

		require.ErrorIs(t, <-slept, context.DeadlineExceeded, "Sleep returned after the step's timeout had passed")
		require.ErrorIs(t, <-ran, context.DeadlineExceeded)
	}
}
