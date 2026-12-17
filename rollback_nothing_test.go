//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rollbackRefused rolls plan back against the file journal at path, and
// requires the rollback to be refused with ErrNothingToRollBack, leaving the
// journal's file and its directory as they were.
func rollbackRefused(t *testing.T, path string, plan *pipeline.Plan, opts ...pipeline.Option) {
	t.Helper()

	before, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)

	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	res, err := pipeline.Rollback(t.Context(), plan, j, opts...)
	require.ErrorIs(t, err, pipeline.ErrNothingToRollBack)
	assert.Nil(t, res)
	require.NoError(t, j.Close())

	after, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)
	assert.Equal(t, before, after, "nothing is written to the journal")

	now, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	assert.Equal(t, entryNames(entries), entryNames(now), "nor beside it")
}

func entryNames(entries []os.DirEntry) []string {
	out := make([]string, 0, len(entries))

	for _, e := range entries {
		out = append(out, e.Name())
	}

	return out
}

// openClosed creates an empty file journal at path.
func openClosed(t *testing.T, path string) {
	t.Helper()

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)
	require.NoError(t, j.Close())
}

func TestRollback_RefusesAJournalWithNoAttempts(t *testing.T) {
	t.Parallel()

	var c calls

	path := journalPath(t)
	openClosed(t, path)

	plan := mustPlan(t, pipeline.Effect("a", undoable{c: &c, name: "a"}))

	rollbackRefused(t, path, plan)
	rollbackRefused(t, path, plan, pipeline.WithStrictUndo())

	assert.Zero(t, c.get("undo a"))

	res, err := pipeline.Rollback(t.Context(), plan, pipeline.MemoryJournal())
	require.ErrorIs(t, err, pipeline.ErrNothingToRollBack)
	assert.Nil(t, res)

	// Run is unaffected.
	runToFile(t, path, plan)
	assert.Equal(t, 1, c.get("a"))
}

// An attempt that called no step's Run, because Check found the work done,
// leaves nothing to roll back. A rollback that undid nothing would let Run
// start over a journal whose latest attempt passed.
func TestRollback_RefusesWhenNoStepRan(t *testing.T) {
	t.Parallel()

	done := &checkStep{done: func() bool { return true }}
	plan := mustPlan(t, pipeline.Effect("done", done))

	path := journalPath(t)
	runToFile(t, path, plan)
	require.Zero(t, done.runCalls.Load())

	rollbackRefused(t, path, plan)

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	defer func() { _ = j.Close() }()

	_, err = pipeline.Run(t.Context(), plan, j)
	require.ErrorIs(t, err, pipeline.ErrAlreadyComplete, "the latest attempt is still the passed run")
}

// After a real run, a rollback undoes it; then there is nothing left, and
// another rollback is refused.
func TestRollback_AfterARunUndoesItThenHasNothingLeft(t *testing.T) {
	t.Parallel()

	var c calls

	path := journalPath(t)
	plan := mustPlan(t, pipeline.Effect("a", undoable{c: &c, name: "a"}), pipeline.Effect("b", &checkStep{
		done: func() bool { return true },
	}))
	runToFile(t, path, plan)

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	res, err := pipeline.Rollback(t.Context(), plan, j)
	require.NoError(t, err)
	assert.Equal(t, pipeline.OutcomePassed, res.Outcome)
	assert.Equal(t, 1, c.get("undo a"))
	require.NoError(t, j.Close())

	rollbackRefused(t, path, plan)
	assert.Equal(t, 1, c.get("undo a"), "nothing is undone twice")

	st, err := pipeline.Inspect(path)
	require.NoError(t, err)
	assert.Len(t, st.Attempts, 2, "the refusal is not an attempt")
}

// A step that ran with no Undo is something for a rollback to reach: it is
// made, and records the step as skipped, unless WithStrictUndo refuses it.
// The step keeps its outcome, so a later rollback reaches it again.
func TestRollback_AStepWithoutUndoIsSomethingToReach(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t, pipeline.Effect("a", ok()))
	j := pipeline.MemoryJournal()
	require.NoError(t, resumeOn(t, j, plan).err)

	_, err := pipeline.Rollback(t.Context(), plan, j, pipeline.WithStrictUndo())
	require.ErrorIs(t, err, pipeline.ErrNoUndo)

	for range 2 {
		out := resumeRollback(t, j, plan)
		require.NoError(t, out.err)
		assert.Equal(t, pipeline.OutcomePassed, out.res.Outcome)

		finished := kinds(out.events, pipeline.EventUndoFinished)
		require.Len(t, finished, 1)
		assert.Equal(t, pipeline.ReasonNoUndo, finished[0].Reason)
	}
}

// A rollback that has not finished is carried on with even when it has
// nothing left to undo, so that it can pass and Run take the journal again.
func TestRollback_FinishesAnUnfinishedRollbackWithNothingLeft(t *testing.T) {
	t.Parallel()

	var c calls

	path := journalPath(t)
	plan := mustPlan(t, pipeline.Effect("a", undoable{c: &c, name: "a"}))
	runToFile(t, path, plan)

	// The rollback undoes a, then fails to record that it has finished.
	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	hooked(j, func(e pipeline.Event) error {
		if e.Kind == pipeline.EventRunFinished {
			return errors.New("disk full")
		}

		return nil
	})

	_, err = pipeline.Rollback(t.Context(), plan, j)
	require.Error(t, err)
	require.NoError(t, j.Close())
	assert.Equal(t, 1, c.get("undo a"))

	j, err = pipeline.OpenJournal(path)
	require.NoError(t, err)

	defer func() { _ = j.Close() }()

	_, err = pipeline.Run(t.Context(), plan, j)
	require.ErrorIs(t, err, pipeline.ErrRollbackUnfinished)

	res, err := pipeline.Rollback(t.Context(), plan, j)
	require.NoError(t, err)
	assert.Equal(t, pipeline.OutcomePassed, res.Outcome)
	assert.Equal(t, 1, c.get("undo a"), "nothing is undone twice")

	_, err = pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err, "Run takes the journal again")
	assert.Equal(t, 2, c.get("a"))
}
