//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ruffel/pipeline"
)

// A launcher starts a run in another process and follows the attempt it
// writes. It reads the journal's LastSeq before it starts the run, and
// follows the first attempt to start after it: the attempt before, which has
// finished, is not mistaken for it, however soon Follow is called. Here a
// goroutine stands in for the other process, and resumes a run that failed.
func ExampleFollow_next() {
	dir, err := os.MkdirTemp("", "follow")
	if err != nil {
		fmt.Println(err)

		return
	}
	defer func() { _ = os.RemoveAll(dir) }()

	journal := filepath.Join(dir, "deploy.journal")
	broken := true

	plan, err := pipeline.NewPlan("deploy",
		pipeline.Effect("migrate", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return nil })),
		pipeline.Effect("switch", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
			if broken {
				return errors.New("no capacity")
			}

			return nil
		})),
	)
	if err != nil {
		fmt.Println(err)

		return
	}

	// The worker the launcher starts: one attempt on the journal.
	worker := func() error {
		j, err := pipeline.OpenJournal(journal)
		if err != nil {
			return err
		}

		_, err = pipeline.Run(context.Background(), plan, j)

		return errors.Join(err, j.Close())
	}

	fmt.Println("first attempt:", worker())

	broken = false

	// Where the journal ends before the run is started. There is no journal
	// before a first run, and the next attempt is then the first.
	var after int64

	st, err := pipeline.Inspect(journal)

	switch {
	case err == nil:
		after = st.LastSeq
	case !errors.Is(err, pipeline.ErrNoJournal):
		fmt.Println(err)

		return
	}

	exited := make(chan error, 1)

	go func() { exited <- worker() }()

	view := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		switch e.Kind { //nolint:exhaustive // The view shows these alone.
		case pipeline.EventRunStarted:
			fmt.Println("started attempt", e.Attempt)
		case pipeline.EventStepFinished:
			fmt.Println(e.Path, e.Outcome)
		case pipeline.EventRunFinished:
			fmt.Println("finished:", e.Outcome)
		}
	})

	st, err = pipeline.Follow(context.Background(), journal, pipeline.FollowOptions{After: after, Next: true}, view)
	if err != nil {
		fmt.Println(err)

		return
	}

	fmt.Println("attempts:", len(st.Attempts))
	fmt.Println("worker:", <-exited)

	// Output:
	// first attempt: deploy/switch: no capacity
	// started attempt 2
	// deploy/migrate skipped
	// deploy/switch passed
	// finished: passed
	// attempts: 2
	// worker: <nil>
}
