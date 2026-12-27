package pipeline_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// next10Check checks what st.Next says, and that the last line of
// DescribeState says the same as line.
func next10Check(t *testing.T, st *pipeline.State, want pipeline.Next, line string) {
	t.Helper()

	assert.Equal(t, want, st.Next())

	text := cli.DescribeState(st)
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	assert.Equal(t, line, lines[len(lines)-1], text)
}

// next10Rollback rolls the journal back with plan, and checks that it is
// refused, or starts, as verdict says. One that starts records an attempt,
// whether or not its Undos pass.
func next10Rollback(t *testing.T, plan *pipeline.Plan, j *pipeline.Journal, verdict pipeline.RollbackVerdict, opts ...pipeline.Option) {
	t.Helper()

	before := len(next10State(t, j).Attempts)
	_, err := pipeline.Rollback(context.Background(), plan, j, opts...)

	switch verdict { //nolint:exhaustive // A live attempt is not rolled back here.
	case pipeline.RollbackUndoes:
		require.Len(t, next10State(t, j).Attempts, before+1, "the rollback started: %v", err)
	case pipeline.RollbackNothingToUndo:
		require.ErrorIs(t, err, pipeline.ErrNothingToRollBack)
	case pipeline.RollbackIrreversible:
		require.ErrorIs(t, err, pipeline.ErrIrreversible)
	case pipeline.RollbackRemoved:
		require.ErrorIs(t, err, pipeline.ErrPlanChanged)
	case pipeline.RollbackUndeclared:
		var refused *pipeline.NoUndoError

		require.ErrorAs(t, err, &refused)
		assert.Equal(t, next10State(t, j).Next().Undeclared, refused.Paths, "the two name the same steps, in the same order")
	default:
		t.Fatalf("no rollback to try for %q", verdict)
	}
}

// next10State returns the state of j.
func next10State(t *testing.T, j *pipeline.Journal) *pipeline.State {
	t.Helper()

	st, err := j.State()
	require.NoError(t, err)

	return st
}

// next10Undoable is a step with an Undo, that fails with err.
func next10Undoable(err error) pipeline.Step { return shownStep{runErr: err} }

func TestNext_NothingRun(t *testing.T) {
	t.Parallel()

	want := pipeline.Next{Situation: pipeline.SituationNothingRun, Rollback: pipeline.RollbackNothingToUndo}

	j := pipeline.MemoryJournal()
	next10Check(t, next10State(t, j), want, "nothing has run yet")
	next10Check(t, nil, want, "nothing has run yet")
	next10Rollback(t, mustPlan(t, pipeline.Effect("a", next10Undoable(nil))), j, pipeline.RollbackNothingToUndo)
}

// A run that passed has nothing to do, and a rollback undoes it, finds
// nothing to undo, or is refused.
func TestNext_Finished(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		elems []pipeline.Element
		want  pipeline.Next
		line  string
	}{
		{
			"rollback undoes it",
			[]pipeline.Element{pipeline.Effect("a", next10Undoable(nil))},
			pipeline.Next{Situation: pipeline.SituationFinished, Rollback: pipeline.RollbackUndoes},
			"next: nothing to do; rollback undoes it",
		},
		{
			"every step found done",
			[]pipeline.Element{pipeline.Effect("a", doneStep{})},
			pipeline.Next{Situation: pipeline.SituationFinished, Rollback: pipeline.RollbackNothingToUndo},
			"next: nothing to do, and nothing to roll back",
		},
		{
			"past the point of no return",
			[]pipeline.Element{
				pipeline.Effect("a", next10Undoable(nil)),
				pipeline.Effect("drop", pipeline.StepFunc(nothing)).Irreversible(),
			},
			pipeline.Next{Situation: pipeline.SituationFinished, Rollback: pipeline.RollbackIrreversible, PointOfNoReturn: "p/drop"},
			"next: nothing to do; rollback is refused: p/drop can't be undone",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			plan := mustPlan(t, tc.elems...)
			j := pipeline.MemoryJournal()

			_, err := pipeline.Run(context.Background(), plan, j)
			require.NoError(t, err)

			next10Check(t, next10State(t, j), tc.want, tc.line)
			next10Rollback(t, plan, j, tc.want.Rollback)
		})
	}
}

