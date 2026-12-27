package prechecks_test

import (
	"context"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/examples/internal/readme/prechecks"
)

// The first attempt fails with web1 down. The resume skips the prechecks,
// which would fail, and finishes the deploy.
func TestPrechecks_AResumeSkipsThemOnceTheDeployHasBegun(t *testing.T) {
	t.Parallel()

	plan, err := prechecks.Plan(1)
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()

	if _, err := pipeline.Run(context.Background(), plan, j); err == nil {
		t.Fatal("the first attempt passed; it should fail with web1 down")
	}

	if _, err := pipeline.Run(context.Background(), plan, j); err != nil {
		t.Fatalf("the resume failed: %v", err)
	}

	st, err := j.State()
	if err != nil {
		t.Fatal(err)
	}

	if got := st.Element("deploy/prechecks").Reason; got != pipeline.ReasonCondition {
		t.Errorf("the prechecks were %q on the resume, not skipped on their condition", got)
	}
}
