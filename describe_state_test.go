package pipeline_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shownStep is a step for the status tests: its Run fails with runErr, and
// records warn as a warning, and its Undo fails with undoErr.
type shownStep struct {
	runErr, undoErr error
	warn            string
}

func (s shownStep) Run(_ context.Context, sc *pipeline.StepContext) error {
	if s.warn != "" {
		if err := sc.RecordWarning(s.warn); err != nil {
			return err
		}
	}

	return s.runErr
}

func (s shownStep) Undo(context.Context, *pipeline.StepContext) error { return s.undoErr }

// shownState runs plan on a memory journal once for each entry of runs,
// which says whether the attempt rolls back, and returns the journal's state.
func shownState(t *testing.T, plan func(attempt int) *pipeline.Plan, attempts ...func(*pipeline.Plan, *pipeline.Journal)) *pipeline.State {
	t.Helper()

	j := pipeline.MemoryJournal()

	for i, a := range attempts {
		a(plan(i+1), j)
	}

	st, err := j.State()
	require.NoError(t, err)

	return st
}

func runIt(opts ...pipeline.Option) func(*pipeline.Plan, *pipeline.Journal) {
	return func(p *pipeline.Plan, j *pipeline.Journal) {
		_, _ = pipeline.Run(context.Background(), p, j, opts...)
	}
}

func rollItBack(p *pipeline.Plan, j *pipeline.Journal) {
	_, _ = pipeline.Rollback(context.Background(), p, j)
}

func namedPlan(t *testing.T, name string, elems ...pipeline.Element) *pipeline.Plan {
	t.Helper()

	p, err := pipeline.NewPlan(name, elems...)
	require.NoError(t, err)

	return p
}

func TestDescribeState_Empty(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "nothing has run yet\n", pipeline.DescribeState(replay(t)))
	assert.Equal(t, "nothing has run yet\n", pipeline.DescribeState(nil))
}

func TestDescribeState_PassedAfterAFailure(t *testing.T) {
	t.Parallel()

	plan := func(attempt int) *pipeline.Plan {
		var err error
		if attempt == 1 {
			err = errors.New("disk full")
		}

		return namedPlan(t, "publish",
			pipeline.Effect("style.css", shownStep{}),
			pipeline.Effect("index.html", shownStep{runErr: err}),
		)
	}

	st := shownState(t, plan, runIt(), runIt())

	//nolint:dupword // An attempt and the root can end alike.
	assert.Equal(t, `attempt 1  run       failed
attempt 2  run       passed

passed       publish
skipped      ├── style.css  (earlier-attempt, done)
passed       └── index.html

next: nothing to do; rollback undoes it
`, pipeline.DescribeState(st))
}

func TestDescribeState_FailedWithANestedGroupAndItsHandler(t *testing.T) {
	t.Parallel()

	plan := func(int) *pipeline.Plan {
		return namedPlan(t, "deploy",
			pipeline.Effect("build", shownStep{}),
			pipeline.Group("hosts",
				pipeline.Effect("a", shownStep{}),
				pipeline.Group("pair",
					pipeline.Effect("b", shownStep{runErr: errors.Join(errors.New("connection refused"), errors.New("no route to host"))}),
					pipeline.Effect("c", shownStep{}),
				),
			).OnFailure(pipeline.Effect("cleanup", shownStep{runErr: errors.New("cleanup failed")})),
			pipeline.Effect("announce", shownStep{}),
		)
	}

	st := shownState(t, plan, runIt())

	//nolint:dupword // An attempt and the root can end alike.
	assert.Equal(t, `attempt 1  run       failed

failed       deploy
passed       ├── build
failed       ├── hosts
passed       │   ├── a
failed       │   ├── pair
failed       │   │   ├── b  (connection refused; no route to host)
not-reached  │   │   └── c
failed       │   └── cleanup  (cleans up on failure; cleanup failed)
not-reached  └── announce

next: run resumes it, or rollback undoes it
`, pipeline.DescribeState(st))
}

