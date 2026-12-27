package pipeline_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/plain"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resume10Started returns the run.started event of each attempt in j, in
// order.
func resume10Started(t *testing.T, j *pipeline.Journal) []pipeline.Event {
	t.Helper()

	events, err := j.Events()
	require.NoError(t, err)

	var started []pipeline.Event

	for _, e := range events {
		if e.Kind == pipeline.EventRunStarted {
			started = append(started, e)
		}
	}

	return started
}

// resume10Attempt runs or rolls back plan on j, with a recorder and a plain
// observer, and returns the run.started the observers saw, what the plain
// observer wrote, and the error.
func resume10Attempt(
	t *testing.T, do func(context.Context, *pipeline.Plan, *pipeline.Journal, ...pipeline.Option) (*pipeline.Result, error),
	ctx context.Context, plan *pipeline.Plan, j *pipeline.Journal, opts ...pipeline.Option,
) (pipeline.Event, string, error) {
	t.Helper()

	var (
		rec   recorder
		shown bytes.Buffer
	)

	// A clock that stands still, so the plain observer writes no durations.
	opts = append(opts, pipeline.WithClock(readyNow{}), pipeline.WithObservers(&rec, plain.New(&shown)))
	_, err := do(ctx, plan, j, opts...)

	events := rec.all()
	require.NotEmpty(t, events)
	require.Equal(t, pipeline.EventRunStarted, events[0].Kind)

	return events[0], shown.String(), err
}

// resume10FailsOnce is a step that fails on the first attempt and passes on
// every later one.
func resume10FailsOnce() pipeline.Step {
	return pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		if sc.Attempt() == 1 {
			return errors.New("disk full")
		}

		return nil
	})
}

func TestResumes_AFirstAttemptHasNone(t *testing.T) {
	t.Parallel()

	j := pipeline.MemoryJournal()
	started, plain, err := resume10Attempt(t, pipeline.Run, context.Background(), mustPlan(t, pipeline.Effect("a", ok())), j)
	require.NoError(t, err)
	assert.Nil(t, started.Resumes)
	assert.NotContains(t, plain, "↻")
}

func TestResumes_AfterACrashMidStep(t *testing.T) {
	t.Parallel()

	plan := namedPlan(t, "upgrade",
		pipeline.Effect("backup", ok()),
		pipeline.Effect("apply", ok()),
		pipeline.Effect("verify", ok()),
	)

	crash := pipelinetest.CrashAfter("upgrade/apply", pipelinetest.Running)
	_, err := pipeline.Run(context.Background(), plan, crash.Journal)
	require.ErrorIs(t, err, pipelinetest.ErrCrashed)

	crash.Restart()

	started, plain, err := resume10Attempt(t, pipeline.Run, context.Background(), plan, crash.Journal)
	require.NoError(t, err)

	first := resume10Started(t, crash.Journal)[0]
	assert.Nil(t, first.Resumes)

	assert.Equal(t, &pipeline.ResumeInfo{
		Run: first.Run, Attempt: 1, Interrupted: true, InFlight: []string{"upgrade/apply"},
	}, started.Resumes)

	assert.Equal(t, `▶ upgrade
  ↻ resuming after attempt 1, interrupted during upgrade/apply
  ⊘ backup — earlier-attempt
  ✓ apply
  ✓ verify
✓ upgrade passed
`, plain)

	// What it says is what State says of the attempt it resumes.
	st, err := crash.Journal.State()
	require.NoError(t, err)
	assert.Equal(t, st.Attempts[0].InFlight, started.Resumes.InFlight)
	assert.Empty(t, st.Attempts[0].Outcome)
}

func TestResumes_AfterACrashAtAGate(t *testing.T) {
	t.Parallel()

	plan := namedPlan(t, "upgrade",
		pipeline.Gate("approve", pipeline.GateOptions{Approvers: []pipeline.Approver{approves("ops", "ada")}}),
		pipeline.Effect("apply", ok()),
	)

	crash := pipelinetest.CrashAfter("upgrade/approve", pipelinetest.GateWaiting)
	_, err := pipeline.Run(context.Background(), plan, crash.Journal)
	require.ErrorIs(t, err, pipelinetest.ErrCrashed)

	crash.Restart()

	started, plain, err := resume10Attempt(t, pipeline.Run, context.Background(), plan, crash.Journal)
	require.NoError(t, err)
	require.NotNil(t, started.Resumes)
	assert.True(t, started.Resumes.Interrupted)
	assert.Equal(t, []string{"upgrade/approve"}, started.Resumes.InFlight)
	assert.Contains(t, plain, "\n  ↻ resuming after attempt 1, interrupted during upgrade/approve\n")
}

