package steptools

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
)

// Each node's answer is its item's result, and a node that never answered
// fails the step with ErrNoResult.
func TestRestartAll_RecordsEachNode(t *testing.T) {
	t.Parallel()

	step := restartAll{
		fleet: &fleet{answers: map[string]error{"node1": nil, "node2": errors.New("refused")}},
		nodes: []string{"node1", "node2", "node3"},
	}

	r := pipelinetest.RunStep(t, pipeline.Effect("restart", step))
	if r.Err == nil {
		t.Fatal("the step passed with a node that failed and one that never answered")
	}

	if !errors.Is(r.Err, pipeline.ErrNoResult) {
		t.Errorf("the error %v does not name the node that never answered", r.Err)
	}

	items := r.Items()

	want := map[string]pipeline.ItemStatus{
		"node1": pipeline.ItemPassed,
		"node2": pipeline.ItemFailed,
		"node3": pipeline.ItemPending,
	}
	for id, status := range want {
		if items[id].Status != status {
			t.Errorf("%s is %s, want %s", id, items[id].Status, status)
		}
	}
}

// waitHealthy waits on the run's clock, so a fake one drives it without
// sleeping.
func TestWaitHealthy_WaitsOnTheRunsClock(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(time.Unix(0, 0))
	a := &app{readyAfter: 3}

	stop := make(chan struct{})
	defer close(stop)

	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				if clock.Waiters() > 0 {
					clock.Advance(5 * time.Second)
				}
			}
		}
	}()

	r := pipelinetest.RunStep(t, pipeline.Observe("healthy", pipeline.StepFunc(
		func(ctx context.Context, sc *pipeline.StepContext) error { return waitHealthy(ctx, sc, a) },
	)), pipelinetest.WithRunOptions(pipeline.WithClock(clock)))
	if r.Err != nil {
		t.Fatal(r.Err)
	}

	if a.asked != 3 || len(r.Messages()) != 2 {
		t.Errorf("asked %d times, with messages %q", a.asked, r.Messages())
	}
}

// An error from the app ends the wait, and fails the step.
func TestWaitHealthy_StopsOnAnError(t *testing.T) {
	t.Parallel()

	refused := errors.New("connection refused")
	a := &app{readyAfter: 1, err: refused}

	r := pipelinetest.RunStep(t, pipeline.Observe("healthy", pipeline.StepFunc(
		func(ctx context.Context, sc *pipeline.StepContext) error { return waitHealthy(ctx, sc, a) },
	)))
	if !errors.Is(r.Err, refused) || a.asked != 1 {
		t.Errorf("asked %d times, and failed with %v", a.asked, r.Err)
	}
}
