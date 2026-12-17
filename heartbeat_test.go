package pipeline_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// beats collects a run's progress reports as they are made.
type beats struct {
	mu     sync.Mutex
	events []pipeline.Event
	ch     chan pipeline.Event
}

func newBeats() *beats {
	return &beats{ch: make(chan pipeline.Event, 100)}
}

func (b *beats) OnEvent(_ context.Context, e pipeline.Event) {
	if e.Kind != pipeline.EventProgress {
		return
	}

	b.mu.Lock()
	b.events = append(b.events, e)
	b.mu.Unlock()

	b.ch <- e
}

func (b *beats) all() []pipeline.Event {
	b.mu.Lock()
	defer b.mu.Unlock()

	return append([]pipeline.Event(nil), b.events...)
}

// heartbeatRun runs a plan of one step, "apply", in the background, on clock.
// The step calls Heartbeat with fn, then after, and returns what Heartbeat
// returned. Run's error is sent on the channel returned.
func heartbeatRun(
	t *testing.T, clock *pipelinetest.FakeClock, b *beats, interval time.Duration, fn func() error, after func(),
) <-chan error {
	t.Helper()

	step := func(_ context.Context, sc *pipeline.StepContext) error {
		err := sc.Heartbeat("apply", interval, fn)

		after()

		return err
	}

	plan := mustPlan(t, pipeline.Effect("apply", pipeline.StepFunc(step)))
	done := make(chan error, 1)

	go func() {
		_, err := pipeline.Run(t.Context(), plan, pipeline.MemoryJournal(),
			pipeline.WithClock(clock), pipeline.WithObservers(b))
		done <- err
	}()

	return done
}

// tick waits for the heartbeat to wait on clock, then moves the clock on by
// d and returns the report that makes.
func tick(t *testing.T, clock *pipelinetest.FakeClock, b *beats, d time.Duration) pipeline.Event {
	t.Helper()

	require.Eventually(t, func() bool { return clock.Waiters() == 1 }, 5*time.Second, time.Millisecond)
	clock.Advance(d)

	select {
	case e := <-b.ch:
		return e
	case <-time.After(5 * time.Second):
		require.FailNow(t, "no progress report")

		return pipeline.Event{}
	}
}

// Each interval that passes while fn runs is one report, saying how long fn
// has run so far.
func TestHeartbeat_ReportsEachInterval(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(time.Unix(0, 0))
	b := newBeats()
	release := make(chan struct{})

	done := heartbeatRun(t, clock, b, time.Minute, func() error {
		<-release

		return nil
	}, func() {})

	for i, want := range []string{"still running (1m0s)", "still running (2m0s)", "still running (3m0s)"} {
		e := tick(t, clock, b, time.Minute)
		assert.Equal(t, "apply", e.Key, "report %d", i)
		assert.Equal(t, want, e.Message, "report %d", i)
		assert.Zero(t, e.Current, "report %d", i)
		assert.Zero(t, e.Total, "a heartbeat has no total")
		assert.Equal(t, time.Unix(0, 0).UTC(), e.Started, "the task started when Heartbeat was called")
	}

	close(release)
	require.NoError(t, <-done)
	assert.Len(t, b.all(), 3)
}

// The elapsed time is rounded to the second.
func TestHeartbeat_RoundsElapsedToTheSecond(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(time.Unix(0, 0))
	b := newBeats()
	release := make(chan struct{})

	done := heartbeatRun(t, clock, b, 1500*time.Millisecond, func() error {
		<-release

		return nil
	}, func() {})

	assert.Equal(t, "still running (2s)", tick(t, clock, b, 1600*time.Millisecond).Message)

	close(release)
	require.NoError(t, <-done)
}

// Heartbeat returns fn's error itself, not a wrapping of it.
func TestHeartbeat_ReturnsFnsError(t *testing.T) {
	t.Parallel()

	failed := errors.New("apply failed")

	var got error

	run := pipelinetest.RunStep(t, pipeline.Effect("apply", pipeline.StepFunc(
		func(_ context.Context, sc *pipeline.StepContext) error {
			got = sc.Heartbeat("apply", time.Minute, func() error { return failed })

			return got
		})),
		pipelinetest.WithRunOptions(pipeline.WithClock(pipelinetest.NewFakeClock(time.Unix(0, 0)))))

	assert.Same(t, failed, got)
	require.ErrorIs(t, run.Err, failed)
}

