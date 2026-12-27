package pipeline_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noundo10Version returns the schema version an attempt's events were
// written as, which is one for the whole attempt.
func noundo10Version(t *testing.T, events []pipeline.Event) int {
	t.Helper()

	require.NotEmpty(t, events)

	for _, e := range events {
		require.Equal(t, events[0].V, e.V, "an attempt is written as one version")
	}

	return events[0].V
}

// noundo10Unmarked rewrites events as a release before v0.10.0 wrote them:
// with no noUndo on undo.finished, and at the version the attempt needed
// without it.
func noundo10Unmarked(events []pipeline.Event, version int) []pipeline.Event {
	out := make([]pipeline.Event, len(events))

	for i, e := range events {
		e.NoUndo = ""
		e.V = min(e.V, version)
		out[i] = e
	}

	return out
}

// The case the marker is for: run, roll back, run. The archive's Undo
// restored the files the edit changed, so the second run does the edit
// again, as it does the archive. With or without WithStrictUndo, which only
// decides whether the rollback is let through.
func TestRollback_ANoUndoStepIsDoneAgainOnceItsRollbackPasses(t *testing.T) {
	t.Parallel()

	for name, opts := range map[string][]pipeline.Option{
		"strict":     {pipeline.WithStrictUndo()},
		"not strict": nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var c calls

			plan := archivePlan(t, &c)
			j := pipeline.MemoryJournal()

			require.NoError(t, resumeOn(t, j, plan).err)
			require.NoError(t, resumeRollback(t, j, plan, opts...).err)

			again := resumeOn(t, j, plan)
			require.NoError(t, again.err)
			assert.Equal(t, 2, c.get("archive"))
			assert.Equal(t, 2, c.get("edit"), "the archive's Undo took the edit back, so it is done again")
			assert.Contains(t, trace(again.events), "step.running p/edit")
			assert.NotContains(t, trace(again.events), "step.finished p/edit skipped/earlier-attempt")

			// The journal now has what the second run did, and a rollback
			// takes all of it back again.
			back := resumeRollback(t, j, plan, opts...)
			require.NoError(t, back.err)
			assert.Equal(t, 2, c.get("undo archive"))
		})
	}
}

// After the rollback has passed, nothing it reached is left to roll back:
// another Rollback is refused, where it used to reach the marked steps again
// and pass having undone nothing.
func TestRollback_NothingIsLeftOnceANoUndoStepIsBackAtNeverStarted(t *testing.T) {
	t.Parallel()

	var c calls

	plan := archivePlan(t, &c)
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)
	require.NoError(t, resumeRollback(t, j, plan, pipeline.WithStrictUndo()).err)

	again := resumeRollback(t, j, plan, pipeline.WithStrictUndo())
	require.ErrorIs(t, again.err, pipeline.ErrNothingToRollBack)
	assert.Empty(t, again.events)
}

// A step with no Undo and no marker is as it was: the rollback leaves it
// done, the next run skips it, and every later rollback reaches it again.
func TestRollback_AnUnmarkedStepWithNoUndoStaysDone(t *testing.T) {
	t.Parallel()

	var c calls

	plan := archivePlan(t, &c, pipeline.Effect("notify", counted(&c, "notify", nil)))
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)

	back := resumeRollback(t, j, plan)
	require.NoError(t, back.err)

	for _, e := range back.events {
		if e.Kind == pipeline.EventUndoFinished && e.Path == "p/notify" {
			assert.Empty(t, e.NoUndo)
			assert.Equal(t, pipeline.ReasonNoUndo, e.Reason)
		}
	}

	st := stateOf(t, j)
	assert.Equal(t, pipeline.StatusPassed, st.Element("p/notify").Status)
	assert.True(t, st.Element("p/notify").RunCalled)
	assert.Equal(t, pipeline.StatusNotReached, st.Element("p/edit").Status)
	assert.Equal(t, pipeline.StatusStarted, st.Element("p").Status, "notify's work still stands")

	require.NoError(t, resumeOn(t, j, plan).err)
	assert.Equal(t, 1, c.get("notify"))
	assert.Equal(t, 2, c.get("edit"))

	assert.Equal(t, []string{
		"undo.finished p/notify skipped/no-undo",
		"undo.finished p/setting skipped/no-undo",
		"undo.finished p/edit skipped/no-undo",
		"undo.started p/archive",
		"undo.finished p/archive undone",
	}, trace(resumeRollback(t, j, plan).events))
}