func TestDescribeState_RollbackWithAnUndoError(t *testing.T) {
	t.Parallel()

	plan := func(int) *pipeline.Plan {
		return namedPlan(t, "release",
			pipeline.Effect("config", shownStep{}),
			pipeline.Effect("binary", shownStep{undoErr: errors.New("binary is in use")}),
		)
	}

	st := shownState(t, plan, runIt(), rollItBack)

	assert.Equal(t, `attempt 1  run       passed
attempt 2  rollback  failed

passed       release
passed       ├── config
passed       └── binary  (undo failed: binary is in use)

next: rollback again; run is refused until it passes
`, pipeline.DescribeState(st))
}

func TestDescribeState_Warnings(t *testing.T) {
	t.Parallel()

	items := func(_ context.Context, sc *pipeline.StepContext) error {
		return errors.Join(
			putItem(sc, "db1", pipeline.ItemPassed, "", nil),
			putItem(sc, "db2", pipeline.ItemWarned, "replica lag 40s", nil),
		)
	}

	plan := func(int) *pipeline.Plan {
		return namedPlan(t, "check",
			pipeline.Effect("disk", shownStep{warn: "disk 91% full"}),
			pipeline.Observe("replicas", pipeline.StepFunc(items)),
		)
	}

	st := shownState(t, plan, runIt())

	//nolint:dupword // An attempt and the root can end alike.
	assert.Equal(t, `attempt 1  run       passed

passed       check
passed       ├── disk
passed       └── replicas

warnings:
  check/disk: disk 91% full
  check/replicas [db2]: replica lag 40s

next: nothing to do; rollback undoes it
`, pipeline.DescribeState(st))
}

func TestDescribeState_PointOfNoReturn(t *testing.T) {
	t.Parallel()

	plan := func(int) *pipeline.Plan {
		return namedPlan(t, "migrate",
			pipeline.Effect("backup", shownStep{}),
			pipeline.Effect("drop-columns", pipeline.StepFunc(nothing)).Irreversible(),
			pipeline.Effect("reindex", shownStep{runErr: errors.New("timed out")}),
		)
	}

	st := shownState(t, plan, runIt())

	//nolint:dupword // An attempt and the root can end alike.
	assert.Equal(t, `attempt 1  run       failed

failed       migrate
passed       ├── backup
passed       ├── drop-columns  (point of no return)
failed       └── reindex  (timed out)

next: run resumes it; rollback is refused: migrate/drop-columns can't be undone
`, pipeline.DescribeState(st))
}

// A graceful stop waits for the DrainOnStop group that had started, and the
// status says so while the run is still live.
func TestDescribeState_StoppingWithADrainingGroup(t *testing.T) {
	t.Parallel()

	plan := namedPlan(t, "roll",
		pipeline.Group("batch",
			pipeline.Effect("a", shownStep{}).Timeout(time.Minute),
			pipeline.Effect("b", shownStep{}).Timeout(time.Minute),
		).DrainOnStop(),
		pipeline.Effect("after", shownStep{}),
	)
	spec := plan.Spec()

	st := replay(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Run: "r1", Attempt: 1, Path: "roll", Plan: &spec},
		pipeline.Event{Kind: pipeline.EventGroupStarted, Run: "r1", Path: "roll/batch"},
		started("r1", "roll/batch/a"),
		running("roll/batch/a"),
		finished("r1", "roll/batch/a", pipeline.OutcomePassed, ""),
		started("r1", "roll/batch/b"),
		running("roll/batch/b"),
		pipeline.Event{Kind: pipeline.EventStopRequested, Run: "r1", Mode: pipeline.StopGraceful, By: "control", Who: "alice"},
	)
	st.Live = true

	assert.Equal(t, `attempt 1  run       running  (asked to stop by alice)

started      roll
started      ├── batch  (finishing before the stop)
passed       │   ├── a
started      │   └── b
not-reached  └── after

next: wait, it is stopping
`, pipeline.DescribeState(st))

	// Once the process has gone, nothing is finishing the group.
	st.Live = false

	assert.Equal(t, `attempt 1  run       interrupted during roll/batch/b  (asked to stop by alice)

started      roll
started      ├── batch  (was finishing before the stop)
passed       │   ├── a
started      │   └── b
not-reached  └── after

next: run resumes it, or rollback undoes it
`, pipeline.DescribeState(st))
}

