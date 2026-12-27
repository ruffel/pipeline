package pipeline_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stopAfterTrace is trace with the stop requests in it.
func stopAfterTrace(events []pipeline.Event) []string {
	return trace(events, pipeline.EventStopRequested)
}

// stopAfterSeen returns an observer that closes the channel it also returns
// when the run records a stop request.
func stopAfterSeen() (pipeline.Observer, <-chan struct{}) {
	seen := make(chan struct{})

	var once sync.Once

	return pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventStopRequested {
			once.Do(func() { close(seen) })
		}
	}), seen
}

// stopAfterWaits is a step that counts its call, says it has started, and
// waits for until before it returns err.
func stopAfterWaits(c *calls, name string, started chan<- struct{}, until <-chan struct{}, err error) pipeline.Step {
	return pipeline.StepFunc(func(ctx context.Context, _ *pipeline.StepContext) error {
		c.add(name)

		if started != nil {
			close(started)
		}

		select {
		case <-until:
		case <-ctx.Done():
			return ctx.Err()
		}

		return err
	})
}

// stopAfterPlan is p: g(a, b), c, each step counted.
func stopAfterPlan(t *testing.T, c *calls) *pipeline.Plan {
	t.Helper()

	return mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("a", counted(c, "a", nil)),
			pipeline.Effect("b", counted(c, "b", nil)),
		),
		pipeline.Effect("c", counted(c, "c", nil)),
	)
}

func TestStopAfter_AStepStopsTheRunAndAResumeCarriesOn(t *testing.T) {
	t.Parallel()

	// The path may be given in full or from below the root.
	for _, path := range []string{"p/g/a", "g/a"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			var c calls

			plan := stopAfterPlan(t, &c)
			j := pipeline.MemoryJournal()

			first := resumeOn(t, j, plan, pipeline.WithStopAfter(path))

			assert.Equal(t, pipeline.ErrStopped, first.err, "nothing failed, so the stop is the whole error")
			require.NotNil(t, first.res)
			assert.Equal(t, pipeline.OutcomeStopped, first.res.Outcome)
			assert.True(t, pipeline.StoppedCleanly(first.res, first.err))
			assert.Equal(t, []string{
				"group.started p/g",
				"step.started p/g/a",
				"step.running p/g/a",
				"step.finished p/g/a passed",
				"stop.requested p",
				"group.finished p/g stopped",
			}, stopAfterTrace(first.events))

			st := state(t, j)
			assert.Equal(t, &pipeline.StopRequest{Mode: pipeline.StopGraceful, By: "stop-after", Who: "p/g/a"}, st.Attempts[0].Stop)
			assert.Equal(t, pipeline.SituationResume, st.Next().Situation)
			assert.Equal(t, pipeline.StatusNotReached, st.Element("p/g/b").Status)
			assert.Contains(t, pipeline.DescribeState(st), "asked to stop after p/g/a")

			// A resume without the option does the rest.
			second := resumeOn(t, j, plan)

			require.NoError(t, second.err)
			assert.Equal(t, []string{
				"group.started p/g",
				"step.finished p/g/a skipped/earlier-attempt",
				"step.started p/g/b",
				"step.running p/g/b",
				"step.finished p/g/b passed",
				"group.finished p/g passed",
				"step.started p/c",
				"step.running p/c",
				"step.finished p/c passed",
			}, stopAfterTrace(second.events))
			assert.Equal(t, 1, c.get("a"))
			assert.Equal(t, 1, c.get("b"))
			assert.Equal(t, 1, c.get("c"))
		})
	}
}

func TestStopAfter_ANestedGroupFinishesFirst(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t,
		pipeline.Group("dc1",
			pipeline.Group("node1",
				pipeline.Effect("x", counted(&c, "x", nil)),
				pipeline.Effect("y", counted(&c, "y", nil)),
			),
			pipeline.Group("node2",
				pipeline.Effect("z", counted(&c, "z", nil)),
			),
		),
	)

	out := runPlan(t, t.Context(), plan, pipeline.WithStopAfter("dc1/node1"))

	assert.Equal(t, pipeline.ErrStopped, out.err)
	assert.True(t, pipeline.StoppedCleanly(out.res, out.err))
	assert.Equal(t, []string{
		"group.started p/dc1",
		"group.started p/dc1/node1",
		"step.started p/dc1/node1/x",
		"step.running p/dc1/node1/x",
		"step.finished p/dc1/node1/x passed",
		"step.started p/dc1/node1/y",
		"step.running p/dc1/node1/y",
		"step.finished p/dc1/node1/y passed",
		"group.finished p/dc1/node1 passed",
		"stop.requested p",
		"group.finished p/dc1 stopped",
	}, stopAfterTrace(out.events))
	assert.Equal(t, 0, c.get("z"))
}

