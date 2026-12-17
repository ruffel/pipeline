// Command tool is the README's "A tool around it": the undoable file step,
// with run, rollback and status commands around the journal.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/ruffel/pipeline"
)

func main() {
	plan, err := pipeline.NewPlan("publish",
		pipeline.Effect("style.css", file{"style.css", "h1 { color: teal }\n"}),
		pipeline.Effect("index.html", file{"index.html", "<h1>hello</h1>\n"}),
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	ctx := context.Background()
	view := pipeline.NewPlainObserver(os.Stdout)

	switch {
	case len(os.Args) < 2:
		err = errors.New("usage: publish run|rollback|status")
	case os.Args[1] == "rollback":
		err = rollback(ctx, plan, view)
	case os.Args[1] == "status":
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
	defer pipeline.HandleSignals(stopper, pipeline.SignalOptions{})()

	res, err := pipeline.Run(ctx, plan, j,
		pipeline.WithObservers(view), pipeline.WithStopper(stopper))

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
	j, err := pipeline.OpenJournal(journal)
	if err != nil {
		return err
	}
	defer j.Close()

	_, err = pipeline.Rollback(ctx, plan, j, pipeline.WithObservers(view))

	return err // if an Undo failed, rollback again carries on from it
}

func status() error {
	st, err := pipeline.Inspect(journal)
	if err != nil {
		return err
	}

	if len(st.Attempts) == 0 {
		fmt.Println("nothing started: run publishes the site")

		return nil
	}

	last := len(st.Attempts) - 1

	for i, a := range st.Attempts {
		what := "run"
		if a.Rollback {
			what = "rollback"
		}

		// An attempt with no outcome is still running, or its process died.
		outcome := string(a.Outcome)

		switch {
		case outcome != "":
		case st.Live && i == last:
			outcome = "running"
		default:
			outcome = "interrupted"
		}

		fmt.Printf("attempt %d  %-8s  %s\n", a.Attempt, what, outcome)
	}

	fmt.Println()

	for _, step := range st.Plan.Children {
		fmt.Printf("  %-11s  %s\n", st.Element(step.Path).Status, step.Name)
	}

	fmt.Println()

	switch latest := st.Attempts[last]; {
	case st.Live:
		fmt.Println("running now")
	case latest.Rollback && latest.Outcome == pipeline.OutcomePassed:
		fmt.Println("rolled back: run publishes it again")
	case latest.Rollback:
		fmt.Println("the rollback did not finish: run rollback again")
	case latest.Outcome == pipeline.OutcomePassed:
		fmt.Println("published: rollback undoes it")
	default:
		fmt.Println("unfinished: run carries on, rollback undoes it")
	}

	return nil
}
