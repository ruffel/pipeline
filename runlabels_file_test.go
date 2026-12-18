//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"os"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rmdep10AddRunLabels gives every run.started in the journal at path the
// labels that WithRunLabels recorded before v0.10.0, as an older release
// wrote them.
func rmdep10AddRunLabels(t *testing.T, path string) {
	t.Helper()

	data, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	added := 0

	for i, line := range lines {
		if strings.Contains(line, `"kind":"run.started"`) {
			lines[i] = `{"labels":{"operation":"u-42"},` + line[1:]
			added++
		}
	}

	require.Positive(t, added)
	//nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
}

// Run labels are gone, but a journal written by a release that had them
// still reads, and resumes, as one without them.
func TestJournal_RunLabelsFromAnOlderReleaseAreIgnored(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	runToFile(t, path, mustPlan(t, pipeline.Effect("a", ok()), pipeline.Effect("b", fail("boom"))))

	before, err := pipeline.Inspect(path)
	require.NoError(t, err)

	rmdep10AddRunLabels(t, path)

	data, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)
	require.Contains(t, string(data), `"labels":{"operation":"u-42"}`)

	after, err := pipeline.Inspect(path)
	require.NoError(t, err)
	assert.Equal(t, before.Attempts, after.Attempts)
	assert.Equal(t, before.LastSeq, after.LastSeq)

	for _, p := range []string{"p", "p/a", "p/b"} {
		assert.Equal(t, before.Element(p), after.Element(p), p)
	}

	events, _, err := pipeline.ReadEvents(path)
	require.NoError(t, err)
	require.NotEmpty(t, events)
	assert.Equal(t, pipeline.EventRunStarted, events[0].Kind)

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	defer func() { _ = j.Close() }()

	_, err = pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok()), pipeline.Effect("b", ok())), j)
	require.NoError(t, err, "the run resumes")

	state, err := j.State()
	require.NoError(t, err)
	assert.Len(t, state.Attempts, 2)
	assert.Equal(t, pipeline.StatusPassed, state.Element("p/b").Status)
}