// An element an earlier attempt finished finishes again as skipped, so the
// same option stops the run at the same place, doing nothing past it.
func TestStopAfter_SkippedCounts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		path string
		want []string
	}{
		{
			name: "a settled group",
			path: "g",
			want: []string{"group.finished p/g skipped/settled", "stop.requested p"},
		},
		{
			name: "a step in a settled group",
			path: "g/b",
			want: []string{"group.finished p/g skipped/settled", "stop.requested p"},
		},
		{
			name: "a step skipped as done",
			path: "a",
			want: []string{"step.finished p/a skipped/earlier-attempt", "stop.requested p"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var c calls

			plan := mustPlan(t,
				pipeline.Effect("a", counted(&c, "a", nil)),
				pipeline.Group("g",
					pipeline.Effect("b", counted(&c, "b", nil)),
				),
				pipeline.Effect("d", counted(&c, "d", nil)),
			)
			j := pipeline.MemoryJournal()

			first := resumeOn(t, j, plan, pipeline.WithStopAfter(tt.path))
			require.True(t, pipeline.StoppedCleanly(first.res, first.err), "%v", first.err)

			c.reset()

			again := resumeOn(t, j, plan, pipeline.WithStopAfter(tt.path))

			require.True(t, pipeline.StoppedCleanly(again.res, again.err), "%v", again.err)
			assert.Equal(t, tt.want, stopAfterTrace(again.events)[len(stopAfterTrace(again.events))-2:])
			assert.Equal(t, 0, c.get("a")+c.get("b")+c.get("d"), "nothing ran again, or past the element")
			assert.Equal(t, pipeline.StatusNotReached, state(t, j).Element("p/d").Status)
		})
	}
}

// An element skipped because a step before it ended its group early has
// finished as much as it will.
func TestStopAfter_AnElementItsGroupSkipped(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t,
		pipeline.Group("g",
			pipeline.Effect("a", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return pipeline.ErrSkipGroup })),
			pipeline.Effect("b", counted(&c, "b", nil)),
		),
		pipeline.Effect("c", counted(&c, "c", nil)),
	)

	out := runPlan(t, t.Context(), plan, pipeline.WithStopAfter("g/b"))

	assert.True(t, pipeline.StoppedCleanly(out.res, out.err), "%v", out.err)
	assert.Equal(t, []string{
		"group.started p/g",
		"step.started p/g/a",
		"step.running p/g/a",
		"step.finished p/g/a passed",
		"step.finished p/g/b skipped/group-skipped",
		"stop.requested p",
		"group.finished p/g passed",
	}, stopAfterTrace(out.events))
	assert.Equal(t, 0, c.get("b")+c.get("c"))
}