// A step that ran and that a change of plan removed with its Undo keeps a
// rollback from starting, and Next names it.
func TestNext_RemovedWithItsUndo(t *testing.T) {
	t.Parallel()

	before := mustPlan(t,
		pipeline.Effect("a", next10Undoable(nil)),
		pipeline.Effect("b", next10Undoable(nil)),
		pipeline.Effect("c", next10Undoable(errors.New("broken"))),
	)
	after := mustPlan(t, pipeline.Effect("a", next10Undoable(nil)))
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(context.Background(), before, j)
	require.Error(t, err)

	next10Check(t, next10State(t, j),
		pipeline.Next{Situation: pipeline.SituationResume, Rollback: pipeline.RollbackUndoes},
		"next: run resumes it, or rollback undoes it")

	_, err = pipeline.Run(context.Background(), after, j, pipeline.WithPlanChange())
	require.NoError(t, err)

	next10Check(t, next10State(t, j),
		pipeline.Next{Situation: pipeline.SituationFinished, Rollback: pipeline.RollbackRemoved, Removed: []string{"p/b", "p/c"}},
		"next: nothing to do; rollback is refused: p/b, p/c ran and were removed from the plan, with their Undo")
	next10Rollback(t, after, j, pipeline.RollbackRemoved, pipeline.WithPlanChange())
}

// A run that failed, was stopped or cancelled, or whose runner died, is
// resumed, whatever it was doing when it ended.
func TestNext_Resume(t *testing.T) {
	t.Parallel()

	undoes := pipeline.Next{Situation: pipeline.SituationResume, Rollback: pipeline.RollbackUndoes}

	for _, tc := range []struct {
		name string
		run  func(t *testing.T) (*pipeline.Plan, *pipeline.Journal)
		want pipeline.Next
		line string
	}{
		{"failed", next10Failed, undoes, "next: run resumes it, or rollback undoes it"},
		{
			"failed before any Run", func(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
				t.Helper()

				plan := mustPlan(t, pipeline.Effect("a", doneStep{checkErr: errors.New("no route")}))
				j := pipeline.MemoryJournal()
				_, _ = pipeline.Run(context.Background(), plan, j)

				return plan, j
			},
			pipeline.Next{Situation: pipeline.SituationResume, Rollback: pipeline.RollbackNothingToUndo},
			"next: run resumes it; there is nothing to roll back",
		},
		{
			"failed past the point of no return", func(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
				t.Helper()

				plan := mustPlan(t,
					pipeline.Effect("drop", pipeline.StepFunc(nothing)).Irreversible(),
					pipeline.Effect("b", next10Undoable(errors.New("broken"))),
				)
				j := pipeline.MemoryJournal()
				_, _ = pipeline.Run(context.Background(), plan, j)

				return plan, j
			},
			pipeline.Next{Situation: pipeline.SituationResume, Rollback: pipeline.RollbackIrreversible, PointOfNoReturn: "p/drop"},
			"next: run resumes it; rollback is refused: p/drop can't be undone",
		},
		{
			// Rollback has to name the steps in the order it would reach
			// them, which for an OrderFrom group is not the plan's.
			"failed after steps with no Undo", func(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
				t.Helper()

				order := pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
					return putValue(sc, "nodes", []string{"n2", "n1"})
				})
				plan := mustPlan(t,
					pipeline.Effect("decide", order).NoUndo("only a record"),
					pipeline.Group("nodes",
						pipeline.Effect("n1", pipeline.StepFunc(nothing)),
						pipeline.Ensure("n2", pipeline.StepFunc(nothing)),
					).OrderFrom(orderAt("p/decide", "nodes")),
					pipeline.Observe("look", pipeline.StepFunc(nothing)),
					pipeline.Effect("b", next10Undoable(errors.New("broken"))),
				)
				j := pipeline.MemoryJournal()
				_, _ = pipeline.Run(context.Background(), plan, j)

				return plan, j
			},
			pipeline.Next{
				Situation: pipeline.SituationResume, Rollback: pipeline.RollbackUndeclared,
				Undeclared: []string{"p/nodes/n1", "p/nodes/n2"},
			},
			"next: run resumes it; rollback is refused: p/nodes/n1, p/nodes/n2 have no Undo, and give no reason",
		},
		{"stopped", next10Stopped, undoes, "next: run resumes it, or rollback undoes it"},
		{"cancelled", next10Cancelled, undoes, "next: run resumes it, or rollback undoes it"},
		{"crashed", next10Crashed, undoes, "next: run resumes it, or rollback undoes it"},
		{"crashed while a stop drained a group", next10CrashedDraining, undoes, "next: run resumes it, or rollback undoes it"},
		{"crashed while waiting at a gate", next10CrashedWaiting, undoes, "next: run resumes it, or rollback undoes it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			plan, j := tc.run(t)

			next10Check(t, next10State(t, j), tc.want, tc.line)
			next10Rollback(t, plan, j, tc.want.Rollback)
		})
	}
}

