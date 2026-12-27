//go:build unix

package childplan

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
)

// operation is a deploy as a tool keeps it: the fleet, and the journals of
// the parent and the child.
type operation struct {
	fleet         *fleet
	parent, child string
}

func newOperation(t *testing.T) operation {
	t.Helper()

	dir := t.TempDir()

	return operation{
		fleet:  newFleet("n1", "n2", "n3"),
		parent: filepath.Join(dir, "deploy.jsonl"),
		child:  filepath.Join(dir, "deploy.hosts.jsonl"),
	}
}

// attempt runs or rolls back the operation as a new process would.
func (o operation) attempt(t *testing.T,
	start func(context.Context, *pipeline.Plan, *pipeline.Journal, ...pipeline.Option) (*pipeline.Result, error),
) error {
	t.Helper()

	plan, err := newPlan(o.fleet, o.child)
	if err != nil {
		t.Fatal(err)
	}

	j, err := pipeline.OpenJournal(o.parent)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()

	_, err = start(t.Context(), plan, j)

	return err
}

func (o operation) wantDeployed(t *testing.T, want ...string) {
	t.Helper()

	if !slices.Equal(o.fleet.deployed, want) {
		t.Errorf("deployed %v, want %v", o.fleet.deployed, want)
	}
}

// The child resumes at the step that failed, with the plan it began with.
func TestChildPlan_ResumesWhereItFailed(t *testing.T) {
	t.Parallel()

	o := newOperation(t)
	o.fleet.broken = "n2"

	if err := o.attempt(t, pipeline.Run); err == nil {
		t.Fatal("the first attempt passed, and n2 is broken")
	}

	o.wantDeployed(t, "n1")

	// By the time it is resumed, the fleet has another host.
	o.fleet.broken = ""
	o.fleet.names = append(o.fleet.names, "n4")

	if err := o.attempt(t, pipeline.Run); err != nil {
		t.Fatal(err)
	}

	o.wantDeployed(t, "n1", "n2", "n3")

	for name, times := range o.fleet.deploys {
		if times != 1 {
			t.Errorf("%s was deployed %d times", name, times)
		}
	}

	// Both journals say what happened: the child's names the hosts.
	st, err := pipeline.Inspect(o.child)
	if err != nil {
		t.Fatal(err)
	}

	if got := st.Element("hosts/n1"); len(st.Attempts) != 2 || !got.Done {
		t.Errorf("the child has %d attempts, and n1 is %+v", len(st.Attempts), got)
	}
}

func TestChildPlan_TheParentsRollbackRollsItBack(t *testing.T) {
	t.Parallel()

	o := newOperation(t)
	o.fleet.broken = "n3"

	if err := o.attempt(t, pipeline.Run); err == nil {
		t.Fatal("the run passed, and n3 is broken")
	}

	o.wantDeployed(t, "n1", "n2")

	if err := o.attempt(t, pipeline.Rollback); err != nil {
		t.Fatal(err)
	}

	o.wantDeployed(t)

	// Rolled back, the operation can be run again from the start.
	o.fleet.broken = ""

	if err := o.attempt(t, pipeline.Run); err != nil {
		t.Fatal(err)
	}

	o.wantDeployed(t, "n1", "n2", "n3")
}

// A crash of the parent at any point, just after the child has finished among
// them, does no host twice, and undoes every one.
func TestChildPlan_SurvivesACrash(t *testing.T) {
	t.Parallel()

	step := func(o operation) pipeline.StepNode {
		return pipeline.Effect("hosts", childPlan{journal: o.child, build: o.fleet.hostPlan})
	}
	opts := []pipelinetest.StepOption{
		pipelinetest.Under("deploy"),
		pipelinetest.Given(hosts.Step, hosts.Key, []string{"n1", "n2", "n3"}),
	}

	t.Run("run", func(t *testing.T) {
		t.Parallel()

		pipelinetest.CheckIdempotent(t, func(t *testing.T) operation {
			t.Helper()

			o := newOperation(t)

			t.Cleanup(func() {
				o.wantDeployed(t, "n1", "n2", "n3")

				for name, times := range o.fleet.deploys {
					if times != 1 {
						t.Errorf("%s was deployed %d times", name, times)
					}
				}
			})

			return o
		}, step, opts...)
	})

	t.Run("undo", func(t *testing.T) {
		t.Parallel()

		pipelinetest.CheckUndoIdempotent(t, func(t *testing.T) operation {
			t.Helper()

			o := newOperation(t)

			t.Cleanup(func() { o.wantDeployed(t) })

			return o
		}, step, opts...)
	})
}
