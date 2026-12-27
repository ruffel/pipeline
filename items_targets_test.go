package pipeline_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// items10Statuses returns the status of each target in items.
func items10Statuses(items map[string]pipeline.ItemState) map[string]pipeline.ItemStatus {
	out := make(map[string]pipeline.ItemStatus, len(items))
	for id, it := range items {
		out[id] = it.Status
	}

	return out
}

// items10Run runs a plan of one Effect step "a" doing do on j, and returns
// the run's error.
func items10Run(t *testing.T, j *pipeline.Journal, do func(*pipeline.StepContext) error, opts ...pipeline.Option) error {
	t.Helper()

	plan := mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		return do(sc)
	})))

	_, err := pipeline.Run(t.Context(), plan, j, opts...)

	return err
}

// The targets NewItems names are recorded at once, in one event, as
// pending, before any result, which replaces that.
func TestNewItems_NamesItsTargetsAsPending(t *testing.T) {
	t.Parallel()

	var (
		before, after map[string]pipeline.ItemState
		errs          error
	)

	j := pipeline.MemoryJournal()

	err := items10Run(t, j, func(sc *pipeline.StepContext) error {
		items := sc.NewItems("node1", "node2", "node3", "node2")

		st, err := j.State()
		require.NoError(t, err)

		before = st.Items("p/a")

		items.Add("node3", nil, "14 states")

		st, err = j.State()
		require.NoError(t, err)

		after = st.Items("p/a")
		errs = items.Err()

		return nil
	})
	require.NoError(t, err, "a step that returns nil passes with targets still pending")

	assert.Equal(t, map[string]pipeline.ItemState{
		"node1": {Status: pipeline.ItemPending, Run: before["node1"].Run},
		"node2": {Status: pipeline.ItemPending, Run: before["node1"].Run},
		"node3": {Status: pipeline.ItemPending, Run: before["node1"].Run},
	}, before, "every target is there before any result")
	assert.NotEmpty(t, before["node1"].Run)

	assert.Equal(t, map[string]pipeline.ItemStatus{
		"node1": pipeline.ItemPending, "node2": pipeline.ItemPending, "node3": pipeline.ItemPassed,
	}, items10Statuses(after))
	assert.Equal(t, "14 states", after["node3"].Message)

	require.ErrorIs(t, errs, pipeline.ErrNoResult)
	require.EqualError(t, errs, "pipeline: no result for 2 targets: node1, node2", "in the order they were named")

	events, err := j.Events()
	require.NoError(t, err)

	targets := kinds(events, pipeline.EventTargets)
	require.Len(t, targets, 1, "the names are in one event")
	assert.Equal(t, []string{"node1", "node2", "node3"}, targets[0].Targets, "each target once")
	assert.Equal(t, pipeline.ItemPending, targets[0].ItemStatus)
	assert.True(t, pipeline.EventTargets.Durable())
}

// The error for the targets with no result comes after the failures, and
// names only the first few.
func TestItems_ErrNamesTheFirstTargetsWithNoResult(t *testing.T) {
	t.Parallel()

	ids := make([]string, 13)
	for k := range ids {
		ids[k] = "n" + strconv.Itoa(k)
	}

	_, errs := recordInStep(t, nil, func(s *pipeline.StepContext) error {
		items := s.NewItems(ids...)
		items.Add("n0", errors.New("refused"), "")

		return items.Err()
	})

	assert.EqualError(t, errs, "n0: refused\n"+
		"pipeline: no result for 12 targets: n1, n2, n3, n4, n5, n6, n7, n8, n9, n10 and 2 more")
}

// An id that can't be recorded is kept as an error, and the others are
// named all the same.
func TestNewItems_KeepsAnErrorForAnIDItCannotRecord(t *testing.T) {
	t.Parallel()

	out, errs := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
		items := s.NewItems("node1", "", "host-"+adminPassword)
		items.Add("node1", nil, "ok")

		return items.Err()
	})

	require.ErrorIs(t, errs, pipeline.ErrSecretRecorded)
	require.NotErrorIs(t, errs, pipeline.ErrNoResult, "an id that wasn't named isn't waited on")
	assert.Equal(t, "pipeline: item id is empty\n"+
		`pipeline: refused to record a secret: item "host-[secret]" holds an input secret`, errs.Error())
	assert.Equal(t, []string{"node1"}, itemIDs(out.state.Items("p/a")))

	for _, e := range out.events {
		assert.NotContains(t, strings.Join(e.Targets, ","), adminPassword)
	}
}

// Pending is not a result, nor is what earlier versions marked a target that
// had replied: Record refuses them.
func TestItems_RecordRefusesWhatIsNotAResult(t *testing.T) {
	t.Parallel()

	for status, want := range map[pipeline.ItemStatus]string{
		pipeline.ItemPending: "is not a result", "answered": "unknown item status",
	} {
		out, err := recordInStep(t, nil, func(s *pipeline.StepContext) error {
			return putItem(s, "node1", status, "", nil)
		})

		require.ErrorContains(t, err, want)
		assert.Empty(t, out.state.Items("p/a"), status)
	}
}

