package pipeline_test

import (
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seq11Paths lists the path of n and of everything beneath it, failure
// handlers included.
func seq11Paths(n pipeline.NodeSpec) []string {
	paths := []string{n.Path}

	for _, c := range n.Children {
		paths = append(paths, seq11Paths(c)...)
	}

	if n.OnFailure != nil {
		paths = append(paths, seq11Paths(*n.OnFailure)...)
	}

	return paths
}

// Plan.Element finds an element by path, as the plan's spec does, without
// describing the whole plan: every element of the plan, the root and failure
// handlers among them, comes back as p.Spec().Element would return it.
func TestPlan_ElementIsTheSpecsElement(t *testing.T) {
	t.Parallel()

	plan, err := pipeline.NewPlanFromGroup(pipeline.Group("p",
		pipeline.Group("checks",
			pipeline.Observe("ring", noop()),
		).Parallel(4).ContinueOnError().Labels(pipeline.Labels{"team": "db"}).Description("Read-only checks"),
		pipeline.Group("deploy",
			pipeline.Effect("backup", reversible{}).Tries(3, time.Second).Timeout(time.Minute),
			pipeline.Group("nodes",
				pipeline.Effect("n1", ok()),
				pipeline.Effect("n2", ok()),
			).Parallel(0).CancelOnError(),
		).RecoverOnFailure(pipeline.Effect("restore", ok()).Timeout(time.Minute)),
		pipeline.Gate("approve", pipeline.GateOptions{Approvers: []pipeline.Approver{approves("ok", "alice")}}),
		pipeline.Effect("switch", ok()).Irreversible(),
	).OnFailure(pipeline.Effect("tidy", ok())))
	require.NoError(t, err)

	paths := seq11Paths(plan.Spec())
	require.Contains(t, paths, "p/deploy/restore")
	require.Contains(t, paths, "p/tidy")

	for _, path := range paths {
		want, ok := plan.Spec().Element(path)
		require.True(t, ok, path)

		got, ok := plan.Element(path)
		require.True(t, ok, path)
		assert.Equal(t, want, got, path)
	}

	_, ok := plan.Element("p/missing")
	assert.False(t, ok)

	_, ok = plan.Element("")
	assert.False(t, ok)

	// What it returns is a copy: changing it changes nothing in the plan.
	got, _ := plan.Element("p/checks")
	got.Labels["team"] = "web"
	got.Children[0].Name = "changed"

	again, _ := plan.Element("p/checks")
	assert.Equal(t, "db", again.Labels["team"])
	assert.Equal(t, "ring", again.Children[0].Name)
}
