// Package deploy is the guide's "Bigger plans": a plan for deploying to a
// fleet of hosts, built from a function for each group, and its gate with a timeout.
// The fleet and most steps are stubs; the code the guide shows is real.
package deploy

import (
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
)

// Plan is the plan the guide describes, for a fleet of three hosts.
func Plan() (*pipeline.Plan, error) {
	return newPlan(&fleet{
		hosts:   []string{"web1", "web2", "web3"},
		backups: "/var/backups",
	})
}

func newPlan(f *fleet) (*pipeline.Plan, error) {
	return pipeline.NewPlan("deploy",
		prechecks(f),
		pipeline.Effect("backup", backup{f}),
		hosts("canary", f, f.hosts[:1]),
		pipeline.Gate("continue", pipeline.GateOptions{
			Prompt:    "The canary is healthy. Deploy to the rest?",
			Approvers: []pipeline.Approver{cli.StdinApprover()},
		}),
		hosts("rest", f, f.hosts[1:]),
		pipeline.Observe("verify", verify{f}),
	)
}

// prechecks only read the fleet, so a resumed run makes them again.
func prechecks(f *fleet) pipeline.GroupNode {
	return pipeline.Group("prechecks",
		pipeline.Observe("disk-space", diskSpace{f}),
		pipeline.Observe("healthy", healthy{f}),
	).Parallel(2)
}

// hosts deploys to a batch of hosts, two at a time.
func hosts(name string, f *fleet, batch []string) pipeline.GroupNode {
	groups := make([]pipeline.Element, 0, len(batch))

	for _, n := range batch {
		groups = append(groups, host(f, n))
	}

	return pipeline.Group(name, groups...).Parallel(2)
}

// host deploys to one host. If that fails, its logs are collected, and a later
// attempt carries on from the step that failed.
func host(f *fleet, name string) pipeline.GroupNode {
	return pipeline.Group(name,
		pipeline.Effect("drain", drain{f, name}),
		pipeline.Effect("packages", packages{f, name}).Tries(3, 10*time.Second),
		pipeline.Effect("restart", restart{f, name}).Timeout(2*time.Minute),
	).
		OnFailure(pipeline.Effect("collect-logs", collectLogs{f, name})).
		Labels(pipeline.Labels{"host": name})
}

// Continue is the gate from "Gates", which gives up waiting after a while.
func Continue() pipeline.GateNode {
	return pipeline.Gate("continue", pipeline.GateOptions{
		Prompt:    "The canary is healthy. Deploy to the rest?",
		Approvers: []pipeline.Approver{cli.StdinApprover()},
		Timeout:   30 * time.Minute,
		OnTimeout: pipeline.TimeoutStop,
	})
}
