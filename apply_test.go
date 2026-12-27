//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordedJournals returns the paths of the journals this module keeps.
func recordedJournals(t *testing.T) []string {
	t.Helper()

	var paths []string

	for _, pattern := range []string{"testdata/*/*.jsonl", "pipelinetest/testdata/*.jsonl"} {
		found, err := filepath.Glob(pattern)
		require.NoError(t, err)

		paths = append(paths, found...)
	}

	require.NotEmpty(t, paths)

	return paths
}

// A viewer that starts from nothing, or joins part-way with the state so
// far, ends with the state Inspect gives, which reads lines and passes over
// output undecoded.
func TestState_ApplyFollowsAJournalToWhatInspectReads(t *testing.T) {
	t.Parallel()

	for _, path := range recordedJournals(t) {
		t.Run(filepath.Base(path), func(t *testing.T) {
			t.Parallel()

			want, err := pipeline.Inspect(path)
			require.NoError(t, err)

			events := pipelinetest.ReadJournal(t, path)

			for joined := range events {
				st := &pipeline.State{}

				if joined > 0 {
					st, err = pipeline.Replay(events[:joined])
					require.NoError(t, err)
				}

				for _, e := range events[joined:] {
					require.NoError(t, st.Apply(e))
					assert.Equal(t, e.Seq, st.LastSeq)
				}

				require.Equal(t, want, st, "joined after %d events", joined)
			}
		})
	}
}

func TestState_ApplyRefusesAnEventOutOfPlace(t *testing.T) {
	t.Parallel()

	events := pipelinetest.ReadJournal(t, "pipelinetest/testdata/deploy.jsonl")

	st, err := pipeline.Replay(events[:5])
	require.NoError(t, err)

	want, err := pipeline.Replay(events[:5])
	require.NoError(t, err)

	require.ErrorContains(t, st.Apply(events[4]), "sequence numbers must increase", "one it has")
	require.ErrorContains(t, st.Apply(events[1]), "sequence numbers must increase", "one before it")

	newer := events[5]
	newer.V = pipeline.SchemaVersion + 1
	require.ErrorIs(t, st.Apply(newer), pipeline.ErrJournalTooNew)

	assert.Equal(t, want, st, "a refused event changes nothing")
	require.NoError(t, st.Apply(events[5]))
}

// The zero State answers before it is given anything, too.
func TestState_TheZeroStateIsAnEmptyJournal(t *testing.T) {
	t.Parallel()

	var st pipeline.State

	assert.Equal(t, pipeline.SituationNothingRun, st.Next().Situation)
	assert.Equal(t, pipeline.StatusNotReached, st.Element("p/a").Status)
	assert.Empty(t, st.Warnings())
	assert.Empty(t, st.Items("p/a"))
	assert.Empty(t, st.Values("p/a"))

	refused := pipeline.Event{V: pipeline.SchemaVersion, Seq: 0, Kind: pipeline.EventRunStarted}
	require.Error(t, st.Apply(refused))
	assert.Equal(t, pipeline.State{}, st)
}

// releasingClock is a tool's own clock, whose waits never fall due, that
// counts those the run has given up.
type releasingClock struct {
	mu       sync.Mutex
	waits    map[<-chan time.Time]bool
	released int
}

func (*releasingClock) Now() time.Time { return time.Unix(0, 0) }

func (c *releasingClock) After(time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.waits == nil {
		c.waits = map[<-chan time.Time]bool{}
	}

	ch := make(chan time.Time)
	c.waits[ch] = true

	return ch
}

func (c *releasingClock) Release(ch <-chan time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.waits[ch] {
		delete(c.waits, ch)
		c.released++
	}
}

func TestClockReleaser_IsToldOfATimeoutNothingWaitsFor(t *testing.T) {
	t.Parallel()

	clock := &releasingClock{}
	_, err := pipeline.Run(t.Context(), mustPlan(t,
		pipeline.Effect("a", pipeline.StepFunc(nothing)).Timeout(time.Minute),
		pipeline.Effect("b", pipeline.StepFunc(nothing)).Timeout(time.Minute),
	), pipeline.MemoryJournal(), pipeline.WithClock(clock))
	require.NoError(t, err)

	assert.Equal(t, 2, clock.released)
	assert.Empty(t, clock.waits)
}
