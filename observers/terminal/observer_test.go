package terminal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/terminal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Writing to a buffer, the observer uses no color, so output compares
// exactly.

func render(t *testing.T, events ...pipeline.Event) string {
	t.Helper()

	var buf bytes.Buffer

	obs := terminal.New(&buf)
	for _, e := range events {
		obs.OnEvent(t.Context(), e)
	}

	return buf.String()
}

// lines drops the boxes' right edges and padding, so expectations stay
// readable.
func lines(s string) string {
	out := strings.Split(s, "\n")
	for i, l := range out {
		out[i] = strings.TrimRight(strings.TrimSuffix(l, "│"), " ")
	}

	return strings.Join(out, "\n")
}

func upgrade() *pipeline.NodeSpec {
	return &pipeline.NodeSpec{
		Name: "upgrade", Path: "upgrade", Kind: pipeline.KindGroup, Description: "Upgrade the cluster",
		Children: []pipeline.NodeSpec{
			{
				Name: "prechecks", Path: "upgrade/prechecks", Kind: pipeline.KindGroup, Description: "Read-only checks",
				Children: []pipeline.NodeSpec{
					{Name: "ring", Path: "upgrade/prechecks/ring", Kind: pipeline.KindEnsure},
					{Name: "disks", Path: "upgrade/prechecks/disks", Kind: pipeline.KindEnsure},
				},
			},
			{Name: "backup", Path: "upgrade/backup", Kind: pipeline.KindEffect},
			{Name: "apply", Path: "upgrade/apply", Kind: pipeline.KindEffect, Description: "Install the packages"},
		},
	}
}

func TestObserver_SequentialRun(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade(), Attempt: 2},
		pipeline.Event{Kind: pipeline.EventGroupStarted, Path: "upgrade/prechecks"},
		pipeline.Event{Kind: pipeline.EventStepStarted, Path: "upgrade/prechecks/ring"},
		pipeline.Event{Kind: pipeline.EventStepRunning, Path: "upgrade/prechecks/ring"},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/prechecks/ring", Outcome: pipeline.OutcomePassed, DurationMs: 1800},
		pipeline.Event{Kind: pipeline.EventStepStarted, Path: "upgrade/prechecks/disks"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/prechecks/disks", Item: "node1", ItemStatus: pipeline.ItemPassed},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/prechecks/disks", Item: "node2", ItemStatus: pipeline.ItemFailed, Message: "92% full"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/prechecks/disks", Item: "node2", ItemStatus: pipeline.ItemPassed, Message: "cleaned"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/prechecks/disks", Item: "node3", ItemStatus: pipeline.ItemSkipped, Message: "down"},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/prechecks/disks", Outcome: pipeline.OutcomePassed, DurationMs: 900},
		pipeline.Event{Kind: pipeline.EventGroupFinished, Path: "upgrade/prechecks", Outcome: pipeline.OutcomePassed, DurationMs: 2700},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/backup", Outcome: pipeline.OutcomeSkipped, Reason: pipeline.ReasonDone},
		pipeline.Event{Kind: pipeline.EventStepStarted, Path: "upgrade/apply"},
		pipeline.Event{Kind: pipeline.EventValue, Path: "upgrade/apply", Key: "previous", Value: json.RawMessage(`"8.1"`)},
		pipeline.Event{Kind: pipeline.EventOutput, Path: "upgrade/apply", Stream: "stdout", Line: "Unpacking app-core (2.4) ..."},
		pipeline.Event{Kind: pipeline.EventOutput, Path: "upgrade/apply", Stream: "stderr", Line: "E: dpkg was interrupted"},
		pipeline.Event{Kind: pipeline.EventMessage, Path: "upgrade/apply", Level: pipeline.LevelWarn, Message: "careful"},
		pipeline.Event{Kind: pipeline.EventProgress, Path: "upgrade/apply", Message: "configuring", Current: 2, Total: 3},
		pipeline.Event{Kind: pipeline.EventCustom, Path: "upgrade/apply", Type: "deploy.ready", Data: json.RawMessage(`{"port":443}`)},
		pipeline.Event{Kind: pipeline.EventStepRetry, Path: "upgrade/apply", Try: 1, Error: &pipeline.ErrorInfo{Message: "flaky"}},
		pipeline.Event{
			Kind: pipeline.EventStepFinished, Path: "upgrade/apply", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Message: "exit status 1"}, DurationMs: 400,
		},
		pipeline.Event{
			Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Message: "upgrade/apply: exit status 1"}, DurationMs: 3100,
		},
	)

	golden(t, "sequential-run", []byte(out))
}

