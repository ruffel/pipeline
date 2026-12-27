package pipeline_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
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
// pending, before any result; a reply marks one answered, and a result
// replaces either.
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

		items.Answered("node2")
		items.Answered("node3")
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
		"node1": pipeline.ItemPending, "node2": pipeline.ItemAnswered, "node3": pipeline.ItemPassed,
	}, items10Statuses(after))
	assert.Equal(t, "14 states", after["node3"].Message)

	require.ErrorIs(t, errs, pipeline.ErrNoResult)
	require.EqualError(t, errs, "pipeline: no result for 2 targets: node1, node2", "in the order they were named")

	events, err := j.Events()
	require.NoError(t, err)

	targets := kinds(events, pipeline.EventTargets)
	require.Len(t, targets, 3, "the names in one event, and one for each reply")
	assert.Equal(t, []string{"node1", "node2", "node3"}, targets[0].Targets, "each target once")
	assert.Equal(t, pipeline.ItemPending, targets[0].ItemStatus)
	assert.Equal(t, []string{"node2"}, targets[1].Targets)
	assert.Equal(t, pipeline.ItemAnswered, targets[1].ItemStatus)
	assert.True(t, pipeline.EventTargets.Durable())
}

// A reply that comes after its target's result, or a second one, records
// nothing: the result stands.
func TestItems_AnsweredAfterTheResultRecordsNothing(t *testing.T) {
	t.Parallel()

	out, errs := recordInStep(t, nil, func(s *pipeline.StepContext) error {
		items := s.NewItems("node1", "node2")
		items.Add("node1", nil, "ok")
		items.Answered("node1")
		items.Answered("node2")
		items.Answered("node2")
		items.Warn("node2", "slow")

		return items.Err()
	})

	require.NoError(t, errs)
	assert.Equal(t, map[string]pipeline.ItemStatus{
		"node1": pipeline.ItemPassed, "node2": pipeline.ItemWarned,
	}, items10Statuses(out.state.Items("p/a")))

	answered := 0

	for _, e := range kinds(out.events, pipeline.EventTargets) {
		if e.ItemStatus == pipeline.ItemAnswered {
			answered++
		}
	}

	assert.Equal(t, 1, answered)
}

// A target answered without being named is one the step is waiting on too.
func TestItems_AnsweredWithoutBeingNamed(t *testing.T) {
	t.Parallel()

	out, errs := recordInStep(t, nil, func(s *pipeline.StepContext) error {
		items := s.NewItems()
		items.Answered("node1")

		return items.Err()
	})

	require.ErrorIs(t, errs, pipeline.ErrNoResult)
	require.EqualError(t, errs, "pipeline: no result for node1")
	assert.Equal(t, pipeline.ItemAnswered, out.state.Items("p/a")["node1"].Status)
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
		items.Answered("other-" + adminPassword)
		items.Add("node1", nil, "ok")

		return items.Err()
	})

	require.ErrorIs(t, errs, pipeline.ErrSecretRecorded)
	require.NotErrorIs(t, errs, pipeline.ErrNoResult, "an id that wasn't named isn't waited on")
	assert.Equal(t, "pipeline: item id is empty\n"+
		`pipeline: refused to record a secret: item "host-[secret]" holds an input secret`+"\n"+
		`pipeline: refused to record a secret: item "other-[secret]" holds an input secret`, errs.Error())
	assert.Equal(t, []string{"node1"}, itemIDs(out.state.Items("p/a")))

	for _, e := range out.events {
		assert.NotContains(t, strings.Join(e.Targets, ","), adminPassword)
	}
}

// Pending and answered are not results: Item refuses them.
func TestItem_RefusesPendingAndAnswered(t *testing.T) {
	t.Parallel()

	for _, status := range []pipeline.ItemStatus{pipeline.ItemPending, pipeline.ItemAnswered} {
		out, err := recordInStep(t, nil, func(s *pipeline.StepContext) error {
			return s.Item("node1", status, "")
		})

		require.ErrorContains(t, err, "is not a result", status)
		assert.Empty(t, out.state.Items("p/a"), status)
	}
}

// Once the step has returned, naming and answering keep ErrStepReturned, as
// a result does, and a zero Items records no reply.
func TestNewItems_AfterTheStepReturned(t *testing.T) {
	t.Parallel()

	var late *pipeline.StepContext

	out, _ := recordInStep(t, nil, func(s *pipeline.StepContext) error {
		late = s

		return nil
	})

	items := late.NewItems("node1")
	items.Answered("node2")
	require.ErrorIs(t, items.Err(), pipeline.ErrStepReturned)
	require.NotErrorIs(t, items.Err(), pipeline.ErrNoResult, "nothing was named")
	assert.Empty(t, out.state.Items("p/a"))

	var zero pipeline.Items

	zero.Answered("node1")
	require.ErrorIs(t, zero.Err(), pipeline.ErrStepReturned)
}

