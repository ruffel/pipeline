package pipeline_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// journalOf numbers events the way a journal would.
func journalOf(events ...pipeline.Event) []pipeline.Event {
	for i := range events {
		events[i].V = pipeline.SchemaVersion
		events[i].Seq = int64(i + 1)
	}

	return events
}

func replay(t *testing.T, events ...pipeline.Event) *pipeline.State {
	t.Helper()

	s, err := pipeline.Replay(journalOf(events...))
	require.NoError(t, err)

	return s
}

func started(run, path string) pipeline.Event {
	return pipeline.Event{Kind: pipeline.EventStepStarted, Run: run, Path: path}
}

// running records that Run was called, in attempt r1.
func running(path string) pipeline.Event {
	return pipeline.Event{Kind: pipeline.EventStepRunning, Run: "r1", Path: path}
}

func finished(run, path string, o pipeline.Outcome, r pipeline.Reason) pipeline.Event {
	return pipeline.Event{Kind: pipeline.EventStepFinished, Run: run, Path: path, Outcome: o, Reason: r}
}

func runStarted(run string, attempt int) pipeline.Event {
	return pipeline.Event{Kind: pipeline.EventRunStarted, Run: run, Attempt: attempt}
}

func runFinished(run string, o pipeline.Outcome) pipeline.Event {
	return pipeline.Event{Kind: pipeline.EventRunFinished, Run: run, Outcome: o}
}

// Nothing writes group.reset now, but the journals of v0.11 and earlier have
// it, for a group whose failure handler put it back: all that ran beneath the
// group is forgotten, but for an irreversible step, which nothing takes back.
func TestReplay_AGroupResetOfAnOlderJournal(t *testing.T) {
	t.Parallel()

	first := runStarted("r1", 1)
	first.Plan = &pipeline.NodeSpec{Name: "p", Path: "p", Kind: pipeline.KindGroup, Children: []pipeline.NodeSpec{{
		Name: "node", Path: "p/node", Kind: pipeline.KindGroup, Recovers: true,
		Children: []pipeline.NodeSpec{
			{Name: "format", Path: "p/node/format", Kind: pipeline.KindEffect, Irreversible: true},
			{Name: "apply", Path: "p/node/apply", Kind: pipeline.KindEffect, Undo: true},
		},
		OnFailure: &pipeline.NodeSpec{Name: "restore", Path: "p/node/restore", Kind: pipeline.KindEffect},
	}}}

	s := replay(t, first,
		pipeline.Event{Kind: pipeline.EventGroupStarted, Run: "r1", Path: "p/node", Order: []string{"apply", "format"}},
		started("r1", "p/node/apply"),
		running("p/node/apply"),
		pipeline.Event{Kind: pipeline.EventValue, Run: "r1", Path: "p/node/apply", Key: "k", Value: json.RawMessage(`1`)},
		pipeline.Event{Kind: pipeline.EventItem, Run: "r1", Path: "p/node/apply", Item: "h", ItemStatus: pipeline.ItemPassed},
		pipeline.Event{Kind: pipeline.EventWarning, Run: "r1", Path: "p/node/apply", Message: "slow"},
		finished("r1", "p/node/apply", pipeline.OutcomePassed, ""),
		started("r1", "p/node/format"),
		running("p/node/format"),
		finished("r1", "p/node/format", pipeline.OutcomeFailed, ""),
		pipeline.Event{Kind: pipeline.EventGroupReset, Run: "r1", Path: "p/node"},
		started("r1", "p/node/restore"),
		running("p/node/restore"),
		finished("r1", "p/node/restore", pipeline.OutcomePassed, ""),
	)

	assert.Equal(t, pipeline.ElementState{Status: pipeline.StatusNotReached}, s.Element("p/node/apply"))
	assert.Empty(t, s.Values("p/node/apply"))
	assert.Empty(t, s.Items("p/node/apply"))
	assert.Empty(t, s.Warnings())
	assert.Nil(t, s.Order("p/node"))
	assert.Equal(t, pipeline.StatusPassed, s.Element("p/node/restore").Status)
	assert.Equal(t, "p/node/format", s.Next().PointOfNoReturn)
}