// A rollback that fails part-way leaves a marked step as it was, since the
// Undo that takes its work back has not passed, and Run is refused until a
// rollback does. The rollback that finishes the job reaches the step again,
// and it is once that one passes that the step goes back to never started.
func TestRollback_ANoUndoStepIsLeftAsItWasUntilTheRollbackPasses(t *testing.T) {
	t.Parallel()

	var c calls

	fails := true
	plan := mustPlan(t,
		pipeline.Effect("archive", undoable{c: &c, name: "archive", undoFails: &fails}),
		pipeline.Effect("edit", counted(&c, "edit", nil)).NoUndo(restoredWithArchive),
	)
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)

	back := resumeRollback(t, j, plan, pipeline.WithStrictUndo())
	require.Error(t, back.err)
	assert.Equal(t, 4, noundo10Version(t, back.events))

	st := stateOf(t, j)
	assert.Equal(t, pipeline.StatusPassed, st.Element("p/edit").Status)
	assert.True(t, st.Element("p/edit").Done)
	assert.True(t, st.Element("p/edit").RunCalled)
	assert.Equal(t, pipeline.StatusPassed, st.Element("p").Status)

	require.ErrorIs(t, resumeOn(t, j, plan).err, pipeline.ErrRollbackUnfinished)

	fails = false

	finish := resumeRollback(t, j, plan, pipeline.WithStrictUndo())
	require.NoError(t, finish.err)
	assert.Equal(t, []string{
		"undo.finished p/edit skipped/no-undo",
		"undo.started p/archive",
		"undo.finished p/archive undone",
	}, trace(finish.events))
	assert.Equal(t, pipeline.StatusNotReached, stateOf(t, j).Element("p/edit").Status)

	require.NoError(t, resumeOn(t, j, plan).err)
	assert.Equal(t, 2, c.get("edit"))
}

// A rollback with no run.finished, cut off by a crash or still running, has
// not passed, and leaves a marked step that it reached as it was.
func TestReplay_AnUnfinishedRollbackLeavesANoUndoStepAsItWas(t *testing.T) {
	t.Parallel()

	var c calls

	plan := archivePlan(t, &c)
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)
	require.NoError(t, resumeRollback(t, j, plan).err)

	events, err := j.Events()
	require.NoError(t, err)

	for i, e := range slices.Backward(events) {
		if e.Kind == pipeline.EventRunFinished {
			events = events[:i]

			break
		}
	}

	st, err := pipeline.Replay(events)
	require.NoError(t, err)
	assert.Empty(t, st.Attempts[1].Outcome)
	assert.Equal(t, pipeline.StatusPassed, st.Element("p/edit").Status)
	assert.True(t, st.Element("p/edit").RunCalled)
	assert.Equal(t, pipeline.StatusNotReached, st.Element("p/archive").Status, "the archive was undone")
}

// In a group, the marked step going back to never started takes the group
// with it, once nothing else in it stands: the next run enters the group
// and does all of it again. A step with no Undo and no marker keeps its
// group part-way through.
func TestRollback_AGroupGoesBackToNeverStartedWithItsNoUndoSteps(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t,
		pipeline.Group("config",
			pipeline.Effect("archive", undoable{c: &c, name: "archive"}),
			pipeline.Effect("edit", counted(&c, "edit", nil)).NoUndo(restoredWithArchive),
		),
		pipeline.Group("notify",
			pipeline.Effect("prepare", undoable{c: &c, name: "prepare"}),
			pipeline.Effect("send", counted(&c, "send", nil)),
		),
	)
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)
	require.NoError(t, resumeRollback(t, j, plan).err)

	st := stateOf(t, j)
	assert.Equal(t, pipeline.ElementState{Status: pipeline.StatusNotReached}, st.Element("p/config"))
	assert.Equal(t, pipeline.ElementState{Status: pipeline.StatusNotReached}, st.Element("p/config/edit"))
	assert.Equal(t, pipeline.StatusStarted, st.Element("p/notify").Status, "send still stands")
	assert.Equal(t, pipeline.StatusPassed, st.Element("p/notify/send").Status)

	again := resumeOn(t, j, plan)
	require.NoError(t, again.err)
	assert.Contains(t, trace(again.events), "group.started p/config")
	assert.Equal(t, 2, c.get("archive"))
	assert.Equal(t, 2, c.get("edit"))
	assert.Equal(t, 1, c.get("send"))
}

