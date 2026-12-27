package pipeline_test

import (
	"context"
	"fmt"
	"maps"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restoredWithArchive is the reason the tests give a step whose work the
// archive step's Undo takes back.
const restoredWithArchive = "archive's Undo restores /etc/app whole"

// NewPlan refuses a NoUndo marker without a reason, and one on a step that
// has an Undo, changes nothing, or can't be gone back past, and reports every
// such step at once.
func TestNewPlan_NoUndo(t *testing.T) {
	t.Parallel()

	var c calls

	run := func(context.Context, *pipeline.StepContext) error { return nil }
	undo := func(context.Context, *pipeline.StepContext) error { return nil }
	through := func(ctx context.Context, sc *pipeline.StepContext, next pipeline.StepFunc) error {
		return next(ctx, sc)
	}

	_, err := pipeline.NewPlan("p",
		pipeline.Effect("empty", ok()).NoUndo(""),
		pipeline.Ensure("blank", ok()).NoUndo("  "),
		pipeline.Observe("look", ok()).NoUndo("it only reads"),
		pipeline.Effect("has-undo", undoable{c: &c, name: "a"}).NoUndo("it has one"),
		pipeline.Effect("funcs", pipeline.StepFuncs{Run: run, Undo: undo}.Step()).NoUndo("it has one"),
		pipeline.Effect("wrapped", pipeline.WrapWith(undoable{c: &c, name: "inner"}, pipeline.StepHooks{Run: through})).NoUndo("its inner step has one"),
		pipeline.Effect("format", ok()).Irreversible().NoUndo("it can't be undone"),
	)
	require.Error(t, err)

	msg := err.Error()

	for _, want := range []string{
		"p/empty: NoUndo needs a reason",
		"p/blank: NoUndo needs a reason",
		"p/look: an observe step changes nothing, so it has nothing to undo",
		"p/has-undo: a step with an Undo may not be marked NoUndo",
		"p/funcs: a step with an Undo may not be marked NoUndo",
		"p/wrapped: a step with an Undo may not be marked NoUndo",
		"p/format: an irreversible step may not be marked NoUndo",
	} {
		assert.Contains(t, msg, want)
	}

	// A StepFuncs or Wrap without an Undo may be marked.
	_, err = pipeline.NewPlan("p",
		pipeline.Effect("funcs", pipeline.StepFuncs{Run: run}.Step()).NoUndo(restoredWithArchive),
		pipeline.Ensure("wrapped", pipeline.WrapWith(ok(), pipeline.StepHooks{Run: through})).NoUndo(restoredWithArchive),
	)
	require.NoError(t, err)
}

// archivePlan archives /etc/app with an Undo that restores it whole, and
// then edits files inside it with steps marked NoUndo. extra comes last.
func archivePlan(t *testing.T, c *calls, extra ...pipeline.Element) *pipeline.Plan {
	t.Helper()

	elems := append([]pipeline.Element{
		pipeline.Effect("archive", undoable{c: c, name: "archive"}),
		pipeline.Effect("edit", counted(c, "edit", nil)).NoUndo(restoredWithArchive),
		pipeline.Ensure("setting", counted(c, "setting", nil)).NoUndo(restoredWithArchive),
	}, extra...)

	return mustPlan(t, elems...)
}

// Under WithStrictUndo a step marked NoUndo is let through, and recorded as
// any step without an Undo is: skipped, with the reason it was marked with.
// The archive's Undo runs after it, as it always did. Once the rollback has
// passed, the marked steps are back at never started, as the archive is: its
// Undo has taken their work back.
func TestRollback_StrictUndoAcceptsNoUndo(t *testing.T) {
	t.Parallel()

	var c calls

	plan := archivePlan(t, &c)
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)

	var rec recorder

	back := resumeRollback(t, j, plan, pipeline.WithStrictUndo(), pipeline.WithObservers(&rec))
	require.NoError(t, back.err)
	assert.Equal(t, pipeline.OutcomePassed, back.res.Outcome)
	assert.Equal(t, 1, c.get("undo archive"))

	assert.Equal(t, []string{
		"undo.finished p/setting skipped/no-undo",
		"undo.finished p/edit skipped/no-undo",
		"undo.started p/archive",
		"undo.finished p/archive undone",
	}, trace(back.events), "the journal clears nothing before the archive's Undo has run")

	for _, e := range back.events {
		if e.Kind == pipeline.EventUndoFinished && e.Path != "p/archive" {
			assert.Equal(t, restoredWithArchive, e.NoUndo, e.Path)
		}
	}

	// A message before each says why it is left as it is.
	assert.Equal(t, []string{
		"message p/setting no undo: " + restoredWithArchive,
		"undo.finished p/setting skipped/no-undo",
		"message p/edit no undo: " + restoredWithArchive,
		"undo.finished p/edit skipped/no-undo",
		"undo.started p/archive",
		"undo.finished p/archive undone",
	}, trace(back.events, pipeline.EventMessage))
	assert.Len(t, kinds(rec.all(), pipeline.EventMessage), 2, "an observer sees them")

	state, err := j.State()
	require.NoError(t, err)

	for _, path := range []string{"p/archive", "p/edit", "p/setting", "p"} {
		assert.Equal(t, pipeline.ElementState{Status: pipeline.StatusNotReached}, state.Element(path), path)
	}
}

