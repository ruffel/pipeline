//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// historyPlan's journal has every best-effort kind: output, a message,
// progress, a custom event and a retry.
func historyPlan(t *testing.T) *pipeline.Plan {
	t.Helper()

	tries := 0

	return mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
		tries++

		_, _ = s.Stdout().Write([]byte("output\n"))
		s.Info("a message")
		s.Progress("copy", "copying", 1, 2)

		if err := s.Custom("deploy.endpoint-ready", map[string]string{"url": "https://x"}); err != nil {
			return err
		}

		if tries == 1 {
			return errors.New("first try fails")
		}

		return nil
	})).Tries(2, time.Millisecond))
}

// keep returns the events of written that are durable or of the given kinds.
func keep(written []pipeline.Event, include ...pipeline.EventKind) []pipeline.Event {
	var kept []pipeline.Event

	for _, e := range written {
		if e.Kind.Durable() || slices.Contains(include, e.Kind) {
			kept = append(kept, e)
		}
	}

	return kept
}

// A viewer that shows custom events or counts retries gets those from the
// history, and still none of the old output.
func TestFollow_HistoryIncludeAddsKindsToLifecycleHistory(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	written := runToFile(t, path, historyPlan(t))

	for _, kind := range []pipeline.EventKind{
		pipeline.EventOutput, pipeline.EventMessage, pipeline.EventProgress,
		pipeline.EventCustom, pipeline.EventStepRetry,
	} {
		require.NotEmpty(t, kinds(written, kind), "the journal has %s events", kind)
	}

	include := []pipeline.EventKind{pipeline.EventCustom, pipeline.EventStepRetry}

	rec := &recorder{}
	opts := fast(pipeline.FollowOptions{History: pipeline.HistoryLifecycle, HistoryInclude: include})
	require.NoError(t, followErr(pipeline.Follow(t.Context(), path, opts, rec)))

	assert.Equal(t, keep(written, include...), rec.all())
	assert.Len(t, kinds(rec.all(), pipeline.EventCustom), 2, "one custom event per try")
	assert.Len(t, kinds(rec.all(), pipeline.EventStepRetry), 1)
	assert.Empty(t, kinds(rec.all(), pipeline.EventOutput))
	assert.Empty(t, kinds(rec.all(), pipeline.EventMessage))
	assert.Empty(t, kinds(rec.all(), pipeline.EventProgress))
}

// Without HistoryInclude, lifecycle history is lifecycle events alone.
func TestFollow_LifecycleHistoryLeavesOutEveryBestEffortKind(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	written := runToFile(t, path, historyPlan(t))

	rec := &recorder{}
	opts := fast(pipeline.FollowOptions{History: pipeline.HistoryLifecycle})
	require.NoError(t, followErr(pipeline.Follow(t.Context(), path, opts, rec)))

	assert.Equal(t, keep(written), rec.all())
	assert.Empty(t, kinds(rec.all(), pipeline.EventCustom))
	assert.Empty(t, kinds(rec.all(), pipeline.EventStepRetry))
}

// Old output is replayed when it is asked for, decoded like any other event.
func TestFollow_HistoryIncludeCanAskForOutput(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	written := runToFile(t, path, historyPlan(t))

	include := []pipeline.EventKind{pipeline.EventOutput}

	rec := &recorder{}
	opts := fast(pipeline.FollowOptions{History: pipeline.HistoryLifecycle, HistoryInclude: include})
	require.NoError(t, followErr(pipeline.Follow(t.Context(), path, opts, rec)))

	assert.Equal(t, keep(written, include...), rec.all())
	require.Len(t, kinds(rec.all(), pipeline.EventOutput), 2)
	assert.Equal(t, "output", kinds(rec.all(), pipeline.EventOutput)[0].Line)
}

// HistoryAll replays every kind already, so HistoryInclude changes nothing.
func TestFollow_HistoryIncludeIsIgnoredWithHistoryAll(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	written := runToFile(t, path, historyPlan(t))

	rec := &recorder{}
	opts := fast(pipeline.FollowOptions{History: pipeline.HistoryAll, HistoryInclude: []pipeline.EventKind{pipeline.EventCustom}})
	require.NoError(t, followErr(pipeline.Follow(t.Context(), path, opts, rec)))

	assert.Equal(t, written, rec.all())
}
