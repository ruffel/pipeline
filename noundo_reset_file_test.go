//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noundo10Lines returns the lines of the journal file at path that are
// about step, of the given kind.
func noundo10Lines(t *testing.T, path, kind, step string) []string {
	t.Helper()

	raw, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)

	var out []string

	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if strings.Contains(line, `"kind":"`+kind+`"`) && strings.Contains(line, `"path":"`+step+`"`) {
			out = append(out, line)
		}
	}

	return out
}

// The reset survives a file journal: the rollback's line for the marked
// step carries its reason, and Inspect and the next run read
// the step as never started.
func TestRollback_ANoUndoStepIsBackAtNeverStartedInAFileJournal(t *testing.T) {
	t.Parallel()

	var c calls

	plan := archivePlan(t, &c)
	path := filepath.Join(t.TempDir(), "app.jsonl")

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)
	require.NoError(t, resumeOn(t, j, plan).err)
	require.NoError(t, resumeRollback(t, j, plan).err)
	require.NoError(t, j.Close())

	lines := noundo10Lines(t, path, "undo.finished", "p/edit")
	require.Len(t, lines, 1)

	var e pipeline.Event
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &e))
	assert.Equal(t, pipeline.SchemaVersion, e.V)
	assert.Equal(t, restoredWithArchive, e.NoUndo)
	assert.Contains(t, lines[0], `"noUndo":"`+restoredWithArchive+`"`)

	st, err := pipeline.Inspect(path)
	require.NoError(t, err)
	assert.Equal(t, pipeline.ElementState{Status: pipeline.StatusNotReached}, st.Element("p/edit"))

	j, err = pipeline.OpenExistingJournal(path)
	require.NoError(t, err)

	t.Cleanup(func() { _ = j.Close() })

	require.NoError(t, resumeOn(t, j, plan).err)
	assert.Equal(t, 2, c.get("edit"))
}

// A journal whose rollback a release before v0.10.0 wrote leaves the marked
// steps done, as that release did. Rolling back again with this release
// reaches only those steps, undoes nothing, and once it passes the next run
// does them again: the way for an operator who upgraded in between to have
// the edits made again.
func TestRollback_AJournalWrittenBeforeTheResetIsRolledBackAgainToRedoNoUndoSteps(t *testing.T) {
	t.Parallel()

	var c calls

	plan := archivePlan(t, &c)
	mem := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, mem, plan).err)
	require.NoError(t, resumeRollback(t, mem, plan).err)

	events, err := mem.Events()
	require.NoError(t, err)

	j := journalFileOf(t, noundo10Unmarked(events, 1))

	st := stateOf(t, j)
	assert.Equal(t, pipeline.StatusPassed, st.Element("p/edit").Status, "as the release that wrote it read it")
	assert.Equal(t, pipeline.StatusPassed, st.Element("p/setting").Status)

	again := resumeRollback(t, j, plan)
	require.NoError(t, again.err)
	assert.Equal(t, []string{
		"undo.finished p/setting skipped/no-undo",
		"undo.finished p/edit skipped/no-undo",
	}, trace(again.events))
	assert.Equal(t, 1, c.get("undo archive"), "the archive was undone already")

	assert.Equal(t, pipeline.StatusNotReached, stateOf(t, j).Element("p/edit").Status)

	require.NoError(t, resumeOn(t, j, plan).err)
	assert.Equal(t, 2, c.get("archive"))
	assert.Equal(t, 2, c.get("edit"))
}

// journalFileOf returns a journal file that holds events, open for an
// attempt.
func journalFileOf(t *testing.T, events []pipeline.Event) *pipeline.Journal {
	t.Helper()

	var lines []byte

	for _, e := range events {
		line, err := json.Marshal(e)
		require.NoError(t, err)

		lines = append(append(lines, line...), '\n')
	}

	path := filepath.Join(t.TempDir(), "app.jsonl")
	require.NoError(t, os.WriteFile(path, lines, 0o600))

	j, err := pipeline.OpenExistingJournal(path)
	require.NoError(t, err)

	t.Cleanup(func() { _ = j.Close() })

	return j
}

// Up to v0.11 a rollback could pass a step that had no Undo and gave no
// reason. The journal has it as done still, which it may be: the next run
// skips it, and another rollback is refused until a build says why the step
// has no Undo.
func TestRollback_AStepAnOlderReleasePassedStaysDone(t *testing.T) {
	t.Parallel()

	var c calls

	marked := archivePlan(t, &c, pipeline.Effect("notify", counted(&c, "notify", nil)).NoUndo("a message stays sent"))
	unmarked := archivePlan(t, &c, pipeline.Effect("notify", counted(&c, "notify", nil)))

	mem := pipeline.MemoryJournal()
	require.NoError(t, resumeOn(t, mem, marked).err)
	require.NoError(t, resumeRollback(t, mem, marked).err)

	events, err := mem.Events()
	require.NoError(t, err)

	for i := range events {
		if events[i].Path == "p/notify" {
			events[i].NoUndo = ""
		}
	}

	j := journalFileOf(t, events)

	st := stateOf(t, j)
	assert.Equal(t, pipeline.StatusPassed, st.Element("p/notify").Status)
	assert.True(t, st.Element("p/notify").RunCalled)
	assert.Equal(t, pipeline.StatusNotReached, st.Element("p/edit").Status)
	assert.Equal(t, pipeline.StatusStarted, st.Element("p").Status, "notify's work still stands")

	require.NoError(t, resumeOn(t, j, unmarked).err)
	assert.Equal(t, 1, c.get("notify"))
	assert.Equal(t, 2, c.get("edit"))

	var refused *pipeline.NoUndoError

	require.ErrorAs(t, resumeRollback(t, j, unmarked).err, &refused)
	assert.Equal(t, []string{"p/notify"}, refused.Paths)
	require.NoError(t, resumeRollback(t, j, marked).err)
}
