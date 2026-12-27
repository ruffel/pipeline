package childplan

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/ruffel/pipeline"
)

// fleet is what is being deployed to, and counts what is done to it.
type fleet struct {
	mu       sync.Mutex
	names    []string
	broken   string // The host whose deploy fails, if any.
	deploys  map[string]int
	deployed []string
}

func newFleet(names ...string) *fleet {
	return &fleet{names: names, deploys: map[string]int{}}
}

func (f *fleet) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.names)
}

// hostPlan is the child's plan: one step for each host.
func (f *fleet) hostPlan(names []string) (*pipeline.Plan, error) {
	steps := make([]pipeline.Element, 0, len(names))
	for _, name := range names {
		steps = append(steps, pipeline.Effect(name, deployHost{f, name}))
	}

	return pipeline.NewPlan("hosts", steps...)
}

type deployHost struct {
	f    *fleet
	name string
}

func (u deployHost) Run(context.Context, *pipeline.StepContext) error {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()

	if u.name == u.f.broken {
		return errors.New(u.name + " did not come back")
	}

	u.f.deploys[u.name]++

	if !slices.Contains(u.f.deployed, u.name) {
		u.f.deployed = append(u.f.deployed, u.name)
	}

	return nil
}

func (u deployHost) Undo(context.Context, *pipeline.StepContext) error {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()

	u.f.deployed = slices.DeleteFunc(u.f.deployed, func(n string) bool { return n == u.name })

	return nil
}