func TestSplitAttempts_GroupsEventsByRunInTheOrderRunsAppear(t *testing.T) {
	t.Parallel()

	assert.Empty(t, pipeline.SplitAttempts(nil))

	ev := func(seq int64, run string) pipeline.Event {
		return pipeline.Event{Seq: seq, Run: run}
	}

	events := []pipeline.Event{ev(1, "b"), ev(2, "b"), ev(3, "a"), ev(4, "c"), ev(5, "a")}

	assert.Equal(t, [][]pipeline.Event{
		{ev(1, "b"), ev(2, "b")},
		{ev(3, "a"), ev(5, "a")},
		{ev(4, "c")},
	}, pipeline.SplitAttempts(events))
}

func TestReplay_EmptyJournal(t *testing.T) {
	t.Parallel()

	s := replay(t)
	assert.Empty(t, s.Attempts)
	assert.Equal(t, pipeline.SituationNothingRun, s.Next().Situation)
	assert.Equal(t, pipeline.ElementState{Status: pipeline.StatusNotReached}, s.Element("p/a"))
}

func TestReplay_StepLifecycle(t *testing.T) {
	t.Parallel()

	s := replay(t,
		runStarted("r1", 1),
		started("r1", "p/checked-done"),
		finished("r1", "p/checked-done", pipeline.OutcomeSkipped, pipeline.ReasonDone),
		started("r1", "p/ran"),
		running("p/ran"),
		finished("r1", "p/ran", pipeline.OutcomePassed, ""),
		started("r1", "p/crashed"),
		running("p/crashed"),
	)

	assert.Equal(t, pipeline.ElementState{
		Status: pipeline.StatusSkipped, Reason: pipeline.ReasonDone, Run: "r1", Done: true,
	}, s.Element("p/checked-done"), "Check said done, so Run was never called")
	assert.Equal(t, pipeline.ElementState{
		Status: pipeline.StatusPassed, Run: "r1", Done: true, RunCalled: true,
	}, s.Element("p/ran"))
	assert.Equal(t, pipeline.ElementState{
		Status: pipeline.StatusStarted, Run: "r1", RunCalled: true,
	}, s.Element("p/crashed"), "interrupted part-way through Run")
	assert.Equal(t, pipeline.StatusNotReached, s.Element("p/never").Status)
	assert.Equal(t, pipeline.SituationResume, s.Next().Situation, "the attempt never finished")
}

func TestReplay_LaterAttemptsUpdateEarlierOutcomes(t *testing.T) {
	t.Parallel()

	failure := &pipeline.ErrorInfo{Kind: pipeline.ErrorPlain, Message: "boom"}

	s := replay(t,
		runStarted("r1", 1),
		started("r1", "p/a"), running("p/a"), finished("r1", "p/a", pipeline.OutcomePassed, ""),
		started("r1", "p/b"), running("p/b"),
		pipeline.Event{Kind: pipeline.EventStepFinished, Run: "r1", Path: "p/b", Outcome: pipeline.OutcomeFailed, Error: failure},
		runFinished("r1", pipeline.OutcomeFailed),
		runStarted("r2", 2),
		started("r2", "p/a"), finished("r2", "p/a", pipeline.OutcomeSkipped, pipeline.ReasonEarlierAttempt),
		started("r2", "p/b"),
	)

	a := s.Element("p/a")
	assert.Equal(t, pipeline.StatusSkipped, a.Status)
	assert.True(t, a.Done, "skipped as already done keeps it done")
	assert.True(t, a.RunCalled, "Run was called in an earlier attempt")
	assert.Equal(t, "r2", a.Run)

	b := s.Element("p/b")
	assert.Equal(t, pipeline.StatusStarted, b.Status)
	assert.Nil(t, b.Error, "a new start clears the old error")
	assert.True(t, b.RunCalled)

	require.Len(t, s.Attempts, 2)
	assert.Equal(t, pipeline.OutcomeFailed, s.Attempts[0].Outcome)
	assert.Empty(t, s.Attempts[1].Outcome)
}

func TestReplay_FailureClearsDone(t *testing.T) {
	t.Parallel()

	s := replay(t,
		runStarted("r1", 1),
		started("r1", "p/a"), finished("r1", "p/a", pipeline.OutcomePassed, ""),
		runStarted("r2", 2),
		started("r2", "p/a"), finished("r2", "p/a", pipeline.OutcomeFailed, ""),
	)

	assert.False(t, s.Element("p/a").Done)
}