func TestDescribeState_WaitingAtAGate(t *testing.T) {
	t.Parallel()

	plan := namedPlan(t, "upgrade",
		pipeline.Effect("prepare", shownStep{}),
		pipeline.Gate("approve", pipeline.GateOptions{Prompt: "Upgrade?", Approvers: []pipeline.Approver{always("ops")}}),
		pipeline.Effect("switch", shownStep{}),
	)
	spec := plan.Spec()

	st := replay(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Run: "r1", Attempt: 1, Path: "upgrade", Plan: &spec},
		started("r1", "upgrade/prepare"),
		running("upgrade/prepare"),
		finished("r1", "upgrade/prepare", pipeline.OutcomePassed, ""),
		started("r1", "upgrade/approve"),
		pipeline.Event{Kind: pipeline.EventGateWaiting, Run: "r1", Path: "upgrade/approve"},
	)
	st.Live = true

	assert.Equal(t, `attempt 1  run       running

started      upgrade
passed       ├── prepare
started      ├── approve  (waiting for approval)
not-reached  └── switch

next: wait, it is running now
`, pipeline.DescribeState(st))
}

// A gate that a crashed attempt left waiting is not waiting in the attempt
// after it, which has not reached the gate yet: DescribeState goes by the
// rule WaitingGates does, so the two agree.
func TestDescribeState_NotWaitingAtAGateAnEarlierAttemptLeft(t *testing.T) {
	t.Parallel()

	plan := namedPlan(t, "upgrade",
		pipeline.Observe("health", pipeline.StepFunc(nothing)),
		pipeline.Gate("approve", pipeline.GateOptions{Prompt: "Upgrade?", Approvers: []pipeline.Approver{always("ops")}}),
		pipeline.Effect("switch", shownStep{}),
	)
	spec := plan.Spec()

	st := replay(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Run: "r1", Attempt: 1, Path: "upgrade", Plan: &spec},
		started("r1", "upgrade/health"),
		running("upgrade/health"),
		finished("r1", "upgrade/health", pipeline.OutcomePassed, ""),
		started("r1", "upgrade/approve"),
		pipeline.Event{Kind: pipeline.EventGateWaiting, Run: "r1", Path: "upgrade/approve"},
		// Attempt 1's runner dies while the gate waits. Attempt 2 is in
		// its health check, short of the gate.
		pipeline.Event{Kind: pipeline.EventRunStarted, Run: "r2", Attempt: 2, Path: "upgrade", Plan: &spec},
		started("r2", "upgrade/health"),
		pipeline.Event{Kind: pipeline.EventStepRunning, Run: "r2", Path: "upgrade/health"},
	)
	require.True(t, st.Element("upgrade/approve").Waiting, "attempt 1 left it waiting")
	require.Empty(t, whileLive(st).Gates)

	st.Live = true

	assert.Equal(t, `attempt 1  run       interrupted during upgrade/approve
attempt 2  run       running

started      upgrade
started      ├── health
started      ├── approve
not-reached  └── switch

next: wait, it is running now
`, pipeline.DescribeState(st))

	st.Live = false

	assert.Equal(t, `attempt 1  run       interrupted during upgrade/approve
attempt 2  run       interrupted during upgrade/health

started      upgrade
started      ├── health
started      ├── approve
not-reached  └── switch

next: run resumes it; there is nothing to roll back
`, pipeline.DescribeState(st))
}

