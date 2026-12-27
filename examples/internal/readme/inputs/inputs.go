// Package inputs is the README's "Inputs": a plan built from a struct of
// inputs with a Secret in it, a step that reads them, and a resume that reads
// them back from the journal. The deploy step and the licence server are
// stubs; the code the README shows is real.
package inputs

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ruffel/pipeline"
)

// deploy is a stub of the step that installs on one host.
type deploy struct{ host string }

func (deploy) Run(context.Context, *pipeline.StepContext) error { return nil }

// activate is the step the README shows.
type activate struct{}

// activateLicense is a stub of a call to a licence server. It refuses the
// password "wrong", so a test can fail an attempt and resume it.
func activateLicense(_ context.Context, _, password string) error {
	if password == "wrong" {
		return errors.New("the licence server refused the password")
	}

	return nil
}

// inputs are what the plan is built from. WithInputs records them with the
// attempt, all but the password: a Secret is never stored.
type inputs struct {
	Hosts    []string        `json:"hosts"`
	Edition  string          `json:"edition"`
	Password pipeline.Secret `json:"password"`
}

func newPlan(in inputs) (*pipeline.Plan, error) {
	steps := make([]pipeline.Element, 0, len(in.Hosts)+1)

	for i, host := range in.Hosts {
		// A host such as "10.0.0.7:22" is not a valid name, so the step is
		// named by its place in the list, and the host goes in a label.
		name := fmt.Sprintf("node%d", i+1)
		steps = append(steps, pipeline.Effect(name, deploy{host}).Labels(pipeline.Labels{"host": host}))
	}

	steps = append(steps, pipeline.Effect("activate", activate{}))

	return pipeline.NewPlan("install", steps...)
}

// Run reads the inputs the run was given. Its Secret holds its value.
func (activate) Run(ctx context.Context, sc *pipeline.StepContext) error {
	in, ok := pipeline.InputsOf[inputs](sc)
	if !ok {
		return errors.New("the run was given no inputs")
	}

	sc.Info("activating the " + in.Edition + " edition")

	return activateLicense(ctx, in.Edition, in.Password.Reveal())
}

// Install is a tool's run command: a first run with the inputs it was given,
// or a resume with those the journal recorded and the password given now.
func Install(ctx context.Context, journal string, hosts []string, password string) error {
	in, found, err := load(journal, pipeline.NewSecret(password))
	if err != nil {
		return err
	}

	if !found {
		in.Hosts, in.Edition = hosts, "standard"
	}

	return run(ctx, journal, in)
}

// load returns the inputs the journal recorded, if it has any, with the
// password given now.
func load(journal string, password pipeline.Secret) (inputs, bool, error) {
	st, err := pipeline.Inspect(journal)

	switch {
	case errors.Is(err, pipeline.ErrNoJournal):
		return inputs{Password: password}, false, nil // a first run
	case err != nil:
		return inputs{}, false, err
	}

	in, found, err := pipeline.DecodeInputsOf[inputs](st)
	in.Password = password

	return in, found, err
}

func run(ctx context.Context, journal string, in inputs) error {
	plan, err := newPlan(in)
	if err != nil {
		return err
	}

	j, err := pipeline.OpenJournal(journal)
	if err != nil {
		return err
	}
	defer j.Close()

	_, err = pipeline.Run(ctx, plan, j, pipeline.WithInputs(in))

	return err
}

// resumeOptions returns the options for an attempt with in, or an error if
// the journal's steps have already used an input that in changes.
func resumeOptions(j *pipeline.Journal, in inputs) ([]pipeline.Option, error) {
	st, err := j.State()
	if err != nil {
		return nil, err
	}

	unchanged := []pipeline.Option{pipeline.WithInputs(in)}

	was, found, err := pipeline.DecodeInputsOf[inputs](st)
	if err != nil || !found {
		return unchanged, err
	}

	if in.Edition == was.Edition || !slices.Equal(in.Hosts, was.Hosts) {
		return unchanged, nil // Run refuses a change of hosts, and names them.
	}

	if st.Element("install/activate").RunCalled {
		return nil, fmt.Errorf("%s has been activated already: roll back to change it", was.Edition)
	}

	return []pipeline.Option{pipeline.WithInputs(in), pipeline.WithNewInputs()}, nil
}