func TestReplay_SkippedBecauseAStepSkippedTheRunKeepsDoneAsItWas(t *testing.T) {
	t.Parallel()

	s := replay(t,
		runStarted("r1", 1),
		finished("r1", "p/a", pipeline.OutcomeSkipped, pipeline.ReasonRunSkipped),
	)

	el := s.Element("p/a")
	assert.Equal(t, pipeline.StatusSkipped, el.Status)
	assert.False(t, el.Done)
}

func TestReplay_NextFollowsTheLatestAttempt(t *testing.T) {
	t.Parallel()

	for outcome, want := range map[pipeline.Outcome]pipeline.Situation{
		pipeline.OutcomePassed:    pipeline.SituationFinished,
		pipeline.OutcomeFailed:    pipeline.SituationResume,
		pipeline.OutcomeStopped:   pipeline.SituationResume,
		pipeline.OutcomeCancelled: pipeline.SituationResume,
	} {
		s := replay(t, runStarted("r1", 1), runFinished("r1", outcome))
		assert.Equal(t, want, s.Next().Situation, outcome)
	}
}

func TestReplay_AttemptsAndPlan(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC)
	plan := &pipeline.NodeSpec{Name: "p", Path: "p", Kind: pipeline.KindGroup}

	s := replay(t,
		pipeline.Event{
			Kind: pipeline.EventRunStarted, Run: "r1", Attempt: 1, TS: t0, Plan: plan,
			Fingerprint: "sha256:abc",
		},
		pipeline.Event{Kind: pipeline.EventRunFinished, Run: "r1", TS: t0.Add(time.Minute), Outcome: pipeline.OutcomePassed},
	)

	assert.Equal(t, plan, s.Plan)
	assert.Equal(t, "sha256:abc", s.Fingerprint)
	assert.Equal(t, []pipeline.AttemptState{{
		Run: "r1", Attempt: 1, Seq: 1, Started: t0, Finished: t0.Add(time.Minute), Outcome: pipeline.OutcomePassed,
	}}, s.Attempts)
	assert.Equal(t, int64(2), s.LastSeq)
}

func TestReplay_ValuesAndItemsKeepTheLatest(t *testing.T) {
	t.Parallel()

	s := replay(t,
		runStarted("r1", 1),
		pipeline.Event{Kind: pipeline.EventValue, Run: "r1", Path: "p/backup", Key: "dir", Value: json.RawMessage(`"/old"`)},
		pipeline.Event{Kind: pipeline.EventItem, Run: "r1", Path: "p/stage", Item: "node7", ItemStatus: pipeline.ItemFailed, Message: "timeout"},
		pipeline.Event{Kind: pipeline.EventItem, Run: "r1", Path: "p/stage", Item: "node8", ItemStatus: pipeline.ItemPassed},
		runStarted("r2", 2),
		pipeline.Event{Kind: pipeline.EventValue, Run: "r2", Path: "p/backup", Key: "dir", Value: json.RawMessage(`"/new"`)},
		pipeline.Event{Kind: pipeline.EventItem, Run: "r2", Path: "p/stage", Item: "node7", ItemStatus: pipeline.ItemPassed},
	)

	v, ok := s.Value("p/backup", "dir")
	require.True(t, ok)
	assert.JSONEq(t, `"/new"`, string(v))

	_, ok = s.Value("p/backup", "missing")
	assert.False(t, ok)

	items := s.Items("p/stage")
	assert.Equal(t, map[string]pipeline.ItemState{
		"node7": {Status: pipeline.ItemPassed, Run: "r2"},
		"node8": {Status: pipeline.ItemPassed, Run: "r1"},
	}, items)

	delete(items, "node7")
	assert.Len(t, s.Items("p/stage"), 2, "Items returns a copy")
}

