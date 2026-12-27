// Command migrate applies schema migrations to a mock database. It shows a
// tool built to be resumed and rolled back: every step asks the database
// whether its work is done, and says how to undo it, or why it has nothing
// of its own to undo.
//
// Apply the migrations, then undo them:
//
//	go run . plan
//	go run . run
//	go run . status
//	go run . rollback
//
// See a failure, and recover from it either way:
//
//	go run . run -fail 002-add-email-index
//	go run . run        # resumes: 001 is checked, not applied again
//	go run . rollback   # or undoes what was done, in reverse
//
// Stop it part-way with Ctrl-C, or kill it from another terminal, and run it
// again: it carries on from the journal.
//
//	go run . run -pace 5s
//	pkill -9 migrate    # from another terminal: go run's own pid is not the tool's
//
// A stopped or killed run leaves the database in maintenance mode, as status
// shows: only a failure runs the schema group's handler, which turns it off.
//
// To start again, remove the journal and the state directory.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/observers/plain"
)

const usage = `usage: migrate <command> [flags]

commands:
  plan      print the plan, and what each step can check and undo
  run       apply the migrations, or carry on applying them
  rollback  undo what the journal says was done
  status    show the attempts so far, each step, and the database
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	commands := map[string]func([]string) error{
		"plan": plan, "run": run, "rollback": rollback, "status": status,
	}

	command, ok := commands[os.Args[1]]
	if !ok {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	if err := command(os.Args[2:]); err != nil {
		fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
		os.Exit(1)
	}
}

// options are the flags every command takes.
type options struct {
	journal  string
	state    string
	to       int
	password string
}

func flags(name string) (*flag.FlagSet, *options) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	o := &options{}

	fs.StringVar(&o.journal, "journal", "migrate.jsonl", "the migration's journal")
	fs.StringVar(&o.state, "state", ".migrate-state", "directory for the mock database")
	fs.IntVar(&o.to, "to", 0, "the schema version to migrate to (default: the latest, or what the journal says)")
	fs.StringVar(&o.password, "password", "correct-horse-battery", "the database password; never written to the journal")

	return fs, o
}

// plan prints the plan: every step that may run, and whether it has a Check
// and an Undo, before anything changes.
func plan(args []string) error {
	fs, o := flags("plan")
	_ = fs.Parse(args)

	p, _, err := build(o, faults{})
	if err != nil {
		return err
	}

	fmt.Print(cli.Describe(p.Spec()))

	return nil
}

// run applies the migrations. On a journal that already has attempts it
// resumes: the same call, doing only what is left.
func run(args []string) error {
	fs, o := flags("run")
	fail := fs.String("fail", "", "a migration whose Run fails, such as 002-add-email-index")
	pace := fs.Duration("pace", 400*time.Millisecond, "how long each migration takes")
	_ = fs.Parse(args)

	res, err := attempt(o, faults{fail: *fail, pace: *pace}, false, pipeline.Run)

	switch {
	case err == nil:
		return nil
	case errors.Is(err, pipeline.ErrAlreadyComplete):
		return fmt.Errorf("%s holds a finished migration; roll it back, or remove it and %s to start again", o.journal, o.state)
	case errors.Is(err, pipeline.ErrRollbackUnfinished):
		return errors.New("a rollback has not finished; run rollback again first")
	case errors.Is(err, pipeline.ErrInputsChanged):
		return fmt.Errorf("%s is a migration of another database; use its -state", o.journal)
	case res == nil:
		return err // refused before anything ran
	case res.Outcome == pipeline.OutcomeStopped, res.Outcome == pipeline.OutcomeCancelled:
		return fmt.Errorf("%s; run again to carry on, or roll back: %w", res.Outcome, err)
	default:
		return fmt.Errorf("failed; fix the cause and run again to carry on, or roll back: %w", err)
	}
}

// rollback undoes what the journal's attempts did, by calling each step's
// Undo in reverse plan order. If an Undo fails, calling it again carries on
// from that step.
func rollback(args []string) error {
	fs, o := flags("rollback")
	_ = fs.Parse(args)

	// A rollback has nothing to work from without a journal, so it opens
	// one only if it is there: a mistyped -journal is reported, not created.
	res, err := attempt(o, faults{}, true, pipeline.Rollback)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		return fmt.Errorf("no journal at %s: no migration has run from here", o.journal)
	case errors.Is(err, pipeline.ErrNothingToRollBack):
		return fmt.Errorf("%s has nothing to roll back: no migration has run, or it has been rolled back", o.journal)
	case err != nil && res != nil:
		return fmt.Errorf("the rollback did not finish; run rollback again to carry on: %w", err)
	}

	return err
}

// attempt makes one attempt on the journal: do is pipeline.Run or
// pipeline.Rollback, which take the same plan, journal and options. A run
// creates the journal, and the state directory first, since the journal may
// be inside it. A rollback opens the journal only if it is there, before
// anything else, so a rollback with no journal changes nothing.
func attempt(
	o *options, f faults, existing bool,
	do func(context.Context, *pipeline.Plan, *pipeline.Journal, ...pipeline.Option) (*pipeline.Result, error),
) (*pipeline.Result, error) {
	open := pipeline.OpenJournal
	if existing {
		open = pipeline.OpenExistingJournal
	} else if err := os.MkdirAll(o.state, 0o700); err != nil {
		return nil, err
	}

	// One writer at a time: a second migrate on this journal fails here,
	// with an error that names the process holding it.
	j, err := open(o.journal)
	if err != nil {
		return nil, err
	}

	defer func() { _ = j.Close() }()

	if err := os.MkdirAll(o.state, 0o700); err != nil {
		return nil, err
	}

	p, in, err := build(o, f)
	if err != nil {
		return nil, err
	}

	// Ctrl-C lets the running step finish and starts nothing new; a second
	// Ctrl-C cancels the running step.
	stopper := pipeline.NewStopper()

	release := cli.HandleSignals(stopper, cli.SignalOptions{})
	defer release()

	return do(context.Background(), p, j,
		pipeline.WithInputs(in),
		pipeline.WithStopper(stopper),
		pipeline.WithObservers(plain.New(os.Stdout)))
}

// build works out the inputs and builds the plan from them.
//
// A journal with attempts already says what was started, so a resume or a
// rollback needs no flags: the target is read back from the journal, and the
// plan comes out the same shape. Only the password has to be given again.
func build(o *options, f faults) (*pipeline.Plan, inputs, error) {
	file, err := filepath.Abs(filepath.Join(o.state, "database.json"))
	if err != nil {
		return nil, inputs{}, err
	}

	in := inputs{Database: file, Target: o.to, Password: pipeline.NewSecret(o.password)}

	// No journal yet is a first run: nothing was started.
	var (
		started inputs
		found   bool
	)

	st, err := pipeline.Inspect(o.journal)
	if err == nil {
		started, found, err = pipeline.DecodeInputsOf[inputs](st)
	}

	if err != nil && !errors.Is(err, pipeline.ErrNoJournal) {
		return nil, in, err
	}

	switch {
	case found && in.Target != 0 && in.Target != started.Target:
		return nil, in, fmt.Errorf("%s is a migration to version %d; remove it and %s to start another",
			o.journal, started.Target, o.state)
	case found:
		in.Target = started.Target
	case in.Target == 0:
		in.Target = len(migrations)
	}

	if in.Target < 1 || in.Target > len(migrations) {
		return nil, in, fmt.Errorf("-to must be between 1 and %d", len(migrations))
	}

	p, err := newPlan(&database{file: file}, in, f)

	return p, in, err
}

// status shows the attempts so far and where each step stands, from the
// journal alone, and what the database itself says. It works while a run is
// in progress.
func status(args []string) error {
	fs, o := flags("status")
	_ = fs.Parse(args)

	st, err := pipeline.Inspect(o.journal)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		fmt.Printf("no journal at %s: no migration has been started with it\n", o.journal)
	case err != nil:
		return err
	default:
		fmt.Print(cli.DescribeState(st))
	}

	db := database{file: filepath.Join(o.state, "database.json")}

	s, err := db.load()
	if err != nil {
		return err
	}

	applied := "none"
	if len(s.Applied) > 0 {
		applied = strings.Join(s.Applied, ", ")
	}

	fmt.Printf("\ndatabase: version %d (%s), maintenance mode %v\n", len(s.Applied), applied, s.Maintenance)

	if s.Analyzed > 0 {
		fmt.Printf("statistics: computed at version %d\n", s.Analyzed)
	}

	// The backup recorded its archive's name in the journal: the status
	// reads it back with the same Record the step stored it with.
	if st != nil {
		file, found, err := archive.Load(st)
		if err != nil {
			return err
		}

		if found {
			fmt.Printf("backup: %s\n", file)
		}
	}

	return nil
}
