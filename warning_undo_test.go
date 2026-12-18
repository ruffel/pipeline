package pipeline_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// warn11Step is a step whose Run and Undo are the functions it is given. A
// nil one does nothing.
type warn11Step struct {
	run, undo func(context.Context, *pipeline.StepContext) error
}

func (w warn11Step) Run(ctx context.Context, s *pipeline.StepContext) error {
	if w.run == nil {
		return nil
	}

	return w.run(ctx, s)
}

func (w warn11Step) Undo(ctx context.Context, s *pipeline.StepContext) error {
	if w.undo == nil {
		return nil
	}

	return w.undo(ctx, s)
}

// warn11Records records a warning and the items it is given, as "id=message"
// for a warned item, and "id" for one that passed.
func warn11Records(s *pipeline.StepContext, warning string, items ...string) error {
	errs := make([]error, 0, 1+len(items))
	errs = append(errs, s.RecordWarning(warning))

	for _, item := range items {
		id, msg, warned := strings.Cut(item, "=")

		status := pipeline.ItemPassed
		if warned {
			status = pipeline.ItemWarned
		}

		errs = append(errs, s.Item(id, status, msg))
	}

	return errors.Join(errs...)
}

// An Undo that passes takes back the step's work, and with it what its Run
// recorded, but what the Undo itself recorded is about the undoing, and
// stands: in the state, in DescribeState and in the rollback's closing
// list. Its warned items stand as warnings of the step's own, and the step
// has no items, so the Run that does the work again finds none.
func TestRecordWarning_AnUndoThatPassesKeepsWhatItRecorded(t *testing.T) {
	t.Parallel()

	var (
		undone   = false
		previous map[string]pipeline.ItemState
	)

	plan := mustPlan(t, pipeline.Effect("a", warn11Step{
		run: func(_ context.Context, s *pipeline.StepContext) error {
			previous = s.PreviousItems()

			if undone {
				return nil
			}

			return warn11Records(s, "the old packages could not be removed", "node7=held back", "node9=slow")
		},
		undo: func(_ context.Context, s *pipeline.StepContext) error {
			return warn11Records(s, "restored the config; could not remove a temp archive",
				"node9=restored by hand", "node8=left a lock file", "node7")
		},
	}))
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)
	require.Len(t, warned(stateOf(t, j)), 3)

	var b strings.Builder

	back := resumeRollback(t, j, plan, pipeline.WithObservers(pipeline.NewPlainObserver(&b)))
	require.NoError(t, back.err)

	state := stateOf(t, j)
	assert.Equal(t, []string{
		"p/a: restored the config; could not remove a temp archive",
		"p/a[node8]: left a lock file",
		"p/a[node9]: restored by hand",
	}, warned(state), "what the Run said went with its work, and node7's warning with the result that replaced it")

	for _, w := range state.Warnings() {
		assert.Equal(t, back.res.Run, w.Run, "the rollback recorded it")
	}

	assert.Equal(t, pipeline.StatusNotReached, state.Element("p/a").Status)
	assert.Empty(t, state.Items("p/a"), "a step undone has no items")

	described := pipeline.DescribeState(state)
	assert.Contains(t, described, "p/a: restored the config; could not remove a temp archive\n")
	assert.Contains(t, described, "p/a [node8]: left a lock file\n")

	assert.Contains(t, b.String(), `! 3 warnings
  a — restored the config; could not remove a temp archive
  a: node9 — restored by hand
  a: node8 — left a lock file
`, "the rollback's own list has them, in the order they were recorded")

	undone = true

	require.NoError(t, resumeOn(t, j, plan).err)
	assert.Empty(t, previous, "the Run that does the work again finds no items")
	assert.Empty(t, warned(stateOf(t, j)), "the step ran again, and says afresh what is wrong")
}

// A step whose Undo failed keeps what its Run and that Undo recorded, as it
// keeps its outcome. The rollback that then undoes it keeps only what its
// own Undo recorded.
func TestRecordWarning_AFailedUndosWarningsGoWhenALaterOnePasses(t *testing.T) {
	t.Parallel()

	fails := true
	plan := mustPlan(t, pipeline.Effect("a", warn11Step{
		run: func(_ context.Context, s *pipeline.StepContext) error {
			return s.RecordWarning("the old packages could not be removed")
		},
		undo: func(_ context.Context, s *pipeline.StepContext) error {
			if fails {
				return errors.Join(warn11Records(s, "the first undo got half way", "node1=locked"), errors.New("boom"))
			}

			return s.RecordWarning("the second undo restored the config by hand")
		},
	}))
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)
	require.ErrorContains(t, resumeRollback(t, j, plan).err, "boom")
	assert.Equal(t, []string{
		"p/a: the old packages could not be removed",
		"p/a: the first undo got half way",
		"p/a[node1]: locked",
	}, warned(stateOf(t, j)), "an Undo that failed takes nothing back")

	fails = false

	require.NoError(t, resumeRollback(t, j, plan).err)
	assert.Equal(t, []string{"p/a: the second undo restored the config by hand"}, warned(stateOf(t, j)))
}
