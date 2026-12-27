//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seq11Plan has a step that writes output, and one that writes output and
// fails while broken is set.
func seq11Plan(t *testing.T, broken *atomic.Bool) *pipeline.Plan {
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

// seq11Next is the attempt that running plan once more would write to the
// journal at path. It runs on a copy, so nothing is written to path: the
// test writes the events itself, as far as it likes.
func seq11Next(t *testing.T, path string, plan *pipeline.Plan) []pipeline.Event {
	t.Helper()

	data, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	if !errors.Is(err, fs.ErrNotExist) {
		require.NoError(t, err)
	}

	copied := filepath.Join(t.TempDir(), "copy.journal")
	require.NoError(t, os.WriteFile(copied, data, 0o600)) //nolint:gosec // A file in the test's own temp dir.

	return runToFile(t, copied, plan)
}

// seq11Write appends events to the journal at path, as their runner would
// write them.
func seq11Write(t *testing.T, path string, events ...pipeline.Event) {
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

// seq11Events reads every event in the journal at path, and checks that the
// state read with them has every attempt's Seq.
func seq11Events(t *testing.T, path string) []pipeline.Event {
	t.Helper()

	events, st, err := pipeline.ReadEvents(path)
	require.NoError(t, err)
	assert.Equal(t, seq11Starts(events), seq11AttemptSeqs(st))

	return events
}

// seq11Starts returns the sequence number of every run.started in events, in
// order.
func seq11Starts(events []pipeline.Event) []int64 {
	var seqs []int64

	for _, e := range events {
		if e.Kind == pipeline.EventRunStarted {
			seqs = append(seqs, e.Seq)
		}
	}

	return seqs
}

// seq11AttemptSeqs returns the Seq of every attempt of st, in order.
func seq11AttemptSeqs(st *pipeline.State) []int64 {
	seqs := make([]int64, 0, len(st.Attempts))

	for _, a := range st.Attempts {
		seqs = append(seqs, a.Seq)
	}

	return seqs
}

// A viewer attaches to the attempt that is running, after several that
// failed. The attempt's Seq says where it starts: Follow with After one
// before it and Next replays that attempt's lifecycle from its run.started,
// the plan with it, and nothing of the attempts before, then follows it live
// and returns at its run.finished.
func TestFollow_AttachesToTheRunningAttemptFromItsSeq(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	broken.Store(true)

	path := journalPath(t)

	var earlier []pipeline.Event
	for range 3 {
		earlier = append(earlier, runToFile(t, path, seq11Plan(t, &broken))...)
	}

	broken.Store(false)

	next := seq11Next(t, path, seq11Plan(t, &broken))
	require.Equal(t, pipeline.EventRunStarted, next[0].Kind)
	require.Equal(t, pipeline.EventRunFinished, next[len(next)-1].Kind)

	// The attempt's runner takes the journal and writes as far as the
	// second step's output.
	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	t.Cleanup(func() { _ = j.Close() })

	split := slices.IndexFunc(next, func(e pipeline.Event) bool { return e.Kind == pipeline.EventOutput }) + 1
	require.Positive(t, split, "the attempt writes output")
	require.Less(t, split, len(next)-1)
	seq11Write(t, path, next[:split]...)

	// The viewer comes along.
	st, err := pipeline.Inspect(path)
	require.NoError(t, err)
	require.True(t, st.Live)
	require.Len(t, st.Attempts, 4)

	attempt := st.Attempts[len(st.Attempts)-1]
	require.Empty(t, attempt.Outcome, "the attempt is running")
	require.Equal(t, next[0].Seq, attempt.Seq)
	assert.Equal(t, seq11Starts(append(earlier, next[:split]...)), seq11AttemptSeqs(st))
	require.Greater(t, attempt.Seq, earlier[len(earlier)-1].Seq)
	require.Greater(t, st.LastSeq, attempt.Seq, "After set to LastSeq would leave out the attempt's run.started")

	rec := &recorder{}
	done := make(chan seq11Result, 1)

	go func() {
		st, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{
			After: attempt.Seq - 1, Next: true, History: pipeline.HistoryLifecycle,
		}), rec)
		done <- seq11Result{st, err}
	}()

	history := keep(next[:split])
	require.Less(t, len(history), split, "the history has output to leave out")
	require.Eventually(t, func() bool { return len(rec.all()) == len(history) }, 10*time.Second, time.Millisecond)

	select {
	case r := <-done:
		t.Fatalf("Follow returned %v while the attempt was running", r.err)
	case <-time.After(30 * time.Millisecond):
	}

	assert.Equal(t, history, rec.all(), "the attempt's lifecycle so far, from its run.started")

	first := rec.all()[0]
	assert.Equal(t, pipeline.EventRunStarted, first.Kind)
	assert.Equal(t, attempt.Seq, first.Seq)
	assert.Equal(t, 4, first.Attempt)
	assert.NotNil(t, first.Plan, "the viewer gets the plan")

	// The attempt goes on, and finishes.
	seq11Write(t, path, next[split:]...)

	r := <-done
	require.NoError(t, r.err)
	assert.Equal(t, append(history, next[split:]...), rec.all(),
		"the attempt's lifecycle, then all it wrote while followed, and nothing of the attempts before")

	for _, e := range rec.all() {
		assert.Equal(t, attempt.Run, e.Run)
	}

	require.Len(t, r.st.Attempts, 4)
	assert.Equal(t, seq11Starts(append(earlier, next...)), seq11AttemptSeqs(r.st))
	assert.Equal(t, pipeline.OutcomePassed, r.st.Attempts[3].Outcome)
	assert.Equal(t, next[len(next)-1].Seq, r.st.LastSeq)

	require.NoError(t, j.Close())

	// Replay, Inspect and Follow agree on every attempt's Seq.
	all := seq11Events(t, path)
	starts := seq11Starts(all)
	require.Len(t, starts, 4)

	replayed, err := pipeline.Replay(all)
	require.NoError(t, err)
	assert.Equal(t, starts, seq11AttemptSeqs(replayed))

	inspected, err := pipeline.Inspect(path)
	require.NoError(t, err)
	assert.Equal(t, starts, seq11AttemptSeqs(inspected))

	followed, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}))
	require.NoError(t, err)
	assert.Equal(t, starts, seq11AttemptSeqs(followed))
}