func TestStopAfter_RefusesWhatItCantStopAfterBeforeWriting(t *testing.T) {
	t.Parallel()

	plan, err := pipeline.NewPlan("p",
		pipeline.Group("g",
			pipeline.Effect("a", ok()),
		).OnFailure(pipeline.Effect("tidy", ok())),
		pipeline.Gate("approve", pipeline.GateOptions{Approvers: []pipeline.Approver{approves("ok", "alice")}}),
		pipeline.Group("p",
			pipeline.Effect("g", ok()),
		),
	)
	require.NoError(t, err)

	tests := []struct {
		path, says string
	}{
		{"nope", `the plan has no element at "nope"`},
		{"g/nope", `the plan has no element at "g/nope"`},
		{"", `the plan has no element at ""`},
		{"p", `"p" is both p and p/p: give the full path`},
		{"approve", "p/approve is a gate"},
		{"p/approve", "p/approve is a gate"},
		{"g/tidy", "p/g/tidy is the failure handler of p/g"},
		{"p/g", `"p/g" is both p/g and p/p/g: give the full path`},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			t.Parallel()

			j := pipeline.MemoryJournal()
			res, err := pipeline.Run(t.Context(), plan, j, pipeline.WithStopAfter(tt.path))

			require.ErrorIs(t, err, pipeline.ErrBadStopAfter)
			require.ErrorContains(t, err, tt.says)
			assert.Nil(t, res)

			events, jerr := j.Events()
			require.NoError(t, jerr)
			assert.Empty(t, events, "refused before anything is written")
		})
	}

	// The root, where it is only that.
	_, err = pipeline.Run(t.Context(), stopAfterPlan(t, &calls{}), pipeline.MemoryJournal(), pipeline.WithStopAfter("p"))
	require.ErrorIs(t, err, pipeline.ErrBadStopAfter)
	require.ErrorContains(t, err, "p is the plan's root")

	// What two paths name is reachable by each one's full path.
	for _, path := range []string{"p/p/g", "p/p"} {
		out := runPlan(t, t.Context(), plan, pipeline.WithStopAfter(path))
		assert.NoError(t, out.err, "%s is the last thing the plan does", path)
	}
}

func TestStopAfter_RollbackRefusesIt(t *testing.T) {
	t.Parallel()

	plan := stopAfterPlan(t, &calls{})
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)

	before, err := j.Events()
	require.NoError(t, err)

	res, err := pipeline.Rollback(t.Context(), plan, j, pipeline.WithStopAfter("g/a"))

	require.ErrorIs(t, err, pipeline.ErrBadStopAfter)
	assert.Nil(t, res)

	after, err := j.Events()
	require.NoError(t, err)
	assert.Equal(t, before, after, "refused before anything is written")
}

// In a parallel group, nothing starts once the element has finished: not
// even a sibling with a free slot.
func TestStopAfter_StartsNoSiblingInAParallelGroup(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t,
		pipeline.Group("par",
			pipeline.Effect("a", counted(&c, "a", nil)),
			pipeline.Effect("b", counted(&c, "b", nil)),
			pipeline.Effect("c", counted(&c, "c", nil)),
		).Parallel(1),
		pipeline.Effect("d", counted(&c, "d", nil)),
	)

	out := runPlan(t, t.Context(), plan, pipeline.WithStopAfter("par/a"))

	assert.True(t, pipeline.StoppedCleanly(out.res, out.err), "%v", out.err)
	assert.Equal(t, []string{
		"group.started p/par",
		"step.started p/par/a",
		"step.running p/par/a",
		"step.finished p/par/a passed",
		"stop.requested p",
		"group.finished p/par stopped",
	}, stopAfterTrace(out.events))
	assert.Equal(t, 0, c.get("b")+c.get("c")+c.get("d"))
}

// A sibling already running finishes, as under any graceful stop, and a
// group running beside the element starts nothing more.
func TestStopAfter_ARunningSiblingFinishes(t *testing.T) {
	t.Parallel()

	var c calls

	seen, stopped := stopAfterSeen()
	xStarted := make(chan struct{})

	plan := mustPlan(t,
		pipeline.Group("par",
			pipeline.Effect("a", stopAfterWaits(&c, "a", nil, xStarted, nil)),
			pipeline.Group("node",
				pipeline.Effect("x", stopAfterWaits(&c, "x", xStarted, stopped, nil)),
				pipeline.Effect("y", counted(&c, "y", nil)),
			),
		).Parallel(0),
	)

	out := runPlan(t, t.Context(), plan, pipeline.WithStopAfter("par/a"), pipeline.WithObservers(seen))

	assert.Equal(t, pipeline.ErrStopped, out.err)
	assert.True(t, pipeline.StoppedCleanly(out.res, out.err))
	assert.Equal(t, 1, c.get("x"), "x was running, and finished")
	assert.Equal(t, 0, c.get("y"), "y would have started after the element finished")
	assert.Equal(t, pipeline.StatusPassed, out.state.Element("p/par/node/x").Status)
	assert.Equal(t, pipeline.StatusStopped, out.state.Element("p/par/node").Status)

	got := stopAfterTrace(out.events)
	assert.Less(t, slices.Index(got, "step.finished p/par/a passed"), slices.Index(got, "stop.requested p"))
	assert.Less(t, slices.Index(got, "stop.requested p"), slices.Index(got, "step.finished p/par/node/x passed"))
}