// DescribeSpec draws from a plan's spec the tree that Describe draws from
// the plan, also once the spec has been through a journal's JSON.
func TestDescribeSpec_AgreesWithDescribe(t *testing.T) {
	t.Parallel()

	plan := namedPlan(t, "upgrade",
		pipeline.Group("prechecks",
			pipeline.Observe("ring", pipeline.StepFunc(nothing)),
			pipeline.Observe("disk", pipeline.StepFunc(nothing)).Timeout(time.Minute),
		).Parallel(8).ContinueOnError(),
		pipeline.Effect("order", pipeline.StepFunc(nothing)),
		pipeline.Group("nodes",
			pipeline.Effect("node1", pipeline.StepFunc(nothing)),
			pipeline.Effect("node2", pipeline.StepFunc(nothing)),
		).OrderFrom(orderAt("upgrade/order", "nodes")),
		pipeline.Effect("backup", reversible{}).Description("Snapshot the data directory").Tries(3, time.Second),
		pipeline.Group("batch",
			pipeline.Ensure("maintenance", pipeline.StepFunc(nothing)).Timeout(time.Minute),
			pipeline.Effect("drain", pipeline.StepFunc(nothing)).Timeout(time.Minute),
		).DrainOnStop(),
		pipeline.Group("hosts",
			pipeline.Effect("host1", pipeline.StepFunc(nothing)),
		).Parallel(0).CancelOnError().OnFailure(pipeline.Effect("cleanup", pipeline.StepFunc(nothing))),
		pipeline.Group("swap",
			pipeline.Effect("cutover", pipeline.StepFunc(nothing)).Irreversible(),
		).OnFailure(pipeline.Effect("revert", pipeline.StepFunc(nothing))),
		pipeline.Gate("approve", pipeline.GateOptions{
			Prompt: "Go on?", Approvers: []pipeline.Approver{always("ops")},
			Timeout: time.Hour, OnTimeout: pipeline.TimeoutStop,
		}).Description("Wait for the change window"),
		pipeline.Ensure("monitoring", pipeline.StepFunc(nothing)),
	)

	want := pipeline.Describe(plan)
	assert.Equal(t, want, pipeline.DescribeSpec(plan.Spec()))

	encoded, err := json.Marshal(plan.Spec())
	require.NoError(t, err)

	var decoded pipeline.NodeSpec
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	assert.Equal(t, want, pipeline.DescribeSpec(decoded))

	assert.Contains(t, want, "until batch passes", "the tree has every kind of note")
	assert.True(t, strings.HasPrefix(want, "upgrade\n"))

	assert.Empty(t, pipeline.DescribeSpec(pipeline.NodeSpec{}))
}

// An attempt made with Force says so, and an element skipped without its
// work done gives only the reason.
func TestDescribeState_ForcedAndSkippedNotDone(t *testing.T) {
	t.Parallel()

	skipRun := func(context.Context, *pipeline.StepContext) error { return pipeline.ErrSkipRun }

	plan := func(int) *pipeline.Plan {
		return namedPlan(t, "tidy",
			pipeline.Effect("look", pipeline.StepFunc(skipRun)),
			pipeline.Effect("sweep", shownStep{}),
		)
	}

	st := shownState(t, plan, runIt(), runIt(pipeline.Force()))

	assert.Equal(t, `attempt 1  run       passed
attempt 2  run       passed  (forced)

passed       tidy
passed       ├── look
skipped      └── sweep  (run-skipped)

next: nothing to do; rollback is refused: tidy/look has no Undo, and gives no reason
`, pipeline.DescribeState(st))
}

// DescribeState is a status command's output, from the journal alone.
func ExampleDescribeState() {
	upload := func(_ context.Context, sc *pipeline.StepContext) error {
		if sc.Attempt() == 1 {
			return errors.New("connection refused")
		}

		return nil
	}

	plan, err := pipeline.NewPlan("release",
		pipeline.Observe("build", pipeline.StepFunc(nothing)),
		pipeline.Group("publish",
			pipeline.Effect("upload", pipeline.StepFunc(upload)).NoUndo("releases are never deleted"),
			pipeline.Effect("announce", pipeline.StepFunc(nothing)),
		),
	)
	if err != nil {
		fmt.Println(err)

		return
	}

	journal := pipeline.MemoryJournal()
	_, _ = pipeline.Run(context.Background(), plan, journal)

	st, err := journal.State()
	if err != nil {
		fmt.Println(err)

		return
	}

	fmt.Print(pipeline.DescribeState(st))

	// Output:
	// attempt 1  run       failed
	//
	// failed       release
	// passed       ├── build
	// failed       └── publish
	// failed           ├── upload  (connection refused)
	// not-reached      └── announce
	//
	// next: run resumes it, or rollback undoes it
}