func TestReplay_BestEffortEventsChangeNoState(t *testing.T) {
	t.Parallel()

	s := replay(t,
		runStarted("r1", 1),
		pipeline.Event{Kind: pipeline.EventOutput, Run: "r1", Path: "p/a", Line: "x"},
		pipeline.Event{Kind: pipeline.EventProgress, Run: "r1", Path: "p/a", Key: "k", Current: 1, Total: 2},
		pipeline.Event{Kind: pipeline.EventMessage, Run: "r1", Path: "p/a", Level: "warn", Message: "w"},
		pipeline.Event{Kind: pipeline.EventCustom, Run: "r1", Path: "p/a", Type: "x.y", Data: json.RawMessage(`{}`)},
		pipeline.Event{Kind: pipeline.EventStepRetry, Run: "r1", Path: "p/a", Try: 1},
	)

	assert.Equal(t, pipeline.StatusNotReached, s.Element("p/a").Status)
}

func TestReplay_RefusesBadJournals(t *testing.T) {
	t.Parallel()

	_, err := pipeline.Replay([]pipeline.Event{{V: pipeline.SchemaVersion + 1, Seq: 1, Kind: pipeline.EventRunStarted}})
	require.ErrorContains(t, err, fmt.Sprintf("schema version %d is newer", pipeline.SchemaVersion+1))
	require.ErrorIs(t, err, pipeline.ErrJournalTooNew)

	_, err = pipeline.Replay([]pipeline.Event{
		{V: 1, Seq: 2, Kind: pipeline.EventRunStarted},
		{V: 1, Seq: 2, Kind: pipeline.EventRunFinished},
	})
	require.ErrorContains(t, err, "sequence numbers must increase")
}

func TestEventKind_Durable(t *testing.T) {
	t.Parallel()

	for _, k := range []pipeline.EventKind{
		pipeline.EventRunStarted, pipeline.EventRunFinished, pipeline.EventGroupStarted, pipeline.EventGroupFinished,
		pipeline.EventStepStarted, pipeline.EventStepRunning, pipeline.EventStepFinished, pipeline.EventValue, pipeline.EventItem, pipeline.EventTargets,
		"some.future.kind",
	} {
		assert.True(t, k.Durable(), k)
	}

	for _, k := range []pipeline.EventKind{
		pipeline.EventOutput, pipeline.EventProgress, pipeline.EventMessage, pipeline.EventCustom, pipeline.EventStepRetry,
	} {
		assert.False(t, k.Durable(), k)
	}
}

// The plan's root has a state like any group's, taken from its attempts.
func TestState_TheRootFollowsItsAttempts(t *testing.T) {
	t.Parallel()

	var c calls

	fails := true
	plan := mustPlan(t,
		pipeline.Effect("a", undoable{c: &c, name: "a"}),
		pipeline.Effect("b", undoable{c: &c, name: "b", runFails: &fails}),
	)
	j := pipeline.MemoryJournal()

	assert.Equal(t, pipeline.StatusNotReached, state(t, j).Element("p").Status)

	require.Error(t, resumeOn(t, j, plan).err)

	root := state(t, j).Element("p")
	assert.Equal(t, pipeline.StatusFailed, root.Status)
	assert.False(t, root.Done)
	require.NotNil(t, root.Error)
	assert.Contains(t, root.Error.Message, "b failed")

	fails = false

	require.NoError(t, resumeOn(t, j, plan).err)

	root = state(t, j).Element("p")
	assert.Equal(t, pipeline.StatusPassed, root.Status)
	assert.True(t, root.Done)
	assert.Nil(t, root.Error)
}

// A run that crashed leaves its root started, like the step it was in.
func TestState_TheRootOfACrashedRunIsStarted(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t, pipeline.Effect("a", undoable{c: &c, name: "a"}))
	crash := pipelinetest.CrashAfter("p/a", pipelinetest.Running)

	_, err := pipeline.Run(t.Context(), plan, crash.Journal)
	require.ErrorIs(t, err, pipelinetest.ErrCrashed)

	assert.Equal(t, pipeline.StatusStarted, state(t, crash.Journal).Element("p").Status)
}