// A sibling that fails once the stop is made leaves the run stopped, with
// the failure in its error: not a clean stop.
func TestStopAfter_ASiblingThatFailsIsNoCleanStop(t *testing.T) {
	t.Parallel()

	var c calls

	seen, stopped := stopAfterSeen()
	xStarted := make(chan struct{})

	plan := mustPlan(t,
		pipeline.Group("par",
			pipeline.Effect("a", stopAfterWaits(&c, "a", nil, xStarted, nil)),
			pipeline.Group("node",
				pipeline.Effect("x", stopAfterWaits(&c, "x", xStarted, stopped, errors.New("boom"))),
				pipeline.Effect("y", counted(&c, "y", nil)),
			).ContinueOnError(),
		).Parallel(0),
	)

	out := runPlan(t, t.Context(), plan, pipeline.WithStopAfter("par/a"), pipeline.WithObservers(seen))

	require.ErrorIs(t, out.err, pipeline.ErrStopped)
	require.ErrorContains(t, out.err, "p/par/node/x: boom")
	assert.Equal(t, pipeline.OutcomeStopped, out.res.Outcome)
	assert.False(t, pipeline.StoppedCleanly(out.res, out.err))
	assert.Equal(t, 0, c.get("y"))
}

// Inside a DrainOnStop group, the stop waits for the group, as any stop
// does.
func TestStopAfter_ADrainingGroupFinishesFirst(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t,
		pipeline.Group("node",
			pipeline.Effect("stop", counted(&c, "stop", nil)).Timeout(time.Minute),
			pipeline.Effect("start", counted(&c, "start", nil)).Timeout(time.Minute),
		).DrainOnStop(),
		pipeline.Effect("next", counted(&c, "next", nil)),
	)

	out := runPlan(t, t.Context(), plan, pipeline.WithStopAfter("node/stop"))

	assert.True(t, pipeline.StoppedCleanly(out.res, out.err), "%v", out.err)
	assert.Equal(t, 1, c.get("start"), "the group runs to its end")
	assert.Equal(t, 0, c.get("next"))
	assert.Equal(t, pipeline.StatusPassed, out.state.Element("p/node").Status)
}

func TestStopAfter_ChangesNothingUnlessTheElementPasses(t *testing.T) {
	t.Parallel()

	skipRun := pipeline.Effect("a", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return pipeline.ErrSkipRun }))

	tests := []struct {
		name    string
		elems   []pipeline.Element
		path    string
		outcome pipeline.Outcome
	}{
		{
			name:    "the element fails",
			elems:   []pipeline.Element{pipeline.Effect("a", fail("boom")), pipeline.Effect("b", ok())},
			path:    "a",
			outcome: pipeline.OutcomeFailed,
		},
		{
			name:    "the run fails before it",
			elems:   []pipeline.Element{pipeline.Effect("a", fail("boom")), pipeline.Effect("b", ok())},
			path:    "b",
			outcome: pipeline.OutcomeFailed,
		},
		{
			name:    "the element ends the run early",
			elems:   []pipeline.Element{skipRun, pipeline.Effect("b", ok())},
			path:    "a",
			outcome: pipeline.OutcomePassed,
		},
		{
			name:    "the run ends early before it",
			elems:   []pipeline.Element{skipRun, pipeline.Effect("b", ok())},
			path:    "b",
			outcome: pipeline.OutcomePassed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			out := runPlan(t, t.Context(), mustPlan(t, tt.elems...), pipeline.WithStopAfter(tt.path))

			assert.Equal(t, tt.outcome, out.res.Outcome)
			require.NotErrorIs(t, out.err, pipeline.ErrStopped)
			assert.False(t, pipeline.StoppedCleanly(out.res, out.err))
			assert.NotContains(t, stopAfterTrace(out.events), "stop.requested p")
		})
	}
}