func rolling() *pipeline.NodeSpec {
	return &pipeline.NodeSpec{
		Name: "upgrade", Path: "upgrade", Kind: pipeline.KindGroup,
		Children: []pipeline.NodeSpec{
			{Name: "nodes", Path: "upgrade/nodes", Kind: pipeline.KindGroup, Parallel: true, Children: []pipeline.NodeSpec{
				{Name: "node1", Path: "upgrade/nodes/node1", Kind: pipeline.KindGroup, Children: []pipeline.NodeSpec{
					{Name: "packages", Path: "upgrade/nodes/node1/packages", Kind: pipeline.KindEffect},
				}},
				{Name: "node10", Path: "upgrade/nodes/node10", Kind: pipeline.KindEffect},
			}},
		},
	}
}

func TestObserver_ParallelLinesNameTheirElement(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: rolling()},
		pipeline.Event{Kind: pipeline.EventGroupStarted, Path: "upgrade/nodes"},
		pipeline.Event{Kind: pipeline.EventGroupStarted, Path: "upgrade/nodes/node1"},
		pipeline.Event{Kind: pipeline.EventStepStarted, Path: "upgrade/nodes/node10"},
		pipeline.Event{Kind: pipeline.EventStepStarted, Path: "upgrade/nodes/node1/packages"},
		pipeline.Event{Kind: pipeline.EventOutput, Path: "upgrade/nodes/node1/packages", Stream: "stdout", Line: "Unpacking"},
		pipeline.Event{Kind: pipeline.EventOutput, Path: "upgrade/nodes/node10", Stream: "stderr", Line: "warning: low disk"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/nodes/node10", Item: "disk0", ItemStatus: pipeline.ItemPassed},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/nodes/node1/packages", Outcome: pipeline.OutcomePassed, DurationMs: 4000},
		pipeline.Event{Kind: pipeline.EventGroupFinished, Path: "upgrade/nodes/node1", Outcome: pipeline.OutcomePassed, DurationMs: 4100},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/nodes/node10", Outcome: pipeline.OutcomePassed, DurationMs: 5000},
		pipeline.Event{Kind: pipeline.EventGroupFinished, Path: "upgrade/nodes", Outcome: pipeline.OutcomePassed, DurationMs: 5000},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed, DurationMs: 5000},
	)

	assert.Equal(t, `▶ nodes
│ ▶ node1
│ │ [node1/packages] │ Unpacking
│ │ [node10        ] ┃ warning: low disk
│ │ [node10        ] │ ✓ disk0
│ ✓ node1/packages (4s)
│ ✓ node1 (4.1s)
│ ✓ node10 · 1 passed (5s)
✓ nodes (5s)
`, between(t, out))
}

func TestObserver_NestedParallelGroupsNameInFull(t *testing.T) {
	t.Parallel()

	spec := &pipeline.NodeSpec{Name: "run", Path: "run", Kind: pipeline.KindGroup, Children: []pipeline.NodeSpec{
		{Name: "regions", Path: "run/regions", Kind: pipeline.KindGroup, Parallel: true, Children: []pipeline.NodeSpec{
			{Name: "eu", Path: "run/regions/eu", Kind: pipeline.KindGroup, Parallel: true, Children: []pipeline.NodeSpec{
				{Name: "n1", Path: "run/regions/eu/n1", Kind: pipeline.KindEffect},
			}},
			{Name: "us", Path: "run/regions/us", Kind: pipeline.KindGroup, Parallel: true, Children: []pipeline.NodeSpec{
				{Name: "n1", Path: "run/regions/us/n1", Kind: pipeline.KindEffect},
			}},
		}},
	}}

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "run", Plan: spec},
		pipeline.Event{Kind: pipeline.EventOutput, Path: "run/regions/eu/n1", Line: "a"},
		pipeline.Event{Kind: pipeline.EventOutput, Path: "run/regions/us/n1", Line: "b"},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "run/regions/us/n1", Outcome: pipeline.OutcomePassed},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "run", Outcome: pipeline.OutcomePassed},
	)

	assert.Equal(t, `│ │ [eu/n1] │ a
│ │ [us/n1] │ b
│ ✓ us/n1
`, between(t, out))
}