func next10Failed(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
	t.Helper()

	plan := mustPlan(t,
		pipeline.Effect("a", next10Undoable(nil)),
		pipeline.Effect("b", next10Undoable(errors.New("broken"))),
	)
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(context.Background(), plan, j)
	require.Error(t, err)

	return plan, j
}

func next10Stopped(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
	t.Helper()

	plan := mustPlan(t,
		pipeline.Effect("a", next10Undoable(nil)),
		pipeline.Effect("b", next10Undoable(nil)),
	)
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(context.Background(), plan, j, pipeline.WithStopAfter("p/a"))
	require.ErrorIs(t, err, pipeline.ErrStopped)

	return plan, j
}

func next10Cancelled(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
	t.Helper()

	stopper := pipeline.NewStopper()
	plan := mustPlan(t,
		pipeline.Effect("a", next10Undoable(nil)),
		pipeline.Effect("b", pipeline.StepFunc(func(ctx context.Context, _ *pipeline.StepContext) error {
			stopper.Cancel("ops")
			<-ctx.Done()

			return ctx.Err()
		})).NoUndo("nothing to undo"),
	)
	j := pipeline.MemoryJournal()

	res, err := pipeline.Run(context.Background(), plan, j, pipeline.WithStopper(stopper))
	require.ErrorIs(t, err, pipeline.ErrStopped)
	require.Equal(t, pipeline.OutcomeCancelled, res.Outcome)

	return plan, j
}

func next10Crashed(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
	t.Helper()

	plan := mustPlan(t,
		pipeline.Effect("a", next10Undoable(nil)),
		pipeline.Effect("b", next10Undoable(nil)),
	)
	crash := pipelinetest.CrashAfter("p/b", pipelinetest.Running)

	_, err := pipeline.Run(context.Background(), plan, crash.Journal)
	require.Error(t, err)
	require.True(t, crash.Crashed())

	crash.Restart()

	return plan, crash.Journal
}

// next10CrashedDraining is a run whose runner died while a graceful stop
// waited for a DrainOnStop group: nothing is finishing the group.
func next10CrashedDraining(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
	t.Helper()

	stopper := pipeline.NewStopper()
	plan := mustPlan(t,
		pipeline.Group("batch",
			pipeline.Effect("a", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
				stopper.Stop("ops")

				return nil
			})).Timeout(time.Minute).NoUndo("nothing to undo"),
			pipeline.Effect("b", next10Undoable(nil)).Timeout(time.Minute),
		).DrainOnStop(),
		pipeline.Effect("after", next10Undoable(nil)),
	)
	crash := pipelinetest.CrashAfter("p/batch/b", pipelinetest.Running)

	_, err := pipeline.Run(context.Background(), plan, crash.Journal, pipeline.WithStopper(stopper))
	require.Error(t, err)
	require.True(t, crash.Crashed())

	crash.Restart()

	st := next10State(t, crash.Journal)
	require.Equal(t, []string{"p/batch"}, whileLive(st).Draining, "the stop was waiting for the group")

	return plan, crash.Journal
}

// next10CrashedWaiting is a run whose runner died while a gate waited: the
// gate is waiting for nothing.
func next10CrashedWaiting(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
	t.Helper()

	plan := mustPlan(t,
		pipeline.Effect("a", next10Undoable(nil)),
		pipeline.Gate("go", pipeline.GateOptions{Prompt: "Go?", Approvers: []pipeline.Approver{approves("ops", "alice")}}),
	)
	crash := pipelinetest.CrashAfter("p/go", pipelinetest.GateWaiting)

	_, err := pipeline.Run(context.Background(), plan, crash.Journal)
	require.Error(t, err)
	require.True(t, crash.Crashed())

	crash.Restart()

	st := next10State(t, crash.Journal)
	require.Len(t, whileLive(st).Gates, 1, "the gate was waiting")

	return plan, crash.Journal
}