// Replies and results from many goroutines at once lose nothing, and a
// reply never undoes a result, whichever comes first.
func TestItems_ConcurrentRepliesAndResults(t *testing.T) {
	t.Parallel()

	const n = 64

	ids := make([]string, n)
	for k := range ids {
		ids[k] = "node" + strconv.Itoa(k)
	}

	var errs error

	out, _ := recordInStep(t, nil, func(s *pipeline.StepContext) error {
		items := s.NewItems(ids...)

		var wg sync.WaitGroup

		for _, id := range ids {
			wg.Go(func() { items.Answered(id) })
			wg.Go(func() { items.Add(id, nil, "ok") })
		}

		wg.Wait()

		errs = items.Err()

		return nil
	})

	require.NoError(t, errs)

	for id, it := range out.state.Items("p/a") {
		assert.Equal(t, pipeline.ItemPassed, it.Status, id)
	}

	assert.Len(t, out.state.Items("p/a"), n)
}

// A target an attempt named and never gave a result stays pending: the next
// attempt reads it back as such, and naming it again makes a target an
// earlier attempt finished pending once more.
func TestNewItems_ALaterAttempt(t *testing.T) {
	t.Parallel()

	j := pipeline.MemoryJournal()

	// The first attempt answers node1 and fails node2; node3 never replies.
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
		previous = sc.PreviousItems()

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
	}, items10Statuses(previous), "PreviousItems has the target that got no result as pending")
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

// A targets event with a status this release doesn't know changes nothing.
func TestState_PassesOverATargetsStatusItDoesNotKnow(t *testing.T) {
	t.Parallel()

	st, err := pipeline.Replay([]pipeline.Event{
		{V: 1, Seq: 1, Kind: pipeline.EventItem, Run: "r1", Path: "p/a", Item: "node1", ItemStatus: pipeline.ItemPassed},
		{V: 1, Seq: 2, Kind: pipeline.EventTargets, Run: "r1", Path: "p/a", ItemStatus: "queued", Targets: []string{"node1", "node2"}},
		{V: 1, Seq: 3, Kind: pipeline.EventTargets, Run: "r1", Path: "p/a", ItemStatus: pipeline.ItemAnswered, Targets: []string{"node3"}},
	})
	require.NoError(t, err)

	assert.Equal(t, map[string]pipeline.ItemStatus{
		"node1": pipeline.ItemPassed, "node3": pipeline.ItemAnswered,
	}, items10Statuses(st.Items("p/a")))
}

// An attempt that names its targets is written as the version it would be
// without them: a reader that doesn't know the kind passes over it.
func TestNewItems_RaisesNoSchemaVersion(t *testing.T) {
	t.Parallel()

	j := pipeline.MemoryJournal()

	require.NoError(t, items10Run(t, j, func(sc *pipeline.StepContext) error {
		items := sc.NewItems("node1", "node2")
		items.Answered("node1")
		items.Add("node1", nil, "ok")

		return nil
	}))

	events, err := j.Events()
	require.NoError(t, err)

	for _, e := range events {
		assert.Equal(t, 1, e.V, e.Kind)
	}
}

// The slog observer logs the targets a step names in one record, at Info,
// and each reply at Debug.
func TestSlogObserver_LogsTargets(t *testing.T) {
	t.Parallel()

	plan := slogObsPlan(t, "deploy", pipeline.Effect("apply", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		items := sc.NewItems("node1", "node2")
		items.Answered("node2")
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

	require.Len(t, targets, 2)
	assert.Equal(t, "INFO", targets[0].level())
	assert.Equal(t, []string{"item_status", "path", "run", "targets"}, targets[0].keys())
	assert.Equal(t, "pending", targets[0]["item_status"])
	assert.Equal(t, []any{"node1", "node2"}, targets[0]["targets"])
	assert.Equal(t, "DEBUG", targets[1].level())
	assert.Equal(t, "answered", targets[1]["item_status"])
	assert.Equal(t, []any{"node2"}, targets[1]["targets"])

	var info bytes.Buffer

	_, err = pipeline.Run(t.Context(), plan, pipeline.MemoryJournal(), pipeline.WithObservers(
		pipeline.NewSlogObserver(slog.New(slog.NewTextHandler(&info, nil)), pipeline.SlogOptions{})))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(info.String(), "msg=targets"), "a reply is not logged at Info")
}

// DescribeState says how many of a step's targets have no result.
func TestDescribeState_SaysWhichTargetsHaveNoResult(t *testing.T) {
	t.Parallel()

	j := pipeline.MemoryJournal()

	err := items10Run(t, j, func(sc *pipeline.StepContext) error {
		items := sc.NewItems("node1", "node2", "node3")
		items.Answered("node2")
		items.Add("node3", nil, "ok")

		return items.Err()
	})
	require.Error(t, err)

	st, err := j.State()
	require.NoError(t, err)

	assert.Contains(t, pipeline.DescribeState(st),
		"failed       └── a  (pipeline: no result for 2 targets: node1, node2; 2 of 3 targets without a result, 1 answered)\n")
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
			items.Answered(r.node)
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
