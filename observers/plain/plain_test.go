package plain_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/plain"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObserver_Rendering(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	obs := plain.New(&buf)
	plan := &pipeline.NodeSpec{Name: "upgrade", Path: "upgrade", Kind: pipeline.KindGroup, Children: []pipeline.NodeSpec{
		{Name: "prechecks", Path: "upgrade/prechecks", Kind: pipeline.KindGroup, Description: "Read-only checks"},
		{Name: "apply", Path: "upgrade/apply", Kind: pipeline.KindEffect, Description: "Install the packages"},
	}}

	for _, e := range []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: plan},
		{Kind: pipeline.EventGroupStarted, Path: "upgrade/prechecks"},
		{Kind: pipeline.EventStepStarted, Path: "upgrade/prechecks/ring"},
		{Kind: pipeline.EventStepRunning, Path: "upgrade/prechecks/ring"},
		{Kind: pipeline.EventProgress, Path: "upgrade/prechecks/ring", Message: "probing", Current: 2, Total: 3},
		{Kind: pipeline.EventStepFinished, Path: "upgrade/prechecks/ring", Outcome: pipeline.OutcomePassed, DurationMs: 1800},
		{Kind: pipeline.EventGroupFinished, Path: "upgrade/prechecks", Outcome: pipeline.OutcomePassed, DurationMs: 1900},
		{Kind: pipeline.EventStepFinished, Path: "upgrade/backup", Outcome: pipeline.OutcomeSkipped, Reason: pipeline.ReasonDone},
		{Kind: pipeline.EventStepStarted, Path: "upgrade/apply"},
		{Kind: pipeline.EventValue, Path: "upgrade/apply", Key: "previous", Value: json.RawMessage(`"8.1"`)},
		{Kind: pipeline.EventOutput, Path: "upgrade/apply", Stream: "stdout", Line: "E: dpkg was interrupted"},
		{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node7", ItemStatus: pipeline.ItemFailed, Message: "timeout"},
		{Kind: pipeline.EventMessage, Path: "upgrade/apply", Level: pipeline.LevelWarn, Message: "careful"},
		{Kind: pipeline.EventCustom, Path: "upgrade/apply", Type: "deploy.ready", Data: json.RawMessage(`{"port":443}`)},
		{Kind: pipeline.EventStepRetry, Path: "upgrade/apply", Try: 1, Error: &pipeline.ErrorInfo{Message: "flaky"}},
		{
			Kind: pipeline.EventStepFinished, Path: "upgrade/apply", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Message: "exit status 1"}, DurationMs: 400,
		},
		{
			Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Message: "upgrade/apply: exit status 1"}, DurationMs: 2300,
		},
	} {
		obs.OnEvent(t.Context(), e)
	}

	assert.Equal(t, `▶ upgrade
  ▶ prechecks — Read-only checks
      │ prechecks/ring: probing (2/3)
    ✓ ring (1.8s)
  ✓ prechecks (1.9s)
  ⊘ backup — done
  · apply — Install the packages
    │ apply: E: dpkg was interrupted
    │ apply: node7 failed — timeout
    │ apply: [WARN] careful
    │ apply: [deploy.ready] {"port":443}
    │ apply: try 1 failed — flaky, retrying
  ✗ apply — exit status 1 (400ms)
✗ upgrade failed — upgrade/apply: exit status 1 (2.3s)
`, buf.String())
}

func TestObserver_ARealRun(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g", pipeline.Effect("a", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
			_, _ = s.Stdout().Write([]byte("hello\n"))

			return nil
		}))),
	), pipeline.WithObservers(plain.New(&buf)))

	require.NoError(t, out.err)

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	assert.Equal(t, "▶ p", lines[0])
	assert.Equal(t, "  ▶ g", lines[1])
	assert.Equal(t, "      │ g/a: hello", lines[2])
	assert.True(t, strings.HasPrefix(lines[3], "    ✓ a"))
	assert.True(t, strings.HasPrefix(lines[len(lines)-1], "✓ p passed"))
}

