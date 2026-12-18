package terminal_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// targetsNodes returns n target ids, node1 to noden.
func targetsNodes(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("node%d", i+1)
	}

	return ids
}

// A step that names its targets gets one line for them, which names them
// when there are few and only counts them when there are many, and each
// result's row says how many are back. A target that answered and never
// got a result is counted on the step's line.
func TestObserver_TargetsNamedBeforeTheirResults(t *testing.T) {
	t.Parallel()

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.EffectFunc("drain", func(_ context.Context, sc *pipeline.StepContext) error {
			items := sc.NewItems("web1", "web2")
			items.Answered("web2")
			items.Add("web2", nil, "drained")
			items.Warn("web1", "slow to drain")

			return items.Err()
		}),
		pipeline.EffectFunc("packages", func(_ context.Context, sc *pipeline.StepContext) error {
			nodes := targetsNodes(12)
			items := sc.NewItems(nodes...)

			// Replies come in any order, some before their results.
			items.Answered("node3")
			items.Answered("node7")
			items.Add("node3", nil, "2.4 installed")

			for _, id := range nodes {
				switch id {
				case "node3":
				case "node5":
					items.Add(id, errors.New("dpkg was interrupted"), "")
				case "node7":
					// It answered, and its result never came.
				case "node9":
					items.Skip(id, "already on 2.4")
				default:
					items.Add(id, nil, "")
				}
			}

			return items.Err()
		}),
	)
	require.NoError(t, err)

	var buf bytes.Buffer

	_, err = pipeline.Run(t.Context(), plan, pipeline.MemoryJournal(), catchupOpts(&buf)...)
	require.Error(t, err)

	pipelinetest.Golden(t, "targets-named", buf.Bytes())

	// A viewer that replays the journal draws the same.
	j := pipeline.MemoryJournal()

	buf.Reset()
	_, err = pipeline.Run(t.Context(), plan, j, catchupOpts(&buf)...)
	require.Error(t, err)
	assert.Equal(t, buf.String(), catchupReplay(t, j))
}

// Targets mid-run: one line for 300 targets, and a row for each result so
// far, which counts the targets that answered as back, with no step line
// yet to sum them.
func TestObserver_TargetsMidRun(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventStepStarted, Path: "upgrade/backup"},
		pipeline.Event{Kind: pipeline.EventTargets, Path: "upgrade/backup", ItemStatus: pipeline.ItemPending, Targets: targetsNodes(300)},
		pipeline.Event{Kind: pipeline.EventTargets, Path: "upgrade/backup", ItemStatus: pipeline.ItemAnswered, Targets: []string{"node12"}},
		pipeline.Event{Kind: pipeline.EventTargets, Path: "upgrade/backup", ItemStatus: pipeline.ItemAnswered, Targets: []string{"node40"}},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/backup", Item: "node12", ItemStatus: pipeline.ItemPassed},
		pipeline.Event{Kind: pipeline.EventTargets, Path: "upgrade/backup", ItemStatus: pipeline.ItemAnswered, Targets: []string{"node2"}},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/backup", Item: "node40", ItemStatus: pipeline.ItemWarned, Message: "disk 91% full"},
		// A result for a target the step never named has no count.
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/backup", Item: "witness", ItemStatus: pipeline.ItemPassed},
	)

	assert.Equal(t, `· backup
│ ◌ 300 targets pending
│ ✓ node12 · 2 of 300 back
│ ! node40 · 3 of 300 back — disk 91% full
│ ✓ witness
`, out[strings.LastIndex(out, "╯\n")+len("╯\n"):])
}