// Every journal numbers its events, so an attempt's Seq is read from a
// journal that a release before it wrote, and attaching to an attempt of one
// works the same.
func TestState_AttemptSeqOfAnOlderJournal(t *testing.T) {
	t.Parallel()

	path := olderJournal(t, "path-put-back.jsonl")

	all := seq11Events(t, path)
	starts := seq11Starts(all)
	require.Equal(t, []int64{1, 15, 23}, starts)

	replayed, err := pipeline.Replay(all)
	require.NoError(t, err)
	assert.Equal(t, starts, seq11AttemptSeqs(replayed))

	inspected, err := pipeline.Inspect(path)
	require.NoError(t, err)
	assert.Equal(t, starts, seq11AttemptSeqs(inspected))

	followed, err := pipeline.Follow(t.Context(), path, fast(pipeline.FollowOptions{}))
	require.NoError(t, err)
	assert.Equal(t, starts, seq11AttemptSeqs(followed))

	// The second attempt, followed from its Seq: its events alone.
	second := inspected.Attempts[1]

	rec := &recorder{}
	st, err := pipeline.Follow(t.Context(), path,
		fast(pipeline.FollowOptions{After: second.Seq - 1, Next: true, History: pipeline.HistoryLifecycle}), rec)
	require.NoError(t, err)

	var want []pipeline.Event

	for _, e := range all {
		if e.Run == second.Run {
			want = append(want, e)
		}
	}

	assert.Equal(t, keep(want), rec.all())
	require.Len(t, st.Attempts, 2, "Follow stops at the attempt's end")
	assert.Equal(t, starts[:2], seq11AttemptSeqs(st))
}

type seq11Result struct {
	st  *pipeline.State
	err error
}
