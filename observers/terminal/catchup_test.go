package terminal_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/terminal"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// catchupCodedError is an error with a stable code, as a library's error
// can have one.
type catchupCodedError struct{ code, msg string }

func (e catchupCodedError) Error() string     { return e.msg }
func (e catchupCodedError) ErrorCode() string { return e.code }

// catchupOpts are the options every real run here is given: a clock that
// doesn't move, so no line has a duration, and the terminal view.
func catchupOpts(buf *bytes.Buffer, opts ...pipeline.Option) []pipeline.Option {
	clock := pipelinetest.NewFakeClock(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))

	return append([]pipeline.Option{pipeline.WithClock(clock), pipeline.WithObservers(terminal.New(buf))}, opts...)
}

// catchupReplay renders a journal's events, as a viewer that replays it
// sees them.
func catchupReplay(t *testing.T, j *pipeline.Journal) string {
	t.Helper()

	events, err := j.Events()
	require.NoError(t, err)

	return render(t, events...)
}

// A failure's code follows its message wherever the error is shown, and a
// failure wrapped with Permanent says so: the step's line, a retry, an item
// and the closing box.
func TestObserver_CatchupErrorCodesAndPermanence(t *testing.T) {
	t.Parallel()

	tries := 0

	plan, err := pipeline.NewPlan("deploy",
		pipeline.EffectFunc("connect", func(context.Context, *pipeline.StepContext) error {
			tries++
			if tries == 1 {
				return catchupCodedError{code: "SSH_TIMEOUT", msg: "ssh: i/o timeout"}
			}

			return nil
		}).Tries(2, 0),
		pipeline.EffectFunc("hosts", func(_ context.Context, sc *pipeline.StepContext) error {
			items := catchupItems(sc)
			items.Add("web1", nil, "")
			items.Add("web2", catchupCodedError{code: "SSH_AUTH_FAILED", msg: "ssh: handshake failed"}, "")

			return items.Err()
		}),
	)
	require.NoError(t, err)

	var buf bytes.Buffer

	_, err = pipeline.Run(t.Context(), plan, pipeline.MemoryJournal(), catchupOpts(&buf)...)
	require.Error(t, err)

	out := buf.String()
	assert.Equal(t, `· connect
│ ↻ try 1 failed — ssh: i/o timeout [SSH_TIMEOUT]; retrying
✓ connect
· hosts
│ ✓ web1
│ ✗ web2 — ssh: handshake failed [SSH_AUTH_FAILED]
✗ hosts — web2: ssh: handshake failed [SSH_AUTH_FAILED] · 1 passed, 1 failed
`, between(t, out))
	assert.Contains(t, lines(out), `│ Failed:
│   ✗ hosts — web2: ssh: handshake failed [SSH_AUTH_FAILED]
│`)

	plan, err = pipeline.NewPlan("deploy",
		pipeline.EffectFunc("validate", func(context.Context, *pipeline.StepContext) error {
			return pipeline.Permanent(catchupCodedError{code: "BAD_INPUT", msg: "no such region"})
		}).Tries(3, time.Minute),
	)
	require.NoError(t, err)

	buf.Reset()

	_, err = pipeline.Run(t.Context(), plan, pipeline.MemoryJournal(), catchupOpts(&buf)...)
	require.Error(t, err)

	out = buf.String()
	assert.Equal(t, "✗ validate — no such region [BAD_INPUT] (permanent)\n", between(t, out))
	assert.Contains(t, lines(out), "│   ✗ validate — no such region [BAD_INPUT] (permanent)\n")
}

// An Undo's failure shows its code too, on its line and in the closing box.
func TestObserver_CatchupUndoFailureShowsItsCode(t *testing.T) {
	t.Parallel()

	plan, err := pipeline.NewPlan("deploy",
		pipeline.Effect("release", pipeline.StepFuncs{
			Run: func(context.Context, *pipeline.StepContext) error { return nil },
			Undo: func(context.Context, *pipeline.StepContext) error {
				return catchupCodedError{code: "LOCKED", msg: "release is locked"}
			},
		}.Step()),
	)
	require.NoError(t, err)

	j := pipeline.MemoryJournal()

	var buf bytes.Buffer

	_, err = pipeline.Run(t.Context(), plan, j, catchupOpts(&buf)...)
	require.NoError(t, err)

	buf.Reset()

	_, err = pipeline.Rollback(t.Context(), plan, j, catchupOpts(&buf)...)
	require.Error(t, err)

	out := buf.String()
	assert.Equal(t, "✗ release undo failed — release is locked [LOCKED]\n", between(t, out))
	assert.Contains(t, lines(out), "│   ✗ undo of release — release is locked [LOCKED]\n")
}

