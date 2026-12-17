package terminal_test

import (
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
)

// A stop the run made itself, after the element the option named, says
// after what.
func TestObserver_StopAfterSaysAfterWhat(t *testing.T) {
	t.Parallel()

	out := render(t,
		pipeline.Event{Kind: pipeline.EventRunStarted, Path: "upgrade", Plan: upgrade()},
		pipeline.Event{Kind: pipeline.EventGroupFinished, Path: "upgrade/prechecks", Outcome: pipeline.OutcomeSkipped, Reason: pipeline.ReasonSettled},
		pipeline.Event{Kind: pipeline.EventStopRequested, Path: "upgrade", Mode: pipeline.StopGraceful, By: "stop-after", Who: "upgrade/prechecks"},
		pipeline.Event{
			Kind: pipeline.EventRunFinished, Path: "upgrade", Outcome: pipeline.OutcomeStopped,
			Error: &pipeline.ErrorInfo{Message: "pipeline: the run was stopped"},
		},
	)

	assert.Contains(t, between(t, out), "■ stop requested after upgrade/prechecks; running steps will finish\n")
}
