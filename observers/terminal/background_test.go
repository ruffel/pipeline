package terminal_test

import (
	"bytes"
	"sync/atomic"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/terminal"
	"github.com/stretchr/testify/assert"
)

// runEvents is a short run: its opening box, a step, and its closing box.
func runEvents() []pipeline.Event {
	return []pipeline.Event{
		{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade(), Attempt: 1},
		{Kind: pipeline.EventStepStarted, Path: "upgrade/backup"},
		{Kind: pipeline.EventStepFinished, Path: "upgrade/backup", Outcome: pipeline.OutcomePassed},
		{Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomePassed},
	}
}

// The terminal is asked for its background once, when the observer is made,
// before a run starts and a StdinApprover can read stdin, and drawing asks
// nothing more.
func TestObserver_AsksForTheBackgroundOnceWhenMade(t *testing.T) {
	t.Parallel()

	var asked atomic.Int32

	var buf bytes.Buffer

	obs := terminal.New(&buf, terminal.WithTrueColor(), terminal.WithBackgroundQuery(func() bool {
		asked.Add(1)

		return false
	}))

	assert.Equal(t, int32(1), asked.Load(), "asked when made")

	for _, e := range runEvents() {
		obs.OnEvent(t.Context(), e)
	}

	assert.Equal(t, int32(1), asked.Load())

	// The answer is used: a light background gets the muted color for one.
	assert.Contains(t, buf.String(), "\x1b[38;2;153;153;153m", "the light background's muted color")
}

// Without colors the answer changes nothing, so the terminal is not asked.
func TestObserver_WithoutColorsDoesNotAskForTheBackground(t *testing.T) {
	t.Parallel()

	var asked atomic.Int32

	var buf bytes.Buffer

	obs := terminal.New(&buf, terminal.WithBackgroundQuery(func() bool {
		asked.Add(1)

		return true
	}))

	for _, e := range runEvents() {
		obs.OnEvent(t.Context(), e)
	}

	assert.Zero(t, asked.Load())
	assert.NotContains(t, buf.String(), "\x1b[")
}
