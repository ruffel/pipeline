//go:build unix

package reference

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ruffel/pipeline"
)

// The archive is made once, though the step runs twice.
func TestApply_ArchivesOnce(t *testing.T) {
	t.Parallel()

	var done []string

	fails := 1

	plan, err := pipeline.NewPlan("deploy", pipeline.Effect("apply", apply{&done, &fails}))
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()

	if _, err := pipeline.Run(t.Context(), plan, j); err == nil {
		t.Fatal("the first attempt passed; the install should fail")
	}

	if _, err := pipeline.Run(t.Context(), plan, j); err != nil {
		t.Fatal(err)
	}

	if want := []string{"archive", "install", "install"}; !slices.Equal(done, want) {
		t.Errorf("the step did %v, not %v", done, want)
	}
}

func TestOrdered_RunsInTheRecordedOrder(t *testing.T) {
	t.Parallel()

	var took []string

	plan, err := ordered(func(name string) pipeline.GroupNode {
		return pipeline.Group(name, pipeline.Effect("restart", pipeline.StepFunc(
			func(context.Context, *pipeline.StepContext) error {
				took = append(took, name)

				return nil
			})))
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pipeline.Run(t.Context(), plan, pipeline.MemoryJournal()); err != nil {
		t.Fatal(err)
	}

	if want := []string{"web2", "web3", "web1"}; !slices.Equal(took, want) {
		t.Errorf("the hosts were taken in the order %v, not %v", took, want)
	}
}

// A build whose contract for a step has changed is refused the journal.
func TestContracts_AnotherBuildIsRefused(t *testing.T) {
	t.Parallel()

	plan := failsOnce(t)
	j := pipeline.MemoryJournal()
	in := inputs{Target: "eu", Contracts: contracts{
		Operation: "deploy/1", Steps: map[string]string{"deploy/apply": "1"},
	}}

	if _, err := pipeline.Run(t.Context(), plan, j, pipeline.WithInputs(in)); err == nil {
		t.Fatal("the first attempt passed; it should fail")
	}

	later := in
	later.Contracts.Steps = map[string]string{"deploy/apply": "2"}

	if _, err := pipeline.Run(t.Context(), plan, j, pipeline.WithInputs(later)); !errors.Is(err, pipeline.ErrInputsChanged) {
		t.Errorf("the later build's run returned %v, not ErrInputsChanged", err)
	}

	if _, err := pipeline.Run(t.Context(), plan, j, pipeline.WithInputs(in)); err != nil {
		t.Errorf("the same build's resume failed: %v", err)
	}
}

// The three ways to follow a journal see what the reference says they do.
func TestFollow_SeesTheAttemptsAsked(t *testing.T) {
	t.Parallel()

	journal := filepath.Join(t.TempDir(), "deploy.jsonl")
	plan := failsOnce(t)

	run := func() {
		j, err := pipeline.OpenJournal(journal)
		if err != nil {
			t.Error(err)

			return
		}

		defer func() { _ = j.Close() }()

		_ = logged(t.Context(), plan, j)
	}

	for attempt := 1; attempt <= 2; attempt++ {
		var launched, attached seen

		if err := launch(t.Context(), journal, &launched, run); err != nil {
			t.Fatal(err)
		}

		if want := []int{attempt}; !slices.Equal(launched.attempts, want) {
			t.Errorf("launch saw the attempts %v, not %v", launched.attempts, want)
		}

		if err := attach(t.Context(), journal, &attached); err != nil {
			t.Fatal(err)
		}

		if want := []int{attempt}; !slices.Equal(attached.attempts, want) || attached.messages != 0 {
			t.Errorf("attach saw the attempts %v and %d messages, not %v and none",
				attached.attempts, attached.messages, want)
		}
	}

	var all seen

	if _, err := followSome(t.Context(), journal, &all); err != nil {
		t.Fatal(err)
	}

	if len(all.attempts) != 2 || all.messages != 0 || all.custom != 2 {
		t.Errorf("followSome saw %+v, not two attempts with a custom event each", all)
	}
}

// failsOnce is a plan whose only step fails the first time it runs.
func failsOnce(t *testing.T) *pipeline.Plan {
	t.Helper()

	plan, err := pipeline.NewPlan("deploy", pipeline.Effect("apply", pipeline.StepFunc(
		func(_ context.Context, sc *pipeline.StepContext) error {
			sc.Info("applying")

			if err := sc.Custom("try", sc.Attempt()); err != nil {
				return err
			}

			if sc.Attempt() == 1 {
				return errors.New("registry unreachable")
			}

			return nil
		})))
	if err != nil {
		t.Fatal(err)
	}

	return plan
}

// seen counts what an observer was given.
type seen struct {
	attempts         []int
	messages, custom int
}

func (s *seen) OnEvent(_ context.Context, e pipeline.Event) {
	switch e.Kind { //nolint:exhaustive // Only these are counted.
	case pipeline.EventRunStarted:
		s.attempts = append(s.attempts, e.Attempt)
	case pipeline.EventMessage:
		s.messages++
	case pipeline.EventCustom:
		s.custom++
	}
}
