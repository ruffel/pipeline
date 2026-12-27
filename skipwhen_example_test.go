package pipeline_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/ruffel/pipeline"
)

// A precheck of the whole cluster is right before the upgrade starts, and
// wrong once it has: an attempt that took a node down and failed would leave
// the precheck failing every resume. The condition skips the prechecks once
// an earlier attempt has reached the node.
func ExampleGroupNode_SkipWhen() {
	down := false

	ring := func(context.Context, *pipeline.StepContext) error {
		if down {
			return errors.New("node7 is down")
		}

		return nil
	}

	attempts := 0

	upgrade := func(context.Context, *pipeline.StepContext) error {
		if attempts++; attempts == 1 {
			down = true

			return errors.New("mirror unreachable")
		}

		down = false

		return nil
	}

	begun := func(c *pipeline.SkipContext) (string, bool) {
		if c.Prior("upgrade/node7").Status == pipeline.StatusNotReached {
			return "", false
		}

		return "node7's upgrade has begun", true
	}

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Group("prechecks", pipeline.Observe("ring", pipeline.StepFunc(ring))).SkipWhen(begun),
		pipeline.Group("node7", pipeline.Effect("packages", pipeline.StepFunc(upgrade))),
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
	//   ▶ prechecks
	//     ✓ ring
	//   ✓ prechecks
	//   ▶ node7
	//     ✗ packages — mirror unreachable
	//   ✗ node7 — upgrade/node7/packages: mirror unreachable
	// ✗ upgrade failed — upgrade/node7/packages: mirror unreachable
	// first attempt: upgrade/node7/packages: mirror unreachable
	// ▶ upgrade
	//   ↻ resuming after attempt 1, which failed
	//     │ prechecks: [INFO] node7's upgrade has begun
	//   ⊘ prechecks — condition
	//   ▶ node7
	//     ✓ packages
	//   ✓ node7
	// ✓ upgrade passed
	// second attempt: <nil>
}
