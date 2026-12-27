package pipelinetest

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/ruffel/pipeline"
)

// RunUndo tests a step's Undo: it runs the step as [RunStep] does, so its
// Run records what its Undo reads, and then rolls the run back with
// [pipeline.Rollback]. It returns what the rollback did to the step: its
// events and messages, and where the step stands after it, which for a
// step undone, or marked [pipeline.StepNode.NoUndo], is never started.
//
// [StepRun.Err] is the error Rollback returned: nil if the Undo passed, or
// the step is marked NoUndo, and otherwise its error in a
// [pipeline.StepError]. A step with neither is refused with
// [pipeline.ErrNoUndo]. The
// Run may fail, and is undone all the same; test it with RunStep. The
// options are RunStep's, and apply to both the run and the rollback.
//
// It fails tb if the step can't be run at all, or if its Check found the
// work done, so its Run was never called and there is nothing to undo.
func RunUndo(tb testing.TB, step pipeline.StepNode, opts ...StepOption) *StepRun {
	tb.Helper()

	cfg := newStepConfig(tb, opts)

	plan, path, err := stepPlan(step, cfg)
	if err != nil {
		tb.Fatalf("pipelinetest: %v", err)
	}

	j := pipeline.MemoryJournal()

	if run := runOn(tb, cfg, plan, path, j); !run.Element().RunCalled {
		tb.Fatalf("pipelinetest: %s was not run: its Check found the work done, so there is nothing to undo", path)
	}

	return rollbackOn(tb, cfg, plan, path, j)
}

// CheckUndoIdempotent checks that a step's Undo survives a crash at any
// point of a rollback, and copes with a Run that a crash interrupted: that
// a rollback carried on after the crash, which calls the Undo again, still
// passes. That is the contract every Undo must keep, as [CheckIdempotent]'s
// is every Run's.
//
// It runs the step and rolls it back once, and notes every event the Undo
// writes to the journal before its outcome. Then, for each event, in a
// subtest of its own, it runs the step on a new journal, rolls it back,
// crashes just after that event, restarts, and rolls back again. The
// subtest fails if the rollback doesn't write the same event at that point
// again, or the second rollback does not pass. As for CheckIdempotent, the
// crash after the last event is the Undo finishing with nothing recorded,
// so the second rollback calls it again on a system it has already undone.
//
// One more subtest crashes the run just after step.running, so its Run is
// cut off at its first write, or finishes with nothing recorded, restarts,
// and rolls back: the Undo then has to cope with whatever that Run did.
//
// newSystem and newStep are as for CheckIdempotent: a fresh system for each
// subtest, and the step built again on it after each restart. A rollback
// that passes has only passed, so check the system's final state in a
// t.Cleanup that newSystem registers; it runs once for each crash point.
// What a simulated crash can and cannot show is in the package doc. The
// options are [RunStep]'s, and apply to every run and rollback.
func CheckUndoIdempotent[S any](t *testing.T, newSystem func(t *testing.T) S, newStep func(S) pipeline.StepNode,
	opts ...StepOption,
) {
	t.Helper()

	cfg := newStepConfig(t, opts)
	sys := newSystem(t)

	plan, path, err := stepPlan(newStep(sys), cfg)
	if err != nil {
		t.Fatalf("pipelinetest: %v", err)
	}

	j := pipeline.MemoryJournal()

	if run := runOn(t, cfg, plan, path, j); !run.Element().RunCalled {
		t.Fatalf("pipelinetest: %s was not run: its Check found the work done, so there is nothing to undo", path)
	}

	clean := rollbackOn(t, cfg, plan, path, j)
	if errors.Is(clean.Err, pipeline.ErrNoUndo) || (len(clean.events) > 0 && clean.events[0].Reason == pipeline.ReasonNoUndo) {
		t.Fatalf("pipelinetest: %s has no Undo, so there is nothing to crash", path)
	}

	if clean.Err != nil {
		t.Fatalf("pipelinetest: %s's Undo fails without a crash: %v", path, clean.Err)
	}

	t.Run("crash at step.running, then roll back", func(t *testing.T) {
		undoAfterCrashedRun(t, path, newSystem, newStep, opts)
	})

	for i, e := range clean.events {
		if e.Kind == pipeline.EventUndoFinished {
			break
		}

		n, point := i+1, label(e)

		t.Run(fmt.Sprintf("crash after undo event %d (%s)", n, point), func(t *testing.T) {
			undoAfterCrashedUndo(t, path, n, point, newSystem, newStep, opts)
		})
	}
}