func TestObserver_UndoCountsItsItems(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade(), Rollback: true},
		pipeline.Event{Kind: pipeline.EventUndoStarted, Path: "upgrade/backup"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/backup", Item: "node1", ItemStatus: pipeline.ItemPassed},
		pipeline.Event{Kind: pipeline.EventUndoFinished, Path: "upgrade/backup", Outcome: pipeline.OutcomeUndone},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	)

	assert.Equal(t, `· backup
│ ✓ node1
↶ backup undone · 1 passed
`, between(t, out))
}

func TestObserver_EveryLineOfAMultilineDetailIsPrefixed(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: rolling()},
		pipeline.Event{Kind: pipeline.EventMessage, Path: "upgrade/nodes/node10", Level: pipeline.LevelInfo, Message: "checking\ncomplete"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/nodes/node10", Item: "disk0", ItemStatus: pipeline.ItemFailed, Message: "a\nb"},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	)

	assert.Equal(t, `│ │ [node10        ] │ [INFO] checking
│ │ [node10        ] │ complete
│ │ [node10        ] │ ✗ disk0 — a
│ │ [node10        ] │ b
`, between(t, out))
}

func TestObserver_MultilineErrorsStayInTheTree(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{
			Kind: pipeline.EventGroupFinished, Path: "upgrade/prechecks", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Message: "ring: down\ndisks: full"},
		},
		pipeline.Event{
			Kind: pipeline.EventStepFinished, Path: "upgrade/prechecks/ring", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Message: "a\nb"},
		},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeFailed},
	)

	assert.Equal(t, `✗ prechecks — ring: down
  disks: full
│ ✗ ring — a
│   b
`, between(t, out))
	assert.Contains(t, lines(out), `│   ✗ prechecks/ring — a
│     b`)
}

// TestObserver_CancelledStepsAreListedApart covers a cancel: the steps it
// cut short didn't fail on their own.
func TestObserver_CancelledStepsAreListedApart(t *testing.T) {
	t.Parallel()

	cancelled := &pipeline.ErrorInfo{Kind: pipeline.ErrorCancelled, Message: "context canceled"}

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{
			Kind: pipeline.EventStepFinished, Path: "upgrade/backup", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Message: "disk full"},
		},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/apply", Outcome: pipeline.OutcomeFailed, Error: cancelled},
		// A cancel during a retry's backoff keeps the try's error.
		pipeline.Event{
			Kind: pipeline.EventStepFinished, Path: "upgrade/prechecks/ring", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Kind: pipeline.ErrorCancelled, Message: "ring down\ncontext canceled"},
		},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeCancelled},
	)

	assert.Contains(t, lines(out), `│ Failed:
│   ✗ backup — disk full
│
│ Cancelled:
│   ■ apply
│   ■ prechecks/ring — ring down
│     context canceled
│
│ Running it again`)
}

// TestObserver_AWaitingGateNamesItself covers a warning from a gate's
// approver while the gate waits: the gate's line already names it.
func TestObserver_AWaitingGateNamesItself(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventStepStarted, Path: "upgrade/approve"},
		pipeline.Event{Kind: pipeline.EventGateWaiting, Path: "upgrade/approve", Prompt: "Go?"},
		pipeline.Event{Kind: pipeline.EventMessage, Path: "upgrade/approve", Level: pipeline.LevelWarn, Message: "approver withdrew"},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeStopped},
	)

	assert.Equal(t, `⏸ approve — Go?
│ [WARN] approver withdrew
`, between(t, out))
}

// TestObserver_RunLevelMessagesOpenNoStep covers AsyncObserver's warning
// that it dropped events, which has no path.
func TestObserver_RunLevelMessagesOpenNoStep(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventMessage, Level: pipeline.LevelWarn, Message: "observer fell behind"},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	)

	assert.Equal(t, "[WARN] observer fell behind\n", between(t, out))
}

// between returns what a run wrote between its two boxes.
func between(t *testing.T, out string) string {
	t.Helper()

	parts := strings.Split(out, "╯\n")
	require.Len(t, parts, 3)

	return strings.SplitN(parts[1], "╭", 2)[0]
}