// A tool that has the journal but not the steps can still print the plan:
// the journal keeps its spec.
func ExampleDescribeSpec() {
	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Observe("ring", pipeline.StepFunc(nothing)),
		pipeline.Group("node1",
			pipeline.Ensure("maintenance", pipeline.StepFunc(nothing)),
			pipeline.Effect("packages", pipeline.StepFunc(nothing)),
		).OnFailure(pipeline.Effect("restore", pipeline.StepFunc(nothing))),
	)
	if err != nil {
		fmt.Println(err)

		return
	}

	journal := pipeline.MemoryJournal()
	_, _ = pipeline.Run(context.Background(), plan, journal)

	st, err := journal.State()
	if err != nil {
		fmt.Println(err)

		return
	}

	fmt.Print(pipeline.DescribeSpec(*st.Plan))

	// Output:
	// upgrade
	// ├── ring (observe)
	// └── node1
	//     ├── maintenance (ensure, until node1 passes)
	//     ├── packages (effect)
	//     └── restore (effect, cleans up on failure)
}

// A step that a change of plan took out is listed after the plan, where it
// stood, and an OrderFrom group's children come in the order it settled.
func TestDescribeState_RemovedStepsAndASettledOrder(t *testing.T) {
	t.Parallel()

	order := func(_ context.Context, sc *pipeline.StepContext) error {
		return putValue(sc, "nodes", []string{"node2", "node1"})
	}

	plan := func(attempt int) *pipeline.Plan {
		elems := []pipeline.Element{
			pipeline.Effect("order", pipeline.StepFunc(order)),
			pipeline.Group("nodes",
				pipeline.Effect("node1", shownStep{}),
				pipeline.Effect("node2", shownStep{}),
			).OrderFrom(orderAt("site/order", "nodes")),
		}

		if attempt == 1 {
			elems = append(elems, pipeline.Effect("old", shownStep{runErr: errors.New("gone")}))
		}

		return namedPlan(t, "site", elems...)
	}

	st := shownState(t, plan, runIt(), runIt(pipeline.WithPlanChange()))

	//nolint:dupword // An attempt and the root can end alike.
	assert.Equal(t, `attempt 1  run       failed
attempt 2  run       passed

passed       site
skipped      ├── order  (earlier-attempt, done)
skipped      └── nodes  (settled, done)
passed           ├── node2
passed           └── node1

removed by a change of plan:
  failed       site/old

next: nothing to do; rollback is refused: site/old ran and was removed from the plan, with its Undo
`, pipeline.DescribeState(st))
}

// A step that ran and had an Undo, and that a change of plan removed, keeps
// a rollback from starting, as Rollback says; one with no Undo, or one whose
// Run was never called, does not.
func TestDescribeState_RemovedStepsKeepARollbackFromStarting(t *testing.T) {
	t.Parallel()

	plan := func(removed ...pipeline.Element) *pipeline.Plan {
		return namedPlan(t, "site", append([]pipeline.Element{pipeline.Effect("a", shownStep{})}, removed...)...)
	}

	before := func(undoable bool) *pipeline.Plan {
		b := pipeline.Effect("b", pipeline.StepFunc(nothing)).NoUndo("nothing to undo")
		if undoable {
			b = pipeline.Effect("b", shownStep{})
		}

		return plan(
			b,
			pipeline.Effect("c", shownStep{}),
			pipeline.Effect("d", shownStep{runErr: errors.New("gone")}),
			pipeline.Effect("e", shownStep{}),
		)
	}

	for _, tc := range []struct {
		name     string
		undoable bool
		next     string
	}{
		{"with their Undo", true, "rollback is refused: site/b, site/c, site/d ran and were removed from the plan, with their Undo"},
		{"one without an Undo", false, "rollback is refused: site/c, site/d ran and were removed from the plan, with their Undo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			j := pipeline.MemoryJournal()
			after := plan()

			_, err := pipeline.Run(context.Background(), before(tc.undoable), j)
			require.Error(t, err)

			_, err = pipeline.Run(context.Background(), after, j, pipeline.WithPlanChange())
			require.NoError(t, err)

			st, err := j.State()
			require.NoError(t, err)

			_, err = pipeline.Rollback(context.Background(), after, j, pipeline.WithPlanChange())
			require.ErrorIs(t, err, pipeline.ErrPlanChanged)

			//nolint:dupword // An attempt and the root can end alike.
			assert.Equal(t, `attempt 1  run       failed
attempt 2  run       passed

passed       site
skipped      └── a  (earlier-attempt, done)

removed by a change of plan:
  passed       site/b
  passed       site/c
  failed       site/d
  not-reached  site/e

next: nothing to do; `+tc.next+`
`, pipeline.DescribeState(st))
		})
	}

	// With only a step whose Run was never called, or that said it has
	// nothing to undo, the rollback goes ahead.
	j := pipeline.MemoryJournal()
	after := plan()

	fail := func(context.Context, *pipeline.StepContext) error { return errors.New("gone") }

	_, err := pipeline.Run(context.Background(), plan(
		pipeline.Effect("b", pipeline.StepFunc(nothing)).NoUndo("nothing to undo"),
		pipeline.Effect("d", pipeline.StepFunc(fail)).NoUndo("nothing to undo"),
		pipeline.Effect("e", shownStep{}),
	), j)
	require.Error(t, err)

	_, err = pipeline.Run(context.Background(), after, j, pipeline.WithPlanChange())
	require.NoError(t, err)

	st, err := j.State()
	require.NoError(t, err)
	assert.Contains(t, pipeline.DescribeState(st), "next: nothing to do; rollback undoes it\n")

	_, err = pipeline.Rollback(context.Background(), after, j, pipeline.WithPlanChange())
	require.NoError(t, err)
}

