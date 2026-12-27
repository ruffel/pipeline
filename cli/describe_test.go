package cli_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDescribe(t *testing.T) {
	t.Parallel()

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Group("prechecks",
			pipeline.Observe("ring", ok()),
			pipeline.Observe("disk", ok()),
		).Parallel(8).ContinueOnError(),
		pipeline.Effect("backup", reversible{}).Description("Snapshot the data directory"),
		pipeline.Group("node1",
			pipeline.Ensure("maintenance", checked{}),
			pipeline.Effect("packages", ok()).Tries(3, time.Second),
		).Parallel(0).CancelOnError(),
	)
	require.NoError(t, err)

	assert.Equal(t, `upgrade
├── prechecks (parallel, limit 8, continue on error)
│   ├── ring (observe)
│   └── disk (observe)
├── backup (effect, check, undo) — Snapshot the data directory
└── node1 (parallel, cancel on error)
    ├── maintenance (ensure, check, until node1 passes)
    └── packages (effect, 3 tries, 1s apart)
`, cli.Describe(plan.Spec()))
}

// Describe shows a step's timeout, and the wait between its tries when there
// is one.
func TestDescribe_TimeoutAndBackoff(t *testing.T) {
	t.Parallel()

	plan, err := pipeline.NewPlan("p",
		pipeline.Effect("restart", ok()).Timeout(2*time.Minute),
		pipeline.Effect("packages", ok()).Tries(3, 0),
		pipeline.Effect("fetch", ok()).Tries(5, 1500*time.Millisecond).Timeout(30*time.Second),
		pipeline.Effect("once", ok()).Tries(1, time.Second),
	)
	require.NoError(t, err)

	assert.Equal(t, `p
├── restart (effect, timeout 2m0s)
├── packages (effect, 3 tries)
├── fetch (effect, 5 tries, 1.5s apart, timeout 30s)
└── once (effect)
`, cli.Describe(plan.Spec()))
}

// A plan that is not one, and so has no spec, is described as nothing.
func TestDescribe_NoPlanIsEmpty(t *testing.T) {
	t.Parallel()

	assert.Empty(t, cli.Describe((*pipeline.Plan)(nil).Spec()))
	assert.Empty(t, cli.Describe(new(pipeline.Plan).Spec()))
	assert.Empty(t, cli.Describe(pipeline.NodeSpec{}))
}

// Describe prints a plan before anything runs: its groups, each step's kind,
// and what each step can check and undo.
func ExampleDescribe() {
	node := func(name string) pipeline.GroupNode {
		return pipeline.Group(name,
			pipeline.Effect("drain", pipeline.StepFunc(nothing)),
			pipeline.Effect("packages", pipeline.StepFunc(nothing)).Tries(3, 10*time.Second),
		).OnFailure(pipeline.Effect("collect-logs", pipeline.StepFunc(nothing)))
	}

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Group("prechecks",
			pipeline.Observe("disk-space", pipeline.StepFunc(nothing)),
			pipeline.Observe("ring-healthy", pipeline.StepFunc(nothing)),
		).Parallel(2),
		pipeline.Effect("backup", reversible{}),
		node("node1"),
		pipeline.Gate("continue", pipeline.GateOptions{Prompt: "Upgrade the rest?"}),
		pipeline.Group("rest", node("node2"), node("node3")).Parallel(2),
	)
	if err != nil {
		fmt.Println(err)

		return
	}

	fmt.Print(cli.Describe(plan.Spec()))

	// Output:
	// upgrade
	// ├── prechecks (parallel, limit 2)
	// │   ├── disk-space (observe)
	// │   └── ring-healthy (observe)
	// ├── backup (effect, check, undo)
	// ├── node1
	// │   ├── drain (effect)
	// │   ├── packages (effect, 3 tries, 10s apart)
	// │   └── collect-logs (effect, cleans up on failure)
	// ├── continue (gate)
	// └── rest (parallel, limit 2)
	//     ├── node2
	//     │   ├── drain (effect)
	//     │   ├── packages (effect, 3 tries, 10s apart)
	//     │   └── collect-logs (effect, cleans up on failure)
	//     └── node3
	//         ├── drain (effect)
	//         ├── packages (effect, 3 tries, 10s apart)
	//         └── collect-logs (effect, cleans up on failure)
}
