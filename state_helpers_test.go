package pipeline_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// whileLive says what comes next as it stood while the attempt's runner still
// held the journal: a state replayed from events is never live.
func whileLive(st *pipeline.State) pipeline.Next {
	live := *st
	live.Live = true

	return live.Next()
}

func TestNodeSpec_Element(t *testing.T) {
	t.Parallel()

	spec := namedPlan(t, "release",
		pipeline.Effect("build", ok()),
		pipeline.Group("publish",
			pipeline.Effect("upload", ok()),
			pipeline.Group("notify",
				pipeline.Effect("email", ok()),
			).OnFailure(pipeline.Effect("page", ok())),
		).OnFailure(pipeline.Effect("restore", ok())),
	).Spec()

	for _, path := range []string{
		"release", "release/build", "release/publish", "release/publish/upload",
		"release/publish/notify/email", "release/publish/notify/page", "release/publish/restore",
	} {
		n, found := spec.Element(path)
		require.True(t, found, path)
		assert.Equal(t, path, n.Path)
	}

	// The element comes with everything beneath it.
	notify, found := spec.Element("release/publish/notify")
	require.True(t, found)
	require.Len(t, notify.Children, 1)
	assert.Equal(t, "release/publish/notify/email", notify.Children[0].Path)
	require.NotNil(t, notify.OnFailure)
	assert.Equal(t, "release/publish/notify/page", notify.OnFailure.Path)

	// A handler can be looked up from its group too.
	page, found := notify.Element("release/publish/notify/page")
	require.True(t, found)
	assert.Equal(t, pipeline.KindEffect, page.Kind)

	for _, path := range []string{"", "release/missing", "release/publish/notify/sms", "other/build", "build"} {
		_, found := spec.Element(path)
		assert.False(t, found, path)
	}

	// Nothing above the element it is called on is beneath it.
	_, found = notify.Element("release/build")
	assert.False(t, found)
}

func TestWaitingGates_NoneWhenNothingWaits(t *testing.T) {
	t.Parallel()

	assert.Empty(t, whileLive(newStateWithoutAttempts(t)).Gates)

	j := pipeline.MemoryJournal()
	_, err := pipeline.Run(context.Background(), namedPlan(t, "p",
		pipeline.Gate("approve", pipeline.GateOptions{Approvers: []pipeline.Approver{approves("ops", "ada")}}),
		pipeline.Effect("apply", ok()),
	), j)
	require.NoError(t, err)

	st, err := j.State()
	require.NoError(t, err)
	assert.Empty(t, whileLive(st).Gates, "the gate was released")
}

func newStateWithoutAttempts(t *testing.T) *pipeline.State {
	t.Helper()

	st, err := pipeline.Replay(nil)
	require.NoError(t, err)

	return st
}

func TestWaitingGates_OneGateACrashLeftWaiting(t *testing.T) {
	t.Parallel()

	plan := namedPlan(t, "upgrade",
		pipeline.Effect("prepare", ok()),
		pipeline.Gate("approve", pipeline.GateOptions{Prompt: "Upgrade?", Approvers: []pipeline.Approver{approves("ops", "ada")}}),
		pipeline.Effect("switch", ok()),
	)

	crash := pipelinetest.CrashAfter("upgrade/approve", pipelinetest.GateWaiting)
	_, err := pipeline.Run(context.Background(), plan, crash.Journal)
	require.ErrorIs(t, err, pipelinetest.ErrCrashed)

	st, err := crash.Journal.State()
	require.NoError(t, err)

	gates := whileLive(st).Gates
	require.Len(t, gates, 1)
	assert.Equal(t, "upgrade/approve", gates[0].Path)
	assert.Equal(t, "Upgrade?", gates[0].Prompt)

	// The gate is what the attempt was in the middle of.
	assert.Equal(t, []string{"upgrade/approve"}, st.Attempts[0].InFlight)

	// Once a resume releases it, nothing is waiting.
	crash.Restart()

	_, err = pipeline.Run(context.Background(), plan, crash.Journal)
	require.NoError(t, err)

	st, err = crash.Journal.State()
	require.NoError(t, err)
	assert.Empty(t, whileLive(st).Gates)
}

