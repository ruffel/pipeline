package pipeline_test

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
)

// A call that is silent for minutes reports, every interval, that it is still
// running. Here a fake clock stands in for a three-minute call.
func ExampleStepContext_Heartbeat() {
	clock := pipelinetest.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	step := func(_ context.Context, sc *pipeline.StepContext) error {
		return sc.Heartbeat("apply", time.Minute, func() error {
			// The call takes three minutes, by the fake clock. Each minute,
			// it waits for the heartbeat to wait on the clock, then moves
			// the clock on.
			for range 3 {
				for clock.Waiters() == 0 {
					runtime.Gosched()
				}

				clock.Advance(time.Minute)
			}

			return nil
		})
	}

	plan, err := pipeline.NewPlan("deploy", pipeline.Effect("apply", pipeline.StepFunc(step)))
	if err != nil {
		fmt.Println(err)

		return
	}

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(),
		pipeline.WithObservers(pipeline.NewPlainObserver(os.Stdout)), pipeline.WithClock(clock))
	fmt.Println("error:", err)

	// Output:
	// ▶ deploy
	//     │ apply: still running (1m0s)
	//     │ apply: still running (2m0s)
	//     │ apply: still running (3m0s)
	//   ✓ apply (3m0s)
	// ✓ deploy passed (3m0s)
	// error: <nil>
}