// A failure recorded with Record fails the step as one from Add does. With
// no error to record, the item has only its message.
func TestItems_RecordAFailure(t *testing.T) {
	t.Parallel()

	out, errs := recordInStep(t, nil, func(s *pipeline.StepContext) error {
		items := s.NewItems("node1", "node2")
		items.Record("node1", pipeline.ItemFailed, "3 states failed", map[string]int{"states": 14})
		items.Record("node2", pipeline.ItemFailed, "", nil)

		return items.Err()
	})

	require.EqualError(t, errs, "node1: 3 states failed\nnode2: failed")

	node1 := out.state.Items("p/a")["node1"]
	assert.Equal(t, "3 states failed", node1.Message)
	assert.JSONEq(t, `{"states":14}`, string(node1.Data))
	assert.Nil(t, node1.Error)
}

// Once the step has returned, naming targets keeps ErrStepReturned, as a
// result does.
func TestNewItems_AfterTheStepReturned(t *testing.T) {
	t.Parallel()

	var late *pipeline.StepContext

	out, _ := recordInStep(t, nil, func(s *pipeline.StepContext) error {
		late = s

		return nil
	})

	items := late.NewItems("node1")
	require.ErrorIs(t, items.Err(), pipeline.ErrStepReturned)
	require.NotErrorIs(t, items.Err(), pipeline.ErrNoResult, "nothing was named")
	assert.Empty(t, out.state.Items("p/a"))
}

// A target an attempt named and never gave a result stays pending: the next
// attempt reads it back as such, and naming it again makes a target an
// earlier attempt finished pending once more.
func TestNewItems_ALaterAttempt(t *testing.T) {
	t.Parallel()

	j := pipeline.MemoryJournal()

	// The first attempt passes node1 and fails node2; node3 never replies.
	err := items10Run(t, j, func(sc *pipeline.StepContext) error {
		items := sc.NewItems("node1", "node2", "node3")
		items.Add("node1", nil, "ok")
		items.Add("node2", errors.New("refused"), "")

		return items.Err()
	})
	require.ErrorIs(t, err, pipeline.ErrNoResult)
	require.ErrorContains(t, err, "node2: refused")

	var previous map[string]pipeline.ItemState

	err = items10Run(t, j, func(sc *pipeline.StepContext) error {
		previous = sc.NewItems().Previous()

		// Naming every target again, node1 included, makes each pending.
		items := sc.NewItems("node1", "node2", "node3")

		st, err := j.State()
		require.NoError(t, err)
		assert.Equal(t, map[string]pipeline.ItemStatus{
			"node1": pipeline.ItemPending, "node2": pipeline.ItemPending, "node3": pipeline.ItemPending,
		}, items10Statuses(st.Items("p/a")))

		for _, id := range []string{"node1", "node2", "node3"} {
			items.Add(id, nil, "ok")
		}

		return items.Err()
	})
	require.NoError(t, err)

	assert.Equal(t, map[string]pipeline.ItemStatus{
		"node1": pipeline.ItemPassed, "node2": pipeline.ItemFailed, "node3": pipeline.ItemPending,
	}, items10Statuses(previous), "Previous has the target that got no result as pending")
}

// A warned target named again has no warning: it has no result.
func TestNewItems_NamingAWarnedTargetAgainTakesItsWarning(t *testing.T) {
	t.Parallel()

	j := pipeline.MemoryJournal()

	var buf bytes.Buffer

	err := items10Run(t, j, func(sc *pipeline.StepContext) error {
		items := sc.NewItems()
		items.Warn("node1", "slow")
		items.Warn("node2", "slow")

		_ = sc.NewItems("node1")

		return nil
	}, pipeline.WithObservers(pipeline.NewPlainObserver(&buf)))
	require.NoError(t, err)

	st, err := j.State()
	require.NoError(t, err)

	require.Len(t, st.Warnings(), 1)
	assert.Equal(t, "node2", st.Warnings()[0].Item)
	assert.Contains(t, buf.String(), "! 1 warning\n  a: node2 — slow\n", "the plain observer agrees")
}

// The plain observer keeps a warned target's warning when a targets event
// with a status this release doesn't know names it, as replay keeps its
// result.
func TestPlainObserver_KeepsAWarningOverATargetsStatusItDoesNotKnow(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	o := pipeline.NewPlainObserver(&buf)
	for _, e := range []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Run: "r1", Path: "p"},
		{Kind: pipeline.EventStepStarted, Run: "r1", Path: "p/a"},
		{Kind: pipeline.EventItem, Run: "r1", Path: "p/a", Item: "node1", ItemStatus: pipeline.ItemWarned, Message: "slow"},
		{Kind: pipeline.EventTargets, Run: "r1", Path: "p/a", ItemStatus: "queued", Targets: []string{"node1"}},
		{Kind: pipeline.EventStepFinished, Run: "r1", Path: "p/a", Outcome: pipeline.OutcomePassed},
		{Kind: pipeline.EventRunFinished, Run: "r1", Path: "p", Outcome: pipeline.OutcomePassed},
	} {
		o.OnEvent(t.Context(), e)
	}

	assert.Contains(t, buf.String(), "! 1 warning\n  a: node1 — slow\n", "the warning stands, as it does in the state")
}