// undoAfterCrashedRun crashes the step's run just after step.running,
// restarts, and rolls back.
func undoAfterCrashedRun[S any](t *testing.T, path string, newSystem func(t *testing.T) S,
	newStep func(S) pipeline.StepNode, opts []StepOption,
) {
	t.Helper()

	cfg := newStepConfig(t, opts)
	sys := newSystem(t)
	crash := CrashAfter(path, Running)

	if first := runOn(t, cfg, mustStepPlan(t, newStep(sys), cfg), path, crash.Journal); !crash.Crashed() {
		t.Fatalf("pipelinetest: %s did not reach step.running this time: %v", path, first.Err)
	}

	crash.Restart()

	// The step is built again, as a restarted process would, on the same
	// system.
	if undo := rollbackOn(t, cfg, mustStepPlan(t, newStep(sys), cfg), path, crash.Journal); undo.Err != nil {
		t.Errorf("%s cannot be undone after a crash cut off its Run: the rollback failed: %v", path, undo.Err)
	}
}

// undoAfterCrashedUndo runs the step, rolls it back, crashes just after the
// nth event its Undo writes, restarts, and rolls back again.
func undoAfterCrashedUndo[S any](t *testing.T, path string, n int, point string, newSystem func(t *testing.T) S,
	newStep func(S) pipeline.StepNode, opts []StepOption,
) {
	t.Helper()

	cfg := newStepConfig(t, opts)
	sys := newSystem(t)
	plan := mustStepPlan(t, newStep(sys), cfg)

	var armed atomic.Bool

	crash := crashAtEvent(path, n, &armed)

	runOn(t, cfg, plan, path, crash.Journal)
	armed.Store(true)

	first := rollbackOn(t, cfg, plan, path, crash.Journal)
	if !crash.Crashed() || len(first.events) < n || label(first.events[n-1]) != point {
		t.Fatalf("pipelinetest: %s's Undo did not write %s as its event %d this time: %v", path, point, n, first.Err)
	}

	crash.Restart()

	again := rollbackOn(t, cfg, mustStepPlan(t, newStep(sys), cfg), path, crash.Journal)
	if again.Err != nil {
		t.Errorf("%s's Undo does not survive a crash after its event %d (%s): the next rollback failed: %v",
			path, n, point, again.Err)
	}
}

// mustStepPlan is stepPlan, failing t if the plan can't be built.
func mustStepPlan(t *testing.T, step pipeline.StepNode, cfg stepConfig) *pipeline.Plan {
	t.Helper()

	plan, _, err := stepPlan(step, cfg)
	if err != nil {
		t.Fatalf("pipelinetest: %v", err)
	}

	return plan
}

// rollbackOn rolls back what j recorded of plan, and returns what the
// rollback did to the step at path: its events are only the rollback's.
func rollbackOn(tb testing.TB, cfg stepConfig, plan *pipeline.Plan, path string, j *pipeline.Journal) *StepRun {
	tb.Helper()

	before, err := j.Events()
	if err != nil {
		tb.Fatalf("pipelinetest: %v", err)
	}

	_, undoErr := pipeline.Rollback(cfg.ctx, plan, j, cfg.opts...)

	r, events := replayed(tb, path, undoErr, j)

	for _, e := range events[len(before):] {
		if e.Path == path {
			r.events = append(r.events, e)
		}
	}

	return r
}
