package pipeline

// SPIKE tests for Expand. They answer the spike's two questions and check
// resume pinning; they are not the test suite a real change would need.

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

type spikeLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *spikeLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.calls = append(l.calls, s)
}

func (l *spikeLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	out := l.calls
	l.calls = nil

	return out
}

var spikeShards = Record[[]string]{Step: "op/discover", Key: "shards"}

// spikePlan is discover → per-shard (expanded) → swap. found is what discover
// finds on each call; fail names shards whose reindex fails once; prefix
// changes the names build gives, to change the expansion's shape.
func spikePlan(t *testing.T, log *spikeLog, found *[]string, fail map[string]int, prefix string) *Plan {
	t.Helper()

	effect := func(name string) StepNode {
		return Effect(name, StepFuncs{
			Run: func(context.Context, *StepContext) error {
				log.add("run " + name)

				if fail[name] > 0 {
					fail[name]--

					return errors.New("boom")
				}

				return nil
			},
			Undo: func(context.Context, *StepContext) error {
				log.add("undo " + name)

				return nil
			},
		}.Step())
	}

	plan, err := NewPlan("op",
		ObserveFunc("discover", func(_ context.Context, sc *StepContext) error {
			log.add("discover")

			return spikeShards.Store(sc, *found)
		}),
		Expand("per-shard", spikeShards, func(ids []string) (GroupNode, error) {
			var steps []Element
			for _, id := range ids {
				steps = append(steps, effect(prefix+id))
			}

			return Group("ignored", steps...), nil
		}),
		effect("swap"),
	)
	if err != nil {
		t.Fatal(err)
	}

	return plan
}

// Question 1: replay grows the tree mid-attempt, and the paths of elements
// after the expanded group are untouched.
func TestSpikeExpandReplayGrowsTree(t *testing.T) {
	log, found := &spikeLog{}, []string{"a", "b"}
	plan := spikePlan(t, log, &found, nil, "reindex-")
	j := MemoryJournal()

	if _, err := Run(t.Context(), plan, j); err != nil {
		t.Fatal(err)
	}

	got := log.take()
	want := []string{"discover", "run reindex-a", "run reindex-b", "run swap"}

	if !slices.Equal(got, want) {
		t.Fatalf("calls %v, want %v", got, want)
	}

	st, err := j.State()
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{"op/per-shard/reindex-a", "op/per-shard/reindex-b", "op/per-shard", "op/swap"} {
		if el := st.Element(p); el.Status != StatusPassed {
			t.Errorf("%s: %s, want passed", p, el.Status)
		}
	}

	if st.kinds["op/per-shard/reindex-a"] != KindEffect {
		t.Errorf("replay does not know the expanded step's kind: %q", st.kinds["op/per-shard/reindex-a"])
	}

	if len(st.noReturn) != 0 {
		t.Errorf("expanded steps taken as unplanned, so irreversible: %v", st.noReturn)
	}

	// The static plan the journal records knows nothing of the children.
	if _, ok := st.Plan.Element("op/per-shard/reindex-a"); ok {
		t.Log("State.Plan names expanded children")
	} else {
		t.Log("FINDING: State.Plan does not name expanded children; viewers walking it miss them")
	}
}

// Resume pins the expansion: the earlier attempt's value is used, though
// discover finds something else now.
func TestSpikeExpandResumePinned(t *testing.T) {
	log, found := &spikeLog{}, []string{"a", "b", "c"}
	fail := map[string]int{"reindex-b": 1}
	plan := spikePlan(t, log, &found, fail, "reindex-")
	j := MemoryJournal()

	if _, err := Run(t.Context(), plan, j); err == nil {
		t.Fatal("attempt 1 passed, want reindex-b to fail")
	}

	log.take()

	found = []string{"a", "b", "c", "d"}

	if _, err := Run(t.Context(), plan, j); err != nil {
		t.Fatal(err)
	}

	got := log.take()
	want := []string{"discover", "run reindex-b", "run reindex-c", "run swap"}

	if !slices.Equal(got, want) {
		t.Fatalf("calls %v, want %v", got, want)
	}
}

