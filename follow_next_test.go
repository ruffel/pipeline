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
	"testing/synctest"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// follownext10Plan has a step that writes output and a message, and one that
// fails while broken is set, so an attempt that failed can be resumed.
func follownext10Plan(t *testing.T, broken *atomic.Bool) *pipeline.Plan {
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

// follownext10Next is the attempt a launcher's run writes to the journal at
// path: plan run once more, on a copy of the journal. Nothing is written to
// path, so the test can write the events itself, as far as it likes.
func follownext10Next(t *testing.T, path string, plan *pipeline.Plan) []pipeline.Event {
	t.Helper()

	data, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	if !errors.Is(err, fs.ErrNotExist) {
		require.NoError(t, err)
	}

	copied := filepath.Join(t.TempDir(), "copy.journal")
	require.NoError(t, os.WriteFile(copied, data, 0o600)) //nolint:gosec // A file in the test's own temp dir.

	return runToFile(t, copied, plan)
}

// follownext10Write appends events to the journal at path, as their runner
// would write them.
func follownext10Write(t *testing.T, path string, events ...pipeline.Event) {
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

// follownext10After is the sequence number a launcher passes as After: the
// journal's LastSeq before it starts the run, zero when there is no journal.
func follownext10After(t *testing.T, path string) int64 {
	t.Helper()

	st, err := pipeline.Inspect(path)
	if errors.Is(err, pipeline.ErrNoJournal) {
		return 0
	}

	require.NoError(t, err)

	return st.LastSeq
}

// follownext10Follow follows, in the background, the first attempt on the
// journal at path to start after the given sequence number.
func follownext10Follow(ctx context.Context, path string, after int64, rec *recorder) <-chan follownext10Result {
	done := make(chan follownext10Result, 1)

	go func() {
		st, err := pipeline.Follow(ctx, path, fast(pipeline.FollowOptions{After: after, Next: true}), rec)
		done <- follownext10Result{st, err}
	}()

	return done
}

type follownext10Result struct {
	st  *pipeline.State
	err error
}

// follownext10Waiting fails the test if Follow has returned.
func follownext10Waiting(t *testing.T, done <-chan follownext10Result, why string) {
	t.Helper()

	select {
	case r := <-done:
		t.Fatalf("Follow returned %v %s", r.err, why)
	case <-time.After(30 * time.Millisecond):
	}
}

// follownext10Crash runs plan against a new file journal at path, which fails
// to write the first step.finished, as if the runner had died there. It
// returns what the attempt wrote, with the journal still open: close it to
// let the runner go.
func follownext10Crash(t *testing.T, path string, plan *pipeline.Plan) ([]pipeline.Event, *pipeline.Journal) {
	t.Helper()

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	t.Cleanup(func() { _ = j.Close() })

	hooked(j, func(e pipeline.Event) error {
		if e.Kind == pipeline.EventStepFinished {
			return errors.New("crashed")
		}

		return nil
	})

	rec := &recorder{}

	_, err = pipeline.Run(t.Context(), plan, j, pipeline.WithObservers(rec))
	require.Error(t, err)

	return rec.all(), j
}

// A launcher reads the journal's LastSeq, starts a run in another process
// and attaches at once. The attempt before has finished, and nobody holds the
// journal yet: without Next, Follow returns with that attempt. With Next, it
// waits for the new one and follows it to its end.
func TestFollow_NextWaitsForTheAttemptALauncherStarted(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	broken.Store(true)

	path := journalPath(t)
	first := runToFile(t, path, follownext10Plan(t, &broken))

	broken.Store(false)

	after := follownext10After(t, path)
	require.Equal(t, first[len(first)-1].Seq, after)

	next := follownext10Next(t, path, follownext10Plan(t, &broken))

	// The race: the latest attempt is the one before, and it has finished.
	st, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}))
	require.NoError(t, err)
	assert.Equal(t, first[0].Run, st.Attempts[len(st.Attempts)-1].Run)

	rec := &recorder{}
	done := follownext10Follow(t.Context(), path, after, rec)

	follownext10Waiting(t, done, "before the attempt it follows had started")

	// The new runner takes the journal and writes all but its last event.
	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	follownext10Write(t, path, next[:len(next)-1]...)

	require.Eventually(t, func() bool { return len(rec.all()) == len(next)-1 }, 10*time.Second, time.Millisecond)
	follownext10Waiting(t, done, "while the attempt's runner holds the journal")

	follownext10Write(t, path, next[len(next)-1])

	// It returns at the attempt's end, even while its runner still holds
	// the journal.
	r := <-done

	require.NoError(t, j.Close())
	require.NoError(t, r.err)
	assert.Equal(t, next, rec.all(), "the attempt's events, and none of the one before")

	require.Len(t, r.st.Attempts, 2, "the state counts every attempt")
	assert.Equal(t, next[0].Run, r.st.Attempts[1].Run)
	assert.Equal(t, pipeline.OutcomePassed, r.st.Attempts[1].Outcome)
	assert.Equal(t, next[len(next)-1].Seq, r.st.LastSeq)
	assert.Equal(t, pipeline.StatusPassed, r.st.Element("p/b").Status)
}