// A marked step that a change of plan removed is not reached, so it keeps
// its record, and the rollback is written as the version it needs without
// it.
func TestRollback_ARemovedNoUndoStepKeepsItsRecord(t *testing.T) {
	t.Parallel()

	var c calls

	j := pipeline.MemoryJournal()
	require.NoError(t, resumeOn(t, j, archivePlan(t, &c)).err)

	after := mustPlan(t, pipeline.Effect("archive", undoable{c: &c, name: "archive"}))

	back := resumeRollback(t, j, after, pipeline.WithPlanChange(), pipeline.WithStrictUndo())
	require.NoError(t, back.err)
	assert.Equal(t, 1, noundo10Version(t, back.events))

	st := stateOf(t, j)
	assert.Equal(t, pipeline.StatusPassed, st.Element("p/edit").Status)
	assert.Len(t, st.Removed, 2)
}

// Only a rollback with a marked step to reach is written as version 4,
// which a release before it refuses. Every other attempt keeps the version
// it had, so an older release can still read a journal that has none.
func TestRollback_OnlyARollbackThatReachesANoUndoStepIsWrittenAsVersion4(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 4, pipeline.SchemaVersion)

	var c calls

	// The run is version 1; the rollback that reaches edit, 4.
	plan := archivePlan(t, &c)
	j := pipeline.MemoryJournal()
	assert.Equal(t, 1, noundo10Version(t, resumeOn(t, j, plan).events))
	assert.Equal(t, 4, noundo10Version(t, resumeRollback(t, j, plan).events))
	assert.Equal(t, 1, noundo10Version(t, resumeOn(t, j, plan).events), "a run after it")

	// A rollback of a plan with no marked step.
	plain := mustPlan(t,
		pipeline.Effect("archive", undoable{c: &c, name: "archive"}),
		pipeline.Effect("notify", counted(&c, "notify", nil)),
	)
	j = pipeline.MemoryJournal()
	require.NoError(t, resumeOn(t, j, plain).err)
	assert.Equal(t, 1, noundo10Version(t, resumeRollback(t, j, plain).events))

	// A rollback that does not reach the marked step, whose Run was never
	// called: the run failed before it.
	fails := true
	early := mustPlan(t,
		pipeline.Effect("archive", undoable{c: &c, name: "archive", runFails: &fails}),
		pipeline.Effect("edit", counted(&c, "edit", nil)).NoUndo(restoredWithArchive),
	)
	j = pipeline.MemoryJournal()
	require.Error(t, resumeOn(t, j, early).err)
	assert.Equal(t, 1, noundo10Version(t, resumeRollback(t, j, early).events))

	// A rollback that reaches it, of a plan that needs a newer version of
	// its own, is written as the newest.
	d := &datacenter{order: names("n1", "n2")}
	ordered := mustPlan(t, d.decide(),
		pipeline.Group("dc1",
			pipeline.Effect("n1", undoable{c: &c, name: "n1"}),
			pipeline.Effect("n2", counted(&c, "n2", nil)).NoUndo("n1's Undo restores n2 too"),
		).OrderFrom(orderAt("p/decide", "dc1")),
	)
	j = pipeline.MemoryJournal()
	assert.Equal(t, 3, noundo10Version(t, resumeOn(t, j, ordered).events))
	assert.Equal(t, 4, noundo10Version(t, resumeRollback(t, j, ordered).events))
}

// A journal a release before v0.10.0 wrote reads as that release read it.
// Its rollback recorded a marked step as any step with no Undo, so the step
// is still done after it, and the next run skips it, as it did then. A
// rollback by this release reaches the step once more, undoes nothing, and
// once it passes the step is back at never started.
func TestReplay_ARollbackWrittenBeforeTheResetLeavesANoUndoStepDone(t *testing.T) {
	t.Parallel()

	var c calls

	plan := archivePlan(t, &c)
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)
	require.NoError(t, resumeRollback(t, j, plan).err)

	events, err := j.Events()
	require.NoError(t, err)

	old := noundo10Unmarked(events, 1)

	st, err := pipeline.Replay(old)
	require.NoError(t, err)
	assert.Equal(t, pipeline.StatusPassed, st.Element("p/edit").Status)
	assert.True(t, st.Element("p/edit").Done)
	assert.True(t, st.Element("p/edit").RunCalled)
	assert.Equal(t, pipeline.StatusNotReached, st.Element("p/archive").Status)

	// The same journal as this release wrote it.
	st, err = pipeline.Replay(events)
	require.NoError(t, err)
	assert.Equal(t, pipeline.StatusNotReached, st.Element("p/edit").Status)
}

