package standing

import (
	"context"
	"errors"
	"testing"

	"github.com/ruffel/pipeline"
)

// The first attempt applies the settings and fails after finalise. The resume
// leaves the config step standing, records it as done, without calling its
// Run, and finishes.
func TestStanding_AResumeLeavesTheConfigStanding(t *testing.T) {
	t.Parallel()

	h := &host{verifyFails: 1}

	plan, err := newPlan(h)
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()

	if _, err := pipeline.Run(context.Background(), plan, j); err == nil {
		t.Fatal("the first attempt passed; verify should fail")
	}

	if _, err := pipeline.Run(context.Background(), plan, j); err != nil {
		t.Fatalf("the resume failed: %v", err)
	}

	if h.applied != 1 {
		t.Errorf("the config step ran %d times, not once", h.applied)
	}

	st, err := j.State()
	if err != nil {
		t.Fatal(err)
	}

	if el := st.Element("deploy/config"); el.Status != pipeline.StatusSkipped ||
		el.Reason != pipeline.ReasonDone || !el.Done || !el.RunCalled {
		t.Errorf("the config step is %+v on the resume, not done, with the first attempt's Run called", el)
	}

	if got, _ := st.Value("deploy/config", "standing-since"); string(got) != "2" {
		t.Errorf("standing-since is %s, not attempt 2", got)
	}

	said, ran := stand11Second(t, j, "deploy/config")
	if ran {
		t.Error("the resume called the config step's Run")
	}

	if !said {
		t.Error("the resume did not say why it left the config step standing")
	}
}

// Without the wrapper, the resume runs the config step after finalise, and
// fails on every attempt from then on.
func TestStanding_WithoutItTheResumeFails(t *testing.T) {
	t.Parallel()

	h := &host{verifyFails: 1}

	plan, err := pipeline.NewPlan("deploy",
		pipeline.Ensure("config", h.config()),
		pipeline.Effect("finalise", pipeline.StepFunc(h.finalise)),
		pipeline.Observe("verify", pipeline.StepFunc(h.verify)),
	)
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()

	_, _ = pipeline.Run(context.Background(), plan, j)

	if _, err := pipeline.Run(context.Background(), plan, j); !errors.Is(err, errArchived) {
		t.Fatalf("the resume returned %v, not the config step's failure", err)
	}
}

// A forced attempt reads nothing from Prior, so a condition on it runs the
// config again. One on a value finalise recorded, which a forced attempt
// keeps, leaves it standing.
func TestStanding_AForcedAttemptNeedsARecordedValue(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		stands func(*pipeline.StepContext) (string, bool, error)
		passes bool
	}{
		{"prior", finaliseBegun, false},
		{"recorded", archivedBefore, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := &host{}

			plan, err := pipeline.NewPlan("deploy",
				pipeline.Ensure("config", standing(h.config(), tc.stands)),
				pipeline.Effect("finalise", pipeline.StepFunc(h.finalise)),
				pipeline.Observe("verify", pipeline.StepFunc(h.verify)),
			)
			if err != nil {
				t.Fatal(err)
			}

			j := pipeline.MemoryJournal()

			if _, err := pipeline.Run(context.Background(), plan, j); err != nil {
				t.Fatal(err)
			}

			_, err = pipeline.Run(context.Background(), plan, j, pipeline.Force())
			if passed := err == nil; passed != tc.passes {
				t.Errorf("the forced attempt returned %v", err)
			}
		})
	}
}

// A condition that can't tell fails the step, and runs nothing.
func TestStanding_AConditionsErrorFailsTheStep(t *testing.T) {
	t.Parallel()

	h := &host{}
	broken := errors.New("can't tell")

	plan, err := pipeline.NewPlan("deploy",
		pipeline.Ensure("config", standing(h.config(), func(*pipeline.StepContext) (string, bool, error) {
			return "", false, broken
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pipeline.Run(context.Background(), plan, pipeline.MemoryJournal()); !errors.Is(err, broken) {
		t.Errorf("the run returned %v, not the condition's error", err)
	}

	if h.applied != 0 {
		t.Errorf("the config step ran %d times", h.applied)
	}
}