// A run started on a new journal: the launcher passes After zero, as Inspect
// finds no journal, and Follow waits for the file too, rather than report
// that there is no journal.
func TestFollow_NextWaitsForTheJournalToAppear(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	path := journalPath(t)
	after := follownext10After(t, path)
	require.Zero(t, after)

	next := follownext10Next(t, path, follownext10Plan(t, &broken))

	rec := &recorder{}
	done := follownext10Follow(t.Context(), path, after, rec)

	follownext10Waiting(t, done, "before there was a journal")

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	follownext10Waiting(t, done, "on an empty journal")

	follownext10Write(t, path, next...)
	require.NoError(t, j.Close())

	r := <-done
	require.NoError(t, r.err)
	assert.Equal(t, next, rec.all())
}

// Follow can't tell an attempt that is yet to start from one that never will.
// It waits until its context is done, and delivers nothing of the other
// attempts, though its state counts them. The clock is a fake one, which moves
// only while Follow waits, so a slow read can't use up the time.
func TestFollow_NextThatNeverStartsWaitsUntilTheContextIsDone(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	path := journalPath(t)
	runToFile(t, path, follownext10Plan(t, &broken))

	missing := journalPath(t)
	after := follownext10After(t, path)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		rec := &recorder{}
		st, err := pipeline.Follow(ctx, path,
			fast(pipeline.FollowOptions{After: after, Next: true}), rec)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Empty(t, rec.all())
		require.Len(t, st.Attempts, 1)
		assert.Equal(t, pipeline.OutcomePassed, st.Attempts[0].Outcome)

		// Nor does a missing journal end the wait.
		ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		st, err = pipeline.Follow(ctx, missing, fast(pipeline.FollowOptions{Next: true}))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, pipeline.ErrNoJournal)
		assert.Empty(t, st.Attempts)
	})
}

// A viewer attaching late to an attempt that started after After and has
// finished gets that attempt alone, and Follow returns at its end at once:
// the attempt after it is not read.
func TestFollow_NextReplaysAFinishedAttemptAndStopsAtItsEnd(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	broken.Store(true)

	path := journalPath(t)
	runToFile(t, path, follownext10Plan(t, &broken))

	after := follownext10After(t, path)
	second := runToFile(t, path, follownext10Plan(t, &broken))

	broken.Store(false)
	runToFile(t, path, follownext10Plan(t, &broken))

	rec := &recorder{}
	st, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{After: after, Next: true}), rec)
	require.NoError(t, err)
	assert.Equal(t, second, rec.all())

	require.Len(t, st.Attempts, 2, "the state ends where Follow stopped reading")
	assert.Equal(t, second[0].Run, st.Attempts[1].Run)
	assert.Equal(t, pipeline.OutcomeFailed, st.Attempts[1].Outcome)
	assert.Equal(t, second[len(second)-1].Seq, st.LastSeq)
	assert.Equal(t, pipeline.StatusFailed, st.Element("p/b").Status)
}

// With After zero on a journal that has attempts, the first attempt to start
// after it is the journal's first.
func TestFollow_NextAfterZeroFollowsTheFirstAttempt(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	broken.Store(true)

	path := journalPath(t)
	first := runToFile(t, path, follownext10Plan(t, &broken))

	broken.Store(false)
	runToFile(t, path, follownext10Plan(t, &broken))

	rec := &recorder{}
	st, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{Next: true}), rec)
	require.NoError(t, err)
	assert.Equal(t, first, rec.all())
	require.Len(t, st.Attempts, 1)
	assert.Equal(t, pipeline.OutcomeFailed, st.Attempts[0].Outcome)
}

