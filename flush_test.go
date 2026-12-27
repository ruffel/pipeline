package pipeline_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slow is a recorder that takes a while over each event, so an AsyncObserver
// in front of it is still behind when the run ends.
type slow struct{ recorder }

func (s *slow) OnEvent(ctx context.Context, e pipeline.Event) {
	time.Sleep(time.Millisecond)
	s.recorder.OnEvent(ctx, e)
}

// chattyPlan writes enough messages that a slow observer falls behind.
func chattyPlan(t *testing.T) *pipeline.Plan {
	t.Helper()

	return mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
		for range 20 {
			s.Info("working")
		}

		return nil
	})))
}

func lastKind(t *testing.T, events []pipeline.Event) pipeline.EventKind {
	t.Helper()
	require.NotEmpty(t, events)

	return events[len(events)-1].Kind
}

func TestRun_WaitsForAnInlineAsyncObserver(t *testing.T) {
	t.Parallel()

	view := &slow{}
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), chattyPlan(t), j, pipeline.WithObservers(pipeline.NewAsyncObserver(view, 0)))
	require.NoError(t, err)

	written, err := j.Events()
	require.NoError(t, err)
	assert.Equal(t, written, view.all(), "everything is delivered before Run returns")
	assert.Equal(t, pipeline.EventRunFinished, lastKind(t, view.all()))
}

func TestRun_AnAsyncObserverServesSeveralRuns(t *testing.T) {
	t.Parallel()

	view := &slow{}
	a := pipeline.NewAsyncObserver(view, 0)

	for range 2 {
		_, err := pipeline.Run(t.Context(), chattyPlan(t), pipeline.MemoryJournal(), pipeline.WithObservers(a))
		require.NoError(t, err)
		assert.Equal(t, pipeline.EventRunFinished, lastKind(t, view.all()))
	}

	closeOK(t, a)

	finished := 0

	for _, e := range view.all() {
		if e.Kind == pipeline.EventRunFinished {
			finished++
		}
	}

	assert.Equal(t, 2, finished, "the flush after the first run leaves the observer working")
}

func TestRun_WaitsForObserversEvenWhenCancelled(t *testing.T) {
	t.Parallel()

	view := &slow{}
	ctx, cancel := context.WithCancel(t.Context())

	plan := mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(func(ctx context.Context, s *pipeline.StepContext) error {
		for range 20 {
			s.Info("working")
		}

		cancel()
		<-ctx.Done()

		return ctx.Err()
	})))

	res, err := pipeline.Run(ctx, plan, pipeline.MemoryJournal(), pipeline.WithObservers(pipeline.NewAsyncObserver(view, 0)))
	require.ErrorIs(t, err, pipeline.ErrStopped)
	assert.Equal(t, pipeline.OutcomeCancelled, res.Outcome)
	assert.Equal(t, pipeline.EventRunFinished, lastKind(t, view.all()), "a cancelled run's summary is delivered too")
}

func TestRun_AStuckObserverHoldsRunOnlyForTheFlushTimeout(t *testing.T) {
	t.Parallel()

	g := newGate()

	t.Cleanup(func() { close(g.release) })

	start := time.Now()
	res, err := pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok())), pipeline.MemoryJournal(),
		pipeline.WithObservers(pipeline.NewAsyncObserver(g, 0)), pipeline.WithFlushTimeout(50*time.Millisecond))

	require.NoError(t, err)
	assert.Equal(t, pipeline.OutcomePassed, res.Outcome, "a stuck observer doesn't change the result")
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond, "Run waited for the observer")
	assert.Less(t, time.Since(start), 5*time.Second, "but not past the timeout")
}

// flusher counts its flushes, and checks each comes after the run's last
// event.
type flusher struct {
	recorder

	flushes atomic.Int32
	early   atomic.Bool
	panics  bool
}

