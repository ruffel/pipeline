//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipelinetest_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/observers/plain"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deployPlan is the plan testdata/deploy.jsonl recorded: a build, two nodes
// in turn, one of which warns, and a migration that fails on the first
// attempt and passes on the second. Each step moves clock on, so the
// durations the journal holds are the same on every run.
func deployPlan(t *testing.T, clock *pipelinetest.FakeClock) *pipeline.Plan {
	t.Helper()

	step := func(name string, d time.Duration, run func(sc *pipeline.StepContext) error) pipeline.StepNode {
		return pipeline.Effect(name, pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
			clock.Advance(d)

			return run(sc)
		}))
	}

	plan, err := pipeline.NewPlan("deploy",
		step("build", 3*time.Second, func(sc *pipeline.StepContext) error {
			sc.Info("built v2.3.0")

			return nil
		}),
		pipeline.Group("nodes",
			step("node1", 2*time.Second, func(*pipeline.StepContext) error { return nil }),
			step("node2", 2*time.Second, func(sc *pipeline.StepContext) error {
				return sc.RecordWarning("disk 91% full")
			}),
		),
		step("migrate", time.Second, func(sc *pipeline.StepContext) error {
			_, _ = fmt.Fprintln(sc.Stdout(), "applying 0042_add_index")

			if sc.Attempt() == 1 {
				return errors.New("lock timeout")
			}

			return nil
		}),
	)
	require.NoError(t, err)

	return plan
}

// A run recorded to a file journal replays to what its observer printed
// live, and to the goldens the checked-in recording of the same plan gives:
// what testdata/deploy.jsonl holds is what this plan records.
func TestGolden_ARecordedRunReplaysAsItRan(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "deploy.jsonl")
	clock := pipelinetest.NewFakeClock(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	plan := deployPlan(t, clock)

	var live bytes.Buffer

	for range 2 {
		j, err := pipeline.OpenJournal(path)
		require.NoError(t, err)

		_, _ = pipeline.Run(t.Context(), plan, j, pipeline.WithClock(clock),
			pipeline.WithObservers(plain.New(&live)))
		require.NoError(t, j.Close())
	}

	events := pipelinetest.ReadJournal(t, path)

	var replayed bytes.Buffer

	for _, attempt := range pipeline.SplitAttempts(events) {
		pipelinetest.Play(t, attempt, plain.New(&replayed))
	}

	assert.Equal(t, live.String(), replayed.String())
	pipelinetest.Golden(t, "deploy-plain", replayed.Bytes())

	st, err := pipeline.Replay(events)
	require.NoError(t, err)
	pipelinetest.Golden(t, "deploy-state", []byte(cli.DescribeState(st)))
}