func TestObserver_StopsGatesAndResets(t *testing.T) {
	t.Parallel()

	who := "alice"
	until := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventStepStarted, Path: "upgrade/approve"},
		pipeline.Event{Kind: pipeline.EventGateWaiting, Path: "upgrade/approve", Prompt: "Upgrade region 2?", Deadline: until},
		pipeline.Event{Kind: pipeline.EventGateReleased, Path: "upgrade/approve", By: "control", Who: who},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/approve", Outcome: pipeline.OutcomePassed},
		pipeline.Event{Kind: pipeline.EventGroupReset, Path: "upgrade/prechecks"},
		pipeline.Event{Kind: pipeline.EventStopRequested, Who: who},
		pipeline.Event{
			Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeStopped,
			Error: &pipeline.ErrorInfo{Message: "pipeline: stopped"}, DurationMs: 60000,
		},
	)

	assert.Equal(t, `⏸ approve — Upgrade region 2? (waiting until 2026-11-13T12:00:00Z)
▶ approve approved by alice (control)
✓ approve
↺ prechecks reset: a resume runs it again from the start
■ stop requested by alice; running steps will finish
`, between(t, out))
	assert.Contains(t, lines(out), `│ Pipeline stopped
│
│ pipeline: stopped
│
│ Running it again resumes where it stopped.
│
│ Total time: 1m0s`)
}

// A warning a step recorded reads as a warning it only messaged does, and an
// item that warned has a mark and a count of its own.
func TestObserver_RecordedWarningsAndItemsThatWarned(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventStepStarted, Path: "upgrade/apply"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node1", ItemStatus: pipeline.ItemPassed},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node2", ItemStatus: pipeline.ItemWarned, Message: "clock is 2s out"},
		pipeline.Event{Kind: pipeline.EventWarning, Path: "upgrade/apply", Message: "the old packages could not be removed"},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/apply", Outcome: pipeline.OutcomePassed, DurationMs: 400},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed, DurationMs: 400},
	)

	assert.Equal(t, `· apply — Install the packages
│ ✓ node1
│ ! node2 — clock is 2s out
│ [WARN] the old packages could not be removed
✓ apply · 1 passed, 1 warned (400ms)
`, between(t, out))
}

// The closing box lists the warnings recorded in the attempt, a step's and
// its items' alike, after what failed. An item counts by its latest result,
// and a step in a group that was reset has none.
func TestObserver_TheClosingBoxListsWarnings(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventWarning, Path: "upgrade/prechecks/ring", Message: "reset with its group"},
		pipeline.Event{Kind: pipeline.EventGroupReset, Path: "upgrade/prechecks"},
		pipeline.Event{Kind: pipeline.EventWarning, Path: "upgrade/backup", Message: "the snapshot is\n40% larger"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node1", ItemStatus: pipeline.ItemWarned, Message: "slow"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node1", ItemStatus: pipeline.ItemPassed},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node2", ItemStatus: pipeline.ItemWarned, Message: "held back"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node3", ItemStatus: pipeline.ItemWarned},
		pipeline.Event{
			Kind: pipeline.EventStepFinished, Path: "upgrade/apply", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Message: "exit status 1"},
		},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeFailed, DurationMs: 400},
	)

	golden(t, "closing-box-warnings", []byte(out[strings.LastIndex(out, "╭"):]))
}

// A rollback's closing box lists what each Undo that passed recorded: it is
// about the undoing, and stands.
func TestObserver_TheClosingBoxListsAnUndosWarnings(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade(), Rollback: true},
		pipeline.Event{Kind: pipeline.EventUndoStarted, Path: "upgrade/apply"},
		pipeline.Event{Kind: pipeline.EventWarning, Path: "upgrade/apply", Message: "left a lock file"},
		pipeline.Event{Kind: pipeline.EventUndoFinished, Path: "upgrade/apply", Outcome: pipeline.OutcomeUndone},
		pipeline.Event{Kind: pipeline.EventUndoStarted, Path: "upgrade/backup"},
		pipeline.Event{Kind: pipeline.EventWarning, Path: "upgrade/backup", Message: "could not remove a temp archive"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/backup", Item: "node1", ItemStatus: pipeline.ItemWarned, Message: "restored by hand"},
		pipeline.Event{Kind: pipeline.EventUndoFinished, Path: "upgrade/backup", Outcome: pipeline.OutcomeUndone},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	)

	box := out[strings.LastIndex(out, "╭"):]
	assert.Contains(t, box, "3 warnings:")
	assert.Contains(t, box, "apply — left a lock file")
	assert.Contains(t, box, "backup — could not remove a temp archive")
	assert.Contains(t, box, "backup: node1 — restored by hand")
}

