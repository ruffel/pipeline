package operate

import (
	"context"
	"testing"

	"github.com/ruffel/pipeline"
)

// The staged run stops once the prechecks pass, and the next carries on
// from there.
func TestStaged_StopsAfterThePrechecks(t *testing.T) {
	t.Parallel()

	installed := 0

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Group("prechecks",
			pipeline.ObserveFunc("disk", func(context.Context, *pipeline.StepContext) error { return nil }),
		),
		pipeline.EffectFunc("install", func(context.Context, *pipeline.StepContext) error {
			installed++

			return nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()

	if err := Staged(t.Context(), plan, j); err != nil {
		t.Fatal(err)
	}

	if installed != 0 {
		t.Fatal("the staged run went past the prechecks")
	}

	if _, err := pipeline.Run(t.Context(), plan, j); err != nil {
		t.Fatal(err)
	}

	if installed != 1 {
		t.Fatalf("the next run installed %d times, not once", installed)
	}
}
