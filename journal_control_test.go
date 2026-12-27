//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// eachJournal returns an empty journal of each kind, closed when the test
// ends: the methods that work on a run through its journal treat them alike.
func eachJournal(t *testing.T) map[string]*pipeline.Journal {
	t.Helper()

	file, err := pipeline.OpenJournal(journalPath(t))
	require.NoError(t, err)

	t.Cleanup(func() { _ = file.Close() })

	return map[string]*pipeline.Journal{"memory": pipeline.MemoryJournal(), "file": file}
}

// startOn starts plan on j, which the test keeps open. The run reads its
// control directory once an hour, so nothing answers a request but the
// journal it is made through.
func startOn(t *testing.T, j *pipeline.Journal, plan *pipeline.Plan, opts ...pipeline.Option) *liveRun {
	t.Helper()

	lr := &liveRun{j: j, rec: &recorder{}, done: make(chan liveResult, 1)}
	opts = append([]pipeline.Option{pipeline.WithObservers(lr.rec), pipeline.WithControlPoll(time.Hour)}, opts...)

	go func() {
		res, err := pipeline.Run(context.WithoutCancel(t.Context()), plan, j, opts...)
		lr.done <- liveResult{res: res, err: err}
	}()

	return lr
}

func TestJournalApprove_ReleasesAGateNothingElseCould(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			lr := startOn(t, j, mustPlan(t,
				pipeline.Gate("go", pipeline.GateOptions{Prompt: "Go on?"}),
				pipeline.Effect("after", ok()),
			))
			waitFor(t, lr.rec, pipeline.EventGateWaiting)

			st, err := j.State()
			require.NoError(t, err)
			assert.True(t, st.Live, "an attempt is in progress")
			assert.Equal(t, pipeline.SituationWaiting, st.Next().Situation)

			require.NoError(t, j.Approve(t.Context(), "p/go", "alice"))

			// Once it returns, the journal has the approval.
			st, err = j.State()
			require.NoError(t, err)
			assert.False(t, st.Element("p/go").Waiting)

			require.NoError(t, lr.wait(t).err)

			released := kinds(lr.rec.all(), pipeline.EventGateReleased)
			require.Len(t, released, 1)
			assert.Equal(t, "control", released[0].By)
			assert.Equal(t, "alice", released[0].Who)
			assert.Nil(t, released[0].UID, "no file was written, so no user owned one")
		})
	}
}

func TestJournalApprove_OneOfTwoGatesWaiting(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			lr := startOn(t, j, mustPlan(t, pipeline.Group("both",
				pipeline.Gate("a", pipeline.GateOptions{}),
				pipeline.Gate("b", pipeline.GateOptions{}),
			).Parallel(0)))
			require.Eventually(t, func() bool {
				return len(kinds(lr.rec.all(), pipeline.EventGateWaiting)) == 2
			}, 10*time.Second, time.Millisecond)

			require.NoError(t, j.Approve(t.Context(), "p/both/b", "alice"))

			st, err := j.State()
			require.NoError(t, err)
			assert.True(t, st.Element("p/both/a").Waiting)
			assert.False(t, st.Element("p/both/b").Waiting)

			require.NoError(t, j.Approve(t.Context(), "p/both/a", "bob"))
			require.NoError(t, lr.wait(t).err)
		})
	}
}

func TestJournalApprove_ErrGateNotWaiting(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			running, release := make(chan struct{}), make(chan struct{})
			lr := startOn(t, j, mustPlan(t,
				pipeline.Effect("before", blocking(running, release)),
				pipeline.Gate("go", pipeline.GateOptions{Approvers: []pipeline.Approver{approves("test", "bob")}}),
			))

			<-running

			for _, gate := range []string{"p/go", "p/before", "p/nothing"} {
				require.ErrorIs(t, j.Approve(t.Context(), gate, "alice"), pipeline.ErrGateNotWaiting, gate)
			}

			close(release)
			require.NoError(t, lr.wait(t).err)
		})
	}
}