// An Undo that fails shows on its step, which keeps the outcome of its Run.
func TestState_AFailedUndoShowsOnItsStep(t *testing.T) {
	t.Parallel()

	var c calls

	fails := true
	plan := mustPlan(t,
		pipeline.Effect("a", undoable{c: &c, name: "a"}),
		pipeline.Effect("b", undoable{c: &c, name: "b", undoFails: &fails}),
	)
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)
	assert.Nil(t, state(t, j).Element("p/b").UndoError)

	require.Error(t, resumeRollback(t, j, plan).err)

	b := state(t, j).Element("p/b")
	assert.Equal(t, pipeline.StatusPassed, b.Status, "the step is still done")
	assert.True(t, b.Done)
	require.NotNil(t, b.UndoError)
	assert.Contains(t, b.UndoError.Message, "undo b failed")
	assert.Nil(t, state(t, j).Element("p/a").UndoError)

	fails = false

	require.NoError(t, resumeRollback(t, j, plan).err)

	b = state(t, j).Element("p/b")
	assert.Equal(t, pipeline.StatusNotReached, b.Status)
	assert.Nil(t, b.UndoError)
}

// After a rollback that undid everything, nothing reads as done: not the
// groups around the steps, the plan, nor what Observe steps once read.
func TestState_AfterAFullRollbackNothingIsReached(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t,
		pipeline.Group("pre", pipeline.Observe("look", noop())),
		pipeline.Group("g",
			pipeline.Effect("a", undoable{c: &c, name: "a"}),
			pipeline.Effect("b", undoable{c: &c, name: "b"}),
		),
		pipeline.Observe("verify", noop()),
	)
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)
	require.NoError(t, resumeRollback(t, j, plan).err)

	s := state(t, j)

	for _, path := range []string{"p", "p/pre", "p/pre/look", "p/g", "p/g/a", "p/g/b", "p/verify"} {
		el := s.Element(path)
		assert.Equal(t, pipeline.StatusNotReached, el.Status, path)
		assert.False(t, el.Done, path)
	}

	// And a run does it all again.
	require.NoError(t, resumeOn(t, j, plan).err)
	assert.Equal(t, pipeline.StatusPassed, state(t, j).Element("p/g").Status)
	assert.Equal(t, 2, c.get("a"))
}

// A group that failed, and whose steps a rollback undid, no longer reads as
// failed.
func TestState_ARolledBackFailureIsNotReached(t *testing.T) {
	t.Parallel()

	var c calls

	fails := true
	plan := mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("a", undoable{c: &c, name: "a"}),
			pipeline.Effect("b", undoable{c: &c, name: "b", runFails: &fails}),
		),
	)
	j := pipeline.MemoryJournal()

	require.Error(t, resumeOn(t, j, plan).err)
	require.NoError(t, resumeRollback(t, j, plan).err)

	g := state(t, j).Element("p/g")
	assert.Equal(t, pipeline.StatusNotReached, g.Status)
	assert.Nil(t, g.Error)
	assert.Equal(t, pipeline.StatusNotReached, state(t, j).Element("p").Status)
}

// A step a rollback could not undo keeps its outcome, so the groups around
// it are part-way: started, and not done.
func TestState_APartialRollbackLeavesItsGroupsStarted(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t,
		pipeline.Group("pre", pipeline.Observe("look", noop())),
		pipeline.Group("g",
			pipeline.Effect("kept", noop()).NoUndo("nothing to undo"),
			pipeline.Effect("a", undoable{c: &c, name: "a"}),
		),
		pipeline.Group("h", pipeline.Effect("b", undoable{c: &c, name: "b"})),
	)
	j := pipeline.MemoryJournal()

	require.NoError(t, resumeOn(t, j, plan).err)
	require.NoError(t, resumeRollback(t, j, plan).err)

	// A rollback that passes leaves a step done only in a journal of v0.11 or
	// earlier, which recorded one with no Undo and no reason as this does.
	events, err := j.Events()
	require.NoError(t, err)

	s, err := pipeline.Replay(noundo10Unmarked(events, 1))
	require.NoError(t, err)

	assert.Equal(t, pipeline.StatusPassed, s.Element("p/g/kept").Status)
	assert.Equal(t, pipeline.StatusNotReached, s.Element("p/g/a").Status)

	for _, path := range []string{"p", "p/g"} {
		el := s.Element(path)
		assert.Equal(t, pipeline.StatusStarted, el.Status, path)
		assert.False(t, el.Done, path)
		assert.Nil(t, el.Error, path)
	}

	assert.Equal(t, pipeline.StatusNotReached, s.Element("p/h").Status)
	assert.Equal(t, pipeline.StatusPassed, s.Element("p/pre/look").Status, "an observation beside work that is still done is kept")
}
