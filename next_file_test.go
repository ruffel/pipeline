//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"context"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// next10Run is an attempt running in the background on a file journal.
type next10Run struct {
	path string
	done chan error
}

// next10Start opens a file journal at path and makes an attempt on it in the
// background, a rollback if back, holding the journal until it ends.
func next10Start(t *testing.T, path string, plan *pipeline.Plan, back bool, opts ...pipeline.Option) next10Run {
	t.Helper()

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	r := next10Run{path: path, done: make(chan error, 1)}

	go func() {
		var err error

		if back {
			_, err = pipeline.Rollback(context.Background(), plan, j, opts...)
		} else {
			_, err = pipeline.Run(context.Background(), plan, j, opts...)
		}

		_ = j.Close()

		r.done <- err
	}()

	return r
}

// wait waits for the attempt to end, and returns its error.
func (r next10Run) wait(t *testing.T) error {
	t.Helper()

	select {
	case err := <-r.done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the attempt did not end")

		return nil
	}
}

// next10Until inspects the journal at path until Next says situation, and
// returns that state.
func next10Until(t *testing.T, path string, situation pipeline.Situation) *pipeline.State {
	t.Helper()

	var st *pipeline.State

	require.Eventually(t, func() bool {
		var err error

		st, err = pipeline.Inspect(path)

		return err == nil && st.Next().Situation == situation
	}, 30*time.Second, 5*time.Millisecond, "never %s", situation)

	return st
}

// next10Gated blocks until release is closed, after closing running.
func next10Gated(running chan<- struct{}, release <-chan struct{}) pipeline.Step {
	return shownGated{running: running, release: release}
}

// shownGated is a blocking step with an Undo, so what it did can be rolled
// back.
type shownGated struct {
	running chan<- struct{}
	release <-chan struct{}
}

func (s shownGated) Run(context.Context, *pipeline.StepContext) error {
	close(s.running)
	<-s.release

	return nil
}

func (shownGated) Undo(context.Context, *pipeline.StepContext) error { return nil }

func TestNext_Running(t *testing.T) {
	t.Parallel()

	running, release := make(chan struct{}), make(chan struct{})
	plan := mustPlan(t,
		pipeline.Effect("a", next10Undoable(nil)),
		pipeline.Effect("b", next10Gated(running, release)),
	)
	r := next10Start(t, journalPath(t), plan, false)

	<-running

	st := next10Until(t, r.path, pipeline.SituationRunning)
	next10Check(t, st, pipeline.Next{Situation: pipeline.SituationRunning, Rollback: pipeline.RollbackBusy},
		"next: wait, it is running now")

	_, err := pipeline.OpenJournal(r.path)
	require.ErrorIs(t, err, pipeline.ErrJournalBusy, "a rollback can't start")

	close(release)
	require.NoError(t, r.wait(t))

	st, err = pipeline.Inspect(r.path)
	require.NoError(t, err)
	next10Check(t, st, pipeline.Next{Situation: pipeline.SituationFinished, Rollback: pipeline.RollbackUndoes},
		"next: nothing to do; rollback undoes it")
}