// A build that no longer gives the recorded shape is refused before the
// attempt starts.
func TestSpikeExpandChangedBuildRefused(t *testing.T) {
	log, found := &spikeLog{}, []string{"a", "b"}
	j := MemoryJournal()

	if _, err := Run(t.Context(), spikePlan(t, log, &found, map[string]int{"reindex-b": 1}, "reindex-"), j); err == nil {
		t.Fatal("attempt 1 passed")
	}

	res, err := Run(t.Context(), spikePlan(t, log, &found, nil, "rebuild-"), j)
	if !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("err %v, want ErrPlanChanged", err)
	}

	if res != nil {
		t.Fatalf("an attempt was recorded: %+v", res)
	}
}

// Question 2: a rollback rebuilds the children from values that earlier
// attempts recorded, even after a forced attempt expanded differently.
func TestSpikeExpandRollbackAcrossAttempts(t *testing.T) {
	log, found := &spikeLog{}, []string{"a", "b"}
	plan := spikePlan(t, log, &found, nil, "reindex-")
	j := MemoryJournal()

	if _, err := Run(t.Context(), plan, j); err != nil {
		t.Fatal(err)
	}

	found = []string{"b", "c"}

	if _, err := Run(t.Context(), plan, j, Force()); err != nil {
		t.Fatal(err)
	}

	log.take()

	if _, err := Rollback(t.Context(), plan, j); err != nil {
		t.Fatal(err)
	}

	got := log.take()
	want := []string{"undo swap", "undo reindex-c", "undo reindex-b", "undo reindex-a"}

	if !slices.Equal(got, want) {
		t.Fatalf("calls %v, want %v", got, want)
	}

	// After the rollback passes, Run expands afresh from what discover finds.
	found = []string{"d"}

	if _, err := Run(t.Context(), plan, j); err != nil {
		t.Fatal(err)
	}

	got = log.take()
	want = []string{"discover", "run reindex-d", "run swap"}

	if !slices.Equal(got, want) {
		t.Fatalf("after rollback: calls %v, want %v", got, want)
	}
}

// A rollback part-way through, carried on by a second call, still rebuilds.
func TestSpikeExpandRollbackResumed(t *testing.T) {
	log, found := &spikeLog{}, []string{"a", "b"}
	j := MemoryJournal()
	plan := spikePlan(t, log, &found, nil, "reindex-")

	if _, err := Run(t.Context(), plan, j); err != nil {
		t.Fatal(err)
	}

	log.take()

	// Stop the rollback once two undos have run.
	stopper := &Stopper{}
	n := 0
	obs := ObserverFunc(func(_ context.Context, e Event) {
		if e.Kind == EventUndoFinished {
			if n++; n == 2 {
				stopper.Stop("test")
			}
		}
	})

	if _, err := Rollback(t.Context(), plan, j, WithStopper(stopper), WithObservers(obs)); !errors.Is(err, ErrStopped) {
		t.Fatalf("err %v, want ErrStopped", err)
	}

	if _, err := Rollback(t.Context(), plan, j); err != nil {
		t.Fatal(err)
	}

	got := log.take()
	want := []string{"undo swap", "undo reindex-b", "undo reindex-a"}

	if !slices.Equal(got, want) {
		t.Fatalf("calls %v, want %v", got, want)
	}
}

// The expansion survives the trip through a file journal and Inspect.
func TestSpikeExpandFileJournal(t *testing.T) {
	log, found := &spikeLog{}, []string{"a", "b"}
	path := filepath.Join(t.TempDir(), "op.jsonl")

	j, err := OpenJournal(path)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Run(t.Context(), spikePlan(t, log, &found, map[string]int{"reindex-b": 1}, "reindex-"), j); err == nil {
		t.Fatal("attempt 1 passed")
	}

	_ = j.Close()

	st, err := Inspect(path)
	if err != nil {
		t.Fatal(err)
	}

	rec, ok := st.expansions["op/per-shard"]
	if !ok || string(rec.value) != `["a","b"]` || len(rec.spec.Children) != 2 {
		t.Fatalf("expansion after Inspect: %+v %v", rec, ok)
	}

	if el := st.Element("op/per-shard/reindex-b"); el.Status != StatusFailed {
		t.Errorf("reindex-b: %s, want failed", el.Status)
	}
}