// A step with neither an Undo nor the marker is still refused, and it alone
// is named.
func TestRollback_StrictUndoRefusesAnUnmarkedStep(t *testing.T) {
	t.Parallel()

	var c calls

	plan := archivePlan(t, &c, pipeline.Effect("restart", counted(&c, "restart", nil)))
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)

	back := resumeRollback(t, j, plan, pipeline.WithStrictUndo())

	var refused *pipeline.NoUndoError

	require.ErrorAs(t, back.err, &refused)
	assert.Equal(t, []string{"p/restart"}, refused.Paths)
	assert.Empty(t, back.events)
	assert.Zero(t, c.get("undo archive"))
}

// A step marked NoUndo that a change of plan removed is let through under
// WithStrictUndo, as it is while the plan has it. One that was not marked is
// still refused.
func TestRollback_StrictUndoAcceptsARemovedNoUndoStep(t *testing.T) {
	t.Parallel()

	var c calls

	j := pipeline.MemoryJournal()
	require.NoError(t, resumeOn(t, j, archivePlan(t, &c)).err)

	after := mustPlan(t, pipeline.Effect("archive", undoable{c: &c, name: "archive"}))

	back := resumeRollback(t, j, after, pipeline.WithPlanChange(), pipeline.WithStrictUndo())
	require.NoError(t, back.err)
	assert.Equal(t, 1, c.get("undo archive"))

	j = pipeline.MemoryJournal()
	require.NoError(t, resumeOn(t, j, archivePlan(t, &c, pipeline.Effect("restart", ok()))).err)

	back = resumeRollback(t, j, after, pipeline.WithPlanChange(), pipeline.WithStrictUndo())

	var refused *pipeline.NoUndoError

	require.ErrorAs(t, back.err, &refused)
	assert.Equal(t, []string{"p/restart"}, refused.Paths)
}

// A failure handler can be marked too.
func TestRollback_NoUndoOnAFailureHandler(t *testing.T) {
	t.Parallel()

	var c calls

	fails := true
	plan, err := pipeline.NewPlanFromGroup(pipeline.Group("p",
		pipeline.Effect("archive", undoable{c: &c, name: "archive"}),
		pipeline.Effect("apply", undoable{c: &c, name: "apply", runFails: &fails}),
	).OnFailure(pipeline.Effect("alert", counted(&c, "alert", nil)).NoUndo("an alert can't be taken back")))
	require.NoError(t, err)

	j := pipeline.MemoryJournal()
	require.Error(t, resumeOn(t, j, plan).err)
	require.Equal(t, 1, c.get("alert"))

	back := resumeRollback(t, j, plan, pipeline.WithStrictUndo())
	require.NoError(t, back.err)
	assert.Equal(t, pipeline.StatusNotReached, stateOf(t, j).Element("p/alert").Status,
		"the handler is back at never started, and runs only if its group fails again")
	assert.Equal(t, []string{
		"undo.finished p/alert skipped/no-undo",
		"undo.started p/apply",
		"undo.finished p/apply undone",
		"undo.started p/archive",
		"undo.finished p/archive undone",
	}, trace(back.events))
	assert.Equal(t, "p\n├── archive (effect, undo)\n├── apply (effect, undo)\n"+
		"└── alert (effect, no undo: an alert can't be taken back, cleans up on failure)\n", pipeline.Describe(plan))
}

// Describe shows the reason, and so does DescribeSpec of the plan read back
// from the journal, which keeps it.
func TestNoUndo_DescribedAndJournaled(t *testing.T) {
	t.Parallel()

	var c calls

	plan := archivePlan(t, &c)
	want := "p\n" +
		"├── archive (effect, undo)\n" +
		"├── edit (effect, no undo: " + restoredWithArchive + ")\n" +
		"└── setting (ensure, no undo: " + restoredWithArchive + ")\n"
	assert.Equal(t, want, pipeline.Describe(plan))

	path := t.TempDir() + "/app.jsonl"

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	_, err = pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)
	require.NoError(t, j.Close())

	state, err := pipeline.Inspect(path)
	require.NoError(t, err)
	require.NotNil(t, state.Plan)
	assert.Equal(t, plan.Spec(), *state.Plan)
	assert.Equal(t, restoredWithArchive, state.Plan.Children[1].NoUndo)
	assert.Empty(t, state.Plan.Children[0].NoUndo)
	assert.Equal(t, want, pipeline.DescribeSpec(*state.Plan))
}

