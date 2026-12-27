package pipeline_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/ruffel/pipeline"
)

// A condition reads a Record as a step loads it. Once an attempt has stopped
// node7, the precheck that every node is up would fail every resume, so the
// condition skips it on the value the stop step stored.
func ExampleRecord_FromSkipContext() {
	stopped := pipeline.Record[bool]{Step: "upgrade/node7/stop", Key: "stopped"}

	stop := func(_ context.Context, sc *pipeline.StepContext) error {
		return stopped.Store(sc, true)
	}

	attempts := 0

	upgrade := func(context.Context, *pipeline.StepContext) error {
		if attempts++; attempts == 1 {
			return errors.New("mirror unreachable")
		}

		return nil
	}

	// An error, such as a Step that is no step of the plan, leaves the
	// precheck to run, and to fail if a node is down.
	wasStopped := func(c *pipeline.SkipContext) (string, bool) {
		was, _, err := stopped.FromSkipContext(c)
		if err != nil || !was {
			return "", false
		}

		return "node7 was stopped by an earlier attempt", true
	}

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Observe("ring", pipeline.StepFunc(nothing)).SkipWhen(wasStopped),
		pipeline.Group("node7",
			pipeline.Effect("stop", pipeline.StepFunc(stop)),
			pipeline.Effect("packages", pipeline.StepFunc(upgrade)),
		),
	)
	if err != nil {
		fmt.Println(err)

		return
	}

	journal := pipeline.MemoryJournal()

	_, err = pipeline.Run(context.Background(), plan, journal, shown()...)
	fmt.Println("first attempt:", err)

	_, err = pipeline.Run(context.Background(), plan, journal, shown()...)
	fmt.Println("second attempt:", err)

	// Output:
	// ▶ upgrade
	//   ✓ ring
	//   ▶ node7
	//     ✓ stop
	//     ✗ packages — mirror unreachable
	//   ✗ node7 — upgrade/node7/packages: mirror unreachable
	// ✗ upgrade failed — upgrade/node7/packages: mirror unreachable
	// first attempt: upgrade/node7/packages: mirror unreachable
	// ▶ upgrade
	//   ↻ resuming after attempt 1, which failed
	//     │ ring: [INFO] node7 was stopped by an earlier attempt
	//   ⊘ ring — condition
	//   ▶ node7
	//     ⊘ stop — earlier-attempt
	//     ✓ packages
	//   ✓ node7
	// ✓ upgrade passed
	// second attempt: <nil>
}
