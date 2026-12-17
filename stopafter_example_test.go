package pipeline_test

import (
	"context"
	"fmt"

	"github.com/ruffel/pipeline"
)

// A tool runs in stages: "upgrade --stop-after prechecks" stops once the
// prechecks have passed, for an operator to look at what they found, and
// the next run carries on from there.
func ExampleWithStopAfter() {
	check := func(_ context.Context, sc *pipeline.StepContext) error {
		sc.Info("ok")

		return nil
	}

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Group("prechecks",
			pipeline.Observe("disk", pipeline.StepFunc(check)),
			pipeline.Effect("backup", pipeline.StepFunc(check)),
		),
		pipeline.Effect("install", pipeline.StepFunc(check)),
	)
	if err != nil {
		fmt.Println(err)

		return
	}

	ctx := context.Background()
	j := pipeline.MemoryJournal()

	res, err := pipeline.Run(ctx, plan, j, append(shown(), pipeline.WithStopAfter("prechecks"))...)
	fmt.Println("stopped cleanly:", pipeline.StoppedCleanly(res, err))

	_, err = pipeline.Run(ctx, plan, j, shown()...)
	fmt.Println("error:", err)

	// Output:
	// ▶ upgrade
	//   ▶ prechecks
	//       │ prechecks/disk: [INFO] ok
	//     ✓ disk
	//       │ prechecks/backup: [INFO] ok
	//     ✓ backup
	//   ✓ prechecks
	// ■ stop requested after upgrade/prechecks; running steps will finish
	// ■ upgrade stopped — pipeline: the run was stopped
	// stopped cleanly: true
	// ▶ upgrade
	//   ↻ resuming after attempt 1, which was stopped
	//   ⊘ prechecks — settled
	//     │ install: [INFO] ok
	//   ✓ install
	// ✓ upgrade passed
	// error: <nil>
}
