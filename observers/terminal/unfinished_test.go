//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package terminal_test

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/terminal"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unfinished10Opts are the options every run here is given: a clock that
// doesn't move, so no line has a duration.
func unfinished10Opts() []pipeline.Option {
	return []pipeline.Option{
		pipeline.WithClock(pipelinetest.NewFakeClock(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))),
	}
}

// unfinished10Journal opens a journal file of the test's own.
func unfinished10Journal(t *testing.T) (string, *pipeline.Journal) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "run.journal")

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	t.Cleanup(func() { _ = j.Close() })

	return path, j
}

// unfinished10Crash is a step that closes the journal as it runs, as a
// runner that crashes does: its outcome, and the attempt's, are never
// written, and no process holds the journal any more.
func unfinished10Crash(j *pipeline.Journal) func(context.Context, *pipeline.StepContext) error {
	return func(context.Context, *pipeline.StepContext) error { return j.Close() }
}

// unfinished10Follow follows the journal at path with a terminal view, in
// a goroutine of its own as a viewer would, and returns the view, what it
// wrote, and Follow's error once it has returned.
func unfinished10Follow(t *testing.T, path string) (*terminal.Observer, *bytes.Buffer, error) {
	t.Helper()

	var buf bytes.Buffer

	view := terminal.New(&buf)
	done := make(chan error, 1)

	go func() {
		_, err := pipeline.Follow(t.Context(), path, pipeline.FollowOptions{Poll: 2 * time.Millisecond}, view)
		done <- err
	}()

	return view, &buf, <-done
}

// unfinished10Render renders events on a terminal view of its own.
func unfinished10Render(t *testing.T, events ...pipeline.Event) string {
	t.Helper()

	var buf bytes.Buffer

	view := terminal.New(&buf)
	for _, e := range events {
		view.OnEvent(t.Context(), e)
	}

	return buf.String()
}

// unfinished10Lines drops the boxes' right edges and padding, so
// expectations stay readable.
func unfinished10Lines(s string) string {
	out := strings.Split(s, "\n")
	for i, l := range out {
		out[i] = strings.TrimRight(strings.TrimSuffix(l, "│"), " ")
	}

	return strings.Join(out, "\n")
}

// A viewer that follows a run whose runner crashed is told the runner is
// gone, and Interrupted closes the attempt exactly as the next attempt's
// start would have, in the goroutine that called Follow.
func TestObserver_UnfinishedFollowRunnerGone(t *testing.T) {
	t.Parallel()

	path, j := unfinished10Journal(t)

	ok := func(context.Context, *pipeline.StepContext) error { return nil }

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Effect("backup", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
			return sc.RecordWarning("the snapshot is 40% larger")
		})),

		pipeline.Group("nodes", pipeline.Effect("node1", pipeline.StepFunc(unfinished10Crash(j)))),
		pipeline.Effect("finalise", pipeline.StepFunc(ok)),
	)
	require.NoError(t, err)

	_, err = pipeline.Run(t.Context(), plan, j, unfinished10Opts()...)
	require.Error(t, err)

	view, buf, err := unfinished10Follow(t, path)
	require.ErrorIs(t, err, pipeline.ErrRunnerGone)

	before := buf.String()
	assert.NotContains(t, before, "interrupted", "nothing is closed until asked")

	view.Interrupted()

	out := buf.String()
	assert.Equal(t, `╭────────────────────────────────────────────────────────────────────────╮
│                           Pipeline: upgrade
│                       backup ➔ nodes ➔ finalise
╰────────────────────────────────────────────────────────────────────────╯
· backup
│ [WARN] the snapshot is 40% larger
✓ backup
▶ nodes
│ ↯ node1 interrupted
╭────────────────────────────────────────────────────────────────────────╮
│ Pipeline interrupted
│
│ Interrupted during:
│   ↯ nodes/node1
│
│ 1 warning:
│   ! backup — the snapshot is 40% larger
╰────────────────────────────────────────────────────────────────────────╯
`, unfinished10Lines(out))

	// What a replay draws when the next attempt starts, up to that
	// attempt's opening box.
	state, err := pipeline.Inspect(path)
	require.NoError(t, err)
	require.Equal(t, []string{"upgrade/nodes/node1"}, state.Attempts[0].InFlight)

	events := unfinished10Events(t, path)
	next := events[0]
	next.Attempt = 2

	replayed := unfinished10Render(t, append(events, next)...)
	assert.True(t, strings.HasPrefix(replayed, out), "Interrupted draws what the next attempt's start does:\n%s", replayed)
}

// unfinished10Events reads every event in the journal at path, as a
// viewer that replays it does.
func unfinished10Events(t *testing.T, path string) []pipeline.Event {
	t.Helper()

	var events []pipeline.Event

	_, err := pipeline.Follow(t.Context(), path, pipeline.FollowOptions{Poll: 2 * time.Millisecond},
		pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) { events = append(events, e) }))
	require.ErrorIs(t, err, pipeline.ErrRunnerGone)

	return events
}

