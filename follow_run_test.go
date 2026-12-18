//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// followrun10Plan has a step that writes output and a message, and one that
// fails while broken is set, so an attempt that failed can be resumed.
func followrun10Plan(t *testing.T, broken *atomic.Bool) *pipeline.Plan {
	t.Helper()

	return mustPlan(t,
		pipeline.Effect("a", chatty("a output")),
		pipeline.Effect("b", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
			_, _ = s.Stdout().Write([]byte("b output\n"))

			if broken.Load() {
				return errors.New("broken")
			}

			return nil
		})),
	)
}

// followrun10Next is the attempt a launcher starts on the journal at path,
// under a run ID it knows: plan run once more, on a copy of the journal,
// with its events given the run ID id. Nothing is written to path.
func followrun10Next(t *testing.T, path string, plan *pipeline.Plan, id string) []pipeline.Event {
	t.Helper()

	data, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	if !errors.Is(err, fs.ErrNotExist) {
		require.NoError(t, err)
	}

	copied := filepath.Join(t.TempDir(), "copy.journal")
	require.NoError(t, os.WriteFile(copied, data, 0o600)) //nolint:gosec // A file in the test's own temp dir.

	events := runToFile(t, copied, plan)
	for i := range events {
		events[i].Run = id
	}

	return events
}

// followrun10Write appends events to the journal at path, as their runner
// would write them.
func followrun10Write(t *testing.T, path string, events ...pipeline.Event) {
	t.Helper()

	var b strings.Builder

	for _, e := range events {
		line, err := json.Marshal(e)
		require.NoError(t, err)

		b.Write(line)
		b.WriteByte('\n')
	}

	appendBytes(t, path, b.String())
}

// followrun10Follow follows the attempt id on the journal at path in the
// background.
func followrun10Follow(ctx context.Context, path, id string, rec *recorder) <-chan followrun10Result {
	done := make(chan followrun10Result, 1)

	go func() {
		st, err := pipeline.Follow(ctx, path, fast(pipeline.FollowOptions{Run: id}), rec)
		done <- followrun10Result{st, err}
	}()

	return done
}

type followrun10Result struct {
	st  *pipeline.State
	err error
}

// followrun10Waiting fails the test if Follow has returned.
func followrun10Waiting(t *testing.T, done <-chan followrun10Result, why string) {
	t.Helper()

	select {
	case r := <-done:
		t.Fatalf("Follow returned %v %s", r.err, why)
	case <-time.After(30 * time.Millisecond):
	}
}

// A launcher starts a run in another process and attaches at once. The
// attempt before it has finished, and nobody holds the journal yet: without
// Run, Follow returns with that attempt. With Run, it waits for the new one
// and follows it to its end.
func TestFollow_RunWaitsForTheAttemptALauncherStarted(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	broken.Store(true)

	path := journalPath(t)
	first := runToFile(t, path, followrun10Plan(t, &broken))

	broken.Store(false)

	next := followrun10Next(t, path, followrun10Plan(t, &broken), "followrun10-next")

	// The race: the latest attempt is the one before, and it has finished.
	st, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}))
	require.NoError(t, err)
	assert.Equal(t, first[0].Run, st.Attempts[len(st.Attempts)-1].Run)

	rec := &recorder{}
	done := followrun10Follow(t.Context(), path, "followrun10-next", rec)

	followrun10Waiting(t, done, "before the attempt it follows had started")

	// The new runner takes the journal and writes all but its last event.
	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	followrun10Write(t, path, next[:len(next)-1]...)

	require.Eventually(t, func() bool { return len(rec.all()) == len(next)-1 }, 10*time.Second, time.Millisecond)
	followrun10Waiting(t, done, "while the attempt's runner holds the journal")

	followrun10Write(t, path, next[len(next)-1])

	// It returns at the attempt's end, even while its runner still holds
	// the journal.
	r := <-done

	require.NoError(t, j.Close())
	require.NoError(t, r.err)
	assert.Equal(t, next, rec.all(), "the attempt's events, and none of the one before")

	require.Len(t, r.st.Attempts, 2, "the state counts every attempt")
	assert.Equal(t, "followrun10-next", r.st.Attempts[1].Run)
	assert.Equal(t, pipeline.OutcomePassed, r.st.Attempts[1].Outcome)
	assert.Equal(t, next[len(next)-1].Seq, r.st.LastSeq)
	assert.Equal(t, pipeline.StatusPassed, r.st.Element("p/b").Status)
}

// A run started on a new journal: Follow waits for the file too, rather than
// report that there is no journal.
func TestFollow_RunWaitsForTheJournalToAppear(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	path := journalPath(t)
	next := followrun10Next(t, path, followrun10Plan(t, &broken), "followrun10-new")

	rec := &recorder{}
	done := followrun10Follow(t.Context(), path, "followrun10-new", rec)

	followrun10Waiting(t, done, "before there was a journal")

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	followrun10Waiting(t, done, "on an empty journal")

	followrun10Write(t, path, next...)
	require.NoError(t, j.Close())

	r := <-done
	require.NoError(t, r.err)
	assert.Equal(t, next, rec.all())
}

