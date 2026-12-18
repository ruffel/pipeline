package pipeline

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stop11AsWorkEnds returns an option that calls fn once the run's work has
// ended and its watchers have stopped, before the run's last look for
// requests: a request made then is one the watchers did not act on, as when
// a watcher's select picks the end of the work over a request made at the
// same moment.
func stop11AsWorkEnds(fn func()) Option {
	return func(c *config) {
		c.workEnded = fn
	}
}

// stop11Run runs p: a, b, c on a memory journal, and returns the stop the
// journal records and what Run returned.
func stop11Run(t *testing.T, opts ...Option) (*StopRequest, *Result, error) {
	t.Helper()

	plan, err := NewPlan("p",
		Effect("a", StepFunc(func(context.Context, *StepContext) error { return nil })),
		Effect("b", StepFunc(func(context.Context, *StepContext) error { return nil })),
		Effect("c", StepFunc(func(context.Context, *StepContext) error { return nil })),
	)
	require.NoError(t, err)

	j := MemoryJournal()
	res, runErr := Run(t.Context(), plan, j, opts...)
	require.NotNil(t, res)

	state, err := j.State()
	require.NoError(t, err)

	return state.Attempts[len(state.Attempts)-1].Stop, res, runErr
}

// A Stopper's cancel made as the work of a run that stopped after an element
// ends holds nothing back, but it is recorded, so the run is not taken to
// have stopped as asked.
func TestResultStop_ACancelAsTheWorkEndsIsRecorded(t *testing.T) {
	t.Parallel()

	stopper := NewStopper()
	recorded, res, err := stop11Run(t, WithStopper(stopper), WithStopAfter("a"),
		stop11AsWorkEnds(func() { stopper.Cancel("bob") }))

	assert.Equal(t, ErrStopped, err)
	assert.Equal(t, OutcomeStopped, res.Outcome, "the cancel came too late to cut anything")
	assert.Equal(t, &StopRequest{Mode: StopCancel, By: byStopper, Who: "bob"}, res.Stop)
	assert.Equal(t, recorded, res.Stop)
	assert.True(t, StoppedCleanly(res, err))
	assert.False(t, StoppedAfter(res, err), "a cancel outranks the stop after a")
}

// A request made as the work ends is treated the same, stop or cancel: each
// is recorded, and neither changes how the run ended.
func TestResultStop_ARequestAsTheWorkEndsChangesNothingElse(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		ask  func(*Stopper)
		want StopRequest
	}{
		{"stop", func(s *Stopper) { s.Stop("alice") }, StopRequest{Mode: StopGraceful, By: byStopper, Who: "alice"}},
		{"cancel", func(s *Stopper) { s.Cancel("bob") }, StopRequest{Mode: StopCancel, By: byStopper, Who: "bob"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stopper := NewStopper()
			recorded, res, err := stop11Run(t, WithStopper(stopper), stop11AsWorkEnds(func() { tc.ask(stopper) }))

			require.NoError(t, err)
			assert.Equal(t, OutcomePassed, res.Outcome)
			assert.Equal(t, &tc.want, res.Stop)
			assert.Equal(t, recorded, res.Stop)
		})
	}
}
