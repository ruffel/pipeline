//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"context"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stop11Inspected returns the stop the journal at path records for its
// latest attempt.
func stop11Inspected(t *testing.T, path string) *pipeline.StopRequest {
	t.Helper()

	state, err := pipeline.Inspect(path)
	require.NoError(t, err)
	require.NotEmpty(t, state.Attempts)

	return state.Attempts[len(state.Attempts)-1].Stop
}

func TestResultStop_RequestStop(t *testing.T) {
	t.Parallel()

	t.Run("graceful", func(t *testing.T) {
		t.Parallel()

		running, release := make(chan struct{}), make(chan struct{})
		lr := startRun(t, mustPlan(t,
			pipeline.Effect("a", blocking(running, release)),
			pipeline.Effect("b", ok()),
		), fastControl)

		<-running
		require.NoError(t, pipeline.RequestStop(t.Context(), lr.path, pipeline.StopGraceful, "alice"))
		close(release)

		out := lr.wait(t)
		assert.Equal(t, pipeline.ErrStopped, out.err)
		assert.Equal(t, &pipeline.StopRequest{
			Mode: pipeline.StopGraceful, By: "control", Who: "alice", UID: uid(),
		}, out.res.Stop)
		assert.Equal(t, stop11Inspected(t, lr.path), out.res.Stop)
		assert.True(t, pipeline.StoppedCleanly(out.res, out.err))
		assert.False(t, pipeline.StoppedAfter(out.res, out.err))
	})

	t.Run("cancel", func(t *testing.T) {
		t.Parallel()

		lr := startRun(t, mustPlan(t,
			pipeline.Effect("a", waitForCancel()),
			pipeline.Effect("b", ok()),
		), fastControl)

		waitFor(t, lr.rec, pipeline.EventStepRunning)
		require.NoError(t, pipeline.RequestStop(t.Context(), lr.path, pipeline.StopCancel, "bob"))

		out := lr.wait(t)
		require.ErrorIs(t, out.err, context.Canceled)
		assert.Equal(t, pipeline.OutcomeCancelled, out.res.Outcome)
		assert.Equal(t, &pipeline.StopRequest{
			Mode: pipeline.StopCancel, By: "control", Who: "bob", UID: uid(),
		}, out.res.Stop)
		assert.Equal(t, stop11Inspected(t, lr.path), out.res.Stop)
		assert.False(t, pipeline.StoppedAfter(out.res, out.err))
	})
}

// Another process's stop, made before the run reaches the element it was
// asked to stop after, is a clean stop but not the one asked for: a tool
// must not report that the run stopped where it was asked to.
func TestResultStop_RequestStopBeforeTheStopAfterElement(t *testing.T) {
	t.Parallel()

	running, release := make(chan struct{}), make(chan struct{})
	lr := startRun(t, mustPlan(t,
		pipeline.Effect("a", blocking(running, release)),
		pipeline.Effect("b", ok()),
		pipeline.Effect("c", ok()),
	), fastControl, pipeline.WithStopAfter("b"))

	<-running
	require.NoError(t, pipeline.RequestStop(t.Context(), lr.path, pipeline.StopGraceful, "alice"))
	close(release)

	out := lr.wait(t)
	assert.Equal(t, pipeline.ErrStopped, out.err)
	assert.True(t, pipeline.StoppedCleanly(out.res, out.err))
	assert.Equal(t, "control", out.res.Stop.By)
	assert.False(t, pipeline.StoppedAfter(out.res, out.err), "b was never reached")

	state, err := pipeline.Inspect(lr.path)
	require.NoError(t, err)
	assert.Equal(t, pipeline.StatusNotReached, state.Element("p/b").Status)
}
