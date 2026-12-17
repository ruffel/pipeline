// Package operate holds the README's snippets from "Operating a run".
package operate

import (
	"context"
	"fmt"

	"github.com/ruffel/pipeline"
)

// Unit is from "Stopping": a sequence that a stop must not split.
func Unit(stop, install, start, verify pipeline.Element) pipeline.GroupNode {
	return pipeline.Group("node1", stop, install, start, verify).DrainOnStop()
}

// Staged is from "Stopping": a run in stages, which stops once the
// prechecks have passed.
func Staged(ctx context.Context, plan *pipeline.Plan, j *pipeline.Journal) error {
	res, err := pipeline.Run(ctx, plan, j, pipeline.WithStopAfter("prechecks"))
	if pipeline.StoppedCleanly(res, err) {
		fmt.Println("the prechecks passed: look at what they found, then run again to carry on")

		return nil
	}

	return err
}