// A call that returns within the first interval reports nothing, and leaves
// nothing waiting on the clock.
func TestHeartbeat_QuickCallReportsNothing(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(time.Unix(0, 0))
	calls := 0

	run := pipelinetest.RunStep(t, pipeline.Effect("apply", pipeline.StepFunc(
		func(_ context.Context, sc *pipeline.StepContext) error {
			return sc.Heartbeat("apply", time.Minute, func() error {
				calls++

				return nil
			})
		})),
		pipelinetest.WithRunOptions(pipeline.WithClock(clock)))

	require.NoError(t, run.Err)
	assert.Equal(t, 1, calls)

	for _, e := range run.Events() {
		assert.NotEqual(t, pipeline.EventProgress, e.Kind)
	}

	assert.Zero(t, clock.Waiters())
}

// Once Heartbeat has returned it reports nothing more, however far the clock
// moves, and has given up its wait on the clock.
func TestHeartbeat_ReportsNothingAfterItReturns(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(time.Unix(0, 0))
	b := newBeats()
	release := make(chan struct{})
	returned := make(chan struct{})
	moved := make(chan struct{})

	done := heartbeatRun(t, clock, b, time.Minute, func() error {
		<-release

		return nil
	}, func() {
		close(returned)
		<-moved
	})

	assert.Equal(t, "still running (1m0s)", tick(t, clock, b, time.Minute).Message)
	close(release)
	<-returned

	assert.Zero(t, clock.Waiters(), "the heartbeat's wait is given up")
	clock.Advance(time.Hour)
	close(moved)

	require.NoError(t, <-done)
	assert.Len(t, b.all(), 1)
}

// A report that fell due before fn returned is made, even if fn returns at
// once: it is not lost to a race with fn's return.
func TestHeartbeat_ReportsWhatFellDueBeforeFnReturned(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(time.Unix(0, 0))
	b := newBeats()

	done := heartbeatRun(t, clock, b, time.Minute, func() error {
		assert.Eventually(t, func() bool { return clock.Waiters() == 1 }, 5*time.Second, time.Millisecond)
		clock.Advance(time.Minute)

		return nil
	}, func() {})

	require.NoError(t, <-done)

	got := b.all()
	require.Len(t, got, 1)
	assert.Equal(t, "still running (1m0s)", got[0].Message)
}

// An interval of zero or less is a minute.
func TestHeartbeat_DefaultsToAMinute(t *testing.T) {
	t.Parallel()

	for _, interval := range []time.Duration{0, -time.Second} {
		clock := pipelinetest.NewFakeClock(time.Unix(0, 0))
		b := newBeats()
		release := make(chan struct{})

		done := heartbeatRun(t, clock, b, interval, func() error {
			<-release

			return nil
		}, func() {})

		require.Eventually(t, func() bool { return clock.Waiters() == 1 }, 5*time.Second, time.Millisecond)
		clock.Advance(59 * time.Second)
		assert.Equal(t, 1, clock.Waiters(), "nothing falls due before a minute")

		assert.Equal(t, "still running (1m0s)", tick(t, clock, b, time.Second).Message)

		close(release)
		require.NoError(t, <-done)
		assert.Len(t, b.all(), 1, "interval %v", interval)
	}
}

// A panic in fn is not Heartbeat's to recover: it stops reporting and lets
// the panic go on up to the step, which fails with a PanicError.
func TestHeartbeat_LetsAPanicThrough(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(time.Unix(0, 0))

	run := pipelinetest.RunStep(t, pipeline.Effect("apply", pipeline.StepFunc(
		func(_ context.Context, sc *pipeline.StepContext) error {
			return sc.Heartbeat("apply", time.Minute, func() error { panic("boom") })
		})),
		pipelinetest.WithRunOptions(pipeline.WithClock(clock)))

	var perr *pipeline.PanicError
	require.ErrorAs(t, run.Err, &perr)
	assert.Equal(t, "boom", perr.Value)
	assert.Zero(t, clock.Waiters(), "the heartbeat stopped")
}

// A zero StepContext, like one whose step has returned, calls fn and
// reports nothing.
func TestHeartbeat_ZeroStepContextOnlyCallsFn(t *testing.T) {
	t.Parallel()

	failed := errors.New("apply failed")

	var sc pipeline.StepContext

	assert.Same(t, failed, sc.Heartbeat("apply", time.Minute, func() error { return failed }))
}

// Time fn spends before the reporting goroutine is scheduled still counts:
// the start and the first wait are taken before fn is called, so fn can move
// the clock on at once.
func TestHeartbeat_CountsFromTheCall(t *testing.T) {
	t.Parallel()

	start := time.Unix(0, 0)
	clock := pipelinetest.NewFakeClock(start)
	b := newBeats()

	done := heartbeatRun(t, clock, b, time.Minute, func() error {
		clock.Advance(time.Minute)

		return nil
	}, func() {})

	require.NoError(t, <-done)

	got := b.all()
	require.Len(t, got, 1)
	assert.Equal(t, "still running (1m0s)", got[0].Message)
	assert.True(t, got[0].Started.Equal(start), "started %s, want %s", got[0].Started, start)
}
