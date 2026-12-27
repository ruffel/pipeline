// Command detached shows a run that outlives its terminal: the run
// writes a journal, and any other terminal can watch it, approve its gate,
// stop it, or see where it stands. Stop it, or kill it, and running it
// again resumes where it left off.
//
// Try it with two terminals:
//
//	# terminal 1: start the run (nohup ... & works too)
//	go run . run
//
//	# terminal 2: watch it, approve its gate, stop it
//	go run . watch
//	go run . approve
//	go run . stop
//
//	# either terminal: where everything stands, then resume
//	go run . status
//	go run . run
//
// Add -fail node3 to the first run to see a node fail while the node beside
// it finishes; run again without it to resume. Ctrl-C in the runner stops it
// gracefully, and a second Ctrl-C cancels the running steps. Killing a viewer
// never affects the run. watch exits as the run it followed did: with a
// non-zero status unless the run passed.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"os/user"
	"strings"
	"syscall"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/observers/terminal"
)

//nolint:dupword // A usage text names each command, then says what it does.
const usage = `usage: detached <command> [flags]

commands:
  run      run the upgrade, or resume it
  watch    follow the run from another terminal
  approve  approve the gate the run is waiting at
  stop     stop the run (-cancel to cancel its running steps)
  status   show where the run stands
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	commands := map[string]func([]string) error{
		"run": run, "watch": watch, "approve": approve, "stop": stop, "status": status,
	}

	cmd, ok := commands[os.Args[1]]
	if !ok {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	if err := cmd(os.Args[2:]); err != nil {
		fmt.Fprintf(os.Stderr, "detached %s: %v\n", os.Args[1], err)
		os.Exit(1)
	}
}

func flags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	journal := fs.String("journal", "upgrade.jsonl", "the run's journal file")

	return fs, journal
}

// run runs the plan against the journal. If the journal holds an earlier
// attempt that didn't pass, it resumes: what finished is not done again.
func run(args []string) error {
	fs, journal := flags("run")
	state := fs.String("state", ".detached-state", "directory for the mock upgrade's marker files")
	fail := fs.String("fail", "", "a node whose packages fail to install, such as node3")
	_ = fs.Parse(args)

	if err := os.MkdirAll(*state, 0o700); err != nil {
		return err
	}

	plan, err := newPlan(*state, *fail)
	if err != nil {
		return err
	}

	j, err := pipeline.OpenJournal(*journal)
	if errors.Is(err, pipeline.ErrJournalBusy) {
		return fmt.Errorf("%s is in use by another run; follow it with: detached watch", *journal)
	}

	if err != nil {
		return err
	}

	defer func() { _ = j.Close() }()

	// The first Ctrl-C (or SIGTERM) stops the run once its running steps
	// finish, the second cancels them, and a third ends the process.
	// SIGHUP, the terminal going away, is only logged: the run carries on.
	//
	// OnSignal must not block, or the next signal waits: stderr can be a
	// full pipe. Its notices are written on another goroutine, and dropped
	// if that one is stuck.
	stopper := pipeline.NewStopper()
	notices := make(chan string, 2)
	stops := 0

	go func() {
		for n := range notices {
			fmt.Fprintln(os.Stderr, n)
		}
	}()

	release := cli.HandleSignals(stopper, cli.SignalOptions{IgnorePipe: true, OnSignal: func(s os.Signal) {
		if s == syscall.SIGHUP {
			return
		}

		stops++

		notice := "\ncancelling the running steps"
		if stops == 1 {
			notice = "\nstopping once the running steps finish; press Ctrl-C again to cancel them"
		}

		select {
		case notices <- notice:
		default:
		}
	}})

	defer close(notices)
	defer release()

	// A terminal can block, or vanish; behind an AsyncObserver it can't
	// hold up the run, and Run waits for it to catch up before it returns.
	// When the gate is answered at this terminal, though, the view is called
	// directly, so the gate's prompt is on screen before StdinApprover asks.
	var view pipeline.Observer = terminal.New(os.Stdout)
	if !interactive() {
		view = pipeline.NewAsyncObserver(view, pipeline.DefaultChatterLimit)
	}

	_, err = pipeline.Run(context.Background(), plan, j,
		pipeline.WithObservers(view), pipeline.WithStopper(stopper), pipeline.WithRunData(map[string]string{"operator": who()}))

	if errors.Is(err, pipeline.ErrAlreadyComplete) {
		return fmt.Errorf("%s holds a finished upgrade; remove it and %s to start again", *journal, *state)
	}

	return err
}

// watch follows the run from any terminal. It replays where everything
// stands, then shows events as the run writes them. Ctrl-C ends it, and
// never the run.
func watch(args []string) error {
	fs, journal := flags("watch")
	all := fs.Bool("all", false, "replay all past output, not just where everything stands")
	keep := fs.Bool("keep", false, "keep following when the run ends, for the next attempt")
	_ = fs.Parse(args)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	history := pipeline.HistoryLifecycle
	if *all {
		history = pipeline.HistoryAll
	}

	// Follow hands back the journal as it read it, so watch can exit as the
	// run did without reading the journal again.
	view := terminal.New(os.Stdout)
	st, err := pipeline.Follow(ctx, *journal,
		pipeline.FollowOptions{History: history, KeepFollowing: *keep}, view)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		return fmt.Errorf("no journal at %s; start the run with: detached run, or wait for it with -keep", *journal)
	case errors.Is(err, pipeline.ErrRunnerGone):
		view.Interrupted() // close the tree: what was in flight, and why it stopped

		return errors.New("the run ended without finishing, and nothing is running it; resume it with: detached run")
	case ctx.Err() != nil:
		return nil
	case err != nil:
		return err
	}

	// The run has ended. A script waiting on watch gets the run's own
	// result: a non-zero exit unless the latest attempt passed. A journal
	// with no attempts has not passed.
	n := len(st.Attempts)
	if n == 0 {
		return fmt.Errorf("nothing has run on %s yet; start it with: detached run, or wait for it with -keep", *journal)
	}

	if st.Attempts[n-1].Outcome != pipeline.OutcomePassed {
		return fmt.Errorf("the run %s", st.Attempts[n-1].Outcome)
	}

	return nil
}

// approve releases the gate the run is waiting at, from any terminal.
// Without -gate it approves the only gate waiting, as the journal shows.
func approve(args []string) error {
	fs, journal := flags("approve")
	gate := fs.String("gate", "", "the gate's path, if more than one is waiting")
	_ = fs.Parse(args)

	path := *gate
	if path == "" {
		var err error

		if path, err = waitingGate(*journal); err != nil {
			return err
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	err := pipeline.Approve(ctx, *journal, path, who())

	switch {
	case errors.Is(err, pipeline.ErrGateNotWaiting):
		return fmt.Errorf("%s is not waiting for approval", path)
	case errors.Is(err, pipeline.ErrNotRunning):
		return fmt.Errorf("no run is waiting at %s: start one with: detached run", path)
	case err != nil:
		return err
	}

	fmt.Println("approved " + path)

	return nil
}

// waitingGate returns the path of the only gate the latest attempt waits
// at. It names them all if there are several, as a parallel group can have.
func waitingGate(journal string) (string, error) {
	st, err := pipeline.Inspect(journal)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		return "", fmt.Errorf("nothing has run on %s yet; start it with: detached run", journal)
	case err != nil:
		return "", err
	}

	waiting := st.Next().Gates

	switch len(waiting) {
	case 0:
		return "", errors.New("no gate is waiting for approval")
	case 1:
		return waiting[0].Path, nil
	default:
		paths := make([]string, len(waiting))
		for i, g := range waiting {
			paths[i] = g.Path
		}

		return "", fmt.Errorf("%d gates are waiting: name one with -gate: %s", len(waiting), strings.Join(paths, ", "))
	}
}

// stop asks the run to stop, from any terminal, and waits until it has
// seen the request.
func stop(args []string) error {
	fs, journal := flags("stop")
	cancelSteps := fs.Bool("cancel", false, "cancel the running steps instead of letting them finish")
	_ = fs.Parse(args)

	mode := pipeline.StopGraceful
	if *cancelSteps {
		mode = pipeline.StopCancel
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	return pipeline.RequestStop(ctx, *journal, mode, who())
}

// status shows where the run stands, from the journal alone: every attempt,
// each step, a stop being waited for, and what to do next.
func status(args []string) error {
	fs, journal := flags("status")
	_ = fs.Parse(args)

	st, err := pipeline.Inspect(*journal)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		return fmt.Errorf("no journal at %s; start the run with: detached run", *journal)
	case err != nil:
		return err
	}

	fmt.Print(cli.DescribeState(st))

	return nil
}

// who names the operator in the journal.
func who() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}

	return ""
}