// A run that WithStopAfter stopped says so in its closing box, in place of
// the stop's error, and a stop the run didn't make itself says nothing of
// the kind.
func TestObserver_CatchupStoppedAfter(t *testing.T) {
	t.Parallel()

	ok := func(context.Context, *pipeline.StepContext) error { return nil }

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Group("prechecks", pipeline.ObserveFunc("ring", ok)),
		pipeline.EffectFunc("apply", ok),
	)
	require.NoError(t, err)

	var buf bytes.Buffer

	res, err := pipeline.Run(t.Context(), plan, pipeline.MemoryJournal(),
		catchupOpts(&buf, pipeline.WithStopAfter("prechecks"))...)
	require.True(t, pipeline.StoppedCleanly(res, err))

	out := lines(buf.String())
	assert.Contains(t, out, "■ stop requested after upgrade/prechecks; running steps will finish\n")
	assert.Contains(t, out, `│ Pipeline stopped
│
│ Stopped after prechecks, as asked.
│
│ Running it again resumes where it stopped.
│
│ Total time: 0s`)
	assert.NotContains(t, out, pipeline.ErrStopped.Error())

	other := lines(render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventStopRequested, Path: "upgrade", Mode: pipeline.StopGraceful, Who: "alice"},
		pipeline.Event{
			Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeStopped,
			Error: &pipeline.ErrorInfo{Message: pipeline.ErrStopped.Error()},
		},
	))
	assert.NotContains(t, other, "Stopped after")
	assert.Contains(t, other, "│ "+pipeline.ErrStopped.Error()+"\n")

	// A failure no step line showed, such as a group's, is still reported
	// when the run also stopped after the element asked for.
	failed := lines(render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{
			Kind: pipeline.EventStopRequested, Path: "upgrade", Mode: pipeline.StopGraceful,
			By: "stop-after", Who: "upgrade/prechecks",
		},
		pipeline.Event{
			Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeStopped,
			Error: &pipeline.ErrorInfo{Message: pipeline.ErrStopped.Error() + "\nhealth: SkipWhen panicked: boom"},
		},
	))
	assert.Contains(t, failed, "Stopped after prechecks, as asked.")
	assert.Contains(t, failed, "SkipWhen panicked: boom")
}

// A viewer that replays a journal sees an attempt that never finished closed
// as the next starts: the steps it was in the middle of are marked, and
// listed in a box of its own.
func TestObserver_CatchupInterruptedAttemptShowsWhatWasInFlight(t *testing.T) {
	t.Parallel()

	ok := func(context.Context, *pipeline.StepContext) error { return nil }

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.EffectFunc("backup", func(_ context.Context, sc *pipeline.StepContext) error {
			return sc.RecordWarning("the snapshot is 40% larger")
		}),
		pipeline.Group("nodes", pipeline.EffectFunc("node1", ok)),
		pipeline.EffectFunc("finalise", ok),
	)
	require.NoError(t, err)

	crash := pipelinetest.CrashAfter("upgrade/nodes/node1", pipelinetest.Running)

	var buf bytes.Buffer

	_, err = pipeline.Run(t.Context(), plan, crash.Journal, catchupOpts(&buf)...)
	require.Error(t, err)
	require.True(t, crash.Crashed())

	crash.Restart()

	_, err = pipeline.Run(t.Context(), plan, crash.Journal, catchupOpts(&buf)...)
	require.NoError(t, err)

	st, err := crash.Journal.State()
	require.NoError(t, err)
	require.Equal(t, []string{"upgrade/nodes/node1"}, st.Attempts[0].InFlight)

	out := lines(catchupReplay(t, crash.Journal))
	assert.Contains(t, out, `✓ backup
▶ nodes
│ ↯ node1 interrupted
╭────────────────────────────────────────────────────────────────────────╮
│ Pipeline interrupted
│
│ Interrupted during:
│   ↯ nodes/node1
│
│ 1 warning:
│   ! backup — the snapshot is 40% larger
╰────────────────────────────────────────────────────────────────────────╯
╭────────────────────────────────────────────────────────────────────────╮
│                           Pipeline: upgrade
│                               attempt 2
`)
	assert.Contains(t, out, "│ Pipeline passed\n")
	assert.Equal(t, 1, strings.Count(out, "Pipeline interrupted"), "the attempt that finished isn't")
}

