package inputs

import (
	"slices"
	"testing"

	"github.com/ruffel/pipeline"
)

// The page is given everything but the password, and the resume needs only
// that.
func TestResume_AsksForTheSecretAlone(t *testing.T) {
	t.Parallel()

	j := pipeline.MemoryJournal()

	if err := resume(t.Context(), j, "hunter22"); err == nil {
		t.Error("resume carried on with an operation nobody started")
	}

	in := inputs{Hosts: hosts, Edition: "standard", Password: pipeline.NewSecret("wrong")}

	plan, err := newPlan(in)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pipeline.Run(t.Context(), plan, j, pipeline.WithInputs(in)); err == nil {
		t.Fatal("the first attempt passed; activate should have failed")
	}

	shown, err := form(j)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(shown.Hosts, hosts) || shown.Edition != "standard" || shown.Password.Reveal() != "" {
		t.Errorf("the form shows %+v, password %q", shown, shown.Password.Reveal())
	}

	if err := resume(t.Context(), j, ""); err == nil {
		t.Error("resume carried on without the password")
	}

	if err := resume(t.Context(), j, "hunter22"); err != nil {
		t.Errorf("the resume failed: %v", err)
	}
}
