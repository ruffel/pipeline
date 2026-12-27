package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/ruffel/pipeline"
)

var (
	errNoDeploy = errors.New("no such deploy")
	errClosing  = errors.New("the server is shutting down")
)

// deploys are the deploys the server has made, each on a journal of its own in
// dir. A journal stays open from when it is first asked for until the server
// ends, and everything done with the deploy is done through it.
type deploys struct {
	dir string
	// options are given to every run. The tests set a clock.
	options []pipeline.Option

	// stop ends the runs in progress when the server does, and any that is
	// only about to start, which Journal.RequestStop can't reach.
	stop pipeline.Stopper

	mu       sync.Mutex
	journals map[string]*pipeline.Journal // By the deploy's name.
	closing  bool
	running  sync.WaitGroup
}

func openDeploys(dir string, options ...pipeline.Option) (*deploys, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}

	return &deploys{dir: dir, options: options, journals: map[string]*pipeline.Journal{}}, nil
}

// names lists the deploys, those of an earlier server among them.
func (d *deploys) names() ([]string, error) {
	files, err := filepath.Glob(filepath.Join(d.dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}

	for i, file := range files {
		files[i] = strings.TrimSuffix(filepath.Base(file), ".jsonl")
	}

	return files, nil
}

// validName keeps a name from the browser inside dir: a service, an @ and a
// version.
var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,60}@[a-z0-9][a-z0-9.-]{0,60}$`)

// journal returns the journal of a deploy, opening it with open if it isn't
// open yet: OpenJournal makes one, and OpenExistingJournal does not.
func (d *deploys) journal(name string, open func(string) (*pipeline.Journal, error)) (*pipeline.Journal, error) {
	if !validName.MatchString(name) {
		return nil, fmt.Errorf("%w: %q is not a name", errNoDeploy, name)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closing {
		return nil, errClosing
	}

	if j := d.journals[name]; j != nil {
		return j, nil
	}

	j, err := open(filepath.Join(d.dir, name+".jsonl"))
	if errors.Is(err, pipeline.ErrNoJournal) {
		return nil, fmt.Errorf("%w: %s", errNoDeploy, name)
	}

	if err != nil {
		return nil, err
	}

	d.journals[name] = j

	return j, nil
}

// start deploys r, in the background.
func (d *deploys) start(ctx context.Context, r release) error {
	j, err := d.journal(r.name(), pipeline.OpenJournal)
	if err != nil {
		return err
	}

	return d.attempt(ctx, j, r)
}

// resume carries on with a deploy, from the inputs in its journal: nobody has
// to be asked for them again.
func (d *deploys) resume(ctx context.Context, name string) error {
	j, err := d.journal(name, pipeline.OpenExistingJournal)
	if err != nil {
		return err
	}

	st, err := j.State()
	if err != nil {
		return err
	}

	r, ok, err := pipeline.DecodeInputsOf[release](st)
	if err != nil || !ok {
		return errors.Join(fmt.Errorf("%w: %s was never started", errNoDeploy, name), err)
	}

	return d.attempt(ctx, j, r)
}

// attempt runs the plan in the background, and returns once the attempt has
// started, or with the error that kept it from starting: another is in
// progress, or the deploy has finished.
func (d *deploys) attempt(ctx context.Context, j *pipeline.Journal, r release) error {
	plan, err := newPlan(r)
	if err != nil {
		return err
	}

	started, ended := make(chan struct{}), make(chan error, 1)
	onStart := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventRunStarted {
			close(started)
		}
	})

	options := append([]pipeline.Option{
		pipeline.WithInputs(r), pipeline.WithObservers(onStart), pipeline.WithStopper(&d.stop),
	}, d.options...)

	d.mu.Lock()

	if d.closing {
		d.mu.Unlock()

		return errClosing
	}

	d.running.Go(func() {
		// The run outlives the request that began it. How it ends is in the
		// journal, for every page to show.
		_, err := pipeline.Run(context.WithoutCancel(ctx), plan, j, options...)
		ended <- err
	})
	d.mu.Unlock()

	select {
	case <-started:
		return nil
	case err := <-ended:
		select {
		case <-started: // It was over before this looked.
			return nil
		default:
			return err
		}
	}
}

// close stops the deploys in progress, letting their running steps finish, and
// closes the journals.
func (d *deploys) close() error {
	d.mu.Lock()
	d.closing = true
	d.mu.Unlock()

	d.stop.Stop("the server, to shut down")
	d.running.Wait()

	errs := make([]error, 0, len(d.journals))

	for _, j := range d.journals {
		errs = append(errs, j.Close())
	}

	return errors.Join(errs...)
}