// Steps in a parallel group interleave their output; each line names its
// step, even when steps in different groups share a name.
func TestObserver_AttributesInterleavedOutput(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	obs := plain.New(&buf)

	for _, e := range []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Path: "upgrade"},
		{Kind: pipeline.EventOutput, Path: "upgrade/nodes/node1/stop", Line: "stopping"},
		{Kind: pipeline.EventOutput, Path: "upgrade/nodes/node2/stop", Line: "stopping"},
		{Kind: pipeline.EventMessage, Path: "upgrade/nodes/node1/stop", Level: pipeline.LevelInfo, Message: "done"},
	} {
		obs.OnEvent(t.Context(), e)
	}

	assert.Equal(t, `▶ upgrade
        │ nodes/node1/stop: stopping
        │ nodes/node2/stop: stopping
        │ nodes/node1/stop: [INFO] done
`, buf.String())
}

// Two children of a parallel group can each hold a step of the same name,
// and their lines interleave, so what is beneath them is named by its path
// below the group. Everything else keeps its short name.
func TestObserver_NamesWhatRunsSideBySide(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	node := func(name string) pipeline.GroupNode {
		return pipeline.Group(name, pipeline.Effect("drain", ok())).
			OnFailure(pipeline.Effect("undrain", ok()))
	}

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Group("prechecks", pipeline.Observe("disk", ok())).Parallel(2),
		pipeline.Group("nodes", node("node1")).Parallel(2),
		pipeline.Group("after", pipeline.Effect("drain", ok())),
	)
	require.NoError(t, err)

	_, err = pipeline.Run(t.Context(), plan, pipeline.MemoryJournal(),
		pipeline.WithObservers(plain.New(&buf)),
		pipeline.WithClock(pipelinetest.NewFakeClock(time.Unix(0, 0))))
	require.NoError(t, err)

	assert.Equal(t, `▶ upgrade
  ▶ prechecks
    ✓ disk
  ✓ prechecks
  ▶ nodes
    ▶ node1
      ✓ node1/drain
    ✓ node1
  ✓ nodes
  ▶ after
    ✓ drain
  ✓ after
✓ upgrade passed
`, buf.String())
}

// A rollback's last line says what it did, not that something passed.
func TestObserver_ARollbackThatDoesNotPass(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	obs := plain.New(&buf)

	for _, e := range []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Path: "upgrade", Rollback: true},
		{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeFailed},
		{Kind: pipeline.EventRunStarted, Path: "upgrade"},
		{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeFailed},
	} {
		obs.OnEvent(t.Context(), e)
	}

	assert.Equal(t, `▶ upgrade (rollback)
✗ upgrade rollback failed
▶ upgrade
✗ upgrade failed
`, buf.String())
}

func TestObserver_AStoppedRun(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	obs := plain.New(&buf)

	for _, e := range []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Path: "upgrade"},
		{Kind: pipeline.EventGroupStarted, Path: "upgrade/DC1"},
		{Kind: pipeline.EventStopRequested, Path: "upgrade", Mode: pipeline.StopGraceful, By: "stopper", Who: "alice"},
		{Kind: pipeline.EventGroupFinished, Path: "upgrade/DC1", Outcome: pipeline.OutcomeStopped},
		{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeStopped},
	} {
		obs.OnEvent(t.Context(), e)
	}

	assert.Equal(t, `▶ upgrade
  ▶ DC1
■ stop requested by alice; running steps will finish
  ■ DC1
■ upgrade stopped
`, buf.String())
}

func TestObserver_ACancelRequest(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	plain.New(&buf).OnEvent(t.Context(), pipeline.Event{
		Kind: pipeline.EventStopRequested, Path: "upgrade", Mode: pipeline.StopCancel, By: "control", Who: "bob",
	})

	assert.Equal(t, "■ cancel requested by bob; running steps are cancelled\n", buf.String())
}

