package pipeline_test

import (
	"bufio"
	"context"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// awaitApproversWatched returns an approver that waits until its context is
// done, and closes stopped as its Wait returns.
func awaitApproversWatched(name string, stopped chan<- struct{}) pipeline.Approver {
	return approver{name: name, wait: func(ctx context.Context, _ pipeline.GateInfo) (string, error) {
		defer close(stopped)

		<-ctx.Done()

		return "", ctx.Err()
	}}
}

// awaitApproversDeaf returns an approver that ignores its context, and
// waits until unblock is closed.
func awaitApproversDeaf(name string, unblock <-chan struct{}) pipeline.Approver {
	return approver{name: name, wait: func(context.Context, pipeline.GateInfo) (string, error) {
		<-unblock

		return "", nil
	}}
}

// awaitApproversAsked is a writer that closes asked on its first write,
// which is a LineApprover's question.
type awaitApproversAsked struct {
	once  sync.Once
	asked chan struct{}
}

func (w *awaitApproversAsked) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.asked) })

	return len(p), nil
}

// awaitApproversReleaseOnceAsked returns an approver that approves as soon
// as asked is closed.
func awaitApproversReleaseOnceAsked(asked <-chan struct{}) pipeline.Approver {
	return approver{name: "other", wait: func(ctx context.Context, _ pipeline.GateInfo) (string, error) {
		select {
		case <-asked:
			return "bob", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}}
}

// awaitApproversLetGoOf runs a gate with a LineApprover on r, released by
// another approver once the LineApprover has asked, and checks that what is
// written to w at once after Run returns is all read from r.
func awaitApproversLetGoOf(t *testing.T, r io.Reader, w io.Writer) {
	t.Helper()

	asked := &awaitApproversAsked{asked: make(chan struct{})}
	line := cli.LineApprover(r, asked)

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Gate("go", pipeline.GateOptions{
			Approvers: []pipeline.Approver{line, awaitApproversReleaseOnceAsked(asked.asked)},
		}),
	))
	require.NoError(t, out.err)
	assert.Equal(t, "other", kinds(out.events, pipeline.EventGateReleased)[0].By)
	assert.Empty(t, messages(out.events))

	_, err := io.WriteString(w, "next\n")
	require.NoError(t, err)

	type read struct {
		line string
		err  error
	}

	// If the approver took any of the line, the rest never ends: the test
	// fails rather than hang, and its cleanup ends the read.
	done := make(chan read, 1)

	go func() {
		line, err := bufio.NewReader(r).ReadString('\n')
		done <- read{line, err}
	}()

	select {
	case got := <-done:
		require.NoError(t, got.err)
		assert.Equal(t, "next\n", got.line, "the approver took nothing once Run returned")
	case <-time.After(5 * time.Second):
		t.Fatal("the approver took some of the line written once Run returned")
	}
}

// Once a gate is released some other way, a LineApprover on a pipe has
// stopped reading it by the time Run returns, so the program's own read at
// once afterwards gets all of the next line.
func TestGate_ALineApproverHasLetGoOfAPipeWhenRunReturns(t *testing.T) {
	t.Parallel()

	r, w, err := os.Pipe()
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})

	awaitApproversLetGoOf(t, r, w)
}

// An approver still waiting when the gate is released has returned from
// Wait by the time the run goes on, however the gate was released.
func TestGate_WaitsForItsApproversToStop(t *testing.T) {
	t.Parallel()

	t.Run("another approver", func(t *testing.T) {
		t.Parallel()

		stopped := make(chan struct{})

		out := runPlan(t, t.Context(), mustPlan(t,
			pipeline.Gate("go", pipeline.GateOptions{Approvers: []pipeline.Approver{
				awaitApproversWatched("slow", stopped), approves("quick", "dan"),
			}}),
		))
		require.NoError(t, out.err)
		assert.Equal(t, "quick", kinds(out.events, pipeline.EventGateReleased)[0].By)
		assert.Empty(t, messages(out.events))
		awaitApproversClosed(t, stopped)
	})

	t.Run("the timeout on a fake clock", func(t *testing.T) {
		t.Parallel()

		clock := pipelinetest.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		stopped := make(chan struct{})
		advance := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
			if e.Kind == pipeline.EventGateWaiting {
				clock.Advance(time.Hour)
			}
		})

		out := runPlan(t, t.Context(), mustPlan(t,
			pipeline.Gate("go", pipeline.GateOptions{
				Approvers: []pipeline.Approver{awaitApproversWatched("slow", stopped)},
				Timeout:   time.Minute, OnTimeout: pipeline.TimeoutContinue,
			}),
		), pipeline.WithClock(clock), pipeline.WithObservers(advance))
		require.NoError(t, out.err)
		assert.Equal(t, "timeout", kinds(out.events, pipeline.EventGateReleased)[0].By)
		assert.Empty(t, messages(out.events))
		assert.Zero(t, clock.Waiters(), "the wait for the approvers is not on the run's clock")
		awaitApproversClosed(t, stopped)
	})

	t.Run("a cancel", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stopped := make(chan struct{})
		cancelWhileWaiting := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
			if e.Kind == pipeline.EventGateWaiting {
				cancel()
			}
		})

		out := runPlan(t, ctx, mustPlan(t,
			pipeline.Gate("go", pipeline.GateOptions{Approvers: []pipeline.Approver{awaitApproversWatched("slow", stopped)}}),
		), pipeline.WithObservers(cancelWhileWaiting))
		require.ErrorIs(t, out.err, context.Canceled)
		awaitApproversClosed(t, stopped)
	})
}