func TestWaitingGates_SeveralInAParallelGroup(t *testing.T) {
	t.Parallel()

	// Each gate's approver says when it is asked, which is after the gate
	// has recorded that it is waiting, and then never answers.
	var asked sync.WaitGroup

	asked.Add(2)

	waits := func(name string) pipeline.Approver {
		var once sync.Once

		return approver{name: name, wait: func(ctx context.Context, _ pipeline.GateInfo) (string, error) {
			once.Do(asked.Done)
			<-ctx.Done()

			return "", ctx.Err()
		}}
	}

	plan := namedPlan(t, "roll",
		pipeline.Group("approvals",
			pipeline.Gate("east", pipeline.GateOptions{Approvers: []pipeline.Approver{waits("east")}}),
			pipeline.Effect("watch", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
				asked.Wait()

				return nil
			})),
			pipeline.Gate("west", pipeline.GateOptions{Approvers: []pipeline.Approver{waits("west")}}),
		).Parallel(0),
		pipeline.Effect("apply", ok()),
	)

	// The process dies once both gates are waiting: the run is cancelled
	// to end it, and the journal records nothing after the crash.
	crash := pipelinetest.CrashAfter("roll/approvals/watch", pipelinetest.Finished)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)

	go func() {
		_, err := pipeline.Run(ctx, plan, crash.Journal)
		done <- err
	}()

	require.Eventually(t, crash.Crashed, 10*time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, pipelinetest.ErrCrashed)

	st, err := crash.Journal.State()
	require.NoError(t, err)

	gates := whileLive(st).Gates
	require.Len(t, gates, 2)
	assert.Equal(t, "roll/approvals/east", gates[0].Path, "in plan order")
	assert.Equal(t, "roll/approvals/west", gates[1].Path)
	assert.Equal(t, pipeline.KindGate, gates[0].Kind)

	assert.ElementsMatch(t, []string{"roll/approvals/east", "roll/approvals/west"}, st.Attempts[0].InFlight)
}

func TestWaitingGates_NotAGateAnEarlierAttemptLeftWaiting(t *testing.T) {
	t.Parallel()

	spec := namedPlan(t, "upgrade",
		pipeline.Effect("prepare", ok()),
		pipeline.Gate("approve", pipeline.GateOptions{Approvers: []pipeline.Approver{approves("ops", "ada")}}),
	).Spec()

	st := replay(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Run: "r1", Attempt: 1, Path: "upgrade", Plan: &spec},
		started("r1", "upgrade/prepare"),
		finished("r1", "upgrade/prepare", pipeline.OutcomePassed, ""),
		started("r1", "upgrade/approve"),
		pipeline.Event{Kind: pipeline.EventGateWaiting, Run: "r1", Path: "upgrade/approve"},
	)
	require.Len(t, whileLive(st).Gates, 1)

	// A second attempt that has not reached the gate yet is not waiting at
	// it.
	st = replay(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Run: "r1", Attempt: 1, Path: "upgrade", Plan: &spec},
		started("r1", "upgrade/approve"),
		pipeline.Event{Kind: pipeline.EventGateWaiting, Run: "r1", Path: "upgrade/approve"},
		pipeline.Event{Kind: pipeline.EventRunStarted, Run: "r2", Attempt: 2, Path: "upgrade", Plan: &spec},
	)
	assert.Empty(t, whileLive(st).Gates)
}

