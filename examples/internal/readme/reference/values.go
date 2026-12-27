// Package reference holds the code of docs/reference.md that no other package
// has. What the steps work on is a stub; the code the reference shows is real.
package reference

import (
	"context"
	"errors"

	"github.com/ruffel/pipeline"
)

// The latch of "Recorded values and inputs".

// apply archives a directory, then installs into it.
type apply struct {
	// done lists the calls made, and installFails how many installs fail.
	done         *[]string
	installFails *int
}

var archived = pipeline.Record[bool]{Key: "archived"}

func (a apply) Run(ctx context.Context, sc *pipeline.StepContext) error {
	done, _, err := archived.Load(sc)
	if err != nil {
		return err
	}

	if !done {
		if err := a.archive(ctx); err != nil {
			return err
		}

		if err := archived.Store(sc, true); err != nil {
			return err
		}
	}

	return a.install(ctx)
}

func (a apply) archive(context.Context) error {
	*a.done = append(*a.done, "archive")

	return nil
}

func (a apply) install(context.Context) error {
	*a.done = append(*a.done, "install")

	if *a.installFails > 0 {
		*a.installFails--

		return errors.New("disk full")
	}

	return nil
}

// "An order decided during the run".

// ordered is given host, which returns the group that deploys to one host.
func ordered(host func(name string) pipeline.GroupNode) (*pipeline.Plan, error) {
	eu := pipeline.Record[[]string]{Step: "deploy/order", Key: "eu"}

	return pipeline.NewPlan("deploy",
		pipeline.Effect("order", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
			// The host that holds the master goes last.
			return eu.Store(sc, []string{"web2", "web3", "web1"})
		})),
		pipeline.Group("eu", host("web1"), host("web2"), host("web3")).
			OrderFrom(eu),
	)
}

// "Keeping an incompatible build out".

type inputs struct {
	Target    string    `json:"target"`
	Contracts contracts `json:"contracts"`
}

type contracts struct {
	Operation string            `json:"operation"`
	Steps     map[string]string `json:"steps,omitempty"` // by path
	Migration string            `json:"migration,omitempty"`
}
