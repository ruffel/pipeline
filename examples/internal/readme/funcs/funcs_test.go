package funcs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
)

// The wrapped step keeps its Check: a second run finds the file written and
// doesn't write it again.
func TestFuncs_TheWrappedStepKeepsItsCheck(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "app.conf")

	plan, err := newPlan(path)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(cli.Describe(plan.Spec()), "config (effect, check)") {
		t.Fatalf("Describe doesn't show the Check:\n%s", cli.Describe(plan.Spec()))
	}

	want := []pipeline.Status{pipeline.StatusPassed, pipeline.StatusSkipped}

	for i, status := range want {
		j := pipeline.MemoryJournal()

		if _, err := pipeline.Run(context.Background(), plan, j); err != nil {
			t.Fatal(err)
		}

		state, err := j.State()
		if err != nil {
			t.Fatal(err)
		}

		if got := state.Element("configure/config").Status; got != status {
			t.Fatalf("run %d: the step is %s, not %s", i+1, got, status)
		}
	}

	got, err := os.ReadFile(path) //nolint:gosec // A file the test made.
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != "port = 8080\n" {
		t.Fatalf("app.conf holds %q", got)
	}
}

// An error from the Check is explained, and the step's Undo hook adds no Undo:
// writeConfig has none.
func TestFuncs_TheWrapperExplainsAFailedCheck(t *testing.T) {
	t.Parallel()

	// A directory where the file should be: reading it fails.
	path := t.TempDir()

	plan, err := newPlan(path)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(cli.Describe(plan.Spec()), "undo") {
		t.Fatalf("Describe shows an Undo:\n%s", cli.Describe(plan.Spec()))
	}

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal())
	if err == nil || !strings.Contains(err.Error(), "couldn't tell whether it was done, so changed nothing: ") {
		t.Fatalf("the run's error is %v", err)
	}
}
