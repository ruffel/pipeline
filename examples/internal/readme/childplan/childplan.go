// Package childplan is docs/recipes.md's "A plan inside a step": a step that
// builds a plan from what an earlier step found, and runs it on a journal of
// its own. The hosts are a stub; the code the recipe shows is real.
package childplan

import (
	"context"
	"errors"
	"fmt"

	"github.com/ruffel/pipeline"
)

// hosts are the hosts that the discover step found. The child's plan is built
// from what the journal has, so that a resume builds the same one, though the
// fleet has changed since.
var hosts = pipeline.Record[[]string]{Step: "deploy/discover", Key: "hosts"}

// childPlan is a step that runs a plan of its own, on a journal of its own.
type childPlan struct {
	// journal is the child's journal, at the same path on every attempt.
	journal string
	build   func(hosts []string) (*pipeline.Plan, error)
}

func (c childPlan) Run(ctx context.Context, sc *pipeline.StepContext) error {
	return c.attempt(ctx, sc, pipeline.Run, pipeline.ErrAlreadyComplete)
}

// Undo rolls the child back: the parent's rollback knows nothing of its steps.
func (c childPlan) Undo(ctx context.Context, sc *pipeline.StepContext) error {
	return c.attempt(ctx, sc, pipeline.Rollback, pipeline.ErrNothingToRollBack)
}

// attempt makes one attempt at the child, with Run or Rollback. An error that
// matches done says that an earlier attempt finished the work, and that this
// process, or the one before it, ended before the parent recorded that.
func (c childPlan) attempt(
	ctx context.Context, sc *pipeline.StepContext,
	start func(context.Context, *pipeline.Plan, *pipeline.Journal, ...pipeline.Option) (*pipeline.Result, error),
	done error,
) error {
	found, _, err := hosts.Load(sc)
	if err != nil {
		return err
	}

	plan, err := c.build(found)
	if err != nil {
		return err
	}

	j, err := pipeline.OpenJournal(c.journal)
	if err != nil {
		return err
	}
	defer func() { _ = j.Close() }()

	sc.Info("its journal is " + c.journal)

	if _, err := start(ctx, plan, j); err != nil && !errors.Is(err, done) {
		return fmt.Errorf("%s: %w", plan.Name(), err)
	}

	return nil
}

// newPlan finds the hosts, then deploys to them with a plan of their own.
func newPlan(f *fleet, journal string) (*pipeline.Plan, error) {
	return pipeline.NewPlan("deploy",
		pipeline.Observe("discover", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
			_, err := hosts.StoreOnce(sc, f.list())

			return err
		})),
		pipeline.Effect("hosts", childPlan{journal: journal, build: f.hostPlan}),
	)
}
