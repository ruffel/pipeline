package deploy_test

import (
	"os"
	"testing"

	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/examples/internal/readme/deploy"
)

// The guide shows this tree as what Describe prints for the plan, and the
// root module's guide test holds it to the guide.
func TestPlan_DescribesAsTheGuideSays(t *testing.T) {
	t.Parallel()

	plan, err := deploy.Plan()
	if err != nil {
		t.Fatal(err)
	}

	want, err := os.ReadFile("testdata/describe.txt")
	if err != nil {
		t.Fatal(err)
	}

	if got := cli.Describe(plan.Spec()); got != string(want) {
		t.Errorf("Describe printed:\n%s\ntestdata/describe.txt has:\n%s", got, want)
	}
}