func TestAttemptState_InFlight(t *testing.T) {
	t.Parallel()

	plan := namedPlan(t, "p",
		pipeline.Effect("a", ok()),
		pipeline.Effect("b", ok()),
		pipeline.Effect("c", ok()),
	)

	crash := pipelinetest.CrashAfter("p/b", pipelinetest.Running)
	_, err := pipeline.Run(context.Background(), plan, crash.Journal)
	require.ErrorIs(t, err, pipelinetest.ErrCrashed)

	st, err := crash.Journal.State()
	require.NoError(t, err)
	require.Len(t, st.Attempts, 1)
	assert.Equal(t, []string{"p/b"}, st.Attempts[0].InFlight)

	assert.Equal(t, `attempt 1  run       interrupted during p/b

started      p
passed       ├── a
started      ├── b
not-reached  └── c

next: run resumes it; rollback is refused: p/b, p/a have no Undo, and give no reason
`, cli.DescribeState(st))

	// The resume finishes everything, and the attempt that crashed still
	// says what it was in the middle of.
	crash.Restart()

	_, err = pipeline.Run(context.Background(), plan, crash.Journal)
	require.NoError(t, err)

	st, err = crash.Journal.State()
	require.NoError(t, err)
	require.Len(t, st.Attempts, 2)
	assert.Equal(t, []string{"p/b"}, st.Attempts[0].InFlight)
	assert.Empty(t, st.Attempts[1].InFlight)
	assert.Contains(t, cli.DescribeState(st), "attempt 1  run       interrupted during p/b\nattempt 2  run       passed\n")
}

func TestAttemptState_InFlightOfARollback(t *testing.T) {
	t.Parallel()

	plan := namedPlan(t, "p",
		pipeline.Effect("a", shownStep{}),
		pipeline.Effect("b", shownStep{}),
	)

	crash := pipelinetest.CrashAfter("p/b", pipelinetest.UndoStarted)
	_, err := pipeline.Run(context.Background(), plan, crash.Journal)
	require.NoError(t, err)

	_, err = pipeline.Rollback(context.Background(), plan, crash.Journal)
	require.ErrorIs(t, err, pipelinetest.ErrCrashed)

	st, err := crash.Journal.State()
	require.NoError(t, err)
	require.Len(t, st.Attempts, 2)
	assert.Empty(t, st.Attempts[0].InFlight, "the run finished")
	assert.True(t, st.Attempts[1].Rollback)
	assert.Equal(t, []string{"p/b"}, st.Attempts[1].InFlight, "the undo that was under way")
	assert.Contains(t, cli.DescribeState(st), "attempt 2  rollback  interrupted during p/b\n")
}

func TestAttemptState_InFlightInStartOrder(t *testing.T) {
	t.Parallel()

	st := replay(t,
		runStarted("r1", 1),
		started("r1", "p/g/c"),
		started("r1", "p/g/a"),
		started("r1", "p/g/b"),
		finished("r1", "p/g/a", pipeline.OutcomePassed, ""),
		// Another attempt's events are not this one's.
		started("r0", "p/g/d"),
	)
	assert.Equal(t, []string{"p/g/c", "p/g/b"}, st.Attempts[0].InFlight)
	assert.Contains(t, cli.DescribeState(st), "attempt 1  run       interrupted during p/g/c, p/g/b\n")

	// While its process holds the journal, it is running, not interrupted.
	st.Live = true
	assert.Contains(t, cli.DescribeState(st), "attempt 1  run       running\n")
}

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

// doneStep is a step whose Check finds its work already done, or fails with
// checkErr, so its Run is never called.
type doneStep struct{ checkErr error }

func (doneStep) Run(context.Context, *pipeline.StepContext) error { return nil }

func (s doneStep) Check(context.Context, *pipeline.StepContext) (bool, error) {
	return s.checkErr == nil, s.checkErr
}

func (doneStep) Undo(context.Context, *pipeline.StepContext) error { return nil }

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

func namedPlan(t *testing.T, name string, elems ...pipeline.Element) *pipeline.Plan {
	t.Helper()

	p, err := pipeline.NewPlan(name, elems...)
	require.NoError(t, err)

	return p
}
