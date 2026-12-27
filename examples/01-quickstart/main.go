// Command quickstart is the smallest tool that can be resumed and rolled
// back: three steps that each write a file, one that reads each back, and
// the run, rollback and status commands around them. It is the program the
// guide in docs/guide.md builds up, a step at a time.
//
//	go run . plan
//	go run . run
//	go run . status
//	go run . rollback
//
// See a failure, then carry on or undo it:
//
//	go run . run -fail index.html
//	go run . run        # resumes: style.css and script.js are found done
//	go run . rollback   # removes the files, last one first
//
// Each step asks the disk whether its work is done, not only the journal:
// remove style.css after the failed run, and the next run writes it again.
//
// To start again, roll back and remove site.jsonl.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/observers/terminal"
)

// journal is the record of the operation: what resume, rollback and status
// all read.
const journal = "site.jsonl"

const usage = `usage: quickstart <command> [flags]

commands:
  plan      print the plan, and what each step can check and undo
  run       publish the site, or carry on publishing it
  rollback  undo what the journal says was done
  status    show the attempts so far and where each step stands
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	flags := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	fail := flags.String("fail", "", "a step whose Run fails, such as index.html")
	_ = flags.Parse(os.Args[2:])

	plan, err := newPlan(*fail)
	if err != nil {
		fmt.Fprintf(os.Stderr, "quickstart: %v\n", err)
		os.Exit(1)
	}

	ctx := context.Background()
	view := terminal.New(os.Stdout)

	switch os.Args[1] {
	case "plan":
		fmt.Print(cli.Describe(plan.Spec()))
	case "run":
		err = run(ctx, plan, view)
	case "rollback":
		err = rollback(ctx, plan, view)
	case "status":
		err = status()
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "quickstart: %v\n", err)
		os.Exit(1)
	}
}

// site is the files the site is made of, in the order they are written.
var site = []file{
	{"style.css", "h1 { color: teal }\n"},
	{"script.js", "console.log('hello')\n"},
	{"index.html", "<h1>hello</h1>\n"},
}

// newPlan is the whole operation. Every command builds it the same way,
// because a resume and a rollback need the plan the run had.
func newPlan(fail string) (*pipeline.Plan, error) {
	steps := make([]pipeline.Element, 0, len(site)+1)

	for _, f := range site {
		if f.path == fail {
			steps = append(steps, pipeline.Effect(f.path, broken{f}))
		} else {
			steps = append(steps, pipeline.Effect(f.path, f))
		}
	}

	steps = append(steps, pipeline.Observe("verify", pipeline.StepFunc(verify)))

	return pipeline.NewPlan("publish", steps...)
}

// file is a step that writes one file.
type file struct{ path, content string }

func (f file) Run(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("writing " + f.path)

	return os.WriteFile(f.path, []byte(f.content), 0o600)
}

// Check reports whether the file is already as it should be. It runs before
// every Run, so a file removed or edited between attempts is written again.
func (f file) Check(context.Context, *pipeline.StepContext) (bool, error) {
	got, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	return string(got) == f.content, err
}

// Undo removes the file. It can be called twice, or after a Run that died
// before it wrote anything, so a file already gone is not an error.
func (f file) Undo(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("removing " + f.path)

	err := os.Remove(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// broken is a file step whose Run fails, for -fail. Check and Undo are found
// on the value the plan is given, and embedding the file passes them on.
type broken struct{ file }

func (broken) Run(context.Context, *pipeline.StepContext) error {
	return errors.New("disk full (-fail)")
}

// verify reads every file back. It changes nothing, so it is an Observe
// step, and every attempt runs it again. Each file gets a result of its own,
// so a failure names the files that are wrong, and the step goes on to the
// rest before it fails.
func verify(_ context.Context, sc *pipeline.StepContext) error {
	items := sc.NewItems()

	for _, f := range site {
		got, err := os.ReadFile(f.path)
		if err == nil && string(got) != f.content {
			err = errors.New("changed since it was written")
		}

		items.Add(f.path, err, fmt.Sprintf("%d bytes", len(got)))
	}

	return items.Err()
}

// run publishes the site. On a journal that already has attempts it resumes:
// the same call, doing only what is left.
func run(ctx context.Context, plan *pipeline.Plan, view pipeline.Observer) error {
	j, err := pipeline.OpenJournal(journal)
	if err != nil {
		return err // ErrJournalBusy: another process is running it
	}

	defer func() { _ = j.Close() }()

	// Ctrl-C stops the run once its running step finishes.
	stopper := pipeline.NewStopper()
	defer cli.HandleSignals(stopper, cli.SignalOptions{})()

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

// rollback undoes what the journal says was done, by calling each step's
// Undo in reverse plan order. If an Undo fails, rollback again carries on
// from it.
func rollback(ctx context.Context, plan *pipeline.Plan, view pipeline.Observer) error {
	// OpenJournal would create an empty journal where there is none, and the
	// rollback would find nothing to roll back. OpenExistingJournal says so.
	j, err := pipeline.OpenExistingJournal(journal)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		return fmt.Errorf("no journal at %s: nothing has been published from here", journal)
	case err != nil:
		return err
	}

	defer func() { _ = j.Close() }()

	_, err = pipeline.Rollback(ctx, plan, j, pipeline.WithObservers(view))
	if errors.Is(err, pipeline.ErrNothingToRollBack) {
		return errors.New("nothing to roll back: nothing was published, or it has been rolled back")
	}

	return err
}

// status shows the attempts so far, where each step stands and what to do
// next, from the journal alone. It works while a run is in progress.
func status() error {
	st, err := pipeline.Inspect(journal)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		return fmt.Errorf("no journal at %s: nothing has been published from here; start with: go run . run", journal)
	case err != nil:
		return err
	}

	fmt.Print(cli.DescribeState(st))

	return nil
}
