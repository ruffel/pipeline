package pipeline_test

// SPIKE: crash an Expand plan after every event, in a run and in a rollback.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
)

// spikeSystem records which shards are reindexed and which steps ran.
type spikeSystem struct {
	mu      sync.Mutex
	done    map[string]bool
	runs    map[string]int
	undos   map[string]int
	found   []string
	undoing []string
}

func newSpikeSystem(found ...string) *spikeSystem {
	return &spikeSystem{done: map[string]bool{}, runs: map[string]int{}, undos: map[string]int{}, found: found}
}

var crashShards = pipeline.Record[[]string]{Step: "op/discover", Key: "shards"}

func (s *spikeSystem) effect(name string) pipeline.StepNode {
	return pipeline.Effect(name, pipeline.StepFuncs{
		Run: func(context.Context, *pipeline.StepContext) error {
			s.mu.Lock()
			defer s.mu.Unlock()

			s.runs[name]++
			s.done[name] = true

			return nil
		},
		Check: func(context.Context, *pipeline.StepContext) (bool, error) {
			s.mu.Lock()
			defer s.mu.Unlock()

			return s.done[name], nil
		},
		Undo: func(context.Context, *pipeline.StepContext) error {
			s.mu.Lock()
			defer s.mu.Unlock()

			s.undos[name]++
			s.done[name] = false

			return nil
		},
	}.Step())
}

func (s *spikeSystem) plan(t *testing.T) *pipeline.Plan {
	t.Helper()

	plan, err := pipeline.NewPlan("op",
		pipeline.ObserveFunc("discover", func(_ context.Context, sc *pipeline.StepContext) error {
			s.mu.Lock()
			found := slices.Clone(s.found)
			s.mu.Unlock()

			return crashShards.Store(sc, found)
		}),
		pipeline.Expand("per-shard", crashShards, func(ids []string) (pipeline.GroupNode, error) {
			var steps []pipeline.Element
			for _, id := range ids {
				steps = append(steps, s.effect("reindex-"+id))
			}

			return pipeline.Group("g", steps...).Parallel(2), nil
		}),
		s.effect("swap"),
	)
	if err != nil {
		t.Fatal(err)
	}

	return plan
}

type crashPoint struct{ path, kind string }

// points lists every (path, kind) a clean run of plan writes, in order.
func points(t *testing.T, events []pipeline.Event) []crashPoint {
	t.Helper()

	var out []crashPoint

	for _, e := range events {
		p := crashPoint{e.Path, string(e.Kind)}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}

	return out
}

func TestSpikeExpandCrashEverywhereInRun(t *testing.T) {
	clean := newSpikeSystem("a", "b", "c")
	j := pipeline.MemoryJournal()

	if _, err := pipeline.Run(t.Context(), clean.plan(t), j); err != nil {
		t.Fatal(err)
	}

	events, err := j.Events()
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range points(t, events) {
		t.Run(fmt.Sprintf("%s@%s", p.kind, p.path), func(t *testing.T) {
			sys := newSpikeSystem("a", "b", "c")
			c := pipelinetest.CrashAfter(p.path, pipelinetest.Point(p.kind))

			_, _ = pipeline.Run(t.Context(), sys.plan(t), c.Journal)

			if !c.Crashed() {
				t.Fatal("did not crash")
			}

			c.Restart()

			// Discovery now finds more: a resume must not pick it up if the
			// group has been expanded already.
			sys.mu.Lock()
			sys.found = []string{"a", "b", "c", "d"}
			sys.mu.Unlock()

			if _, err := pipeline.Run(t.Context(), sys.plan(t), c.Journal); err != nil && !errors.Is(err, pipeline.ErrAlreadyComplete) {
				t.Fatalf("resume: %v", err)
			}

			st, err := c.Journal.State()
			if err != nil {
				t.Fatal(err)
			}

			expandedBeforeCrash := crashedAfterExpansion(t, c.Journal)

			for _, name := range []string{"reindex-a", "reindex-b", "reindex-c", "swap"} {
				if !sys.done[name] {
					t.Errorf("%s not done", name)
				}

				if sys.runs[name] > 1 {
					t.Errorf("%s ran %d times", name, sys.runs[name])
				}
			}

			if expandedBeforeCrash && sys.done["reindex-d"] {
				t.Error("reindex-d ran, though the group had been expanded with a, b, c")
			}

			if !expandedBeforeCrash && !sys.done["reindex-d"] {
				t.Error("reindex-d did not run, though the group was first expanded after the restart")
			}

			if el := st.Element("op/per-shard"); el.Status != pipeline.StatusPassed && el.Status != pipeline.StatusSkipped {
				t.Errorf("per-shard: %s", el.Status)
			}
		})
	}
}

