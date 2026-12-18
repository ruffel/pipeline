package standing

import (
	"context"
	"errors"
	"testing"

	"github.com/ruffel/pipeline"
)

// The first attempt applies the states and fails after finalise. The resume
// leaves the highstate standing, records it as done, without calling its
// Run, and finishes.
func TestStanding_AResumeLeavesTheHighstateStanding(t *testing.T) {
	t.Parallel()

	n := &node{verifyFails: 1}

	plan, err := newPlan(n)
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

	if n.highstates != 1 {
		t.Errorf("the highstate ran %d times, not once", n.highstates)
	}

	st, err := j.State()
	if err != nil {
		t.Fatal(err)
	}

	if el := st.Element("upgrade/highstate"); el.Status != pipeline.StatusSkipped ||
		el.Reason != pipeline.ReasonDone || !el.Done || !el.RunCalled {
		t.Errorf("the highstate is %+v on the resume, not done, with the first attempt's Run called", el)
	}

	if got, _ := st.Value("upgrade/highstate", "standing-since"); string(got) != "2" {
		t.Errorf("standing-since is %s, not attempt 2", got)
	}

	said, ran := stand11Second(t, j, "upgrade/highstate")
	if ran {
		t.Error("the resume called the highstate's Run")
	}

	if !said {
		t.Error("the resume did not say why it left the highstate standing")
	}
}

// Without the wrapper, the resume runs the highstate after finalise, and
// fails on every attempt from then on.
func TestStanding_WithoutItTheResumeFails(t *testing.T) {
	t.Parallel()

	n := &node{verifyFails: 1}

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Ensure("highstate", n.highstate()),
		pipeline.Effect("finalise", pipeline.StepFunc(n.finalise)),
		pipeline.Observe("verify", pipeline.StepFunc(n.verify)),
	)
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()

	_, _ = pipeline.Run(context.Background(), plan, j)

	if _, err := pipeline.Run(context.Background(), plan, j); !errors.Is(err, errArchived) {
		t.Fatalf("the resume returned %v, not the highstate's failure", err)
	}
}

// A forced attempt reads nothing from Prior, so a condition on it runs the
// highstate again. One on a value finalise recorded, which a forced attempt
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

			n := &node{}

			plan, err := pipeline.NewPlan("upgrade",
				pipeline.Ensure("highstate", standing(n.highstate(), tc.stands)),
				pipeline.Effect("finalise", pipeline.StepFunc(n.finalise)),
				pipeline.Observe("verify", pipeline.StepFunc(n.verify)),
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

	n := &node{}
	broken := errors.New("can't tell")

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Ensure("highstate", standing(n.highstate(), func(*pipeline.StepContext) (string, bool, error) {
			return "", false, broken
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pipeline.Run(context.Background(), plan, pipeline.MemoryJournal()); !errors.Is(err, broken) {
		t.Errorf("the run returned %v, not the condition's error", err)
	}

	if n.highstates != 0 {
		t.Errorf("the highstate ran %d times", n.highstates)
	}
}
