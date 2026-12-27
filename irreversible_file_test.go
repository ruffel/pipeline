//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A journal that does not say what a step was when it ran is not taken to
// say it could be undone. No run writes such a journal: this one has had
// the plans cut out of it.
func TestRollback_AJournalWithoutItsPlansIsRefused(t *testing.T) {
	t.Parallel()

	var c calls

	fails := true
	plan := laterPlan(t, &c, &fails, true)
	path := journalPath(t)

	runToFile(t, path, plan)

	data, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)

	var cut bytes.Buffer

	for line := range bytes.Lines(data) {
		var e map[string]json.RawMessage

		require.NoError(t, json.Unmarshal(line, &e))
		delete(e, "plan")

		out, err := json.Marshal(e)
		require.NoError(t, err)

		cut.Write(out)
		cut.WriteByte('\n')
	}

	require.NoError(t, os.WriteFile(path, cut.Bytes(), 0o600))

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	t.Cleanup(func() { _ = j.Close() })

	back := resumeRollback(t, j, plan)
	require.ErrorIs(t, back.err, pipeline.ErrIrreversible)
	require.ErrorContains(t, back.err, "or may have: attempt 1 ran p/backup")
	assert.Empty(t, back.events)

	for _, name := range []string{"backup", "alter-table", "node1"} {
		assert.Zero(t, c.get("undo "+name), "nothing is undone")
	}
}
