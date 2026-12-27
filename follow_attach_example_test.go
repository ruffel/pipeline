//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/ruffel/pipeline"
)

// A viewer attaches to the attempt that is running, after one that failed.
// The attempt's Seq is where its run.started is in the journal: Follow from
// the sequence number before it, with Next, replays that attempt from its
// start, the plan with it, and nothing of the attempt before, then follows
// it to its end. With After zero it would replay the failed attempt too, and
// with the journal's LastSeq it would leave out the attempt's run.started.
// Here a goroutine stands in for the run's own process.
func ExampleFollow_attach() {
	dir, err := os.MkdirTemp("", "follow")
	if err != nil {
		fmt.Println(err)

		return
	}
	defer func() { _ = os.RemoveAll(dir) }()

	journal := filepath.Join(dir, "deploy.journal")
	broken := true

	// The second attempt's switch tells the example it has started, then
	// waits for the viewer.
	switching, release := make(chan struct{}), make(chan struct{})

	plan, err := pipeline.NewPlan("deploy",
		pipeline.Effect("migrate", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return nil })),
		pipeline.Effect("switch", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
			if broken {
				return errors.New("no capacity")
			}

			close(switching)
			<-release

			return nil
		})),
	)
	if err != nil {
		fmt.Println(err)

		return
	}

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
	exited := make(chan error, 1)

	go func() { exited <- worker() }()

	<-switching

	// The viewer comes along while the second attempt is running.
	st, err := pipeline.Inspect(journal)
	if err != nil {
		fmt.Println(err)

		return
	}

	attempt := st.Attempts[len(st.Attempts)-1]
	fmt.Println("attaching to attempt", attempt.Attempt, "of", len(st.Attempts), "live:", st.Live)

	var once sync.Once

	view := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		switch e.Kind { //nolint:exhaustive // The view shows these alone.
		case pipeline.EventRunStarted:
			fmt.Println("started attempt", e.Attempt, "of plan", e.Plan.Name)
		case pipeline.EventStepStarted:
			fmt.Println(e.Path, "started")

			// Let the run go on once the viewer has caught up with it.
			if e.Path == "deploy/switch" {
				once.Do(func() { close(release) })
			}
		case pipeline.EventStepFinished:
			fmt.Println(e.Path, e.Outcome)
		case pipeline.EventRunFinished:
			fmt.Println("finished:", e.Outcome)
		}
	})

	st, err = pipeline.Follow(context.Background(), journal, pipeline.FollowOptions{
		After:   attempt.Seq - 1,
		Next:    true,
		History: pipeline.HistoryLifecycle,
	}, view)
	if err != nil {
		fmt.Println(err)

		return
	}

	fmt.Println("outcome:", st.Attempts[len(st.Attempts)-1].Outcome)
	fmt.Println("worker:", <-exited)

	// Output:
	// first attempt: deploy/switch: no capacity
	// attaching to attempt 2 of 2 live: true
	// started attempt 2 of plan deploy
	// deploy/migrate skipped
	// deploy/switch started
	// deploy/switch passed
	// finished: passed
	// outcome: passed
	// worker: <nil>
}
