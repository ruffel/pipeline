// Package upgrade is the README's "Bigger plans": a plan for upgrading a
// cluster, built from a function for each group, and its gate with a timeout.
// The cluster and most steps are stubs; the code the README shows is real.
package upgrade

import (
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
)

// Plan is the plan the README describes, for a cluster of three nodes.
func Plan() (*pipeline.Plan, error) {
	return newPlan(&cluster{
		nodes:   []string{"node1", "node2", "node3"},
		backups: "/var/backups",
	})
}

func newPlan(c *cluster) (*pipeline.Plan, error) {
	return pipeline.NewPlan("upgrade",
		prechecks(c),
		pipeline.Effect("backup", backup{c}),
		nodes("canary", c, c.nodes[:1]),
		pipeline.Gate("continue", pipeline.GateOptions{
			Prompt:    "The canary is upgraded. Upgrade the rest?",
			Approvers: []pipeline.Approver{cli.StdinApprover()},
		}),
		nodes("rest", c, c.nodes[1:]),
		pipeline.Observe("verify", verify{c}),
	)
}

// prechecks only read the cluster, so a resumed run makes them again.
func prechecks(c *cluster) pipeline.GroupNode {
	return pipeline.Group("prechecks",
		pipeline.Observe("disk-space", diskSpace{c}),
		pipeline.Observe("ring-healthy", ringHealthy{c}),
	).Parallel(2)
}

// nodes upgrades a batch of nodes, two at a time.
func nodes(name string, c *cluster, batch []string) pipeline.GroupNode {
	groups := make([]pipeline.Element, 0, len(batch))

	for _, n := range batch {
		groups = append(groups, node(c, n))
	}

	return pipeline.Group(name, groups...).Parallel(2)
}

// node upgrades one node. If that fails, its logs are collected, and a later
// attempt carries on from the step that failed.
func node(c *cluster, name string) pipeline.GroupNode {
	return pipeline.Group(name,
		pipeline.Effect("drain", drain{c, name}),
		pipeline.Effect("packages", packages{c, name}).Tries(3, 10*time.Second),
		pipeline.Effect("restart", restart{c, name}).Timeout(2*time.Minute),
	).
		OnFailure(pipeline.Effect("collect-logs", collectLogs{c, name})).
		Labels(pipeline.Labels{"node": name})
}

// Continue is the gate from "Gates", which gives up waiting after a while.
func Continue() pipeline.GateNode {
	return pipeline.Gate("continue", pipeline.GateOptions{
		Prompt:    "The canary is upgraded. Upgrade the rest?",
		Approvers: []pipeline.Approver{cli.StdinApprover()},
		Timeout:   30 * time.Minute,
		OnTimeout: pipeline.TimeoutStop,
	})
}