// Follow can't tell an attempt that is yet to start from one that never will.
// It waits until its context is done, and delivers nothing of the other
// attempts, though its state counts them.
func TestFollow_RunThatNeverStartsWaitsUntilTheContextIsDone(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	path := journalPath(t)
	runToFile(t, path, followrun10Plan(t, &broken))

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	rec := &recorder{}
	st, err := pipeline.Follow(ctx, path, fast(pipeline.FollowOptions{Run: "followrun10-never"}), rec)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Empty(t, rec.all())
	require.Len(t, st.Attempts, 1)
	assert.Equal(t, pipeline.OutcomePassed, st.Attempts[0].Outcome)

	// Nor does a missing journal end the wait.
	ctx, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	st, err = pipeline.Follow(ctx, journalPath(t), fast(pipeline.FollowOptions{Run: "followrun10-never"}))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, pipeline.ErrNoJournal)
	assert.Empty(t, st.Attempts)
}

// A viewer attaching late to an attempt that has finished gets that attempt
// alone, and Follow returns at its end: what came after it is not read.
func TestFollow_RunReplaysAFinishedAttemptAndStopsAtItsEnd(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	broken.Store(true)

	path := journalPath(t)
	first := runToFile(t, path, followrun10Plan(t, &broken))

	broken.Store(false)
	runToFile(t, path, followrun10Plan(t, &broken))

	rec := &recorder{}
	st, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{Run: first[0].Run}), rec)
	require.NoError(t, err)
	assert.Equal(t, first, rec.all())

	require.Len(t, st.Attempts, 1, "the state ends where Follow stopped reading")
	assert.Equal(t, pipeline.OutcomeFailed, st.Attempts[0].Outcome)
	assert.Equal(t, first[len(first)-1].Seq, st.LastSeq)
	assert.Equal(t, pipeline.StatusFailed, st.Element("p/b").Status)
}

// History and After apply to the attempt's events as to any: a late viewer
// can skip its old output, or what it already has, and still get the rest
// of the attempt.
func TestFollow_RunWithHistoryAndAfter(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	broken.Store(true)

	path := journalPath(t)
	runToFile(t, path, followrun10Plan(t, &broken))

	broken.Store(false)

	second := runToFile(t, path, followrun10Plan(t, &broken))
	id := second[0].Run

	rec := &recorder{}
	_, err := pipeline.Follow(t.Context(), path,
		fast(pipeline.FollowOptions{Run: id, History: pipeline.HistoryLifecycle}), rec)
	require.NoError(t, err)
	assert.Equal(t, keep(second), rec.all(), "the attempt's lifecycle, without its output")

	rec = &recorder{}
	_, err = pipeline.Follow(t.Context(), path,
		fast(pipeline.FollowOptions{Run: id, After: second[2].Seq}), rec)
	require.NoError(t, err)
	assert.Equal(t, second[3:], rec.all())
}

// The attempt's runner is gone before it finished: no process holds the
// journal. Follow reports it, as it does for the latest attempt, having
// delivered everything the attempt wrote.
func TestFollow_RunReportsItsRunnerGone(t *testing.T) {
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

	rec := &recorder{}

	_, err = pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok())), j, pipeline.WithObservers(rec))
	require.Error(t, err)

	written := rec.all()
	id := written[0].Run

	followed := &recorder{}
	done := followrun10Follow(t.Context(), path, id, followed)

	followrun10Waiting(t, done, "while the runner still holds the journal")
	require.NoError(t, j.Close())

	r := <-done
	require.ErrorIs(t, r.err, pipeline.ErrRunnerGone)
	assert.Equal(t, written, followed.all())
	require.Len(t, r.st.Attempts, 1)
	assert.Empty(t, r.st.Attempts[0].Outcome, "the attempt never finished")
}

// Another attempt started after the one followed, which never finished: its
// runner is gone, whoever holds the journal now. Follow says so at once,
// and the state ends with the attempt it followed.
func TestFollow_RunReportsItsRunnerGoneWhenALaterAttemptStarted(t *testing.T) {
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

	rec := &recorder{}
	plan := mustPlan(t, pipeline.Effect("a", ok()))

	_, err = pipeline.Run(t.Context(), plan, j, pipeline.WithObservers(rec))
	require.Error(t, err)
	require.NoError(t, j.Close())

	crashed := rec.all()

	// A resume takes the journal, and is still running when the viewer
	// attaches.
	j, err = pipeline.OpenJournal(path)
	require.NoError(t, err)

	t.Cleanup(func() { _ = j.Close() })

	release := make(chan struct{})
	resumed := make(chan error, 1)

	blocked := mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		<-release

		return nil
	})))

	go func() {
		_, err := pipeline.Run(context.Background(), blocked, j)
		resumed <- err
	}()

	require.Eventually(t, func() bool {
		st, err := pipeline.Inspect(path)

		return err == nil && len(st.Attempts) == 2
	}, 10*time.Second, time.Millisecond)

	followed := &recorder{}
	st, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{Run: crashed[0].Run}), followed)
	require.ErrorIs(t, err, pipeline.ErrRunnerGone)
	assert.Equal(t, crashed, followed.all())
	require.Len(t, st.Attempts, 1, "the later attempt is not read")
	assert.Equal(t, crashed[len(crashed)-1].Seq, st.LastSeq)
	assert.True(t, st.Live, "the later attempt's runner holds the journal")

	close(release)
	require.NoError(t, <-resumed)
}

// One attempt has one end: there is nothing to keep following.
func TestFollow_RunRefusesKeepFollowing(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	written := runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok())))

	rec := &recorder{}
	st, err := pipeline.Follow(t.Context(), path,
		fast(pipeline.FollowOptions{Run: written[0].Run, KeepFollowing: true}), rec)
	require.ErrorContains(t, err, "Run and KeepFollowing")
	require.NotNil(t, st)
	assert.Empty(t, rec.all())
}