// Interrupted closes an attempt once: called again, or followed by the next
// attempt's start, it draws nothing more about it.
func TestObserver_UnfinishedInterruptedIsIdempotent(t *testing.T) {
	t.Parallel()

	path, j := unfinished10Journal(t)

	plan, err := pipeline.NewPlan("upgrade", pipeline.Effect("apply", pipeline.StepFunc(unfinished10Crash(j))))
	require.NoError(t, err)

	_, err = pipeline.Run(t.Context(), plan, j, unfinished10Opts()...)
	require.Error(t, err)

	view, buf, err := unfinished10Follow(t, path)
	require.ErrorIs(t, err, pipeline.ErrRunnerGone)

	view.Interrupted()

	once := buf.String()
	require.Equal(t, 1, strings.Count(once, "Pipeline interrupted"))
	assert.Contains(t, unfinished10Lines(once), "↯ apply interrupted\n")

	view.Interrupted()
	assert.Equal(t, once, buf.String(), "a second call draws nothing")

	spec := plan.Spec()
	view.OnEvent(t.Context(), pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: &spec, Attempt: 2})

	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "Pipeline interrupted"), "the next attempt doesn't close it again")
	assert.Contains(t, out, "attempt 2")
}

// After a run that finished, or before any has started, there is nothing to
// close.
func TestObserver_UnfinishedNothingToClose(t *testing.T) {
	t.Parallel()

	t.Run("finished", func(t *testing.T) {
		t.Parallel()

		path, j := unfinished10Journal(t)

		plan, err := pipeline.NewPlan("upgrade",
			pipeline.Effect("apply", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return nil })))
		require.NoError(t, err)

		_, err = pipeline.Run(t.Context(), plan, j, unfinished10Opts()...)
		require.NoError(t, err)
		require.NoError(t, j.Close())

		view, buf, err := unfinished10Follow(t, path)
		require.NoError(t, err)

		before := buf.String()
		require.Contains(t, before, "Pipeline passed")

		view.Interrupted()
		assert.Equal(t, before, buf.String())
	})

	t.Run("not started", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer

		view := terminal.New(&buf)
		view.Interrupted()
		assert.Empty(t, buf.String())

		// An empty journal: Follow delivers nothing, and returns nil.
		path, j := unfinished10Journal(t)
		require.NoError(t, j.Close())

		view, out, err := unfinished10Follow(t, path)
		require.NoError(t, err)

		view.Interrupted()
		assert.Empty(t, out.String())
	})
}

// A rollback that never finished is closed as one: the steps whose Undo it
// was in the middle of are marked, and listed as undos.
func TestObserver_UnfinishedRollback(t *testing.T) {
	t.Parallel()

	path, j := unfinished10Journal(t)

	ok := func(context.Context, *pipeline.StepContext) error { return nil }

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Effect("backup", pipeline.StepFuncs{Run: ok, Undo: ok}.Step()),
		pipeline.Effect("apply", pipeline.StepFuncs{Run: ok, Undo: unfinished10Crash(j)}.Step()),
	)
	require.NoError(t, err)

	_, err = pipeline.Run(t.Context(), plan, j, unfinished10Opts()...)
	require.NoError(t, err)

	_, err = pipeline.Rollback(t.Context(), plan, j, unfinished10Opts()...)
	require.Error(t, err)

	view, buf, err := unfinished10Follow(t, path)
	require.ErrorIs(t, err, pipeline.ErrRunnerGone)

	view.Interrupted()

	out := unfinished10Lines(buf.String())
	assert.True(t, strings.HasSuffix(out, `│                          rollback · attempt 2
│                             backup ➔ apply
╰────────────────────────────────────────────────────────────────────────╯
↯ apply interrupted
╭────────────────────────────────────────────────────────────────────────╮
│ Rollback interrupted
│
│ Interrupted during:
│   ↯ undo of apply
╰────────────────────────────────────────────────────────────────────────╯
`), out)
	assert.Contains(t, out, "│ Pipeline passed\n", "the run before it finished, and is not closed again")
	assert.Equal(t, 1, strings.Count(out, "↯ apply interrupted\n"), "the rollback's step is marked once")
	assert.NotContains(t, out, "↯ backup", "only the step whose Undo was in flight is marked")
}

// Interrupted takes the observer's lock, as OnEvent does, so a viewer can
// call it from any goroutine. Run with -race.
func TestObserver_UnfinishedInterruptedIsSafeAlongsideOnEvent(t *testing.T) {
	t.Parallel()

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Effect("apply", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return nil })))
	require.NoError(t, err)

	spec := plan.Spec()

	var buf bytes.Buffer

	view := terminal.New(&buf)

	var wg sync.WaitGroup

	wg.Go(func() {
		for i := range 50 {
			view.OnEvent(t.Context(), pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: &spec, Attempt: i + 1})
			view.OnEvent(t.Context(), pipeline.Event{Kind: pipeline.EventStepStarted, Path: "upgrade/apply"})
		}
	})

	for range 50 {
		view.Interrupted()
	}

	wg.Wait()

	view.Interrupted()

	// Each of the 50 attempts is closed once, by the next start or by
	// Interrupted.
	assert.Equal(t, 50, strings.Count(buf.String(), "Pipeline interrupted"))
}
