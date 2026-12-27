// Command staged is the README's "Gates" and "Stopping": the publish tool of
// "A tool around it" with a gate before it publishes the page, a run command
// that takes --stop-after, and an approve command.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/observers/plain"
)

func newPlan() (*pipeline.Plan, error) {
	return pipeline.NewPlan("publish",
		pipeline.Effect("style.css", file{"style.css", "h1 { color: teal }\n"}),
		pipeline.Gate("go-live", pipeline.GateOptions{Prompt: "Publish index.html?"}),
		pipeline.Effect("index.html", file{"index.html", "<h1>hello</h1>\n"}),
	)
}

func main() {
	plan, err := newPlan()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: publish run [--stop-after step] | rollback | status | approve [gate]")
		os.Exit(2)
	}

	flags := flag.NewFlagSet("publish "+os.Args[1], flag.ExitOnError)
	stopAfter := flags.String("stop-after", "", "stop once this step has finished; run again to carry on")
	_ = flags.Parse(os.Args[2:])

	ctx := context.Background()
	view := plain.New(os.Stdout)

	switch os.Args[1] {
	case "rollback":
		err = rollback(ctx, plan, view)
	case "status":
		err = status()
	case "approve":
		err = approve(ctx, flags.Arg(0))
	default:
		err = run(ctx, plan, view, *stopAfter)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// file is a step that writes one file.
type file struct{ path, content string }

func (f file) Run(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("writing " + f.path)

	return os.WriteFile(f.path, []byte(f.content), 0o600)
}

// Check reports whether the file is already as it should be.
func (f file) Check(context.Context, *pipeline.StepContext) (bool, error) {
	got, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	return string(got) == f.content, err
}

// Undo removes the file. A file already gone is not an error: Undo can be
// called twice.
func (f file) Undo(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("removing " + f.path)

	err := os.Remove(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

const journal = "site.jsonl"

func run(ctx context.Context, plan *pipeline.Plan, view pipeline.Observer, stopAfter string) error {
	j, err := pipeline.OpenJournal(journal)
	if err != nil {
		return err // ErrJournalBusy: another process is running it
	}
	defer j.Close()

	// Ctrl-C stops the run once its running step finishes.
	stopper := pipeline.NewStopper()
	defer cli.HandleSignals(stopper, cli.SignalOptions{})()

	opts := []pipeline.Option{pipeline.WithObservers(view), pipeline.WithStopper(stopper)}
	if stopAfter != "" {
		opts = append(opts, pipeline.WithStopAfter(stopAfter))
	}

	res, err := pipeline.Run(ctx, plan, j, opts...)

	switch {
	case err == nil:
		return nil
	case res.StoppedAfter(): // not Ctrl-C, another process, or a gate's timeout
		fmt.Println("stopped, and nothing failed: run again to carry on")

		return nil
	case errors.Is(err, pipeline.ErrBadStopAfter):
		return fmt.Errorf("--stop-after %s: %w", stopAfter, err) // nothing ran
	case errors.Is(err, pipeline.ErrAlreadyComplete):
		return errors.New("already published: roll it back, or use a new journal to publish again")
	case errors.Is(err, pipeline.ErrRollbackUnfinished):
		return errors.New("a rollback has not finished: run rollback again")
	case res == nil:
		return err // refused before anything ran: a changed plan, or a busy journal
	case res.Outcome == pipeline.OutcomeStopped, res.Outcome == pipeline.OutcomeCancelled:
		return fmt.Errorf("%s: run again to resume: %w", res.Outcome, err)
	default:
		return fmt.Errorf("failed: fix the cause and run again to resume, or roll back: %w", err)
	}
}

func rollback(ctx context.Context, plan *pipeline.Plan, view pipeline.Observer) error {
	j, err := pipeline.OpenExistingJournal(journal)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		return fmt.Errorf("no journal at %s: nothing has been published from here", journal)
	case err != nil:
		return err
	}

	defer j.Close()

	_, err = pipeline.Rollback(ctx, plan, j, pipeline.WithObservers(view))
	if errors.Is(err, pipeline.ErrNothingToRollBack) {
		return errors.New("nothing to roll back: nothing was published, or it has been rolled back")
	}

	return err // if an Undo failed, rollback again carries on from it
}

func status() error {
	st, err := pipeline.Inspect(journal)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		return fmt.Errorf("no journal at %s: nothing has been published from here", journal)
	case err != nil:
		return err
	}

	fmt.Print(cli.DescribeState(st)) // "nothing has run yet" for an empty journal

	return nil
}

func approve(ctx context.Context, gate string) error {
	if gate == "" {
		st, err := pipeline.Inspect(journal)

		switch {
		case errors.Is(err, pipeline.ErrNoJournal):
			return fmt.Errorf("no journal at %s: nothing has been published from here", journal)
		case err != nil:
			return err
		}

		waiting := st.Next().Gates

		switch len(waiting) {
		case 0:
			return errors.New("no gate is waiting for approval")
		case 1:
			gate = waiting[0].Path
		default:
			paths := make([]string, len(waiting))
			for i, g := range waiting {
				paths[i] = g.Path
			}

			return fmt.Errorf("%d gates are waiting: name one of %s", len(waiting), strings.Join(paths, ", "))
		}
	}

	err := pipeline.Approve(ctx, journal, gate, "publish approve")

	switch {
	case errors.Is(err, pipeline.ErrGateNotWaiting):
		return fmt.Errorf("%s is not waiting for approval", gate)
	case errors.Is(err, pipeline.ErrNotRunning):
		return fmt.Errorf("no run is waiting at %s: start one with publish run", gate)
	case err != nil:
		return err
	}

	fmt.Println("approved " + gate)

	return nil
}