// A joined error has a line per error. Each line the observer writes for an
// element stays one line, with the duration on it; the journal keeps the
// message as it is.
func TestObserver_AJoinedErrorIsOneLine(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	obs := plain.New(&buf)

	for _, e := range []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Path: "p"},
		{Kind: pipeline.EventStepRetry, Path: "p/ok", Try: 1, Error: &pipeline.ErrorInfo{Message: "a: down\nb: down"}},
		{
			Kind: pipeline.EventStepFinished, Path: "p/ok", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Message: "first\n\n  second\r\n"}, DurationMs: 400,
		},
		{
			Kind: pipeline.EventRunFinished, Path: "p", Outcome: pipeline.OutcomeCancelled,
			Error: &pipeline.ErrorInfo{Message: "p/ok: context deadline exceeded\npipeline: the run was stopped"}, DurationMs: 2001,
		},
	} {
		obs.OnEvent(t.Context(), e)
	}

	assert.Equal(t, `▶ p
    │ ok: try 1 failed — a: down; b: down, retrying
  ✗ ok — first; second (400ms)
✗ p cancelled — p/ok: context deadline exceeded; pipeline: the run was stopped (2.001s)
`, buf.String())
}

func TestObserver_StepsThatFailInAGroupThatContinues(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("g", pipeline.Effect("a", fail("boom a")), pipeline.Effect("b", fail("boom b"))).ContinueOnError(),
	), pipeline.WithObservers(plain.New(&buf)),
		pipeline.WithClock(pipelinetest.NewFakeClock(time.Unix(0, 0))))

	require.Error(t, out.err)
	assert.Equal(t, "p/g/a: boom a\np/g/b: boom b", out.state.Element("p/g").Error.Message,
		"the journal keeps the message as it is")

	assert.Equal(t, `▶ p
  ▶ g
    ✗ a — boom a
    ✗ b — boom b
  ✗ g — p/g/a: boom a; p/g/b: boom b
✗ p failed — p/g/a: boom a; p/g/b: boom b
`, buf.String())
}

// A cancelled run's error is joined with ErrStopped.
func TestObserver_ACancelledRun(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	out := runPlan(t, ctx, mustPlan(t,
		pipeline.Effect("a", pipeline.StepFunc(func(ctx context.Context, _ *pipeline.StepContext) error {
			cancel()

			return ctx.Err()
		})),
	), pipeline.WithObservers(plain.New(&buf)),
		pipeline.WithClock(pipelinetest.NewFakeClock(time.Unix(0, 0))))

	require.ErrorIs(t, out.err, pipeline.ErrStopped)

	assert.Equal(t, `▶ p
  ✗ a — context canceled
✗ p cancelled — p/a: context canceled; pipeline: the run was stopped
`, buf.String())
}

// A message of several lines keeps its lines, and each names its step.
func TestObserver_EveryLineOfAMessageNamesItsStep(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	obs := plain.New(&buf)

	for _, e := range []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Path: "upgrade"},
		{Kind: pipeline.EventMessage, Path: "upgrade/nodes/node1", Level: pipeline.LevelInfo, Message: "checking\ncomplete"},
		{Kind: pipeline.EventItem, Path: "upgrade/nodes/node2", Item: "disk0", ItemStatus: pipeline.ItemFailed, Message: "a\nb"},
		{Kind: pipeline.EventWarning, Message: "observer fell\nbehind"},
	} {
		obs.OnEvent(t.Context(), e)
	}

	assert.Equal(t, `▶ upgrade
      │ nodes/node1: [INFO] checking
      │ nodes/node1: complete
      │ nodes/node2: disk0 failed — a
      │ nodes/node2: b
  │ [WARN] observer fell
  │ behind
`, buf.String())
}