// What a try that failed recorded no longer stands once the next try calls
// Run, but what that try's Check recorded before does. A core before
// v0.11.0 numbers no try, and every try's warnings stand.
func TestObserver_TheClosingBoxListsTheLastTrysWarnings(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventStepRunning, Path: "upgrade/backup", Try: 1},
		pipeline.Event{Kind: pipeline.EventWarning, Path: "upgrade/backup", Message: "the mirror timed out", Try: 1},
		pipeline.Event{Kind: pipeline.EventStepRetry, Path: "upgrade/backup", Try: 1},
		pipeline.Event{Kind: pipeline.EventWarning, Path: "upgrade/backup", Message: "the clock is out", Try: 2},
		pipeline.Event{Kind: pipeline.EventStepRunning, Path: "upgrade/backup", Try: 2},
		pipeline.Event{Kind: pipeline.EventWarning, Path: "upgrade/backup", Message: "the mirror is slow", Try: 2},
		pipeline.Event{Kind: pipeline.EventStepRunning, Path: "upgrade/apply"},
		pipeline.Event{Kind: pipeline.EventWarning, Path: "upgrade/apply", Message: "held back"},
		pipeline.Event{Kind: pipeline.EventStepRetry, Path: "upgrade/apply", Try: 1},
		pipeline.Event{Kind: pipeline.EventWarning, Path: "upgrade/apply", Message: "held back"},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	)

	box := out[strings.LastIndex(out, "╭"):]
	assert.Contains(t, box, "4 warnings:")
	assert.NotContains(t, box, "timed out")
	assert.Contains(t, box, "backup — the clock is out")
	assert.Contains(t, box, "backup — the mirror is slow")
	assert.Equal(t, 2, strings.Count(box, "apply — held back"))
}

// A run that passes or is cancelled lists its warnings too, and one with
// none has no heading for them.
func TestObserver_WarningsWhateverTheOutcome(t *testing.T) {
	t.Parallel()

	warned := pipeline.Event{Kind: pipeline.EventWarning, Path: "upgrade/backup", Message: "disk at 91%"}

	passed := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		warned,
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed, DurationMs: 400},
	)
	assert.Contains(t, lines(passed), `│ Pipeline passed
│
│ 1 warning:
│   ! backup — disk at 91%
│
│ Total time: 400ms`)

	cancelled := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		warned,
		pipeline.Event{
			Kind: pipeline.EventStepFinished, Path: "upgrade/apply", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Kind: pipeline.ErrorCancelled, Message: "context canceled"},
		},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeCancelled},
	)
	assert.Contains(t, lines(cancelled), `│ Cancelled:
│   ■ apply
│
│ 1 warning:
│   ! backup — disk at 91%
│
│ Running it again resumes where it stopped.`)

	none := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node1", ItemStatus: pipeline.ItemPassed},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed, DurationMs: 400},
	)
	assert.NotContains(t, none, "warning")
}

// A warned item's ID is kept on one line in the closing box, so it can't be
// taken for its message's lines.
func TestObserver_KeepsAWarnedItemOnOneLine(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "first\nsecond", ItemStatus: pipeline.ItemWarned, Message: "slow"},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed, DurationMs: 400},
	)
	assert.Contains(t, lines(out), `│ 1 warning:
│   ! apply: first; second — slow
│
│ Total time: 400ms`)
}

// A live item's ID is kept on one line too, while its message's lines are
// written one per line under the step, as other details' are.
func TestObserver_KeepsALiveItemOnOneLine(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "first\nsecond", ItemStatus: pipeline.ItemPassed, Message: "a\nb"},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	)

	assert.Equal(t, `· apply — Install the packages
│ ✓ first; second — a
│ b
`, between(t, out))
}

// An item's warning is listed where its latest result put it: one that
// warns again moves after those recorded since, and those of many items
// that warn and then pass are all gone.
func TestObserver_ListsAnItemByItsLatestResult(t *testing.T) {
	t.Parallel()

	events := make([]pipeline.Event, 0, 4+2*100+2)
	events = append(events,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "x", ItemStatus: pipeline.ItemWarned, Message: "one"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "y", ItemStatus: pipeline.ItemWarned, Message: "two"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/backup", Item: "x", ItemStatus: pipeline.ItemWarned, Message: "three"},
	)

	for i := range 100 {
		item := fmt.Sprintf("n%d", i)
		events = append(events,
			pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: item, ItemStatus: pipeline.ItemWarned},
			pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: item, ItemStatus: pipeline.ItemPassed})
	}

	events = append(events,
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "x", ItemStatus: pipeline.ItemWarned, Message: "four"},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed, DurationMs: 400})

	assert.Contains(t, lines(render(t, events...)), `│ 3 warnings:
│   ! apply: y — two
│   ! backup: x — three
│   ! apply: x — four
│
│ Total time: 400ms`)
}

