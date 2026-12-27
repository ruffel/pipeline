// Package funcs is the README's "Steps from functions": a step built from
// closures with StepFuncs, and wrappers built with Wrap and WrapWith.
package funcs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/ruffel/pipeline"
)

// writeConfig writes a file, unless it is already as it should be.
func writeConfig(path, content string) pipeline.Step {
	return pipeline.StepFuncs{
		Run: func(_ context.Context, sc *pipeline.StepContext) error {
			sc.Info("writing " + path)

			return os.WriteFile(path, []byte(content), 0o600)
		},
		Check: func(context.Context, *pipeline.StepContext) (bool, error) {
			got, err := os.ReadFile(path) //nolint:gosec // The plan names the file.
			if errors.Is(err, fs.ErrNotExist) {
				return false, nil
			}

			return string(got) == content, err
		},
	}.Step()
}

// timed reports how long a step's Run takes.
func timed(inner pipeline.Step) pipeline.Step {
	return pipeline.WrapWith(inner, pipeline.StepHooks{
		Run: func(ctx context.Context, sc *pipeline.StepContext, next pipeline.StepFunc) error {
			start := sc.Now()
			err := next(ctx, sc)
			sc.Info(fmt.Sprintf("took %s", sc.Now().Sub(start).Round(time.Millisecond)))

			return err
		},
	})
}

// explained says what an error from a step's Check means, and notes each
// Undo.
func explained(inner pipeline.Step) pipeline.Step {
	return pipeline.WrapWith(inner, pipeline.StepHooks{
		Check: func(ctx context.Context, sc *pipeline.StepContext,
			next func(context.Context, *pipeline.StepContext) (bool, error),
		) (bool, error) {
			done, err := next(ctx, sc)
			if err != nil {
				return false, fmt.Errorf("couldn't tell whether it was done, so changed nothing: %w", err)
			}

			return done, nil
		},
		Undo: func(ctx context.Context, sc *pipeline.StepContext, next pipeline.StepFunc) error {
			sc.Info("undoing")

			return next(ctx, sc)
		},
	})
}

// newPlan writes the app's config, says how long that took, and explains a
// failed Check.
func newPlan(path string) (*pipeline.Plan, error) {
	return pipeline.NewPlan("configure",
		pipeline.Effect("config", explained(timed(writeConfig(path, "port = 8080\n")))),
	)
}