// A target named again, as the next try names it, has no result: the
// warning its last one gave no longer stands, and the step's line counts it
// pending. A result it had before it was named counts as back.
func TestObserver_TargetsNamedAgain(t *testing.T) {
	t.Parallel()

	targets := func(status pipeline.ItemStatus, ids ...string) pipeline.Event {
		return pipeline.Event{Kind: pipeline.EventTargets, Path: "upgrade/apply", ItemStatus: status, Targets: ids}
	}

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventStepRunning, Path: "upgrade/apply", Try: 1},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node1", ItemStatus: pipeline.ItemWarned, Message: "held back"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node2", ItemStatus: pipeline.ItemWarned, Message: "slow"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node3", ItemStatus: pipeline.ItemWarned, Message: "reboot due"},
		pipeline.Event{Kind: pipeline.EventStepRetry, Path: "upgrade/apply", Try: 1, Error: &pipeline.ErrorInfo{Message: "flaky"}},
		pipeline.Event{Kind: pipeline.EventStepRunning, Path: "upgrade/apply", Try: 2},
		targets(pipeline.ItemPending, "node1"),
		targets(pipeline.ItemAnswered, "node2"),
		// node3 keeps its result, and a status this release doesn't know
		// changes nothing.
		targets(pipeline.ItemStatus("lost"), "node3"),
		targets(pipeline.ItemPending, "node3", "node4"),
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node3", ItemStatus: pipeline.ItemWarned, Message: "reboot due"},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/apply", Outcome: pipeline.OutcomePassed},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	)

	assert.Contains(t, out, "│ ◌ 1 target pending: node1\n")
	assert.Contains(t, out, "│ ◌ 2 targets pending: node3, node4\n")
	assert.Contains(t, out, "│ ! node3 · 2 of 4 back — reboot due\n")
	assert.Contains(t, out, "✓ apply · 1 warned, 1 answered, 2 pending\n")

	box := out[strings.LastIndex(out, "╭"):]
	assert.Contains(t, box, "1 warning:")
	assert.Contains(t, box, "apply: node3 — reboot due")
	assert.NotContains(t, box, "held back")
	assert.NotContains(t, box, "slow")
}

// An attempt that resumes one that did not pass says which, and how it
// ended, under its opening box.
func TestObserver_TargetsResumeLine(t *testing.T) {
	t.Parallel()

	started := func(rollback bool, r *pipeline.ResumeInfo) string {
		out := render(t, pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade(), Attempt: 2, Rollback: rollback, Resumes: r})

		return out[strings.LastIndex(out, "╯\n")+len("╯\n"):]
	}

	interrupted := &pipeline.ResumeInfo{
		Run: "r1", Attempt: 1, Interrupted: true, InFlight: []string{"upgrade/prechecks/disks", "upgrade/apply"},
	}

	assert.Equal(t, "↻ resuming after attempt 1, interrupted during prechecks/disks, apply\n", started(false, interrupted))
	assert.Equal(t, "↻ resuming after attempt 1, interrupted\n", started(false, &pipeline.ResumeInfo{Attempt: 1, Interrupted: true}))
	assert.Equal(t, "↻ resuming after attempt 3, which failed\n", started(false, &pipeline.ResumeInfo{Attempt: 3, Outcome: pipeline.OutcomeFailed}))
	assert.Equal(t, "↻ rolling back after attempt 1, which was stopped\n", started(true, &pipeline.ResumeInfo{Attempt: 1, Outcome: pipeline.OutcomeStopped}))
	assert.Equal(t, "↻ resuming the rollback after attempt 2, which was cancelled\n",
		started(true, &pipeline.ResumeInfo{Attempt: 2, Rollback: true, Outcome: pipeline.OutcomeCancelled}))
	assert.Empty(t, started(false, nil))
}

// A real run that resumes a failed attempt says so, and so does a viewer
// following the journal: the line comes from run.started alone.
func TestObserver_TargetsResumeOfARealRun(t *testing.T) {
	t.Parallel()

	fail := true

	plan, err := pipeline.NewPlan("deploy",
		pipeline.EffectFunc("migrate", func(context.Context, *pipeline.StepContext) error {
			if fail {
				return errors.New("lock held")
			}

			return nil
		}),
	)
	require.NoError(t, err)

	j := pipeline.MemoryJournal()

	var buf bytes.Buffer

	_, err = pipeline.Run(t.Context(), plan, j, catchupOpts(&buf)...)
	require.Error(t, err)

	fail = false

	buf.Reset()
	_, err = pipeline.Run(t.Context(), plan, j, catchupOpts(&buf)...)
	require.NoError(t, err)

	assert.Contains(t, buf.String(), "╯\n↻ resuming after attempt 1, which failed\n✓ migrate\n")
}

// A SkipWhen reason of more than one line stays on the skipped step's line.
func TestObserver_TargetsSkipReasonOnOneLine(t *testing.T) {
	t.Parallel()

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.ObserveFunc("backup", func(context.Context, *pipeline.StepContext) error { return nil }).
			SkipWhen(func(*pipeline.SkipContext) (string, bool) { return "a snapshot\nwas taken today\n", true }),
	)
	require.NoError(t, err)

	var buf bytes.Buffer

	_, err = pipeline.Run(t.Context(), plan, pipeline.MemoryJournal(), catchupOpts(&buf)...)
	require.NoError(t, err)

	assert.Equal(t, "⊘ backup — condition: a snapshot; was taken today\n", between(t, buf.String()))
}
