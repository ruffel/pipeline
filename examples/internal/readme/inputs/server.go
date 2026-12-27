package inputs

import (
	"context"
	"errors"

	"github.com/ruffel/pipeline"
)

// Recipes: "Secrets on resume".

// form returns the inputs a page shows before a resume: those the journal
// has, with every Secret empty.
func form(j *pipeline.Journal) (inputs, error) {
	st, err := j.State()
	if err != nil {
		return inputs{}, err
	}

	in, found, err := pipeline.DecodeInputsOf[inputs](st)
	if err == nil && !found {
		err = errors.New("nothing has been started here")
	}

	return in, err
}

// resume carries on with those inputs and the password the page sent.
func resume(ctx context.Context, j *pipeline.Journal, password string) error {
	in, err := form(j)
	if err != nil {
		return err
	}

	if password == "" {
		return errors.New("the password is needed again")
	}

	in.Password = pipeline.NewSecret(password)

	plan, err := newPlan(in)
	if err != nil {
		return err
	}

	_, err = pipeline.Run(ctx, plan, j, pipeline.WithInputs(in))

	return err
}
