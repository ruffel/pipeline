package childplan

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/ruffel/pipeline"
)

// cluster is the system being upgraded, and counts what is done to it.
type cluster struct {
	mu       sync.Mutex
	names    []string
	broken   string // The node whose upgrade fails, if any.
	upgrades map[string]int
	upgraded []string
}

func newCluster(names ...string) *cluster {
	return &cluster{names: names, upgrades: map[string]int{}}
}

func (c *cluster) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.names)
}

// nodePlan is the child's plan: one step for each node.
func (c *cluster) nodePlan(names []string) (*pipeline.Plan, error) {
	steps := make([]pipeline.Element, 0, len(names))
	for _, name := range names {
		steps = append(steps, pipeline.Effect(name, upgradeNode{c, name}))
	}

	return pipeline.NewPlan("nodes", steps...)
}

type upgradeNode struct {
	c    *cluster
	name string
}

func (u upgradeNode) Run(context.Context, *pipeline.StepContext) error {
	u.c.mu.Lock()
	defer u.c.mu.Unlock()

	if u.name == u.c.broken {
		return errors.New(u.name + " did not come back")
	}

	u.c.upgrades[u.name]++

	if !slices.Contains(u.c.upgraded, u.name) {
		u.c.upgraded = append(u.c.upgraded, u.name)
	}

	return nil
}

func (u upgradeNode) Undo(context.Context, *pipeline.StepContext) error {
	u.c.mu.Lock()
	defer u.c.mu.Unlock()

	u.c.upgraded = slices.DeleteFunc(u.c.upgraded, func(n string) bool { return n == u.name })

	return nil
}