// The warnings recorded in the attempt follow the run's last line, step
// warnings and warned items alike, so they aren't lost above it. An item
// counts by its latest result.
func TestObserver_ListsTheAttemptsWarnings(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("backup", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
			return s.RecordWarning("the snapshot is larger than the last one")
		})),
		pipeline.Group("nodes", pipeline.Effect("packages", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
			items := s.NewItems()
			items.Warn("node1", "slow mirror")
			items.Add("node1", nil, "")
			items.Add("node2", nil, "")
			items.Warn("node3", "held back\nat 2.3")

			return items.Err()
		}))),
	), pipeline.WithObservers(plain.New(&buf)),
		pipeline.WithClock(pipelinetest.NewFakeClock(time.Unix(0, 0))))

	require.NoError(t, out.err)
	require.Len(t, out.state.Warnings(), 2)

	assert.Equal(t, `✓ p passed
! 2 warnings
  backup — the snapshot is larger than the last one
  nodes/packages: node3 — held back; at 2.3
`, lastLines(buf.String(), 4))
}

// A run that fails or is cancelled lists its warnings too.
func TestObserver_ListsWarningsOfARunThatDoesNotPass(t *testing.T) {
	t.Parallel()

	warn := pipeline.Effect("a", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
		return s.RecordWarning("disk at 91%")
	}))

	t.Run("failed", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer

		out := runPlan(t, t.Context(), mustPlan(t, warn, pipeline.Effect("b", fail("boom"))),
			pipeline.WithObservers(plain.New(&buf)),
			pipeline.WithClock(pipelinetest.NewFakeClock(time.Unix(0, 0))))

		require.Error(t, out.err)
		assert.Equal(t, `✗ p failed — p/b: boom
! 1 warning
  a — disk at 91%
`, lastLines(buf.String(), 3))
	})

	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		out := runPlan(t, ctx, mustPlan(t, warn,
			pipeline.Effect("b", pipeline.StepFunc(func(ctx context.Context, s *pipeline.StepContext) error {
				s.NewItems().Warn("n1", "")

				cancel()

				return ctx.Err()
			})),
		), pipeline.WithObservers(plain.New(&buf)),
			pipeline.WithClock(pipelinetest.NewFakeClock(time.Unix(0, 0))))

		require.ErrorIs(t, out.err, pipeline.ErrStopped)
		assert.Equal(t, `✗ p cancelled — p/b: context canceled; pipeline: the run was stopped
! 2 warnings
  a — disk at 91%
  b: n1
`, lastLines(buf.String(), 4))
	})
}

// A run without warnings ends with its last line, and an observer forgets
// the warnings of the attempt before, and those its steps no longer have.
// What an Undo records is about the undoing, and stands once it passes.
func TestObserver_ListsOnlyWarningsThatStand(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	obs := plain.New(&buf)

	for _, e := range []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Path: "p"},
		{Kind: pipeline.EventWarning, Path: "p/a", Message: "first"},
		{Kind: pipeline.EventRunFinished, Path: "p", Outcome: pipeline.OutcomeStopped},
		{Kind: pipeline.EventRunStarted, Path: "p"},
		{Kind: pipeline.EventWarning, Path: "p/g/b", Message: "reset with its group"},
		{Kind: pipeline.EventGroupReset, Path: "p/g"},
		{Kind: pipeline.EventItem, Path: "p/c", Item: "x", ItemStatus: pipeline.ItemWarned},
		{Kind: pipeline.EventItem, Path: "p/c", Item: "x", ItemStatus: pipeline.ItemFailed, Message: "worse"},
		{Kind: pipeline.EventRunFinished, Path: "p", Outcome: pipeline.OutcomeFailed},
		{Kind: pipeline.EventRunStarted, Path: "p", Rollback: true},
		{Kind: pipeline.EventUndoStarted, Path: "p/d"},
		{Kind: pipeline.EventWarning, Path: "p/d", Message: "said by its undo"},
		{Kind: pipeline.EventUndoFinished, Path: "p/d", Outcome: pipeline.OutcomeUndone},
		{Kind: pipeline.EventRunFinished, Path: "p", Outcome: pipeline.OutcomePassed},
	} {
		obs.OnEvent(t.Context(), e)
	}

	assert.Equal(t, `▶ p
    │ a: [WARN] first
■ p stopped
! 1 warning
  a — first
▶ p
      │ g/b: [WARN] reset with its group
  ↺ g reset: a resume runs it again from the start
    │ c: x warned
    │ c: x failed — worse
✗ p failed
▶ p (rollback)
    │ d: [WARN] said by its undo
  ↶ d undone
✓ p rolled back
! 1 warning
  d — said by its undo
`, buf.String())
}

