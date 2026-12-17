//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On a file journal, Approve can release a gate whose approvers have all
// withdrawn, so it goes on waiting.
func TestGate_OnAFileJournalWaitsOnOnceEveryApproverWithdraws(t *testing.T) {
	t.Parallel()

	lr := startRun(t, mustPlan(t,
		pipeline.Gate("go", pipeline.GateOptions{
			Approvers: []pipeline.Approver{withdraws("a"), withdraws("b")},
		}),
		pipeline.Effect("after", ok()),
	), fastControl)

	require.Eventually(t, func() bool {
		return len(kinds(lr.rec.all(), pipeline.EventMessage)) == 2
	}, 10*time.Second, time.Millisecond, "both withdrawals")

	state, err := pipeline.Inspect(lr.path)
	require.NoError(t, err)
	assert.True(t, state.Element("p/go").Waiting, "the gate waits on")

	require.NoError(t, pipeline.Approve(t.Context(), lr.path, "p/go", "alice"))
	require.NoError(t, lr.wait(t).err)

	released := kinds(lr.rec.all(), pipeline.EventGateReleased)
	require.Len(t, released, 1)
	assert.Equal(t, "control", released[0].By)
}