// The marker and its reason are settings, not part of the plan's shape:
// rewording the reason, or marking a step in a later build, does not strand
// a journal.
func TestNoUndo_LeavesTheFingerprintAlone(t *testing.T) {
	t.Parallel()

	var c calls

	plan := archivePlan(t, &c)
	reworded := mustPlan(t,
		pipeline.Effect("archive", undoable{c: &c, name: "archive"}),
		pipeline.Effect("edit", counted(&c, "edit", nil)).NoUndo("restored with the archive"),
		pipeline.Ensure("setting", counted(&c, "setting", nil)).NoUndo("restored with the archive"),
	)
	unmarked := mustPlan(t,
		pipeline.Effect("archive", undoable{c: &c, name: "archive"}),
		pipeline.Effect("edit", counted(&c, "edit", nil)),
		pipeline.Ensure("setting", counted(&c, "setting", nil)),
	)

	assert.Equal(t, plan.Fingerprint(), reworded.Fingerprint())
	assert.Equal(t, plan.Fingerprint(), unmarked.Fingerprint())

	// A journal run with one wording is rolled back with the other.
	j := pipeline.MemoryJournal()
	require.NoError(t, resumeOn(t, j, plan).err)
	require.NoError(t, resumeRollback(t, j, reworded, pipeline.WithStrictUndo()).err)
	assert.Equal(t, 1, c.get("undo archive"))
}

// NoUndo says that a step has nothing of its own to undo, because another
// step's Undo takes back its work. Here the archive's Undo restores the whole
// config, edit included, so a strict rollback lets edit through.
func ExampleStepNode_NoUndo() {
	config := map[string]string{"app.conf": "port=80"}

	var archived map[string]string

	archive := pipeline.StepFuncs{
		Run: func(context.Context, *pipeline.StepContext) error {
			archived = maps.Clone(config)

			return nil
		},
		Undo: func(_ context.Context, sc *pipeline.StepContext) error {
			sc.Info("restoring the config")

			config = maps.Clone(archived)

			return nil
		},
	}

	edit := func(context.Context, *pipeline.StepContext) error {
		config["app.conf"] = "port=8080"

		return nil
	}

	plan, err := pipeline.NewPlan("configure",
		pipeline.Effect("archive", archive.Step()),
		pipeline.Effect("edit", pipeline.StepFunc(edit)).NoUndo("the archive's Undo restores the config"),
	)
	if err != nil {
		fmt.Println(err)

		return
	}

	fmt.Print(pipeline.Describe(plan))

	journal := pipeline.MemoryJournal()

	if _, err := pipeline.Run(context.Background(), plan, journal); err != nil {
		fmt.Println(err)

		return
	}

	_, err = pipeline.Rollback(context.Background(), plan, journal,
		append(shown(), pipeline.WithStrictUndo())...)
	fmt.Println("error:", err)
	fmt.Println("app.conf:", config["app.conf"])

	// The rollback has passed, so edit is back at never started, with the
	// archive: the next run does both again.
	_, err = pipeline.Run(context.Background(), plan, journal)
	fmt.Println("error:", err)
	fmt.Println("app.conf:", config["app.conf"])

	// Output:
	// configure
	// ├── archive (effect, undo)
	// └── edit (effect, no undo: the archive's Undo restores the config)
	// ▶ configure (rollback)
	//     │ edit: [INFO] no undo: the archive's Undo restores the config
	//   ⊘ edit not undone — no-undo
	//     │ archive: [INFO] restoring the config
	//   ↶ archive undone
	// ✓ configure rolled back
	// error: <nil>
	// app.conf: port=80
	// error: <nil>
	// app.conf: port=8080
}

// A NoUndo step relies on the step whose Undo takes its work back having
// run. One that its Check found done on the first attempt was never run,
// so a rollback does not call its Undo: the rollback passes, and puts the
// marked step back at never started, with its work still in place.
func TestRollback_NoUndoReliesOnTheCoveringStepHavingRun(t *testing.T) {
	t.Parallel()

	var c calls

	archive := pipeline.StepFuncs{
		Check: func(context.Context, *pipeline.StepContext) (bool, error) { return true, nil },
		Run: func(context.Context, *pipeline.StepContext) error {
			c.add("archive")

			return nil
		},
		Undo: func(context.Context, *pipeline.StepContext) error {
			c.add("archive.undo")

			return nil
		},
	}.Step()

	plan := mustPlan(t,
		pipeline.Effect("archive", archive),
		pipeline.Effect("edit", counted(&c, "edit", nil)).NoUndo(restoredWithArchive),
	)
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)
	assert.Zero(t, c.get("archive"), "Check found it done")
	assert.Equal(t, 1, c.get("edit"))

	_, err = pipeline.Rollback(t.Context(), plan, j)
	require.NoError(t, err, "the rollback passes")
	assert.Zero(t, c.get("archive.undo"), "nothing restored the archive")

	st, err := j.State()
	require.NoError(t, err)
	assert.Equal(t, pipeline.StatusNotReached, st.Element("p/edit").Status, "yet the edit is back at never started")
	assert.False(t, st.Element("p/edit").RunCalled)

	// The next run does the edit again, over the edit already in place.
	_, err = pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)
	assert.Equal(t, 2, c.get("edit"))
	assert.Zero(t, c.get("archive"))
}
