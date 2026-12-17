// Package prechecks is the README's "Prechecks on a resume": a group of
// checks of the whole cluster that a resume skips once the upgrade has begun.
// The cluster is a stub; the code the README shows is real.
package prechecks

import (
	"context"
	"errors"

	"github.com/ruffel/pipeline"
)

// cluster is a stub of the system the plan upgrades: a node is down while
// it is being upgraded.
type cluster struct {
	down map[string]bool
}

type (
	diskSpace   struct{ c *cluster }
	ringHealthy struct{ c *cluster }
	upgrade     struct {
		c    *cluster
		node string
		// fails is how many times the upgrade fails before it passes.
		fails *int
	}
)

func (diskSpace) Run(context.Context, *pipeline.StepContext) error { return nil }

func (r ringHealthy) Run(context.Context, *pipeline.StepContext) error {
	for node, down := range r.c.down {
		if down {
			return errors.New(node + " is down")
		}
	}

	return nil
}

func (u upgrade) Run(context.Context, *pipeline.StepContext) error {
	u.c.down[u.node] = true

	if *u.fails > 0 {
		*u.fails--

		return errors.New("the package mirror is unreachable")
	}

	u.c.down[u.node] = false

	return nil
}

// Plan is a cluster's upgrade whose first fails attempts fail with a node
// down.
func Plan(fails int) (*pipeline.Plan, error) {
	c := &cluster{down: map[string]bool{}}

	return pipeline.NewPlan("upgrade",
		prechecks(c),
		pipeline.Group("canary", pipeline.Effect("node1", upgrade{c, "node1", &fails})),
	)
}

// prechecks read the whole cluster, which is right before the upgrade
// starts. Once it has, a node may be down until it is finished, and the
// checks would fail every resume before it reached the node.
func prechecks(c *cluster) pipeline.GroupNode {
	return pipeline.Group("prechecks",
		pipeline.Observe("disk-space", diskSpace{c}),
		pipeline.Observe("ring-healthy", ringHealthy{c}),
	).Parallel(2).SkipWhen(upgradeBegun)
}

// upgradeBegun skips the prechecks once an earlier attempt has reached the
// canary.
func upgradeBegun(sc *pipeline.SkipContext) (string, bool) {
	if sc.Prior("upgrade/canary").Status == pipeline.StatusNotReached {
		return "", false
	}

	return "the upgrade has begun: a node may be down until it is finished", true
}
