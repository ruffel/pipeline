package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
)

// newPlan is the runbook: checks, a gate, the failover, more checks, and a
// gate for the paperwork. Each group is a function below.
func newPlan(c *cluster, approvers []pipeline.Approver, fail string) (*pipeline.Plan, error) {
	return pipeline.NewPlan("db-failover",
		preflight(),

		pipeline.Gate("confirm-failover", pipeline.GateOptions{
			Prompt:    "Proceed with failover? Traffic pauses for ~30s",
			Approvers: approvers,
		}).Description("The last safe moment to abort"),

		failover(c, fail),
		verify(),

		// A gate also waits while a person does work the runbook can't.
		pipeline.Gate("incident-doc", pipeline.GateOptions{
			Prompt:    "Update the incident doc with the failover time, then approve",
			Approvers: approvers,
		}).Description("A manual step: the paper trail lives outside this tool"),
	)
}

func preflight() pipeline.GroupNode {
	return pipeline.Group("preflight",
		pipeline.Observe("check-cluster", report("primary db1 and replica db2 reachable", 300*time.Millisecond)).
			Description("Verifies both database nodes are reachable"),
		pipeline.Observe("check-replica-lag", report("replication lag 0.4s, within threshold", 300*time.Millisecond)).
			Description("The replica must be under 5s behind before cutting over"),
	).Description("Read-only checks, safe to run again")
}

// The failover moves the primary from one database node to the other.
const (
	oldPrimary = "db1"
	newPrimary = "db2"
)

// failover changes the cluster. fail names a step whose Run fails.
func failover(c *cluster, fail string) pipeline.GroupNode {
	return pipeline.Group("failover",
		pipeline.Effect("demote-primary", change{
			c: c, fail: fail == "demote-primary",
			done:  func(s *clusterState) bool { return slices.Contains(s.ReadOnly, oldPrimary) },
			apply: func(s *clusterState) { s.ReadOnly = append(s.ReadOnly, oldPrimary) },
			msg:   oldPrimary + " set read-only",
		}).Description("Sets the current primary read-only"),
		pipeline.Effect("promote-replica", change{
			c: c, fail: fail == "promote-replica",
			done:  func(s *clusterState) bool { return s.Primary == newPrimary },
			apply: func(s *clusterState) { s.Primary = newPrimary },
			msg:   newPrimary + " promoted to primary",
		}).Description("Promotes the replica to primary"),
		pipeline.Effect("update-dns", change{
			c: c, fail: fail == "update-dns",
			done:  func(s *clusterState) bool { return s.DNS == newPrimary },
			apply: func(s *clusterState) { s.DNS = newPrimary },
			msg:   "db.internal points at " + newPrimary,
		}).Description("Repoints db.internal at the new primary"),
	).Description("Changes the cluster; each step asks it whether its change is made")
}

func verify() pipeline.GroupNode {
	return pipeline.Group("verify",
		pipeline.Observe("smoke-test", report("round-trip write OK", 500*time.Millisecond)).
			Description("Round-trip write against the new primary"),
		pipeline.Observe("check-metrics", report("error rate 0.02%, nominal", 600*time.Millisecond)).
			Description("Error rate must stay under 0.1%"),
	).Parallel(2).Description("Health checks after the failover")
}

// approvers answers the gates: the operator at the terminal, or, with -yes,
// an approver that approves at once. [pipeline.Approve] can release a gate
// from another terminal too.
func approvers(yes bool) []pipeline.Approver {
	if yes {
		return []pipeline.Approver{autoApprove{}}
	}

	return []pipeline.Approver{cli.StdinApprover()}
}

// autoApprove is an Approver that approves every gate as soon as it waits.
// The journal records it by name as what released the gate.
type autoApprove struct{}

func (autoApprove) Name() string { return "-yes" }

func (autoApprove) Wait(context.Context, pipeline.GateInfo) (string, error) {
	return who(), nil
}

// change is a failover step. Its Check asks the cluster whether the change
// is made, so a resumed run, or one after a crash, doesn't make it twice.
type change struct {
	c     *cluster
	done  func(*clusterState) bool
	apply func(*clusterState)
	msg   string
	fail  bool
}

func (s change) Check(context.Context, *pipeline.StepContext) (bool, error) {
	st, err := s.c.load()
	if err != nil {
		return false, err
	}

	return s.done(&st), nil
}

func (s change) Run(ctx context.Context, sc *pipeline.StepContext) error {
	if err := sleep(ctx, 400*time.Millisecond); err != nil {
		return err
	}

	if s.fail {
		return errors.New("the cluster refused the change (-fail)")
	}

	st, err := s.c.load()
	if err != nil {
		return err
	}

	s.apply(&st)

	if err := s.c.save(st); err != nil {
		return err
	}

	sc.Info(s.msg)

	return nil
}

// report is a read-only step that waits for d and reports msg.
func report(msg string, d time.Duration) pipeline.StepFunc {
	return func(ctx context.Context, sc *pipeline.StepContext) error {
		if err := sleep(ctx, d); err != nil {
			return err
		}

		sc.Info(msg)

		return nil
	}
}

// cluster is the mock cluster, kept in a file so it outlives the process.
type cluster struct{ file string }

type clusterState struct {
	Primary  string   `json:"primary"`
	ReadOnly []string `json:"readOnly,omitempty"`
	DNS      string   `json:"dns"`
}

func (c *cluster) load() (clusterState, error) {
	b, err := os.ReadFile(c.file)
	if errors.Is(err, os.ErrNotExist) {
		return clusterState{Primary: oldPrimary, DNS: oldPrimary}, nil
	}

	if err != nil {
		return clusterState{}, err
	}

	var st clusterState

	return st, json.Unmarshal(b, &st)
}

// save replaces the state file whole: it writes a temporary file beside it,
// syncs it, and renames it over the old one, so a crash leaves the old
// state or the new, never a torn file that Check can't read.
func (c *cluster) save(st clusterState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}

	dir := filepath.Dir(c.file)

	tmp, err := os.CreateTemp(dir, ".cluster-*.json")
	if err != nil {
		return err
	}

	defer func() { _ = os.Remove(tmp.Name()) }()

	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()

		return err
	}

	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()

		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmp.Name(), c.file); err != nil {
		return err
	}

	// Sync the directory too, so the rename survives a power cut.
	d, err := os.Open(dir) //nolint:gosec // The mock cluster's own state directory.
	if err != nil {
		return err
	}

	defer func() { _ = d.Close() }()

	return d.Sync()
}

// sleep waits for d, or until ctx is done: a cancelled run cuts steps short.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
