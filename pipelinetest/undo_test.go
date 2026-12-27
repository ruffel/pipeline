package pipelinetest_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// box is a fake host with files on it.
type box struct{ files map[string]bool }

func newBox(*testing.T) *box { return &box{files: map[string]bool{}} }

// deploy writes a file, and records which. Its Undo removes the file it
// recorded, if it is there, so it can be called again.
type deploy struct{ b *box }

func (d deploy) Check(context.Context, *pipeline.StepContext) (bool, error) {
	return d.b.files["app"], nil
}

func (d deploy) Run(_ context.Context, sc *pipeline.StepContext) error {
	if err := putValue(sc, "file", "app"); err != nil {
		return err
	}

	d.b.files["app"] = true

	return nil
}

func (d deploy) Undo(_ context.Context, sc *pipeline.StepContext) error {
	var file string

	found, err := getValue(sc, sc.Path(), "file", &file)
	if err != nil || !found {
		// The Run was cut off before it wrote anything.
		return err
	}

	sc.Info("removing " + file)
	delete(d.b.files, file)

	return nil
}

// strictDeploy's Undo fails if the file is not there to remove: it cannot
// be called twice, nor after a Run that never wrote the file.
type strictDeploy struct{ deploy }

func (d strictDeploy) Undo(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("removing app")

	if !d.b.files["app"] {
		return errors.New("rm: app: no such file")
	}

	delete(d.b.files, "app")

	return nil
}

func TestRunUndo_ReturnsWhatTheUndoDid(t *testing.T) {
	t.Parallel()

	b := newBox(t)

	r := pipelinetest.RunUndo(t, pipeline.Effect("deploy", deploy{b}), pipelinetest.Under("upgrade/node1"))

	require.NoError(t, r.Err)
	assert.Equal(t, "upgrade/node1/deploy", r.Path)
	assert.Equal(t, []string{"removing app"}, r.Messages())
	assert.Equal(t, []string{
		"undo.started upgrade/node1/deploy", "undo.finished upgrade/node1/deploy undone",
	}, pipelinetest.Trace(r.Events(), pipeline.EventUndoStarted, pipeline.EventUndoFinished))
	assert.Empty(t, b.files)

	// Undone, the step is as if it had never started, and what its Run
	// recorded is forgotten.
	assert.Equal(t, pipeline.StatusNotReached, r.Element().Status)

	found, err := r.Recorded("file", new(string))
	require.NoError(t, err)
	assert.False(t, found)
}

func TestRunUndo_AStepWithoutUndo(t *testing.T) {
	t.Parallel()

	r := pipelinetest.RunUndo(t, pipeline.Effect("notify", pipeline.StepFunc(
		func(context.Context, *pipeline.StepContext) error { return nil })))

	require.ErrorIs(t, r.Err, pipeline.ErrNoUndo)
	assert.Equal(t, pipeline.StatusPassed, r.Element().Status)
}

// A step marked NoUndo is skipped, and once the rollback has passed it
// is back at never started: another step's Undo took its work back.
func TestRunUndo_AStepMarkedNoUndo(t *testing.T) {
	t.Parallel()

	r := pipelinetest.RunUndo(t, pipeline.Effect("edit", pipeline.StepFunc(
		func(context.Context, *pipeline.StepContext) error { return nil })).NoUndo("the archive restores it"))

	require.NoError(t, r.Err)
	assert.Equal(t, []string{"undo.finished test/edit skipped/no-undo"},
		pipelinetest.Trace(r.Events(), pipeline.EventUndoFinished))
	assert.Equal(t, pipeline.StatusNotReached, r.Element().Status)
}

func TestRunUndo_AFailingUndo(t *testing.T) {
	t.Parallel()

	r := pipelinetest.RunUndo(t, pipeline.Effect("deploy", undoFunc{
		run: func(context.Context, *pipeline.StepContext) error { return nil },
		undo: func(_ context.Context, sc *pipeline.StepContext) error {
			sc.Warn("app is still serving")

			return errors.New("rm: app: permission denied")
		},
	}))

	var serr *pipeline.StepError

	require.ErrorAs(t, r.Err, &serr)
	assert.Equal(t, "test/deploy", serr.Path)
	require.ErrorContains(t, r.Err, "rm: app: permission denied")
	assert.Equal(t, []string{"app is still serving"}, r.Messages())

	// The step keeps its outcome, with the Undo's error beside it.
	assert.Equal(t, pipeline.StatusPassed, r.Element().Status)
	require.NotNil(t, r.Element().UndoError)
	assert.Equal(t, "rm: app: permission denied", r.Element().UndoError.Message)
	assert.Equal(t, []string{"undo.finished test/deploy failed"},
		pipelinetest.Trace(r.Events(), pipeline.EventUndoFinished))
}

func TestRunUndo_TimesTheUndoOnTheClock(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(time.Unix(0, 0))
	undoing := make(chan struct{})

	step := pipeline.Effect("drain", undoFunc{
		run: func(context.Context, *pipeline.StepContext) error { return nil },
		undo: func(ctx context.Context, _ *pipeline.StepContext) error {
			close(undoing)
			<-ctx.Done()

			return ctx.Err()
		},
	}).Timeout(time.Hour)

	got := make(chan *pipelinetest.StepRun, 1)

	go func() {
		got <- pipelinetest.RunUndo(t, step, pipelinetest.WithRunOptions(pipeline.WithClock(clock)))
	}()

	<-undoing
	require.Eventually(t, func() bool { return clock.Waiters() == 1 }, 5*time.Second, time.Millisecond)
	clock.Advance(time.Hour)

	r := <-got
	require.ErrorIs(t, r.Err, context.DeadlineExceeded)
	assert.Zero(t, clock.Waiters())
}