// Replay applies the reset from the journal alone: a rollback's
// undo.finished with noUndo, and its run.finished passed. A noUndo on an
// event of another attempt counts for nothing.
func TestReplay_ANoUndoStepGoesBackToNeverStartedAtThePassedRollback(t *testing.T) {
	t.Parallel()

	run := []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Run: "r1", Path: "p", Attempt: 1},
		started("r1", "p/edit"),
		running("p/edit"),
		{Kind: pipeline.EventValue, Run: "r1", Path: "p/edit", Key: "k", Value: []byte(`1`)},
		{Kind: pipeline.EventStepFinished, Run: "r1", Path: "p/edit", Outcome: pipeline.OutcomePassed},
		{Kind: pipeline.EventRunFinished, Run: "r1", Path: "p", Outcome: pipeline.OutcomePassed},
	}
	rollback := []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Run: "r2", Path: "p", Attempt: 2, Rollback: true},
		{
			Kind: pipeline.EventUndoFinished, Run: "r2", Path: "p/edit",
			Outcome: pipeline.OutcomeSkipped, Reason: pipeline.ReasonNoUndo, NoUndo: restoredWithArchive,
		},
	}
	passed := pipeline.Event{Kind: pipeline.EventRunFinished, Run: "r2", Path: "p", Outcome: pipeline.OutcomePassed}
	failed := pipeline.Event{Kind: pipeline.EventRunFinished, Run: "r2", Path: "p", Outcome: pipeline.OutcomeFailed}

	st := replay(t, append(append(append([]pipeline.Event{}, run...), rollback...), passed)...)
	assert.Equal(t, pipeline.ElementState{Status: pipeline.StatusNotReached}, st.Element("p/edit"))
	assert.Empty(t, st.Values("p/edit"))
	assert.Equal(t, pipeline.ElementState{Status: pipeline.StatusNotReached}, st.Element("p"))

	st = replay(t, append(append(append([]pipeline.Event{}, run...), rollback...), failed)...)
	assert.Equal(t, pipeline.StatusPassed, st.Element("p/edit").Status, "a rollback that failed")
	assert.NotEmpty(t, st.Values("p/edit"))

	// A noUndo on an event that is not the open rollback's.
	stray := rollback[1]
	stray.Run = "r1"
	st = replay(t, append(append([]pipeline.Event{}, run[:5]...), stray, run[5],
		rollback[0], passed)...)
	assert.Equal(t, pipeline.StatusPassed, st.Element("p/edit").Status)
}

// DescribeState says the rollback undid it, and now it has: every step is
// back at never started, and so is the plan.
func TestDescribeState_AfterARollbackThatPassedOverNoUndoSteps(t *testing.T) {
	t.Parallel()

	var c calls

	plan := archivePlan(t, &c)
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)
	require.NoError(t, resumeRollback(t, j, plan, pipeline.WithStrictUndo()).err)

	assert.Equal(t, `attempt 1  run       passed
attempt 2  rollback  passed

not-reached  p
not-reached  ├── archive
not-reached  ├── edit
not-reached  └── setting

next: run does again what the rollback undid
`, pipeline.DescribeState(stateOf(t, j)))
}

// errNoundo10Locked is what the archive's Undo fails with in the status test.
var errNoundo10Locked = errors.New("archive is locked")

// While the rollback has not passed, DescribeState shows the marked steps
// done, as they are.
func TestDescribeState_ARollbackThatFailedLeavesNoUndoStepsDone(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t,
		pipeline.Effect("archive", undoable{c: &c, name: "archive", undo: func(_ context.Context, _ *pipeline.StepContext) error {
			return errNoundo10Locked
		}}),
		pipeline.Effect("edit", counted(&c, "edit", nil)).NoUndo(restoredWithArchive),
	)
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)
	require.ErrorIs(t, resumeRollback(t, j, plan).err, errNoundo10Locked)

	assert.Equal(t, `attempt 1  run       passed
attempt 2  rollback  failed

passed       p
passed       ├── archive  (undo failed: archive is locked)
passed       └── edit

next: rollback again; run is refused until it passes
`, pipeline.DescribeState(stateOf(t, j)))
}
