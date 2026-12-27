// Package steptools is the README's "What a step has to hand": a step that
// names its targets and reports while one long call runs, and a wait on the
// run's clock. The fleet and the app are stubs; the code the README shows is
// real.
package steptools

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ruffel/pipeline"
)

// fleet is a stub of a client that restarts the app on many nodes with one
// call, and calls back as each node answers.
type fleet struct {
	answers map[string]error
}

func (f *fleet) restart(_ context.Context, nodes []string, answered func(node string, err error)) error {
	for _, n := range nodes {
		if err, ok := f.answers[n]; ok {
			answered(n, err)
		}
	}

	return nil
}

// app is a stub of the app's health endpoint: it is healthy once it has been
// asked readyAfter times, and answers with err if that is set.
type app struct {
	asked, readyAfter int
	err               error
}

func (a *app) healthy(context.Context) (bool, error) {
	a.asked++

	return a.err == nil && a.asked >= a.readyAfter, a.err
}

// restartAll restarts the app on every node with one call, which answers
// node by node as each comes back.
type restartAll struct {
	fleet *fleet
	nodes []string
}

func (r restartAll) Run(ctx context.Context, sc *pipeline.StepContext) error {
	// Every node is shown as pending until it answers.
	items := sc.NewItems(r.nodes...)

	// The call can be silent for minutes: report that it is still running.
	err := heartbeat(ctx, sc, "restart", 30*time.Second, func() error {
		return r.fleet.restart(ctx, r.nodes, func(node string, err error) {
			items.Add(node, err, "restarted")
		})
	})
	if err != nil {
		return err
	}

	// A node that failed, or never answered, fails the step.
	return items.Err()
}

// heartbeat calls fn and, until it returns, reports every interval that it is
// still running, so that a call which says nothing for minutes can be told
// from one that has hung.
func heartbeat(
	ctx context.Context, sc *pipeline.StepContext, key string, interval time.Duration, fn func() error,
) error {
	ctx, stop := context.WithCancel(ctx)

	var beating sync.WaitGroup
	defer beating.Wait()
	defer stop()

	start := sc.Now()

	beating.Go(func() {
		for sc.Sleep(ctx, interval) == nil {
			sc.Progress(key, fmt.Sprintf("still running (%s)", sc.Now().Sub(start).Round(time.Second)), 0, 0)
		}
	})

	return fn()
}

// waitHealthy asks the app whether it is healthy every five seconds, until it
// is or the step's Timeout ends the wait.
func waitHealthy(ctx context.Context, sc *pipeline.StepContext, a *app) error {
	for {
		healthy, err := a.healthy(ctx)
		if err != nil || healthy {
			return err
		}

		sc.Info("not healthy yet")

		if err := sc.Sleep(ctx, 5*time.Second); err != nil {
			return err
		}
	}
}
