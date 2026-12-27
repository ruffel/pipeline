package pipeline_test

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/plain"
	"github.com/ruffel/pipeline/pipelinetest"
)

// A step that polls waits between looks with Sleep, on the run's clock. Here
// a fake clock stands in for a service that takes thirty seconds to come up,
// and a step that looks every ten.
func ExampleStepContext_Sleep() {
	clock := pipelinetest.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	up := clock.Now().Add(30 * time.Second)

	step := func(ctx context.Context, sc *pipeline.StepContext) error {
		start := sc.Now()

		for sc.Now().Before(up) {
			sc.Info("not up yet")

			if err := sc.Sleep(ctx, 10*time.Second); err != nil {
				return err
			}
		}

		sc.Info(fmt.Sprintf("up after %s", sc.Now().Sub(start)))

		return nil
	}

	// The test's side: each time the step sleeps, move the clock on.
	go func() {
		for range 3 {
			for clock.Waiters() == 0 {
				runtime.Gosched()
			}

			clock.Advance(10 * time.Second)
		}
	}()

	plan, err := pipeline.NewPlan("deploy", pipeline.Effect("wait-up", pipeline.StepFunc(step)))
	if err != nil {
		fmt.Println(err)

		return
	}

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(),
		pipeline.WithObservers(plain.New(os.Stdout)), pipeline.WithClock(clock))
	fmt.Println("error:", err)

	// Output:
	// ▶ deploy
	//     │ wait-up: [INFO] not up yet
	//     │ wait-up: [INFO] not up yet
	//     │ wait-up: [INFO] not up yet
	//     │ wait-up: [INFO] up after 30s
	//   ✓ wait-up (30s)
	// ✓ deploy passed (30s)
	// error: <nil>
}
