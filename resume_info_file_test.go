//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A file journal with the field reads back with it, and replays to the same
// State as the same journal without it, as one written before it existed.
func TestResumes_AFileJournalReadsTheSameWithOrWithoutIt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "run.jsonl")
	plan := mustPlan(t, pipeline.Effect("a", ok()), pipeline.Effect("b", resume10FailsOnce()))

	for range 2 {
		j, err := pipeline.OpenJournal(path)
		require.NoError(t, err)

		_, _ = pipeline.Run(context.Background(), plan, j)
		require.NoError(t, j.Close())
	}

	events, st, err := pipeline.ReadEvents(path)
	require.NoError(t, err)

	var resumes []*pipeline.ResumeInfo

	for _, e := range events {
		if e.Kind == pipeline.EventRunStarted {
			resumes = append(resumes, e.Resumes)
		}
	}

	require.Len(t, resumes, 2)
	assert.Nil(t, resumes[0])
	assert.Equal(t, &pipeline.ResumeInfo{Run: st.Attempts[0].Run, Attempt: 1, Outcome: pipeline.OutcomeFailed}, resumes[1])

	inspected, err := pipeline.Inspect(path)
	require.NoError(t, err)

	// The same journal, as a release before the field would have written
	// it.
	raw, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)

	var (
		old     strings.Builder
		removed int
	)

	for line := range strings.Lines(string(raw)) {
		var fields map[string]json.RawMessage

		require.NoError(t, json.Unmarshal([]byte(line), &fields))

		if _, ok := fields["resumes"]; ok {
			removed++

			delete(fields, "resumes")
			stripped, err := json.Marshal(fields)
			require.NoError(t, err)

			line = string(stripped) + "\n"
		}

		old.WriteString(line)
	}

	require.Equal(t, 1, removed)

	oldPath := filepath.Join(dir, "old.jsonl")
	require.NoError(t, os.WriteFile(oldPath, []byte(old.String()), 0o600))

	before, err := pipeline.Inspect(oldPath)
	require.NoError(t, err)

	assert.Equal(t, inspected.Attempts, before.Attempts)
	assert.Equal(t, cli.DescribeState(inspected), cli.DescribeState(before))
	assert.Equal(t, pipeline.SituationFinished, before.Next().Situation)
}