// A rollback that passed has undone the work, and one that didn't has to
// be finished.
func TestNext_AfterARollback(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		run  func(t *testing.T) (*pipeline.Plan, *pipeline.Journal)
		want pipeline.Next
		line string
	}{
		{
			"passed", func(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
				t.Helper()

				return next10RolledBack(t, pipeline.Effect("a", next10Undoable(nil)))
			},
			pipeline.Next{Situation: pipeline.SituationRolledBack, Rollback: pipeline.RollbackNothingToUndo},
			"next: run does again what the rollback undid",
		},
		{
			"an Undo failed", func(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
				t.Helper()

				return next10RolledBack(t, pipeline.Effect("a", shownStep{undoErr: errors.New("busy")}))
			},
			pipeline.Next{Situation: pipeline.SituationFinishRollback, Rollback: pipeline.RollbackUndoes},
			"next: rollback again; run is refused until it passes",
		},
		{
			"crashed during an Undo", func(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
				t.Helper()

				return next10RollbackCrashed(t, pipelinetest.UndoStarted)
			},
			pipeline.Next{Situation: pipeline.SituationFinishRollback, Rollback: pipeline.RollbackUndoes},
			"next: rollback again; run is refused until it passes",
		},
		{
			// Every step is undone, but the rollback has not passed: it is
			// carried on with all the same, so that it can.
			"crashed after its last Undo", func(t *testing.T) (*pipeline.Plan, *pipeline.Journal) {
				t.Helper()

				return next10RollbackCrashed(t, pipelinetest.UndoFinished)
			},
			pipeline.Next{Situation: pipeline.SituationFinishRollback, Rollback: pipeline.RollbackUndoes},
			"next: rollback again; run is refused until it passes",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			plan, j := tc.run(t)
			st := next10State(t, j)

			next10Check(t, st, tc.want, tc.line)

			if tc.want.Situation == pipeline.SituationFinishRollback {
				_, err := pipeline.Run(context.Background(), plan, j)
				require.ErrorIs(t, err, pipeline.ErrRollbackUnfinished)
			}

			next10Rollback(t, plan, j, tc.want.Rollback)
		})
	}
}

// next10RolledBack runs a plan of elems, which passes, and rolls it back.
func next10RolledBack(t *testing.T, elems ...pipeline.Element) (*pipeline.Plan, *pipeline.Journal) {
	t.Helper()

	plan := mustPlan(t, elems...)
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(context.Background(), plan, j)
	require.NoError(t, err)

	_, _ = pipeline.Rollback(context.Background(), plan, j)

	return plan, j
}

// next10RollbackCrashed runs a plan that passes, and rolls it back on a
// journal that crashes at point of the first step, the last to be undone.
func next10RollbackCrashed(t *testing.T, point pipelinetest.Point) (*pipeline.Plan, *pipeline.Journal) {
	t.Helper()

	plan := mustPlan(t,
		pipeline.Effect("a", next10Undoable(nil)),
		pipeline.Effect("b", next10Undoable(nil)),
	)
	crash := pipelinetest.CrashAfter("p/a", point)

	_, err := pipeline.Run(context.Background(), plan, crash.Journal)
	require.NoError(t, err)

	_, err = pipeline.Rollback(context.Background(), plan, crash.Journal)
	require.Error(t, err)
	require.True(t, crash.Crashed())

	crash.Restart()

	return plan, crash.Journal
}

// Without a process holding the journal, an attempt with no outcome is not
// running, whatever it was doing: a memory journal's state is never live.
func TestNext_ALiveStateFromReplayedEvents(t *testing.T) {
	t.Parallel()

	plan := namedPlan(t, "roll",
		pipeline.Group("batch",
			pipeline.Effect("a", shownStep{}).Timeout(time.Minute),
		).DrainOnStop(),
	)
	spec := plan.Spec()

	st := replay(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Run: "r1", Attempt: 1, Path: "roll", Plan: &spec},
		pipeline.Event{Kind: pipeline.EventGroupStarted, Run: "r1", Path: "roll/batch"},
		started("r1", "roll/batch/a"),
		running("roll/batch/a"),
		pipeline.Event{Kind: pipeline.EventStopRequested, Run: "r1", Mode: pipeline.StopCancel, By: "control", Who: "alice"},
	)

	next10Check(t, st, pipeline.Next{Situation: pipeline.SituationResume, Rollback: pipeline.RollbackUndoes},
		"next: run resumes it, or rollback undoes it")

	// A cancel waits for no group to drain.
	st.Live = true

	next10Check(t, st, pipeline.Next{Situation: pipeline.SituationStopping, Rollback: pipeline.RollbackBusy},
		"next: wait, it is stopping")
}
