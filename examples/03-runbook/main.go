// Command runbook is an operator-facing runbook for a mock database failover:
// a description on every entry, approval gates, steps that ask the system
// whether their work is done, and a journal that is both the audit log and
// what a second run resumes from.
//
// Run it, answer its gates, and run it again to see a finished journal
// refused:
//
//	go run .
//
// Add -fail update-dns to see a step fail. Run again without it, and the run
// resumes: the steps that finished are checked, not done again. Ctrl-C at a
// gate says no: the run stops, and running again waits at that gate. -yes
// approves every gate, and -format picks the view: terminal, plain or json.
//
// To start again, remove the journal and the state directory.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/observers/plain"
	"github.com/ruffel/pipeline/observers/terminal"
)

func main() {
	yes := flag.Bool("yes", false, "approve every gate")
	format := flag.String("format", "terminal", "how to show the run: terminal, plain or json")
	journal := flag.String("journal", "runbook.jsonl", "the run's journal, which is also its audit log")
	state := flag.String("state", ".runbook-state", "directory for the mock cluster's state")
	fail := flag.String("fail", "", "a failover step whose Run fails, such as update-dns")

	flag.Parse()

	if err := run(*yes, *format, *journal, *state, *fail); err != nil {
		fmt.Fprintf(os.Stderr, "runbook: %v\n", err)

		os.Exit(1)
	}
}

func run(yes bool, format, journal, state, fail string) error {
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}

	view, err := observer(format, os.Stdout)
	if err != nil {
		return err
	}

	// The run is against one cluster: its state file is the run's input, so
	// the journal refuses a resume against another. -fail is left out:
	// running again without it is how a failed run recovers.
	file, err := filepath.Abs(filepath.Join(state, "cluster.json"))
	if err != nil {
		return err
	}

	plan, err := newPlan(&cluster{file: file}, approvers(yes), fail)
	if err != nil {
		return err
	}

	j, err := pipeline.OpenJournal(journal)
	if err != nil {
		return err
	}

	defer func() { _ = j.Close() }()

	// Ctrl-C stops the run once its running steps finish, and at a gate
	// stops it without approving; a second Ctrl-C cancels the running steps.
	stopper := pipeline.NewStopper()

	release := cli.HandleSignals(stopper, cli.SignalOptions{})
	defer release()

	res, err := pipeline.Run(context.Background(), plan, j,
		pipeline.WithObservers(view), pipeline.WithStopper(stopper), pipeline.WithRunData(map[string]string{"operator": who()}),
		pipeline.WithInputs(inputs{Cluster: file}))

	switch {
	case errors.Is(err, pipeline.ErrInputsChanged):
		return fmt.Errorf("%s is a failover of another cluster; use its -state, or remove it to start again", journal)
	case errors.Is(err, pipeline.ErrAlreadyComplete):
		return fmt.Errorf("%s holds a finished failover; remove it and %s to start again", journal, state)
	case res != nil && (res.Outcome == pipeline.OutcomeStopped || res.Outcome == pipeline.OutcomeCancelled):
		return fmt.Errorf("%s; run again to resume: %w", res.Outcome, err)
	default:
		return err
	}
}

// inputs are what the run was started with, recorded in the journal.
type inputs struct {
	Cluster string `json:"cluster"`
}

// observer shows the run. It is called on the run's goroutine, so the view
// and a gate's question on the terminal stay in order.
func observer(format string, w io.Writer) (pipeline.Observer, error) {
	switch format {
	case "terminal":
		return terminal.New(w), nil
	case "plain":
		return plain.New(w), nil
	case "json":
		return pipeline.NewJSONObserver(w), nil
	default:
		return nil, fmt.Errorf("unknown format %q: use terminal, plain or json", format)
	}
}

// who names the operator in the journal.
func who() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}

	return ""
}