// An interrupted rollback names the steps whose Undo it was in the middle
// of, and one with nothing in flight is still closed.
func TestObserver_CatchupInterruptedRollbackAndNothingInFlight(t *testing.T) {
	t.Parallel()

	out := lines(render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade(), Rollback: true},
		pipeline.Event{Kind: pipeline.EventUndoStarted, Path: "upgrade/apply"},
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade(), Rollback: true, Attempt: 3},
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade(), Attempt: 4},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	))

	assert.Contains(t, out, `· apply — Install the packages
↯ apply interrupted
╭────────────────────────────────────────────────────────────────────────╮
│ Rollback interrupted
│
│ Interrupted during:
│   ↯ undo of apply
╰────────────────────────────────────────────────────────────────────────╯
`)
	assert.Contains(t, out, `rollback · attempt 3
│                       prechecks ➔ backup ➔ apply
╰────────────────────────────────────────────────────────────────────────╯
╭────────────────────────────────────────────────────────────────────────╮
│ Rollback interrupted
╰────────────────────────────────────────────────────────────────────────╯
`)
}

// A step a SkipWhen condition skipped says why on its line, where other
// skips give only their reason, and the condition's message isn't written
// a second time. A conditional step that runs messages as any other.
func TestObserver_CatchupConditionalSkipGivesItsReason(t *testing.T) {
	t.Parallel()

	ok := func(context.Context, *pipeline.StepContext) error { return nil }
	skip := func(why string) func(*pipeline.SkipContext) (string, bool) {
		return func(*pipeline.SkipContext) (string, bool) { return why, true }
	}

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Group("prechecks",
			pipeline.ObserveFunc("ring", ok).Description("Every node is up").
				SkipWhen(skip("the upgrade has started: nodes may be down")),
			pipeline.ObserveFunc("disks", func(_ context.Context, sc *pipeline.StepContext) error {
				sc.Info("92% full at most")

				return nil
			}).SkipWhen(func(*pipeline.SkipContext) (string, bool) { return "", false }),
			pipeline.ObserveFunc("quiet", ok).SkipWhen(skip("")),
		),
		pipeline.Group("health", pipeline.ObserveFunc("ping", ok)).SkipWhen(skip("checked by prechecks")),
		pipeline.EffectFunc("apply", ok),
	)
	require.NoError(t, err)

	var buf bytes.Buffer

	_, err = pipeline.Run(t.Context(), plan, pipeline.MemoryJournal(), catchupOpts(&buf)...)
	require.NoError(t, err)

	assert.Equal(t, `▶ prechecks
│ ⊘ ring — condition: the upgrade has started: nodes may be down
│ · disks
│ │ [INFO] 92% full at most
│ ✓ disks
│ ⊘ quiet — condition
✓ prechecks
⊘ health — condition: checked by prechecks
✓ apply
`, between(t, buf.String()))
}

// A rollback says why a step marked NoUndo has nothing to undo on the step's
// own line, where a step with no Undo says only that, and the rollback's
// message giving the reason isn't written a second time.
func TestObserver_CatchupNoUndoGivesItsReasonOnRollback(t *testing.T) {
	t.Parallel()

	ok := func(context.Context, *pipeline.StepContext) error { return nil }

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Effect("archive", pipeline.StepFuncs{Run: ok, Undo: ok}.Step()),
		pipeline.EffectFunc("edit", ok).NoUndo("archive's Undo restores /etc/app whole"),
		pipeline.EffectFunc("notify", ok),
	)
	require.NoError(t, err)

	j := pipeline.MemoryJournal()

	var buf bytes.Buffer

	_, err = pipeline.Run(t.Context(), plan, j, catchupOpts(&buf)...)
	require.NoError(t, err)

	buf.Reset()

	_, err = pipeline.Rollback(t.Context(), plan, j, catchupOpts(&buf)...)
	require.NoError(t, err)

	assert.Equal(t, `⊘ notify not undone — no-undo
⊘ edit not undone — no undo: archive's Undo restores /etc/app whole
↶ archive undone
`, between(t, buf.String()))

	// A message that merely looks like it, outside a rollback, is written.
	spec := plan.Spec()
	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: &spec},
		pipeline.Event{Kind: pipeline.EventMessage, Path: "upgrade/edit", Level: pipeline.LevelInfo, Message: "no undo: archive's Undo restores /etc/app whole"},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	)
	assert.Contains(t, out, "[INFO] no undo: archive's Undo restores /etc/app whole\n")
}

// catchupItems returns a new Items for sc, through whichever method the core
// this module builds against has: NewItems from v0.10.0, Items before it. CI
// builds the module against the released core and lints it against the one
// beside it, so the test must compile against both until it requires
// v0.10.0; then call sc.NewItems directly.
func catchupItems(sc *pipeline.StepContext) *pipeline.Items {
	if c, ok := any(sc).(interface {
		NewItems(ids ...string) *pipeline.Items
	}); ok {
		return c.NewItems()
	}

	return any(sc).(interface{ Items() *pipeline.Items }).Items()
}