// An OrderFrom group whose order names a step it doesn't have fails before
// any child starts, so it gives its own error; a group that a child's
// failure explains does not repeat it.
func TestDescribeState_AGroupWithNoOrderToRunIn(t *testing.T) {
	t.Parallel()

	order := func(_ context.Context, sc *pipeline.StepContext) error {
		return putValue(sc, "nodes", []string{"node2", "node3"})
	}

	plan := func(int) *pipeline.Plan {
		return namedPlan(t, "site",
			pipeline.Effect("order", pipeline.StepFunc(order)).NoUndo("nothing to undo"),
			pipeline.Group("nodes",
				pipeline.Effect("node1", shownStep{}),
				pipeline.Effect("node2", shownStep{}),
			).OrderFrom(orderAt("site/order", "nodes")),
		)
	}

	st := shownState(t, plan, runIt())

	//nolint:dupword // An attempt and the root can end alike.
	assert.Equal(t, `attempt 1  run       failed

failed       site
passed       ├── order
failed       └── nodes  (pipeline: the order site/order recorded as "nodes" names "node3", which is not one of the group's children)
not-reached      ├── node1
not-reached      └── node2

next: run resumes it, or rollback undoes it
`, pipeline.DescribeState(st))
}

// doneStep is a step whose Check finds its work already done, or fails with
// checkErr, so its Run is never called.
type doneStep struct{ checkErr error }

func (doneStep) Run(context.Context, *pipeline.StepContext) error { return nil }

func (s doneStep) Check(context.Context, *pipeline.StepContext) (bool, error) {
	return s.checkErr == nil, s.checkErr
}

func (doneStep) Undo(context.Context, *pipeline.StepContext) error { return nil }

// A run that called no step's Run leaves Rollback nothing to reach, so the
// status doesn't offer one: Rollback refuses with ErrNothingToRollBack.
func TestDescribeState_OffersNoRollbackWhenNothingRan(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		step pipeline.Step
		next string
	}{
		"every step found done": {doneStep{}, "next: nothing to do, and nothing to roll back\n"},
		"failed before any Run": {doneStep{checkErr: errors.New("no route")}, "next: run resumes it; there is nothing to roll back\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plan, err := pipeline.NewPlan("p", pipeline.Effect("a", tc.step))
			require.NoError(t, err)

			j := pipeline.MemoryJournal()

			_, _ = pipeline.Run(context.Background(), plan, j)

			st, err := j.State()
			require.NoError(t, err)
			assert.True(t, strings.HasSuffix(pipeline.DescribeState(st), tc.next), pipeline.DescribeState(st))

			_, err = pipeline.Rollback(context.Background(), plan, j)
			require.ErrorIs(t, err, pipeline.ErrNothingToRollBack)
		})
	}
}