func TestNext_WaitingAtAGate(t *testing.T) {
	t.Parallel()

	approve := make(chan struct{})
	gate := pipeline.Gate("go", pipeline.GateOptions{Prompt: "Go?", Approvers: []pipeline.Approver{
		approver{name: "ops", wait: func(ctx context.Context, _ pipeline.GateInfo) (string, error) {
			select {
			case <-approve:
				return "alice", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}},
	}})
	plan := mustPlan(t, pipeline.Effect("a", next10Undoable(nil)), gate)
	r := next10Start(t, journalPath(t), plan, false)

	spec, found := plan.Spec().Element("p/go")
	require.True(t, found)

	st := next10Until(t, r.path, pipeline.SituationWaiting)
	next10Check(t, st, pipeline.Next{
		Situation: pipeline.SituationWaiting,
		Rollback:  pipeline.RollbackBusy,
		Gates:     []pipeline.NodeSpec{spec},
	}, "next: wait, it is running now")

	close(approve)
	require.NoError(t, r.wait(t))
}

// A graceful stop asked for while a DrainOnStop group runs waits for the
// group, and Next names it; once the group ends, the run has stopped.
func TestNext_DrainingUnderAStop(t *testing.T) {
	t.Parallel()

	stopper := pipeline.NewStopper()
	running, release := make(chan struct{}), make(chan struct{})
	plan := mustPlan(t,
		pipeline.Group("node1",
			pipeline.Effect("drain", next10Undoable(nil)).Timeout(time.Minute),
			pipeline.Effect("upgrade", next10Gated(running, release)).Timeout(time.Minute),
			pipeline.Effect("restore", next10Undoable(nil)).Timeout(time.Minute),
		).DrainOnStop(),
		pipeline.Effect("after", next10Undoable(nil)),
	)
	r := next10Start(t, journalPath(t), plan, false, pipeline.WithStopper(stopper))

	<-running
	stopper.Stop("alice")

	st := next10Until(t, r.path, pipeline.SituationDraining)
	next10Check(t, st, pipeline.Next{
		Situation: pipeline.SituationDraining,
		Rollback:  pipeline.RollbackBusy,
		Draining:  []string{"p/node1"},
	}, "next: wait, it is stopping")

	close(release)
	require.ErrorIs(t, r.wait(t), pipeline.ErrStopped)

	st, err := pipeline.Inspect(r.path)
	require.NoError(t, err)
	assert.Equal(t, pipeline.StatusPassed, st.Element("p/node1").Status, "the group finished")
	next10Check(t, st, pipeline.Next{Situation: pipeline.SituationResume, Rollback: pipeline.RollbackUndoes},
		"next: run resumes it, or rollback undoes it")
}

// A stop or a cancel that waits only for what is running is stopping, in a
// run or a rollback.
func TestNext_Stopping(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		back   bool
		cancel bool
	}{
		{"a run asked to stop", false, false},
		{"a run asked to cancel", false, true},
		{"a rollback asked to stop", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stopper := pipeline.NewStopper()
			running, release := make(chan struct{}), make(chan struct{})
			path := journalPath(t)

			// The step blocks until released, even once cancelled, so
			// the test can look while the attempt is stopping.
			blocked := shownGated{running: running, release: release}

			var plan *pipeline.Plan

			if tc.back {
				plan = mustPlan(t, pipeline.Effect("a", next10Undoable(nil)), pipeline.Effect("b", next10Undo{blocked}))
				require.NoError(t, next10Start(t, path, plan, false).wait(t))
			} else {
				plan = mustPlan(t, pipeline.Effect("a", blocked), pipeline.Effect("b", next10Undoable(nil)))
			}

			r := next10Start(t, path, plan, tc.back, pipeline.WithStopper(stopper))

			<-running

			if tc.cancel {
				stopper.Cancel("alice")
			} else {
				stopper.Stop("alice")
			}

			st := next10Until(t, path, pipeline.SituationStopping)
			next10Check(t, st, pipeline.Next{Situation: pipeline.SituationStopping, Rollback: pipeline.RollbackBusy},
				"next: wait, it is stopping")

			close(release)
			require.ErrorIs(t, r.wait(t), pipeline.ErrStopped)
		})
	}
}

// next10Undo is a step whose Undo blocks as its step does, and whose Run
// passes.
type next10Undo struct{ blocked shownGated }

func (next10Undo) Run(context.Context, *pipeline.StepContext) error { return nil }

func (u next10Undo) Undo(ctx context.Context, sc *pipeline.StepContext) error {
	return u.blocked.Run(ctx, sc)
}

func TestNext_RollingBack(t *testing.T) {
	t.Parallel()

	running, release := make(chan struct{}), make(chan struct{})
	path := journalPath(t)
	plan := mustPlan(t,
		pipeline.Effect("a", next10Undoable(nil)),
		pipeline.Effect("b", next10Undo{shownGated{running: running, release: release}}),
	)

	require.NoError(t, next10Start(t, path, plan, false).wait(t))

	r := next10Start(t, path, plan, true)

	<-running

	st := next10Until(t, path, pipeline.SituationRollingBack)
	next10Check(t, st, pipeline.Next{Situation: pipeline.SituationRollingBack, Rollback: pipeline.RollbackBusy},
		"next: wait, it is running now")

	close(release)
	require.NoError(t, r.wait(t))

	st, err := pipeline.Inspect(path)
	require.NoError(t, err)
	next10Check(t, st, pipeline.Next{Situation: pipeline.SituationRolledBack, Rollback: pipeline.RollbackNothingToUndo},
		"next: run does again what the rollback undid")
}
