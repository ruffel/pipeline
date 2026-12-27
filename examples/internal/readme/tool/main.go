// Command tool is the README's "A tool around it": the undoable file step,
// with run, rollback and status commands around the journal. It is
// examples/01-quickstart in the shape the README builds it.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/observers/plain"
)

func newPlan() (*pipeline.Plan, error) {
	return pipeline.NewPlan("publish",
		pipeline.Effect("style.css", file{"style.css", "h1 { color: teal }\n"}),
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
		fmt.Fprintln(os.Stderr, "usage: publish run | rollback | status")
		os.Exit(2)
	}

	ctx := context.Background()
	view := plain.New(os.Stdout)

	switch os.Args[1] {
	case "rollback":
		err = rollback(ctx, plan, view)
	case "status":
		err = status()
	default:
		err = run(ctx, plan, view)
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

func run(ctx context.Context, plan *pipeline.Plan, view pipeline.Observer) error {
	j, err := pipeline.OpenJournal(journal)
	if err != nil {
		return err // ErrJournalBusy: another process is running it
	}
	defer j.Close()

	// Ctrl-C stops the run once its running step finishes.
	stopper := pipeline.NewStopper()
	defer cli.HandleSignals(stopper, cli.SignalOptions{})()

	res, err := pipeline.Run(ctx, plan, j, pipeline.WithObservers(view), pipeline.WithStopper(stopper))

	switch {
	case err == nil:
		return nil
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