// A stop ends a gate's wait without releasing it. An approval that arrives
// while the gate's own approver is still finishing is too late.
func TestJournalApprove_AGateAStopInterrupted(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			told, finish := make(chan struct{}), make(chan struct{})
			slow := approver{name: "slow", wait: func(ctx context.Context, _ pipeline.GateInfo) (string, error) {
				<-ctx.Done()
				close(told)
				<-finish

				return "", ctx.Err()
			}}
			lr := startOn(t, j, mustPlan(t, pipeline.Gate("go", pipeline.GateOptions{Approvers: []pipeline.Approver{slow}})))
			waitFor(t, lr.rec, pipeline.EventGateWaiting)

			require.NoError(t, j.RequestStop(t.Context(), pipeline.StopGraceful, "bob"))
			<-told

			approved := make(chan error, 1)

			go func() { approved <- j.Approve(t.Context(), "p/go", "alice") }()

			time.AfterFunc(20*time.Millisecond, func() { close(finish) })

			// Not running, if the approver was through before Approve began.
			err := <-approved
			assert.True(t, errors.Is(err, pipeline.ErrGateNotWaiting) || errors.Is(err, pipeline.ErrNotRunning), "%v", err)

			assert.Equal(t, pipeline.ErrStopped, lr.wait(t).err)
			assert.Empty(t, kinds(lr.rec.all(), pipeline.EventGateReleased))
		})
	}
}

// An approval and a timeout that come together: one of them releases the
// gate, and Approve says whether it was the approval.
func TestJournalApprove_RacingTheTimeout(t *testing.T) {
	t.Parallel()

	for range 50 {
		clock := signalClock{fire: make(chan time.Time)}
		j := pipeline.MemoryJournal()
		lr := startOn(t, j, mustPlan(t, pipeline.Gate("go", pipeline.GateOptions{
			Timeout: time.Hour, OnTimeout: pipeline.TimeoutContinue,
		})), pipeline.WithClock(clock))
		waitFor(t, lr.rec, pipeline.EventGateWaiting)

		go close(clock.fire)

		err := j.Approve(t.Context(), "p/go", "alice")

		require.NoError(t, lr.wait(t).err)

		released := kinds(lr.rec.all(), pipeline.EventGateReleased)
		require.Len(t, released, 1)

		if err == nil {
			require.Equal(t, "control", released[0].By)
		} else {
			require.True(t, errors.Is(err, pipeline.ErrGateNotWaiting) || errors.Is(err, pipeline.ErrNotRunning), "%v", err)
			require.Equal(t, "timeout", released[0].By)
		}
	}
}

func TestJournalRequestStop_StopsGracefully(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			running, release := make(chan struct{}), make(chan struct{})
			lr := startOn(t, j, mustPlan(t,
				pipeline.Effect("a", blocking(running, release)),
				pipeline.Effect("b", ok()),
			))

			<-running
			require.NoError(t, j.RequestStop(t.Context(), pipeline.StopGraceful, "alice"))
			require.NoError(t, j.RequestStop(t.Context(), pipeline.StopGraceful, "bob"), "already asked the same way")

			requests := kinds(lr.rec.all(), pipeline.EventStopRequested)
			require.Len(t, requests, 1, "it is recorded while the step still runs")

			close(release)

			out := lr.wait(t)
			assert.Equal(t, pipeline.ErrStopped, out.err)
			assert.Equal(t, pipeline.OutcomeStopped, out.res.Outcome)
			assert.Equal(t, &pipeline.StopRequest{Mode: pipeline.StopGraceful, By: "control", Who: "alice"}, out.res.Stop)
		})
	}
}

func TestJournalRequestStop_ACancelAfterAGracefulStop(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			lr := startOn(t, j, mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(
				func(ctx context.Context, _ *pipeline.StepContext) error {
					<-ctx.Done()

					return context.Cause(ctx)
				}))))
			waitFor(t, lr.rec, pipeline.EventStepRunning)

			require.NoError(t, j.RequestStop(t.Context(), pipeline.StopGraceful, "alice"))
			require.NoError(t, j.RequestStop(t.Context(), pipeline.StopCancel, "bob"))

			out := lr.wait(t)
			require.ErrorIs(t, out.err, context.Canceled)
			require.ErrorContains(t, out.err, "cancel requested by bob")
			assert.Equal(t, pipeline.OutcomeCancelled, out.res.Outcome)
			assert.Equal(t, &pipeline.StopRequest{Mode: pipeline.StopCancel, By: "control", Who: "bob"}, out.res.Stop)
		})
	}
}

// A cancel answers a graceful stop asked for after it.
func TestJournalRequestStop_AGracefulStopAfterACancel(t *testing.T) {
	t.Parallel()

	running, release := make(chan struct{}), make(chan struct{})
	j := pipeline.MemoryJournal()
	lr := startOn(t, j, mustPlan(t, pipeline.Effect("a", blocking(running, release))))

	<-running
	require.NoError(t, j.RequestStop(t.Context(), pipeline.StopCancel, "alice"))
	require.NoError(t, j.RequestStop(t.Context(), pipeline.StopGraceful, "bob"))

	close(release)
	require.Error(t, lr.wait(t).err)
}

