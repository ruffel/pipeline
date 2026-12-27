// Package prechecks is the guide's "Prechecks on a resume": a group of
// checks of the whole fleet that a resume skips once the deploy has begun.
// The fleet is a stub; the code the guide shows is real.
package prechecks

import (
	"context"
	"errors"

	"github.com/ruffel/pipeline"
)

// fleet is a stub of what the plan deploys to: a host is down while it is
// being worked on.
type fleet struct {
	down map[string]bool
}

type (
	diskSpace struct{ f *fleet }
	healthy   struct{ f *fleet }
	deploy    struct {
		f    *fleet
		host string
		// fails is how many times the deploy fails before it passes.
		fails *int
	}
)

func (diskSpace) Run(context.Context, *pipeline.StepContext) error { return nil }

func (r healthy) Run(context.Context, *pipeline.StepContext) error {
	for host, down := range r.f.down {
		if down {
			return errors.New(host + " is down")
		}
	}

	return nil
}

func (u deploy) Run(context.Context, *pipeline.StepContext) error {
	u.f.down[u.host] = true

	if *u.fails > 0 {
		*u.fails--

		return errors.New("the package mirror is unreachable")
	}

	u.f.down[u.host] = false

	return nil
}

// Plan is a deploy whose first fails attempts fail with a host
// down.
func Plan(fails int) (*pipeline.Plan, error) {
	f := &fleet{down: map[string]bool{}}

	return pipeline.NewPlan("deploy",
		prechecks(f),
		pipeline.Group("canary", pipeline.Effect("web1", deploy{f, "web1", &fails})),
	)
}

// prechecks read the whole fleet, which is right before the deploy
// starts. Once it has, a host may be down until it is finished, and the
// checks would fail every resume before it reached the host.
func prechecks(f *fleet) pipeline.GroupNode {
	return pipeline.Group("prechecks",
		pipeline.Observe("disk-space", diskSpace{f}),
		pipeline.Observe("healthy", healthy{f}),
	).Parallel(2).SkipWhen(deployBegun)
}

// deployBegun skips the prechecks once an earlier attempt has reached the
// canary.
func deployBegun(sc *pipeline.SkipContext) (string, bool) {
	if sc.Prior("deploy/canary").Status == pipeline.StatusNotReached {
		return "", false
	}

	return "the deploy has begun: a host may be down until it is finished", true
}