// crashedAfterExpansion reports whether the first attempt recorded the
// group's expansion before it crashed.
func crashedAfterExpansion(t *testing.T, j *pipeline.Journal) bool {
	t.Helper()

	events, err := j.Events()
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range events {
		if e.Attempt > 1 || (e.Kind == pipeline.EventRunStarted && e.Attempt == 2) {
			return false
		}

		if e.Kind == pipeline.EventGroupStarted && e.Path == "op/per-shard" && e.Expanded != nil {
			return true
		}
	}

	return false
}

func TestSpikeExpandCrashEverywhereInRollback(t *testing.T) {
	setup := func(t *testing.T, j *pipeline.Journal) (*spikeSystem, *pipeline.Plan) {
		t.Helper()

		sys := newSpikeSystem("a", "b")
		plan := sys.plan(t)

		if _, err := pipeline.Run(t.Context(), plan, j); err != nil {
			t.Fatal(err)
		}

		// A forced attempt that expands differently: a rollback must undo
		// what both expansions ran.
		sys.mu.Lock()
		sys.found = []string{"b", "c"}
		sys.mu.Unlock()

		if _, err := pipeline.Run(t.Context(), plan, j, pipeline.Force()); err != nil {
			t.Fatal(err)
		}

		return sys, plan
	}

	j := pipeline.MemoryJournal()
	sys, plan := setup(t, j)

	before, _ := j.Events()

	if _, err := pipeline.Rollback(t.Context(), plan, j); err != nil {
		t.Fatal(err)
	}

	all, _ := j.Events()

	for name, n := range sys.undos {
		if n != 1 {
			t.Errorf("clean rollback: %s undone %d times", name, n)
		}
	}

	for _, p := range points(t, all[len(before):]) {
		// Only undo events are the rollback's alone; set-up writes the rest.
		if p.kind != string(pipeline.EventUndoStarted) && p.kind != string(pipeline.EventUndoFinished) {
			continue
		}

		t.Run(fmt.Sprintf("%s@%s", p.kind, p.path), func(t *testing.T) {
			c := pipelinetest.CrashAfter(p.path, pipelinetest.Point(p.kind))
			sys, plan := setup(t, c.Journal)

			_, _ = pipeline.Rollback(t.Context(), plan, c.Journal)

			if !c.Crashed() {
				t.Fatal("did not crash")
			}

			c.Restart()

			if _, err := pipeline.Rollback(t.Context(), plan, c.Journal); err != nil {
				t.Fatalf("rollback carried on: %v", err)
			}

			for _, name := range []string{"swap", "reindex-a", "reindex-b", "reindex-c"} {
				if sys.done[name] {
					t.Errorf("%s still done after rollback", name)
				}

				// Twice only for the step whose Undo the crash interrupted.
				if n := sys.undos[name]; n < 1 || n > 2 || (n == 2 && !(p.kind == string(pipeline.EventUndoStarted) && strings.HasSuffix(p.path, "/"+name))) {
					t.Errorf("%s undone %d times", name, n)
				}
			}
		})
	}
}
