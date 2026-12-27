package progress

import (
	"context"
	"errors"
	"testing"

	"github.com/ruffel/pipeline"
)

// A viewer that joins after the last report still gets the latest one on each
// task, and the bars go when the step finishes.
func TestStream_ALateViewerSeesTheProgressSoFar(t *testing.T) {
	t.Parallel()

	reported, finish := make(chan struct{}), make(chan struct{})

	plan, err := pipeline.NewPlan("import",
		pipeline.Effect("load", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
			sc.Progress("orders", "loading", 1, 9)
			sc.Progress("orders", "loading", 7, 9)
			sc.Progress("customers", "loading", 2, 5)
			sc.Info("a message, which the stream leaves out")
			close(reported)
			<-finish

			return nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()
	ran := make(chan error, 1)

	go func() {
		_, err := pipeline.Run(context.WithoutCancel(t.Context()), plan, j)
		ran <- err
	}()

	<-reported

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	b := bars{}

	err = stream(ctx, j, func(e pipeline.Event) {
		b.apply(e)

		switch e.Kind { //nolint:exhaustive // Only these are of interest.
		case pipeline.EventMessage:
			t.Error("the stream sent an old message")
		case pipeline.EventProgress:
			if e.Key == "customers" {
				if got := b["import/load"]["orders"].Current; got != 7 {
					t.Errorf("the orders bar is at %d, not 7", got)
				}

				close(finish)
			}
		case pipeline.EventRunFinished:
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}

	if len(b) != 0 {
		t.Errorf("the bars left after the step finished are %v", b)
	}

	if err := <-ran; err != nil {
		t.Error(err)
	}
}