func TestJournalControl_WithNoAttemptInProgress(t *testing.T) {
	t.Parallel()

	notRunning := func(t *testing.T, j *pipeline.Journal, when string) {
		t.Helper()

		assert.Equal(t, pipeline.ErrNotRunning, j.Approve(t.Context(), "p/go", "alice"), when)
		assert.Equal(t, pipeline.ErrNotRunning, j.RequestStop(t.Context(), pipeline.StopGraceful, "alice"), when)
		assert.Equal(t, pipeline.ErrNotRunning, j.RequestStop(t.Context(), pipeline.StopCancel, "alice"), when)
	}

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			notRunning(t, j, "nothing has run")

			_, err := pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok())), j)
			require.NoError(t, err)
			notRunning(t, j, "the run has finished")

			_, err = pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", ok())), j,
				pipeline.Force(), pipeline.WithRunData(func() {}))
			require.Error(t, err)
			notRunning(t, j, "the run was refused")

			require.NoError(t, j.Close())
			notRunning(t, j, "the journal is closed")
		})
	}
}

func TestJournalControl_Refusals(t *testing.T) {
	t.Parallel()

	for name, j := range map[string]*pipeline.Journal{"nil": nil, "zero": {}} {
		err := j.Approve(t.Context(), "p/go", "alice")
		require.Error(t, err, name)
		require.NotErrorIs(t, err, pipeline.ErrNotRunning, name)

		err = j.RequestStop(t.Context(), pipeline.StopGraceful, "alice")
		require.Error(t, err, name)
		require.NotErrorIs(t, err, pipeline.ErrNotRunning, name)
	}

	j := pipeline.MemoryJournal()
	lr := startOn(t, j, mustPlan(t, pipeline.Gate("go", pipeline.GateOptions{})))
	waitFor(t, lr.rec, pipeline.EventGateWaiting)

	require.ErrorContains(t, j.RequestStop(t.Context(), "abruptly", "alice"), `unknown stop mode "abruptly"`)

	long := strings.Repeat("a", 5000)
	require.ErrorContains(t, j.RequestStop(t.Context(), pipeline.StopCancel, long), "who is too long")
	require.ErrorContains(t, j.Approve(t.Context(), "p/go", long), "who is too long")

	done, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, j.RequestStop(done, pipeline.StopCancel, "alice"), context.Canceled)
	require.ErrorIs(t, j.Approve(done, "p/go", "alice"), context.Canceled)

	assert.Len(t, lr.rec.all(), 3, "a refused request asks nothing of the run")
	require.NoError(t, j.Approve(t.Context(), "p/go", "alice"))
	require.NoError(t, lr.wait(t).err)
}

// The run waits for its own observer, so a request made from one can't be
// answered: it ends with its context, and is acted on after.
func TestJournalControl_FromTheRunsOwnObserverEndsWithItsContext(t *testing.T) {
	t.Parallel()

	j := pipeline.MemoryJournal()

	var asked []error

	self := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind != pipeline.EventGateWaiting {
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		//nolint:contextcheck // The observer's own context has no end.
		asked = append(asked, j.Approve(ctx, e.Path, "alice"))
	})

	lr := startOn(t, j, mustPlan(t, pipeline.Gate("go", pipeline.GateOptions{})), pipeline.WithObservers(self))
	require.NoError(t, lr.wait(t).err)
	require.Len(t, asked, 1)
	require.ErrorIs(t, asked[0], context.DeadlineExceeded)
}

// Requests that race the end of the run are each answered, truthfully, and
// nothing is written after the attempt has finished.
func TestJournalRequestStop_RacingTheEndOfTheRun(t *testing.T) {
	t.Parallel()

	for i := range 200 {
		j := pipeline.MemoryJournal()
		running, release := make(chan struct{}), make(chan struct{})
		lr := startOn(t, j, mustPlan(t, pipeline.Effect("a", blocking(running, release))))

		<-running

		answers := make([]error, 4)

		var asking sync.WaitGroup

		for n := range answers {
			mode := pipeline.StopGraceful
			if i%2 == 1 {
				mode = pipeline.StopCancel
			}

			asking.Go(func() { answers[n] = j.RequestStop(t.Context(), mode, "alice") })
		}

		close(release)
		asking.Wait()
		lr.wait(t)

		events := lr.rec.all()
		require.Equal(t, pipeline.EventRunFinished, events[len(events)-1].Kind)

		recorded := len(kinds(events, pipeline.EventStopRequested))
		require.LessOrEqual(t, recorded, 1)

		for _, err := range answers {
			if err != nil {
				require.Equal(t, pipeline.ErrNotRunning, err)
			} else {
				require.Equal(t, 1, recorded, "an answered request is in the journal")
			}
		}
	}
}