// undoFunc is a step made of two functions.
type undoFunc struct {
	run, undo func(context.Context, *pipeline.StepContext) error
}

func (u undoFunc) Run(ctx context.Context, sc *pipeline.StepContext) error { return u.run(ctx, sc) }

func (u undoFunc) Undo(ctx context.Context, sc *pipeline.StepContext) error { return u.undo(ctx, sc) }

func TestCheckUndoIdempotent_AnUndoThatSurvivesEveryCrash(t *testing.T) {
	t.Parallel()

	systems := 0

	pipelinetest.CheckUndoIdempotent(t, func(t *testing.T) *box {
		t.Helper()

		systems++

		b := newBox(t)

		t.Cleanup(func() { assert.Empty(t, b.files, "the file is removed") })

		return b
	}, func(b *box) pipeline.StepNode {
		return pipeline.Effect("deploy", deploy{b})
	})

	// A clean run and rollback, a crash at step.running, then a crash after
	// each event of the Undo: undo.started and its message.
	assert.Equal(t, 4, systems)
}

func undoHelperFails(t *testing.T, mode string) string {
	t.Helper()

	return helperProcessFails(t, "TestCheckUndoIdempotent_HelperProcess", "PIPELINETEST_UNDO_HELPER", mode)
}

func TestCheckUndoIdempotent_FailsAnUndoThatCantRunTwice(t *testing.T) {
	t.Parallel()

	out := undoHelperFails(t, "strict")

	assert.Contains(t, out, "test/deploy's Undo does not survive a crash after its event 1 (undo.started)")
	assert.Contains(t, out, "test/deploy's Undo does not survive a crash after its event 2 (message)")
	assert.Contains(t, out, "test/deploy cannot be undone after a crash cut off its Run")
	assert.Contains(t, out, "rm: app: no such file")
}

func TestCheckUndoIdempotent_FailsAStepWithoutUndo(t *testing.T) {
	t.Parallel()

	assert.Contains(t, undoHelperFails(t, "none"), "test/notify has no Undo, so there is nothing to crash")
}

func TestCheckUndoIdempotent_FailsAStepWithNothingToUndo(t *testing.T) {
	t.Parallel()

	assert.Contains(t, undoHelperFails(t, "done"), "its Check found the work done, so there is nothing to undo")
}

func TestCheckUndoIdempotent_FailsAnUndoThatFailsWithoutACrash(t *testing.T) {
	t.Parallel()

	assert.Contains(t, undoHelperFails(t, "broken"), "test/broken's Undo fails without a crash: ")
}

// TestCheckUndoIdempotent_HelperProcess is the helper process the tests
// above run: each mode is a step the check must fail.
func TestCheckUndoIdempotent_HelperProcess(t *testing.T) {
	t.Parallel()

	steps := map[string]func(b *box) pipeline.StepNode{
		"strict": func(b *box) pipeline.StepNode {
			return pipeline.Effect("deploy", strictDeploy{deploy{b}})
		},
		"none": func(*box) pipeline.StepNode {
			return pipeline.Effect("notify", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
				return nil
			}))
		},
		"done": func(b *box) pipeline.StepNode {
			b.files["app"] = true

			return pipeline.Effect("deploy", deploy{b})
		},
		"broken": func(*box) pipeline.StepNode {
			return pipeline.Effect("broken", undoFunc{
				run:  func(context.Context, *pipeline.StepContext) error { return nil },
				undo: func(context.Context, *pipeline.StepContext) error { return errors.New("exit status 1") },
			})
		},
	}

	mode := os.Getenv("PIPELINETEST_UNDO_HELPER")
	if mode == "" {
		t.Skip("run by other tests")
	}

	pipelinetest.CheckUndoIdempotent(t, newBox, steps[mode])
}

func TestRunUndo_AnUndoThatReturnsPastItsTimeoutTimesOut(t *testing.T) {
	t.Parallel()

	clock := pipelinetest.NewFakeClock(time.Unix(0, 0))

	step := pipeline.Effect("drain", undoFunc{
		run: func(context.Context, *pipeline.StepContext) error { return nil },
		undo: func(context.Context, *pipeline.StepContext) error {
			clock.Advance(2 * time.Hour)

			return nil
		},
	}).Timeout(time.Hour)

	r := pipelinetest.RunUndo(t, step, pipelinetest.WithRunOptions(pipeline.WithClock(clock)))

	require.ErrorIs(t, r.Err, context.DeadlineExceeded)
	assert.Equal(t, []string{"undo.finished test/drain failed"},
		pipelinetest.Trace(r.Events(), pipeline.EventUndoFinished))
}

// The steps that stand in for those that recorded what an Undo reads have
// nothing to undo, and don't have the rollback refused.
func TestRunUndo_WithAGivenRecord(t *testing.T) {
	t.Parallel()

	opts := []pipelinetest.StepOption{
		pipelinetest.Under("upgrade"), pipelinetest.Given("upgrade/pick", "name", "app"), pipelinetest.Ran("upgrade/other"),
	}

	b := newBox(t)

	r := pipelinetest.RunUndo(t, pipeline.Effect("deploy", deploy{b}), opts...)
	require.NoError(t, r.Err)
	assert.Empty(t, b.files)

	pipelinetest.CheckUndoIdempotent(t, newBox, func(b *box) pipeline.StepNode {
		return pipeline.Effect("deploy", deploy{b})
	}, opts...)
}