func TestResumes_AfterAFailure(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t, pipeline.Effect("a", ok()), pipeline.Effect("b", resume10FailsOnce()))
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(context.Background(), plan, j)
	require.Error(t, err)

	started, plain, err := resume10Attempt(t, pipeline.Run, context.Background(), plan, j)
	require.NoError(t, err)

	assert.Equal(t, &pipeline.ResumeInfo{
		Run: resume10Started(t, j)[0].Run, Attempt: 1, Outcome: pipeline.OutcomeFailed,
	}, started.Resumes)
	assert.Contains(t, plain, "▶ p\n  ↻ resuming after attempt 1, which failed\n")
}

func TestResumes_AfterAStop(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t, pipeline.Effect("a", ok()), pipeline.Effect("b", ok()))
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(context.Background(), plan, j, pipeline.WithStopAfter("p/a"))
	require.ErrorIs(t, err, pipeline.ErrStopped)

	started, plain, err := resume10Attempt(t, pipeline.Run, context.Background(), plan, j)
	require.NoError(t, err)

	require.NotNil(t, started.Resumes)
	assert.Equal(t, pipeline.OutcomeStopped, started.Resumes.Outcome)
	assert.False(t, started.Resumes.Interrupted)
	assert.Empty(t, started.Resumes.InFlight, "an attempt that ended has nothing in flight")
	assert.Contains(t, plain, "▶ p\n  ↻ resuming after attempt 1, which was stopped\n")
}

func TestResumes_AfterACancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var cancelled atomic.Bool

	plan := mustPlan(t,
		pipeline.Effect("a", ok()),
		pipeline.Effect("b", pipeline.StepFunc(func(ctx context.Context, _ *pipeline.StepContext) error {
			if cancelled.CompareAndSwap(false, true) {
				cancel()
				<-ctx.Done()

				return ctx.Err()
			}

			return nil
		})),
	)
	j := pipeline.MemoryJournal()

	res, err := pipeline.Run(ctx, plan, j)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, pipeline.OutcomeCancelled, res.Outcome)

	started, plain, err := resume10Attempt(t, pipeline.Run, context.Background(), plan, j)
	require.NoError(t, err)

	require.NotNil(t, started.Resumes)
	assert.Equal(t, pipeline.OutcomeCancelled, started.Resumes.Outcome)
	assert.False(t, started.Resumes.Interrupted)
	assert.Contains(t, plain, "▶ p\n  ↻ resuming after attempt 1, which was cancelled\n")
}

func TestResumes_NoneOnAForcedAttempt(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t, pipeline.Effect("a", resume10FailsOnce()))
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(context.Background(), plan, j)
	require.Error(t, err)

	// A forced attempt starts over, whatever came before it.
	started, plain, err := resume10Attempt(t, pipeline.Run, context.Background(), plan, j, pipeline.Force())
	require.NoError(t, err)
	assert.True(t, started.Forced)
	assert.Nil(t, started.Resumes)
	assert.NotContains(t, plain, "↻")

	// The attempt before this one passed: there is nothing to resume, and a
	// forced attempt says nothing either.
	_, err = pipeline.Run(context.Background(), plan, j)
	require.ErrorIs(t, err, pipeline.ErrAlreadyComplete)

	started, _, err = resume10Attempt(t, pipeline.Run, context.Background(), plan, j, pipeline.Force())
	require.NoError(t, err)
	assert.Nil(t, started.Resumes)
}

func TestResumes_ARollback(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t,
		pipeline.Effect("a", shownStep{}),
		pipeline.Effect("b", shownStep{}),
	)

	// After a run that passed, a rollback resumes nothing.
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(context.Background(), plan, j)
	require.NoError(t, err)

	started, plain, err := resume10Attempt(t, pipeline.Rollback, context.Background(), plan, j)
	require.NoError(t, err)
	assert.Nil(t, started.Resumes)
	assert.NotContains(t, plain, "↻")

	// Nor does the run after a rollback that passed.
	started, _, err = resume10Attempt(t, pipeline.Run, context.Background(), plan, j)
	require.NoError(t, err)
	assert.Nil(t, started.Resumes)
}