// After points into an attempt whose runner died before it finished, and
// nobody holds the journal. That attempt is not the next one: Follow waits
// for the next, and gives the observers nothing of the one it passed over,
// even what it wrote after After.
func TestFollow_NextPassesOverAnAttemptStartedBeforeAfter(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	plan := mustPlan(t, pipeline.Effect("a", chatty("a output")), pipeline.Effect("b", ok()))

	crashed, j := follownext10Crash(t, path, plan)
	require.NoError(t, j.Close())
	require.Greater(t, len(crashed), 2)

	after := crashed[1].Seq

	rec := &recorder{}
	done := follownext10Follow(t.Context(), path, after, rec)

	follownext10Waiting(t, done, "with an attempt open that started before After, and its runner gone")
	assert.Empty(t, rec.all())

	resumed := runToFile(t, path, plan)

	r := <-done
	require.NoError(t, r.err)
	assert.Equal(t, resumed, rec.all(), "the resume's events, and none of the crashed attempt's")
	require.Len(t, r.st.Attempts, 2)
	assert.Equal(t, pipeline.OutcomePassed, r.st.Attempts[1].Outcome)
}

// History applies to the attempt's events as to any: a late viewer can skip
// its old output, and still get its lifecycle.
func TestFollow_NextWithHistoryLifecycle(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	broken.Store(true)

	path := journalPath(t)
	runToFile(t, path, follownext10Plan(t, &broken))

	broken.Store(false)

	after := follownext10After(t, path)
	second := runToFile(t, path, follownext10Plan(t, &broken))

	rec := &recorder{}
	_, err := pipeline.Follow(t.Context(), path,
		fast(pipeline.FollowOptions{After: after, Next: true, History: pipeline.HistoryLifecycle}), rec)
	require.NoError(t, err)
	assert.Equal(t, keep(second), rec.all(), "the attempt's lifecycle, without its output")
}

// A rollback is an attempt like any other: a launcher that starts one
// follows it with Next.
func TestFollow_NextFollowsARollback(t *testing.T) {
	t.Parallel()

	var c calls

	fails := true
	plan := mustPlan(t,
		pipeline.Effect("a", undoable{c: &c, name: "a"}),
		pipeline.Effect("b", undoable{c: &c, name: "b", runFails: &fails}),
	)

	path := journalPath(t)
	runToFile(t, path, plan)

	rec := &recorder{}
	done := follownext10Follow(t.Context(), path, follownext10After(t, path), rec)

	follownext10Waiting(t, done, "before the rollback had started")

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	written := &recorder{}

	_, err = pipeline.Rollback(t.Context(), plan, j, pipeline.WithObservers(written))
	require.NoError(t, err)
	require.NoError(t, j.Close())

	r := <-done
	require.NoError(t, r.err)
	assert.Equal(t, written.all(), rec.all())
	require.Len(t, r.st.Attempts, 2)
	assert.True(t, r.st.Attempts[1].Rollback)
	assert.Equal(t, pipeline.OutcomePassed, r.st.Attempts[1].Outcome)
}

// The attempt's runner is gone before it finished: no process holds the
// journal. Follow reports it, as it does for the latest attempt, having
// delivered everything the attempt wrote.
func TestFollow_NextReportsItsRunnerGone(t *testing.T) {
	t.Parallel()

	path := journalPath(t)

	followed := &recorder{}
	done := follownext10Follow(t.Context(), path, 0, followed)

	follownext10Waiting(t, done, "before there was a journal")

	written, j := follownext10Crash(t, path, mustPlan(t, pipeline.Effect("a", ok())))

	follownext10Waiting(t, done, "while the runner still holds the journal")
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
func TestFollow_NextReportsItsRunnerGoneWhenALaterAttemptStarted(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	plan := mustPlan(t, pipeline.Effect("a", ok()))

	crashed, j := follownext10Crash(t, path, plan)
	require.NoError(t, j.Close())

	// A resume takes the journal, and is still running when the viewer
	// attaches.
	j, err := pipeline.OpenJournal(path)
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
	st, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{Next: true}), followed)
	require.ErrorIs(t, err, pipeline.ErrRunnerGone)
	assert.Equal(t, crashed, followed.all())
	require.Len(t, st.Attempts, 1, "the later attempt is not read")
	assert.Equal(t, crashed[len(crashed)-1].Seq, st.LastSeq)
	assert.True(t, st.Live, "the later attempt's runner holds the journal")

	close(release)
	require.NoError(t, <-resumed)
}

// One attempt has one end: there is nothing to keep following.
func TestFollow_NextRefusesKeepFollowing(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok())))

	rec := &recorder{}
	st, err := pipeline.Follow(t.Context(), path,
		fast(pipeline.FollowOptions{Next: true, KeepFollowing: true}), rec)
	require.ErrorContains(t, err, "Next and KeepFollowing")
	require.NotNil(t, st)
	assert.Empty(t, rec.all())
}
