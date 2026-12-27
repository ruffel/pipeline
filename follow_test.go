//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fast polls often, so the tests don't wait on the default interval.
func fast(opts pipeline.FollowOptions) pipeline.FollowOptions {
	opts.Poll = 2 * time.Millisecond

	return opts
}

// chatty writes one output line and one message, then passes.
func chatty(line string) pipeline.Step {
	return pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
		_, _ = s.Stdout().Write([]byte(line + "\n"))
		s.Info("info " + line)

		return nil
	})
}

func TestFollow_AFinishedRunIsReplayedAndFollowReturns(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	written := runToFile(t, path, mustPlan(t,
		pipeline.Group("g", pipeline.Effect("a", chatty("hello"))),
		pipeline.Effect("b", fail("boom")),
	))

	rec := &recorder{}
	require.NoError(t, followErr(pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}), rec)))
	assert.Equal(t, written, rec.all(), "a viewer gets exactly what the runner's observers got")

	// A viewer that replays from the start ends where the journal does.
	followed, err := pipeline.Replay(rec.all())
	require.NoError(t, err)

	inspected, err := pipeline.Inspect(path)
	require.NoError(t, err)
	assert.Equal(t, inspected.Element("p/b"), followed.Element("p/b"))
	assert.Equal(t, inspected.LastSeq, followed.LastSeq)
}

func TestFollow_AfterSkipsWhatTheViewerAlreadyHas(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	written := runToFile(t, path, mustPlan(t, pipeline.Effect("a", chatty("hello"))))

	rec := &recorder{}
	require.NoError(t, followErr(pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{After: written[2].Seq}), rec)))
	assert.Equal(t, written[3:], rec.all())
}

func TestFollow_AJournalThatDoesNotExist(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	rec := &recorder{}

	st, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}), rec)
	require.ErrorIs(t, err, pipeline.ErrNoJournal)
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.NotNil(t, st, "the state is returned with every error")
	assert.Empty(t, st.Attempts)
	assert.Empty(t, rec.all())

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)
	require.NoError(t, j.Close())

	require.NoError(t, followErr(pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}), rec)),
		"an empty journal: nothing has run, and nothing is running")
	assert.Empty(t, rec.all())
}

// A viewer started before the run sees it live, and stops when told to.
func TestFollow_KeepFollowingSeesARunThatStartsLater(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	rec := &recorder{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() {
		done <- followErr(pipeline.Follow(ctx, path, fast(pipeline.FollowOptions{KeepFollowing: true}), rec))
	}()

	written := runToFile(t, path, mustPlan(t, pipeline.Effect("a", chatty("hello"))))

	require.Eventually(t, func() bool { return len(rec.all()) == len(written) }, 10*time.Second, time.Millisecond)

	select {
	case err := <-done:
		t.Fatalf("Follow returned %v while told to keep following", err)
	case <-time.After(20 * time.Millisecond):
	}

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	assert.Equal(t, written, rec.all())
}

// A viewer attaching late can skip old output, and still gets everything
// written from then on.
func TestFollow_LifecycleHistoryThenEverythingLive(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	failing := true

	plan := func() *pipeline.Plan {
		return mustPlan(t,
			pipeline.Effect("old", chatty("old output")),
			pipeline.Effect("flaky", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
				if failing {
					return errors.New("first attempt fails")
				}

				_, _ = s.Stdout().Write([]byte("new output\n"))

				return nil
			})),
		)
	}

	// The runner stays open between its two attempts, so the viewer attaches
	// to a live journal that already has history.
	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	_, err = pipeline.Run(t.Context(), plan(), j)
	require.Error(t, err)

	rec := &recorder{}
	done := make(chan error, 1)

	go func() {
		done <- followErr(pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{History: pipeline.HistoryLifecycle}), rec))
	}()

	// Wait until the viewer has caught up with the first attempt.
	require.Eventually(t, func() bool {
		return len(kinds(rec.all(), pipeline.EventRunFinished)) == 1
	}, 10*time.Second, time.Millisecond)

	failing = false

	_, err = pipeline.Run(t.Context(), plan(), j)
	require.NoError(t, err)
	require.NoError(t, j.Close())
	require.NoError(t, <-done, "the run finished and the runner closed the journal")

	output := kinds(rec.all(), pipeline.EventOutput)
	lines := make([]string, 0, len(output))

	for _, e := range output {
		lines = append(lines, e.Line)
	}

	assert.Equal(t, []string{"new output"}, lines, "old output is skipped, live output is not")
	assert.Empty(t, kinds(rec.all(), pipeline.EventMessage))
	assert.Len(t, kinds(rec.all(), pipeline.EventRunStarted), 2, "lifecycle history is all there")

	state, err := pipeline.Replay(rec.all())
	require.NoError(t, err)
	assert.Equal(t, pipeline.SituationFinished, state.Next().Situation)
	assert.Equal(t, pipeline.StatusSkipped, state.Element("p/old").Status)
}

