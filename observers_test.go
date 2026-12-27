package pipeline_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJSONObserver_WritesTheJournalFormat(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	obs := pipeline.NewJSONObserver(&buf)

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("a", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
				s.Info("hello")

				return putValue(s, "k", map[string]int{"n": 1})
			})),
			pipeline.Effect("b", fail("boom")),
		),
	), pipeline.WithObservers(obs))

	require.Error(t, out.err)
	require.NoError(t, obs.Err())

	var written []pipeline.Event

	scanner := bufio.NewScanner(&buf)
	for scanner.Scan() {
		var e pipeline.Event

		require.NoError(t, json.Unmarshal(scanner.Bytes(), &e))

		written = append(written, e)
	}

	assert.Equal(t, out.events, written, "the observer's file is a copy of the journal")

	state, err := pipeline.Replay(written)
	require.NoError(t, err)
	assert.Equal(t, out.state.Element("p/g/b"), state.Element("p/g/b"))
}

type failingWriter struct{ calls int }

func (f *failingWriter) Write([]byte) (int, error) {
	f.calls++

	return 0, errors.New("disk full")
}

func TestJSONObserver_StopsAtTheFirstWriteError(t *testing.T) {
	t.Parallel()

	w := &failingWriter{}
	obs := pipeline.NewJSONObserver(w)

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", ok())), pipeline.WithObservers(obs))

	require.NoError(t, out.err, "an observer's write error does not fail the run")
	require.ErrorContains(t, obs.Err(), "disk full")
	assert.Equal(t, 1, w.calls)
}