// With nothing left to do after the element, the stop keeps nothing from
// starting, and the run passes.
func TestStopAfter_TheLastElementPasses(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), stopAfterPlan(t, &calls{}), pipeline.WithStopAfter("c"))

	require.NoError(t, out.err)
	assert.Equal(t, pipeline.OutcomePassed, out.res.Outcome)
	assert.False(t, pipeline.StoppedCleanly(out.res, out.err))
}

// Stopping after every element in turn, and carrying on each time, does
// every step once: what a test of a plan's resumes does.
func TestStopAfter_EveryElementInTurn(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t,
		pipeline.Effect("a", counted(&c, "a", nil)),
		pipeline.Group("dc1",
			pipeline.Group("node1",
				pipeline.Effect("x", counted(&c, "x", nil)),
				pipeline.Effect("y", counted(&c, "y", nil)),
			),
			pipeline.Group("node2",
				pipeline.Effect("x", counted(&c, "node2/x", nil)),
			),
		).Parallel(1),
		pipeline.Effect("b", counted(&c, "b", nil)),
	)

	var paths []string

	var walk func(n pipeline.NodeSpec)

	walk = func(n pipeline.NodeSpec) {
		for _, child := range n.Children {
			walk(child)
			paths = append(paths, child.Path)
		}
	}
	walk(plan.Spec())

	j := pipeline.MemoryJournal()

	for _, path := range paths[:len(paths)-1] {
		res, err := pipeline.Run(t.Context(), plan, j, pipeline.WithStopAfter(path))
		require.True(t, pipeline.StoppedCleanly(res, err), "after %s: %v", path, err)

		st := state(t, j)
		assert.True(t, st.Element(path).Done || st.Element(path).Status == pipeline.StatusPassed, "after %s", path)
	}

	_, err := pipeline.Run(t.Context(), plan, j, pipeline.WithStopAfter(paths[len(paths)-1]))
	require.NoError(t, err, "nothing is left after the last")

	for _, name := range []string{"a", "x", "y", "node2/x", "b"} {
		assert.Equal(t, 1, c.get(name), name)
	}
}

func TestStoppedCleanly(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	stopper.Stop("alice")

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	twoSteps := func() *pipeline.Plan { return mustPlan(t, pipeline.Effect("a", ok()), pipeline.Effect("b", ok())) }

	tests := []struct {
		name string
		ctx  context.Context //nolint:containedctx // Each case's run is given its own.
		plan *pipeline.Plan
		opts []pipeline.Option
		want bool
	}{
		{"a stop after an element", t.Context(), twoSteps(), []pipeline.Option{pipeline.WithStopAfter("a")}, true},
		{"a Stopper's stop", t.Context(), twoSteps(), []pipeline.Option{pipeline.WithStopper(stopper)}, true},
		{"a stop, redacted", t.Context(), twoSteps(), []pipeline.Option{pipeline.WithStopAfter("a"), pipeline.WithRedactor(strings.ToUpper)}, true},
		{"a cancel", cancelled, twoSteps(), nil, false},
		{"a failure", t.Context(), mustPlan(t, pipeline.Effect("a", fail("boom"))), nil, false},
		{"a pass", t.Context(), twoSteps(), nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			res, err := pipeline.Run(tt.ctx, tt.plan, pipeline.MemoryJournal(), tt.opts...)
			assert.Equal(t, tt.want, pipeline.StoppedCleanly(res, err), "%v", err)
		})
	}

	// What Run never returns, and what was not returned as it was.
	assert.False(t, pipeline.StoppedCleanly(nil, pipeline.ErrStopped), "no attempt")
	assert.False(t, pipeline.StoppedCleanly(&pipeline.Result{Outcome: pipeline.OutcomeStopped}, nil))
	assert.False(t, pipeline.StoppedCleanly(&pipeline.Result{Outcome: pipeline.OutcomeStopped},
		errors.Join(pipeline.ErrStopped, &pipeline.StepError{Path: "p/a", Err: errors.New("boom")})))
	assert.True(t, pipeline.StoppedCleanly(&pipeline.Result{Outcome: pipeline.OutcomeStopped},
		errors.Join(pipeline.ErrStopped, pipeline.ErrStopped)))
}