// A run that stopped without finishing, with nobody holding the journal: the
// viewer is told, instead of waiting forever.
func TestFollow_ReportsARunnerThatIsGone(t *testing.T) {
	t.Parallel()

	path := journalPath(t)

	// The journal stops taking writes after the step starts: the run ends
	// with no run.finished, as a crash would leave it.
	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	hooked(j, func(e pipeline.Event) error {
		if e.Kind == pipeline.EventStepFinished {
			return errors.New("crashed")
		}

		return nil
	})

	_, err = pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok())), j)
	require.Error(t, err)

	rec := &recorder{}
	done := make(chan error, 1)

	go func() { done <- followErr(pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}), rec)) }()

	// While the runner still holds the journal, the viewer waits.
	select {
	case err := <-done:
		t.Fatalf("Follow returned %v while a process still holds the journal", err)
	case <-time.After(30 * time.Millisecond):
	}

	require.NoError(t, j.Close())
	require.ErrorIs(t, <-done, pipeline.ErrRunnerGone)
	assert.Len(t, rec.all(), 3, "run.started, step.started and step.running were delivered")
}

// The viewer is a separate process from the runner in real use. Here the
// runner is a real child process, killed while the viewer follows it.
func TestFollow_ARunnerKilledWhileAViewerWatches(t *testing.T) {
	t.Parallel()

	path := journalPath(t)

	//nolint:gosec // Re-runs this test binary.
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOpenJournal_KilledWriterChild$")

	child.Env = append(os.Environ(), "RUNBOOK_KILL_TEST_JOURNAL="+path)
	require.NoError(t, child.Start())

	t.Cleanup(func() { _ = child.Process.Kill() })

	// Attach once the runner is up. A viewer that starts before any runner
	// has the journal returns at once: nothing has run.
	require.Eventually(t, func() bool {
		state, err := pipeline.Inspect(path)

		return err == nil && state.Live
	}, 30*time.Second, 5*time.Millisecond)

	rec := &recorder{}
	done := make(chan error, 1)

	go func() { done <- followErr(pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}), rec)) }()

	// The viewer sees the step record its value while the child is alive.
	require.Eventually(t, func() bool {
		return len(kinds(rec.all(), pipeline.EventValue)) == 1
	}, 30*time.Second, 5*time.Millisecond)

	require.NoError(t, child.Process.Kill())
	_ = child.Wait()

	require.ErrorIs(t, <-done, pipeline.ErrRunnerGone)
	assert.Empty(t, kinds(rec.all(), pipeline.EventRunFinished))
}