// A warned item's ID is kept on one line, as its message is, so its warning
// isn't split across lines.
func TestObserver_KeepsAWarnedItemOnOneLine(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	obs := plain.New(&buf)

	for _, e := range []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Path: "p"},
		{Kind: pipeline.EventItem, Path: "p/a", Item: "first\nsecond", ItemStatus: pipeline.ItemWarned, Message: "slow"},
		{Kind: pipeline.EventRunFinished, Path: "p", Outcome: pipeline.OutcomePassed},
	} {
		obs.OnEvent(t.Context(), e)
	}

	assert.Equal(t, `! 1 warning
  a: first; second — slow
`, lastLines(buf.String(), 2))
}

// A live item's ID is kept on one line too, while its message's lines are
// written one per line, as other details' are.
func TestObserver_KeepsALiveItemOnOneLine(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	obs := plain.New(&buf)

	for _, e := range []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Path: "p"},
		{Kind: pipeline.EventItem, Path: "p/a", Item: "first\nsecond", ItemStatus: pipeline.ItemPassed, Message: "a\nb"},
	} {
		obs.OnEvent(t.Context(), e)
	}

	assert.Equal(t, `▶ p
    │ a: first; second passed — a
    │ a: b
`, buf.String())
}

// An item's warning is listed where its latest result put it: one that
// warns again moves after those recorded since, and those of many items
// that warn and then pass are all gone.
func TestObserver_ListsAnItemByItsLatestResult(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	obs := plain.New(&buf)

	events := make([]pipeline.Event, 0, 4+2*100+2)
	events = append(events,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "p"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "p/a", Item: "x", ItemStatus: pipeline.ItemWarned, Message: "one"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "p/a", Item: "y", ItemStatus: pipeline.ItemWarned, Message: "two"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "p/b", Item: "x", ItemStatus: pipeline.ItemWarned, Message: "three"},
	)

	for i := range 100 {
		item := fmt.Sprintf("n%d", i)
		events = append(events,
			pipeline.Event{Kind: pipeline.EventItem, Path: "p/a", Item: item, ItemStatus: pipeline.ItemWarned},
			pipeline.Event{Kind: pipeline.EventItem, Path: "p/a", Item: item, ItemStatus: pipeline.ItemPassed})
	}

	events = append(events,
		pipeline.Event{Kind: pipeline.EventItem, Path: "p/a", Item: "x", ItemStatus: pipeline.ItemWarned, Message: "four"},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "p", Outcome: pipeline.OutcomePassed})

	for _, e := range events {
		obs.OnEvent(t.Context(), e)
	}

	assert.Equal(t, `! 3 warnings
  a: y — two
  b: x — three
  a: x — four
`, lastLines(buf.String(), 4))
}

// lastLines returns the last n lines of s.
func lastLines(s string, n int) string {
	lines := strings.SplitAfter(strings.TrimSuffix(s, "\n"), "\n")

	return strings.Join(lines[max(0, len(lines)-n):], "") + "\n"
}

func TestObserver_AGate(t *testing.T) {
	t.Parallel()

	var buf strings.Builder

	obs := plain.New(&buf)
	deadline := time.Date(2026, 11, 12, 15, 0, 0, 0, time.UTC)

	for _, e := range []pipeline.Event{
		{Kind: pipeline.EventGateWaiting, Path: "upgrade/go", Prompt: "Go on?", Deadline: deadline},
		{Kind: pipeline.EventGateReleased, Path: "upgrade/go", By: "control", Who: "alice"},
		{Kind: pipeline.EventGateReleased, Path: "upgrade/go", By: "timeout", Policy: pipeline.TimeoutContinue},
	} {
		obs.OnEvent(t.Context(), e)
	}

	assert.Equal(t, `  ⏸ go — Go on? (waiting until 2026-11-12T15:00:00Z)
  ▶ go approved by alice (control)
  ▶ go timed out: continue
`, buf.String())
}