// TestObserver_AStopWaitingForAGroup covers the run's own message to a
// DrainOnStop group. The group's line is already there, so the message opens
// no second one.
func TestObserver_AStopWaitingForAGroup(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventGroupStarted, Path: "upgrade/prechecks"},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/prechecks/ring", Outcome: pipeline.OutcomePassed},
		pipeline.Event{Kind: pipeline.EventStopRequested, Who: "alice"},
		pipeline.Event{
			Kind: pipeline.EventMessage, Path: "upgrade/prechecks", Level: pipeline.LevelInfo,
			Message: "a stop was requested: this group finishes first",
		},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/prechecks/disks", Outcome: pipeline.OutcomePassed},
		pipeline.Event{Kind: pipeline.EventGroupFinished, Path: "upgrade/prechecks", Outcome: pipeline.OutcomePassed},
		pipeline.Event{
			Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeStopped,
			Error: &pipeline.ErrorInfo{Message: "pipeline: stopped"},
		},
	)

	assert.Equal(t, `▶ prechecks — Read-only checks
│ ✓ ring
■ stop requested by alice; running steps will finish
│ [INFO] a stop was requested: this group finishes first
│ ✓ disks
✓ prechecks
`, between(t, out))
}

func TestObserver_Rollback(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade(), Attempt: 3, Rollback: true},
		pipeline.Event{Kind: pipeline.EventUndoStarted, Path: "upgrade/apply"},
		pipeline.Event{Kind: pipeline.EventUndoFinished, Path: "upgrade/apply", Outcome: pipeline.OutcomeUndone, DurationMs: 1200},
		pipeline.Event{Kind: pipeline.EventUndoFinished, Path: "upgrade/backup", Outcome: pipeline.OutcomeSkipped, Reason: pipeline.ReasonNoUndo},
		pipeline.Event{Kind: pipeline.EventUndoStarted, Path: "upgrade/prechecks/ring"},
		pipeline.Event{
			Kind: pipeline.EventUndoFinished, Path: "upgrade/prechecks/ring", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Message: "ring locked"},
		},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeFailed, DurationMs: 1300},
	)

	assert.Contains(t, lines(out), "rollback · attempt 3")
	assert.Contains(t, out, `· apply — Install the packages
↶ apply undone (1.2s)
⊘ backup not undone — no-undo
│ ✗ ring undo failed — ring locked
`)
	assert.Contains(t, lines(out), `│ Rollback failed
│
│ Failed:
│   ✗ undo of prechecks/ring — ring locked`)
}

// TestObserver_EachRunStartsAfresh covers a viewer that follows a journal
// from the beginning, and so sees every attempt.
func TestObserver_EachRunStartsAfresh(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventStepStarted, Path: "upgrade/apply"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node1", ItemStatus: pipeline.ItemFailed},
		pipeline.Event{Kind: pipeline.EventStopRequested},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/backup", Outcome: pipeline.OutcomeFailed},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeFailed},
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade(), Attempt: 2},
		pipeline.Event{Kind: pipeline.EventStepStarted, Path: "upgrade/apply"},
		pipeline.Event{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node2", ItemStatus: pipeline.ItemPassed},
		pipeline.Event{Kind: pipeline.EventStepFinished, Path: "upgrade/apply", Outcome: pipeline.OutcomePassed},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	)

	second := out[strings.LastIndex(out, "attempt 2"):]
	assert.Contains(t, second, "✓ apply · 1 passed\n")
	assert.NotContains(t, second, "Failed:")
}

// A warning belongs to the attempt that recorded it: the next one's box
// doesn't list it.
func TestObserver_EachRunListsItsOwnWarnings(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventWarning, Path: "upgrade/backup", Message: "disk at 91%"},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeStopped},
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade(), Attempt: 2},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	)

	first, second, _ := strings.Cut(out, "attempt 2")
	assert.Contains(t, first, "1 warning:")
	assert.NotContains(t, second, "warning")
}