// awaitApproversClosed fails the test unless ch is already closed.
func awaitApproversClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()

	select {
	case <-ch:
	default:
		t.Fatal("the approver's Wait had not returned when Run did")
	}
}

// An approver that ignores its context can't hold the run up for more than
// a second: the run goes on without it, and warns.
func TestGate_GoesOnWithoutAnApproverThatDoesNotStop(t *testing.T) {
	t.Parallel()

	unblock := make(chan struct{})

	t.Cleanup(func() { close(unblock) })

	start := time.Now()

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Gate("go", pipeline.GateOptions{Approvers: []pipeline.Approver{
			awaitApproversDeaf("deaf", unblock), approves("quick", "dan"),
		}}),
		pipeline.Effect("after", ok()),
	))
	took := time.Since(start)

	require.NoError(t, out.err)
	assert.Equal(t, "quick", kinds(out.events, pipeline.EventGateReleased)[0].By)
	assert.Equal(t, []string{"warn: approver deaf did not stop within 1s"}, messages(out.events))
	assert.GreaterOrEqual(t, took, time.Second)
	assert.Less(t, took, 10*time.Second)
	assert.Equal(t, []string{
		"step.started p/go",
		"gate.waiting p/go",
		"message p/go approver deaf did not stop within 1s",
		"gate.released p/go",
		"step.finished p/go passed",
		"step.started p/after",
		"step.running p/after",
		"step.finished p/after passed",
	}, trace(out.events, pipeline.EventMessage))
}

// A gate whose timeout stops the run asks for the stop as soon as it times
// out, not once its approvers have stopped, so a parallel group starts
// nothing more while it waits for them.
func TestGate_ATimeoutThatStopsAsksAtOnce(t *testing.T) {
	t.Parallel()

	unblock := make(chan struct{})

	t.Cleanup(func() { close(unblock) })

	clock := pipelinetest.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	waiting := make(chan struct{})
	advance := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventGateWaiting {
			clock.Advance(time.Hour)
			close(waiting)
		}
	})

	// "a" finishes while the gate waits for its deaf approver, freeing a
	// slot that "c" must not take.
	finishesDuringTheWait := pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		<-waiting
		time.Sleep(200 * time.Millisecond)

		return nil
	})

	var started atomic.Bool

	c := pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		started.Store(true)

		return nil
	})

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g",
			pipeline.Gate("go", pipeline.GateOptions{
				Approvers: []pipeline.Approver{awaitApproversDeaf("deaf", unblock)},
				Timeout:   time.Minute, OnTimeout: pipeline.TimeoutStop,
			}),
			pipeline.Effect("a", finishesDuringTheWait),
			pipeline.Effect("c", c),
		).Parallel(2),
	), pipeline.WithClock(clock), pipeline.WithObservers(advance))

	require.ErrorIs(t, out.err, pipeline.ErrStopped)
	assert.False(t, started.Load(), "c started while the gate waited for its approver")

	var order []string

	for _, e := range out.events {
		switch {
		case e.Kind == pipeline.EventStopRequested:
			order = append(order, "stop "+e.By+" "+e.Who)
		case e.Kind == pipeline.EventMessage && e.Path == "p/g/go":
			order = append(order, "warn "+e.Message)
		case e.Kind == pipeline.EventStepFinished && e.Path == "p/g/go":
			order = append(order, "finished "+string(e.Outcome))
		}
	}

	assert.Equal(t, []string{
		"stop timeout p/g/go",
		"warn approver deaf did not stop within 1s",
		"finished stopped",
	}, order)
}
