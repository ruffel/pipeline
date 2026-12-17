package funcs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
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

	if !strings.Contains(pipeline.Describe(plan), "config (effect, check)") {
		t.Fatalf("Describe doesn't show the Check:\n%s", pipeline.Describe(plan))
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