func TestResumes_ARollbackAfterARunThatFailed(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t,
		pipeline.Effect("a", shownStep{}),
		pipeline.Effect("b", shownStep{runErr: errors.New("disk full")}),
	)
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(context.Background(), plan, j)
	require.Error(t, err)

	started, plain, err := resume10Attempt(t, pipeline.Rollback, context.Background(), plan, j)
	require.NoError(t, err)
	assert.Equal(t, &pipeline.ResumeInfo{
		Run: resume10Started(t, j)[0].Run, Attempt: 1, Outcome: pipeline.OutcomeFailed,
	}, started.Resumes)
	assert.Contains(t, plain, "▶ p (rollback)\n  ↻ rolling back after attempt 1, which failed\n")
}

func TestResumes_ARollbackAfterARunInterruptedMidStep(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t,
		pipeline.Effect("a", shownStep{}),
		pipeline.Effect("b", shownStep{}),
	)

	crash := pipelinetest.CrashAfter("p/b", pipelinetest.Running)
	_, err := pipeline.Run(context.Background(), plan, crash.Journal)
	require.ErrorIs(t, err, pipelinetest.ErrCrashed)

	crash.Restart()

	started, plain, err := resume10Attempt(t, pipeline.Rollback, context.Background(), plan, crash.Journal)
	require.NoError(t, err)
	require.NotNil(t, started.Resumes)
	assert.False(t, started.Resumes.Rollback)
	assert.True(t, started.Resumes.Interrupted)
	assert.Equal(t, []string{"p/b"}, started.Resumes.InFlight)
	assert.Contains(t, plain, "▶ p (rollback)\n  ↻ rolling back after attempt 1, interrupted during p/b\n")
}

func TestResumes_ARollbackAfterAnInterruptedRollback(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t,
		pipeline.Effect("a", shownStep{}),
		pipeline.Effect("b", shownStep{}),
	)

	crash := pipelinetest.CrashAfter("p/b", pipelinetest.UndoStarted)
	_, err := pipeline.Run(context.Background(), plan, crash.Journal)
	require.NoError(t, err)

	_, err = pipeline.Rollback(context.Background(), plan, crash.Journal)
	require.ErrorIs(t, err, pipelinetest.ErrCrashed)

	crash.Restart()

	started, plain, err := resume10Attempt(t, pipeline.Rollback, context.Background(), plan, crash.Journal)
	require.NoError(t, err)

	assert.Equal(t, &pipeline.ResumeInfo{
		Run: resume10Started(t, crash.Journal)[1].Run, Attempt: 2, Rollback: true,
		Interrupted: true, InFlight: []string{"p/b"},
	}, started.Resumes)
	assert.Contains(t, plain, "▶ p (rollback)\n  ↻ resuming the rollback after attempt 2, interrupted during p/b\n")
}

func TestResumes_JSONRoundTrip(t *testing.T) {
	t.Parallel()

	e := pipeline.Event{
		V: 1, Seq: 9, Kind: pipeline.EventRunStarted, Run: "r2", Path: "p", Attempt: 2,
		Resumes: &pipeline.ResumeInfo{Run: "r1", Attempt: 1, Interrupted: true, InFlight: []string{"p/a", "p/b"}},
	}

	raw, err := json.Marshal(e)
	require.NoError(t, err)
	assert.Contains(t, string(raw),
		`"resumes":{"run":"r1","attempt":1,"interrupted":true,"inFlight":["p/a","p/b"]}`)

	var back pipeline.Event
	require.NoError(t, json.Unmarshal(raw, &back))
	assert.Equal(t, e, back)

	// One that ended has an outcome and nothing interrupted or in flight.
	raw, err = json.Marshal(pipeline.ResumeInfo{Run: "r1", Attempt: 1, Rollback: true, Outcome: pipeline.OutcomeFailed})
	require.NoError(t, err)
	assert.JSONEq(t, `{"run":"r1","attempt":1,"rollback":true,"outcome":"failed"}`, string(raw))

	// An event without it has no key for it.
	raw, err = json.Marshal(pipeline.Event{Kind: pipeline.EventRunStarted, Attempt: 1})
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "resumes")
}