func TestObserver_ARealRun(t *testing.T) {
	t.Parallel()

	plan, err := pipeline.NewPlan("deploy",
		pipeline.Group("hosts",
			pipeline.Effect("web1", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
				items := sc.NewItems()
				items.Add("disk0", nil, "")

				return items.Err()
			})),
			pipeline.Effect("web2", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
				return errors.New("unreachable")
			})),
		).Parallel(2),
	)
	require.NoError(t, err)

	var buf syncBuffer

	_, err = pipeline.Run(t.Context(), plan, pipeline.MemoryJournal(), pipeline.WithObservers(terminal.New(&buf)))
	require.Error(t, err)

	out := buf.String()
	assert.Contains(t, out, "Pipeline: deploy")
	assert.Contains(t, out, "│ ✓ web1 · 1 passed")
	assert.Contains(t, out, "│ ✗ web2 — unreachable")
	assert.Contains(t, out, "✗ hosts/web2 — unreachable")
	assert.Contains(t, out, "Pipeline failed")
}

// TestObserver_ConcurrentEvents runs under -race: parallel steps call the
// observer from several goroutines.
func TestObserver_ConcurrentEvents(t *testing.T) {
	t.Parallel()

	var buf syncBuffer

	obs := terminal.New(&buf)
	obs.OnEvent(t.Context(), pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: rolling()})

	var wg sync.WaitGroup

	for _, path := range []string{"upgrade/nodes/node1/packages", "upgrade/nodes/node10"} {
		wg.Go(func() {
			for range 100 {
				obs.OnEvent(context.Background(), pipeline.Event{Kind: pipeline.EventItem, Path: path, Item: "x", ItemStatus: pipeline.ItemPassed})
			}

			obs.OnEvent(context.Background(), pipeline.Event{Kind: pipeline.EventStepFinished, Path: path, Outcome: pipeline.OutcomePassed})
		})
	}

	wg.Wait()

	assert.Equal(t, 2, strings.Count(buf.String(), "· 1 passed"))
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func TestObserver_AChangedPlan(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade(), Attempt: 2},
		pipeline.Event{
			Kind: pipeline.EventPlanChanged, Path: "upgrade",
			Added: []string{"upgrade/hotfix"}, Removed: []string{"upgrade/old", "upgrade/older"},
		},
		pipeline.Event{Kind: pipeline.EventPlanChanged, Path: "upgrade"},
		pipeline.Event{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	)

	assert.Contains(t, out, "± the plan has changed; added upgrade/hotfix; removed upgrade/old, upgrade/older\n")
	assert.Contains(t, out, "± the plan has changed\n", "a reordered plan adds and removes nothing")
}

// A palette's icons replace the default ones wherever an outcome is shown.
func TestObserver_WithPaletteChangesTheIcons(t *testing.T) {
	t.Parallel()

	p := terminal.DefaultPalette()
	p.SuccessIcon, p.ErrorIcon, p.SkipIcon = "OK", "NO", "--"

	var buf bytes.Buffer

	obs := terminal.New(&buf, terminal.WithPalette(p))
	for _, e := range []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		{Kind: pipeline.EventStepFinished, Path: "upgrade/backup", Outcome: pipeline.OutcomeSkipped, Reason: pipeline.ReasonDone},
		{
			Kind: pipeline.EventStepFinished, Path: "upgrade/apply", Outcome: pipeline.OutcomeFailed,
			Error: &pipeline.ErrorInfo{Kind: pipeline.ErrorPlain, Message: "exit status 1"},
		},
		{Kind: pipeline.EventItem, Path: "upgrade/apply", Item: "node1", ItemStatus: pipeline.ItemPassed},
	} {
		obs.OnEvent(t.Context(), e)
	}

	out := buf.String()
	assert.Contains(t, out, "-- backup — done")
	assert.Contains(t, out, "NO apply — exit status 1")
	assert.Contains(t, out, "OK node1")
	assert.NotContains(t, out, "✓")
	assert.NotContains(t, out, "✗")
}

// golden compares got with testdata/<name>.golden, which a run of the tests
// with UPDATE_GOLDEN=1 writes.
func golden(t *testing.T, name string, got []byte) {
	t.Helper()

	path := filepath.Join("testdata", name+".golden")

	if os.Getenv("UPDATE_GOLDEN") != "" {
		require.NoError(t, os.WriteFile(path, got, 0o600))
	}

	want, err := os.ReadFile(path) //nolint:gosec // A file in this package's own testdata.
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))
}