// A targets event with a status this release doesn't know changes nothing. A
// target that an earlier version marked answered still has no result.
func TestState_PassesOverATargetsStatusItDoesNotKnow(t *testing.T) {
	t.Parallel()

	st, err := pipeline.Replay([]pipeline.Event{
		{V: 1, Seq: 1, Kind: pipeline.EventItem, Run: "r1", Path: "p/a", Item: "node1", ItemStatus: pipeline.ItemPassed},
		{V: 1, Seq: 2, Kind: pipeline.EventTargets, Run: "r1", Path: "p/a", ItemStatus: "queued", Targets: []string{"node1", "node2"}},
		// v0.11 and earlier could mark a target that had replied.
		{V: 1, Seq: 3, Kind: pipeline.EventTargets, Run: "r1", Path: "p/a", ItemStatus: "answered", Targets: []string{"node3"}},
	})
	require.NoError(t, err)

	assert.Equal(t, map[string]pipeline.ItemStatus{
		"node1": pipeline.ItemPassed, "node3": pipeline.ItemPending,
	}, items10Statuses(st.Items("p/a")))
}

// An attempt that names its targets is written as the version it would be
// without them: a reader that doesn't know the kind passes over it.
func TestNewItems_RaisesNoSchemaVersion(t *testing.T) {
	t.Parallel()

	j := pipeline.MemoryJournal()

	require.NoError(t, items10Run(t, j, func(sc *pipeline.StepContext) error {
		items := sc.NewItems("node1", "node2")
		items.Add("node1", nil, "ok")

		return nil
	}))

	events, err := j.Events()
	require.NoError(t, err)

	for _, e := range events {
		assert.Equal(t, 1, e.V, e.Kind)
	}
}

// The slog observer logs the targets a step names in one record, at Info.
func TestSlogObserver_LogsTargets(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "deploy", pipeline.Effect("apply", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		items := sc.NewItems("node1", "node2")
		items.Add("node2", nil, "ok")
		items.Add("node1", nil, "ok")

		return items.Err()
	})))

	records, err := slogObsRun(t, plan, pipeline.SlogOptions{})
	require.NoError(t, err)

	var targets []slogObsRecord

	for _, r := range records {
		if r.msg() == "targets" {
			targets = append(targets, r)
		}
	}

	require.Len(t, targets, 1)
	assert.Equal(t, "INFO", targets[0].level())
	assert.Equal(t, []string{"item_status", "path", "run", "targets"}, targets[0].keys())
	assert.Equal(t, "pending", targets[0]["item_status"])
	assert.Equal(t, []any{"node1", "node2"}, targets[0]["targets"])
}

// DescribeState says how many of a step's targets have no result.
func TestDescribeState_SaysWhichTargetsHaveNoResult(t *testing.T) {
	t.Parallel()

	j := pipeline.MemoryJournal()

	err := items10Run(t, j, func(sc *pipeline.StepContext) error {
		items := sc.NewItems("node1", "node2", "node3")
		items.Add("node3", nil, "ok")

		return items.Err()
	})
	require.Error(t, err)

	st, err := j.State()
	require.NoError(t, err)

	assert.Contains(t, pipeline.DescribeState(st),
		"failed       └── a  (pipeline: no result for 2 targets: node1, node2; 2 of 3 targets without a result)\n")
}

// A step that names its targets up front shows each one as pending before
// any result, and Err fails it for a target that never replied.
func ExampleStepContext_NewItems() {
	// Each node's reply to a call made to every node at once.
	type reply struct {
		node string
		err  error
	}

	run := func(_ context.Context, sc *pipeline.StepContext) error {
		nodes := []string{"node1", "node2", "node3"}
		items := sc.NewItems(nodes...)

		for _, r := range []reply{{node: "node2"}, {node: "node1", err: errors.New("2 states failed")}} {
			items.Add(r.node, r.err, "14 states")
		}

		// node3 never replied.
		return items.Err()
	}

	plan, err := pipeline.NewPlan("upgrade", pipeline.Effect("highstate", pipeline.StepFunc(run)))
	if err != nil {
		fmt.Println(err)

		return
	}

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(), shown()...)
	fmt.Println("no result:", errors.Is(err, pipeline.ErrNoResult))

	// Output:
	// ▶ upgrade
	//     │ highstate: 3 targets pending
	//     │ highstate: node2 passed — 14 states
	//     │ highstate: node1 failed — 2 states failed
	//   ✗ highstate — node1: 2 states failed; pipeline: no result for node3
	// ✗ upgrade failed — upgrade/highstate: node1: 2 states failed; pipeline: no result for node3
	// no result: true
}