func (f *flusher) Flush(context.Context) error {
	f.flushes.Add(1)

	if events := f.all(); len(events) == 0 || events[len(events)-1].Kind != pipeline.EventRunFinished {
		f.early.Store(true)
	}

	if f.panics {
		panic("flush bug")
	}

	return context.DeadlineExceeded
}

func TestRun_FlushesEveryFlusherAfterTheLastEvent(t *testing.T) {
	t.Parallel()

	first, second := &flusher{panics: true}, &flusher{}
	plan := mustPlan(t, pipeline.Effect("a", ok()).NoUndo("nothing to undo"))

	j := pipeline.MemoryJournal()

	res, err := pipeline.Run(t.Context(), plan, j, pipeline.WithObservers(first, second))
	require.NoError(t, err, "a Flush's error or panic is not the run's")
	assert.Equal(t, pipeline.OutcomePassed, res.Outcome)

	res, err = pipeline.Rollback(t.Context(), plan, j, pipeline.WithObservers(first, second))
	require.NoError(t, err)
	assert.NotNil(t, res)

	for _, f := range []*flusher{first, second} {
		assert.Equal(t, int32(2), f.flushes.Load(), "once for the run, once for the rollback")
		assert.False(t, f.early.Load())
	}
}

func TestRun_ANegativeFlushTimeoutDoesNotWait(t *testing.T) {
	t.Parallel()

	f := &flusher{}

	_, err := pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok())), pipeline.MemoryJournal(),
		pipeline.WithObservers(f), pipeline.WithFlushTimeout(-1))
	require.NoError(t, err)
	assert.Zero(t, f.flushes.Load())
}

func TestAsyncObserver_FlushWaitsAndKeepsTakingEvents(t *testing.T) {
	t.Parallel()

	view := &slow{}
	a := pipeline.NewAsyncObserver(view, 0)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	require.NoError(t, a.Flush(ctx), "nothing to wait for")

	for range 10 {
		a.OnEvent(t.Context(), event(pipeline.EventMessage, "p", "x"))
	}

	require.NoError(t, a.Flush(ctx))
	assert.Len(t, view.all(), 10)

	a.OnEvent(t.Context(), event(pipeline.EventRunFinished, "p", ""))
	closeOK(t, a)
	assert.Len(t, view.all(), 11, "events after a Flush are delivered")
}

func TestAsyncObserver_FlushGivesUpOnAStuckObserver(t *testing.T) {
	t.Parallel()

	g := newGate()
	a := pipeline.NewAsyncObserver(g, 0)

	a.OnEvent(t.Context(), event(pipeline.EventRunStarted, "p", ""))
	<-g.busy

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	require.ErrorIs(t, a.Flush(ctx), context.DeadlineExceeded)

	a.OnEvent(t.Context(), event(pipeline.EventRunFinished, "p", ""))
	close(g.release)

	closeOK(t, a)
	assert.Len(t, g.all(), 2, "unlike Close, Flush leaves the observer taking events")
}

func TestAsyncObserver_FlushFlushesTheObserverItWraps(t *testing.T) {
	t.Parallel()

	view := &slow{}
	a := pipeline.NewAsyncObserver(pipeline.NewAsyncObserver(view, 0), 0)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	for range 20 {
		a.OnEvent(t.Context(), event(pipeline.EventRunStarted, "p", ""))
	}

	require.NoError(t, a.Flush(ctx))
	assert.Len(t, view.all(), 20, "the inner observer has caught up too")
}

func TestRun_WaitsForNestedAsyncObservers(t *testing.T) {
	t.Parallel()

	view := &slow{}
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), chattyPlan(t), j,
		pipeline.WithObservers(pipeline.NewAsyncObserver(pipeline.NewAsyncObserver(view, 0), 0)))
	require.NoError(t, err)

	written, err := j.Events()
	require.NoError(t, err)
	assert.Len(t, view.all(), len(written), "everything is delivered before Run returns")
	assert.Equal(t, pipeline.EventRunFinished, lastKind(t, view.all()))
}