// The plain observer keeps a warned target's warning when a targets event
// with a status this release doesn't know names it, as replay keeps its
// result.
func TestObserver_KeepsAWarningOverATargetsStatusItDoesNotKnow(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	o := plain.New(&buf)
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

func TestObserver_SaysWhatItResumes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		rollback bool
		resumes  pipeline.ResumeInfo
		want     string
	}{
		{
			"interrupted", false,
			pipeline.ResumeInfo{Attempt: 3, Interrupted: true},
			"resuming after attempt 3, interrupted",
		},
		{
			"interrupted during", false,
			pipeline.ResumeInfo{Attempt: 1, Interrupted: true, InFlight: []string{"p/g/a", "p/g/b"}},
			"resuming after attempt 1, interrupted during p/g/a, p/g/b",
		},
		{
			"failed", false,
			pipeline.ResumeInfo{Attempt: 2, Outcome: pipeline.OutcomeFailed},
			"resuming after attempt 2, which failed",
		},
		{
			"stopped", false,
			pipeline.ResumeInfo{Attempt: 1, Outcome: pipeline.OutcomeStopped},
			"resuming after attempt 1, which was stopped",
		},
		{
			"rollback after a run", true,
			pipeline.ResumeInfo{Attempt: 1, Outcome: pipeline.OutcomeCancelled},
			"rolling back after attempt 1, which was cancelled",
		},
		{
			"rollback after a rollback", true,
			pipeline.ResumeInfo{Attempt: 2, Rollback: true, Outcome: pipeline.OutcomeFailed},
			"resuming the rollback after attempt 2, which failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer

			resumes := tc.resumes
			plain.New(&buf).OnEvent(context.Background(), pipeline.Event{
				Kind: pipeline.EventRunStarted, Path: "p", Rollback: tc.rollback, Resumes: &resumes,
			})

			want := "▶ p\n"
			if tc.rollback {
				want = "▶ p (rollback)\n"
			}

			assert.Equal(t, want+"  ↻ "+tc.want+"\n", buf.String())
		})
	}
}

func TestObserver_ARollback(t *testing.T) {
	t.Parallel()

	var b strings.Builder

	plan := mustPlan(t,
		pipeline.Effect("backup", pipeline.StepFuncs{Run: nothing, Undo: nothing}.Step()),
		pipeline.Effect("apply", ok()).NoUndo("the backup has it"),
	)
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)

	_, err = pipeline.Rollback(t.Context(), plan, j, pipeline.WithObservers(plain.New(&b)))
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	assert.Equal(t, "▶ p (rollback)", lines[0])
	assert.Equal(t, "    │ apply: [INFO] no undo: the backup has it", lines[1])
	assert.Equal(t, "  ⊘ apply not undone — no-undo", lines[2])
	assert.True(t, strings.HasPrefix(lines[3], "  ↶ backup undone"), lines[3])
	assert.True(t, strings.HasPrefix(lines[4], "✓ p rolled back"), lines[4])
}

// The plain observer shows a permanent failure as any other: by the wrapped
// error's own message, and with no retry.
func TestObserver_ShowsAPermanentError(t *testing.T) {
	t.Parallel()

	var buf strings.Builder

	_, err := pipeline.Run(t.Context(), mustPlan(t,
		pipeline.Effect("a", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
			return pipeline.Permanent(errors.New("bad input"))
		})).Tries(3, 0),
	), pipeline.MemoryJournal(), pipeline.WithObservers(plain.New(&buf)))

	require.Error(t, err)
	assert.Contains(t, buf.String(), "bad input")
	assert.NotContains(t, buf.String(), "retrying")
}