func TestFollow_WaitsForAHalfWrittenLineToBeCompleted(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	written := runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok())))

	// A line being written: its first half is in the file, the rest is not.
	appendBytes(t, path, `{"v":1,"seq":99,"kind":"mess`)

	rec := &recorder{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() {
		done <- followErr(pipeline.Follow(ctx, path, fast(pipeline.FollowOptions{KeepFollowing: true}), rec))
	}()

	require.Eventually(t, func() bool { return len(rec.all()) == len(written) }, 10*time.Second, time.Millisecond)

	appendBytes(t, path, `age","level":"info","message":"late"}`+"\n")

	require.Eventually(t, func() bool { return len(rec.all()) == len(written)+1 }, 10*time.Second, time.Millisecond)
	assert.Equal(t, "late", rec.all()[len(written)].Message)

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestFollow_RefusesACorruptJournal(t *testing.T) {
	t.Parallel()

	for name, bad := range map[string]string{
		"not an event":       "this is not json\n",
		"sequence goes back": `{"v":1,"seq":1,"kind":"run.finished"}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := journalPath(t)
			runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok())))
			appendBytes(t, path, bad)

			_, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}), &recorder{})
			require.ErrorIs(t, err, pipeline.ErrJournalCorrupt)
			require.ErrorContains(t, err, "line 6")
		})
	}
}

func TestFollow_AnObserverPanicEndsFollowWithAnError(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok())))

	bad := pipeline.ObserverFunc(func(context.Context, pipeline.Event) { panic("renderer bug") })

	_, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}), bad)
	require.ErrorContains(t, err, "renderer bug")
	require.NotErrorIs(t, err, pipeline.ErrJournalCorrupt, "the journal is fine; the viewer is not")
}

// Output written while the viewer is still replaying history is live output:
// the history filter covers only what the journal held when Follow began.
func TestFollow_HistoryEndsWhereTheJournalStoodAtTheStart(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	written := runToFile(t, path, mustPlan(t, pipeline.Effect("a", chatty("old output"))))
	last := written[len(written)-1].Seq

	rec := &recorder{}
	appended := false

	// The "runner" writes a new line while the viewer handles its first
	// replayed event.
	duringReplay := pipeline.ObserverFunc(func(ctx context.Context, e pipeline.Event) {
		if !appended {
			appended = true

			appendBytes(t, path, fmt.Sprintf(`{"v":1,"seq":%d,"kind":"output","path":"p/a","line":"live output"}`+"\n", last+1))
		}

		rec.OnEvent(ctx, e)
	})

	opts := fast(pipeline.FollowOptions{History: pipeline.HistoryLifecycle})
	require.NoError(t, followErr(pipeline.Follow(t.Context(), path, opts, duringReplay)))

	output := kinds(rec.all(), pipeline.EventOutput)
	require.Len(t, output, 1, "old output is skipped; output written during the replay is not")
	assert.Equal(t, "live output", output[0].Line)
}

// Cancelling stops delivery at the next event, and is not journal damage.
func TestFollow_CancellationStopsDeliveryAtOnce(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	runToFile(t, path, mustPlan(t, pipeline.Effect("a", chatty("hello")), pipeline.Effect("b", ok())))

	ctx, cancel := context.WithCancel(t.Context())
	rec := &recorder{}

	cancelOnFirst := pipeline.ObserverFunc(func(ctx context.Context, e pipeline.Event) {
		rec.OnEvent(ctx, e)
		cancel()
	})

	_, err := pipeline.Follow(ctx, path, fast(pipeline.FollowOptions{}), cancelOnFirst)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, pipeline.ErrJournalCorrupt)
	assert.Len(t, rec.all(), 1, "nothing is delivered after the cancel")

	// Already cancelled: nothing is delivered, and the answer is the cancel,
	// not "the run has ended".
	rec = &recorder{}
	_, err = pipeline.Follow(ctx, path, fast(pipeline.FollowOptions{}), rec)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, rec.all())
}

// A viewer that exits with the run's status gets the state from Follow
// itself: the same one Inspect returns, whatever the observers were spared.
func TestFollow_ResultIsTheJournalReplayed(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	runToFile(t, path, mustPlan(t,
		pipeline.Group("g", pipeline.Effect("a", chatty("hello"))),
		pipeline.Effect("b", fail("boom")),
		pipeline.Effect("c", ok()),
	))

	inspected, err := pipeline.Inspect(path)
	require.NoError(t, err)

	for name, opts := range map[string]pipeline.FollowOptions{
		"everything":         {},
		"lifecycle history":  {History: pipeline.HistoryLifecycle},
		"nothing to deliver": {After: inspected.LastSeq},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := pipeline.Follow(t.Context(), path, fast(opts), &recorder{})
			require.NoError(t, err)

			assert.Equal(t, inspected, got)
			require.Len(t, got.Attempts, 1)
			assert.Equal(t, pipeline.OutcomeFailed, got.Attempts[0].Outcome)
			assert.Equal(t, pipeline.StatusFailed, got.Element("p/b").Status)
			assert.Equal(t, pipeline.StatusNotReached, got.Element("p/c").Status)
		})
	}
}

// The state is returned however Follow ends.
func TestFollow_ResultWhenTheRunnerIsGoneOrTheViewerLeaves(t *testing.T) {
	t.Parallel()

	path := journalPath(t)

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	hooked(j, func(e pipeline.Event) error {
		if e.Kind == pipeline.EventStepFinished {
			return errors.New("crashed")
		}

		return nil
	})

	_, err = pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok())), j)
	require.Error(t, err)

	// The runner still holds the journal, and the viewer gives up waiting
	// once it has seen the step start: a timeout instead could end Follow
	// before it had read anything, on a slow machine.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	leave := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventStepStarted && e.Path == "p/a" {
			cancel()
		}
	})

	live, err := pipeline.Follow(ctx, path, fast(pipeline.FollowOptions{}), leave)
	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, live.Live)
	assert.Equal(t, pipeline.StatusStarted, live.Element("p/a").Status)

	require.NoError(t, j.Close())

	gone, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}))
	require.ErrorIs(t, err, pipeline.ErrRunnerGone)
	assert.False(t, gone.Live)
	assert.True(t, gone.Element("p/a").RunCalled)
	assert.Empty(t, gone.Attempts[0].Outcome, "the attempt never finished")

	// With no journal there is nothing to replay.
	empty, err := pipeline.Follow(t.Context(), journalPath(t), fast(pipeline.FollowOptions{}))
	require.ErrorIs(t, err, pipeline.ErrNoJournal)
	assert.Empty(t, empty.Attempts)
	assert.Equal(t, pipeline.StatusNotReached, empty.Element("p/a").Status)
}

func TestFollow_WaitsForAnAsyncObserver(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	written := runToFile(t, path, mustPlan(t, pipeline.Effect("a", chatty("hello"))))

	view := &slow{}
	require.NoError(t, followErr(pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}),
		pipeline.NewAsyncObserver(view, 0))))
	assert.Equal(t, written, view.all(), "everything is delivered before Follow returns")
}
