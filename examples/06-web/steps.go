package main

import (
	"context"
	"fmt"
	"time"

	"github.com/ruffel/pipeline"
)

// release is what a deploy is of: the inputs its plan is built from.
type release struct {
	Service string `json:"service"`
	Version string `json:"version"`
}

// name names the deploy, and its journal: one operation for each release. No
// service or version has an @, so no two releases share a name.
func (r release) name() string { return r.Service + "@" + r.Version }

// newPlan is a mock deploy. Its steps only wait and print, but each has the
// shape a real one would.
func newPlan(r release) (*pipeline.Plan, error) {
	return pipeline.NewPlan("deploy",
		pipeline.Observe("check", work("the service is healthy")),
		pipeline.Effect("build", work("compiling", "testing", "pushing "+r.name())).
			NoUndo("a build that is not used does no harm"),
		pipeline.Gate("go-live", pipeline.GateOptions{Prompt: fmt.Sprintf("Send users to %s?", r.name())}),
		pipeline.Group("switch",
			pipeline.Effect("eu", switchRegion("eu", r)),
			pipeline.Effect("us", switchRegion("us", r)),
		).Parallel(0),
		pipeline.Observe("verify", work("no errors in either region")),
	)
}

// switchRegion sends a region's users to a release, and back again.
func switchRegion(region string, r release) pipeline.Step {
	return pipeline.StepFuncs{
		Run:  work("draining "+region, region+" serves "+r.name()),
		Undo: work(region + " serves the release before " + r.name()),
	}.Step()
}

// work takes a second over each line it prints.
func work(lines ...string) pipeline.StepFunc {
	return func(ctx context.Context, sc *pipeline.StepContext) error {
		for _, line := range lines {
			if err := sc.Sleep(ctx, time.Second); err != nil {
				return err
			}

			_, _ = fmt.Fprintln(sc.Stdout(), line)
		}

		return nil
	}
}
