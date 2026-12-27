// Command importer is the README's "Quickstart: a command that resumes",
// whole.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/observers/plain"
)

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	plan, err := pipeline.NewPlan("import",
		pipeline.Effect("prepare", pipeline.StepFunc(prepare)),
		pipeline.Effect("load", pipeline.StepFunc(load)),
	)
	if err != nil {
		return err
	}

	j, err := pipeline.OpenJournal("import.jsonl")
	if err != nil {
		return err
	}
	defer j.Close()

	// The first Ctrl-C lets the running step finish, and the second cancels it.
	// Either way, the next run carries on.
	stopper := pipeline.NewStopper()
	defer cli.HandleSignals(stopper, cli.SignalOptions{})()

	_, err = pipeline.Run(ctx, plan, j,
		pipeline.WithObservers(plain.New(os.Stdout)), pipeline.WithStopper(stopper))

	return err
}

func prepare(context.Context, *pipeline.StepContext) error {
	return os.MkdirAll("warehouse", 0o700)
}

func load(_ context.Context, sc *pipeline.StepContext) error {
	orders, err := os.ReadFile("orders.csv")
	if err != nil {
		return err
	}

	sc.Info(fmt.Sprintf("loading %d bytes", len(orders)))

	return os.WriteFile("warehouse/orders.csv", orders, 0o600) //nolint:gosec // A fixed path.
}
