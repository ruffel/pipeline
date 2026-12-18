package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each kind of result is recorded with its status and message, as Item
// records it, and only a failure is kept as an error.
func TestItems_RecordsEachResult(t *testing.T) {
	t.Parallel()

	var errs error

	out, _ := recordInStep(t, nil, func(s *pipeline.StepContext) error {
		items := s.NewItems()
		items.Add("node1", nil, "upgraded")
		items.AddWith("node2", nil, "upgraded", hostKey{Node: "node2"})
		items.Add("node3", errors.New("unreachable\nafter 3 tries"), "upgraded")
		items.Warn("node4", "upgraded, but the old package is still cached")
		items.WarnWith("node5", "upgraded, slowly", hostKey{Node: "node5"})
		items.Skip("node6", "already on the latest version")
		items.SkipWith("node7", "drained", hostKey{Node: "node7"})
		errs = items.Err()

		return nil
	})

	require.EqualError(t, errs, "node3: unreachable\nafter 3 tries")

	got := map[string]pipeline.ItemState{}
	for id, item := range out.state.Items("p/a") {
		got[id] = pipeline.ItemState{Status: item.Status, Message: item.Message, Data: item.Data}
	}

	data := func(node string) []byte {
		return []byte(`{"node":"` + node + `","check":""}`)
	}

	assert.Equal(t, map[string]pipeline.ItemState{
		"node1": {Status: pipeline.ItemPassed, Message: "upgraded"},
		"node2": {Status: pipeline.ItemPassed, Message: "upgraded", Data: data("node2")},
		"node3": {Status: pipeline.ItemFailed, Message: "unreachable\nafter 3 tries"},
		"node4": {Status: pipeline.ItemWarned, Message: "upgraded, but the old package is still cached"},
		"node5": {Status: pipeline.ItemWarned, Message: "upgraded, slowly", Data: data("node5")},
		"node6": {Status: pipeline.ItemSkipped, Message: "already on the latest version"},
		"node7": {Status: pipeline.ItemSkipped, Message: "drained", Data: data("node7")},
	}, got)

	items := kinds(out.events, pipeline.EventItem)
	require.Len(t, items, 7)

	ids := make([]string, 0, len(items))
	for _, e := range items {
		ids = append(ids, e.Item)
	}

	assert.Equal(t, []string{"node1", "node2", "node3", "node4", "node5", "node6", "node7"}, ids,
		"recorded in the order they were added")
}

// Err joins the failures in the order they were added, each prefixed with
// its target, and errors.Is and errors.As still find what they wrap.
func TestItems_ErrJoinsTheFailuresInOrder(t *testing.T) {
	t.Parallel()

	var (
		perm = &fs.PathError{Op: "open", Path: "/etc/app.conf", Err: fs.ErrPermission}
		errs error
	)

	_, _ = recordInStep(t, nil, func(s *pipeline.StepContext) error {
		items := s.NewItems()
		require.NoError(t, items.Err(), "nothing kept yet")

		items.Add("node1", fs.ErrNotExist, "")
		items.Add("node2", nil, "ok")
		items.Add("node3", perm, "")
		items.Warn("node4", "slow")
		items.Skip("node5", "drained")
		items.Add("node6", fmt.Errorf("upgrade: %w", context.DeadlineExceeded), "")
		errs = items.Err()

		return nil
	})

	require.EqualError(t, errs, "node1: file does not exist\n"+
		"node3: open /etc/app.conf: permission denied\n"+
		"node6: upgrade: context deadline exceeded")
	require.ErrorIs(t, errs, fs.ErrNotExist)
	require.ErrorIs(t, errs, fs.ErrPermission)
	require.ErrorIs(t, errs, context.DeadlineExceeded)

	var pathErr *fs.PathError

	require.ErrorAs(t, errs, &pathErr)
	assert.Same(t, perm, pathErr)
}

// What Err returns is what fails the step: warnings and skips don't, and a
// failure does once the step returns it.
func TestItems_OnlyAFailureFailsTheStep(t *testing.T) {
	t.Parallel()

	step := func(fail bool) pipeline.Step {
		return pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
			items := s.NewItems()
			items.Add("node1", nil, "upgraded")
			items.Warn("node2", "upgraded, slowly")
			items.Skip("node3", "drained")

			if fail {
				items.Add("node4", errors.New("unreachable"), "")
			}

			return items.Err()
		})
	}

	passed := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", step(false))))
	require.NoError(t, passed.err)
	assert.Len(t, passed.state.Items("p/a"), 3)

	failed := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", step(true))))
	require.ErrorContains(t, failed.err, "node4: unreachable")
	assert.Len(t, failed.state.Items("p/a"), 4)
}

// A result that can't be recorded is kept as an error, whatever its status,
// so a step that returns Err doesn't pass with a target missing.
func TestItems_KeepsAnErrorRecordingAResult(t *testing.T) {
	t.Parallel()

	for name, add := range map[string]func(*pipeline.Items, string){
		"Add":      func(items *pipeline.Items, id string) { items.Add(id, nil, "ok") },
		"AddWith":  func(items *pipeline.Items, id string) { items.AddWith(id, nil, "ok", hostKey{Node: "db"}) },
		"Warn":     func(items *pipeline.Items, id string) { items.Warn(id, "slow") },
		"WarnWith": func(items *pipeline.Items, id string) { items.WarnWith(id, "slow", nil) },
		"Skip":     func(items *pipeline.Items, id string) { items.Skip(id, "drained") },
		"SkipWith": func(items *pipeline.Items, id string) { items.SkipWith(id, "drained", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out, errs := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
				items := s.NewItems()
				add(items, "host-"+adminPassword)
				add(items, "node1")

				return items.Err()
			})

			require.ErrorIs(t, errs, pipeline.ErrSecretRecorded)
			assert.Equal(t, `pipeline: refused to record a secret: item "host-[secret]" holds an input secret`,
				errs.Error())
			assert.Equal(t, []string{"node1"}, itemIDs(out.state.Items("p/a")), "the refused id is not recorded")
		})
	}
}

// A failed target that can't be recorded keeps both errors: the target's
// own, and why it wasn't recorded.
func TestItems_KeepsAFailureItCouldNotRecord(t *testing.T) {
	t.Parallel()

	_, errs := recordInStep(t, nil, func(s *pipeline.StepContext) error {
		items := s.NewItems()
		items.AddWith("node1", fs.ErrNotExist, "", func() {})

		return items.Err()
	})

	require.ErrorIs(t, errs, fs.ErrNotExist)
	require.ErrorContains(t, errs, "node1: file does not exist\npipeline: item \"node1\": ")
}

// Items is safe for many goroutines at once, and loses no result.
func TestItems_ConcurrentAdds(t *testing.T) {
	t.Parallel()

	const n = 64

	var errs error

	out, _ := recordInStep(t, nil, func(s *pipeline.StepContext) error {
		items := s.NewItems()

		var wg sync.WaitGroup

		for k := range n {
			wg.Go(func() {
				id := "node" + strconv.Itoa(k)

				switch k % 4 {
				case 0:
					items.Add(id, nil, "ok")
				case 1:
					items.Add(id, fmt.Errorf("target %d: %w", k, fs.ErrNotExist), "")
				case 2:
					items.Warn(id, "slow")
				default:
					items.Skip(id, "drained")
				}

				_ = items.Err()
			})
		}

		wg.Wait()

		errs = items.Err()

		return nil
	})

	require.ErrorIs(t, errs, fs.ErrNotExist)

	var joined interface{ Unwrap() []error }

	require.ErrorAs(t, errs, &joined)
	assert.Len(t, joined.Unwrap(), n/4)
	assert.Len(t, out.state.Items("p/a"), n)
}

// Each call to NewItems starts afresh, so a step's next try doesn't return the
// failures of the one before.
func TestItems_EachCallStartsAfresh(t *testing.T) {
	t.Parallel()

	_, _ = recordInStep(t, nil, func(s *pipeline.StepContext) error {
		first := s.NewItems()
		first.Add("node1", errors.New("boom"), "")

		second := s.NewItems()
		second.Add("node1", nil, "ok")

		require.Error(t, first.Err())
		require.NoError(t, second.Err())

		return nil
	})
}

// Once the step has returned, nothing more is recorded, and Items keeps
// ErrStepReturned for each result it was given, as does a zero Items.
func TestItems_AfterTheStepReturned(t *testing.T) {
	t.Parallel()

	var late *pipeline.Items

	out, _ := recordInStep(t, nil, func(s *pipeline.StepContext) error {
		late = s.NewItems()

		return nil
	})

	late.Skip("node1", "drained")
	require.ErrorIs(t, late.Err(), pipeline.ErrStepReturned)
	assert.Empty(t, out.state.Items("p/a"))

	var zero pipeline.Items

	zero.Add("node1", nil, "ok")
	require.ErrorIs(t, zero.Err(), pipeline.ErrStepReturned)
}

// Items records a result for each target of a step that fans out, and
// gathers the failures for the step to return once every target has had
// its turn.
func ExampleItems() {
	upgrade := func(_ context.Context, host string) error {
		if host == "node2" {
			return errors.New("unreachable")
		}

		return nil
	}

	run := func(ctx context.Context, sc *pipeline.StepContext) error {
		items := sc.NewItems()

		for _, host := range []string{"node1", "node2", "node3"} {
			if host == "node3" {
				items.Skip(host, "drained")

				continue
			}

			items.Add(host, upgrade(ctx, host), "upgraded")
		}

		return items.Err()
	}

	plan, err := pipeline.NewPlan("upgrade", pipeline.Effect("packages", pipeline.StepFunc(run)))
	if err != nil {
		fmt.Println(err)

		return
	}

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(), shown()...)
	fmt.Println("error:", err)

	// Output:
	// ▶ upgrade
	//     │ packages: node1 passed — upgraded
	//     │ packages: node2 failed — unreachable
	//     │ packages: node3 skipped — drained
	//   ✗ packages — node2: unreachable
	// ✗ upgrade failed — upgrade/packages: node2: unreachable
	// error: upgrade/packages: node2: unreachable
}

// An observer that reads the collector's errors while an item is being
// recorded doesn't hang the step: Err never waits on a result in progress.
func TestItems_AnObserverCanReadErr(t *testing.T) {
	t.Parallel()

	var items atomic.Pointer[pipeline.Items]

	read := make(chan error, 4)
	observer := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventItem {
			if it := items.Load(); it != nil {
				read <- it.Err()
			}
		}
	})

	step := pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		it := sc.NewItems()
		items.Store(it)
		it.Add("a", errors.New("refused"), "")
		it.Add("b", nil, "ok")

		return it.Err()
	})

	plan, err := pipeline.NewPlan("p", pipeline.Effect("s", step))
	require.NoError(t, err)

	done := make(chan error, 1)

	go func() {
		_, err := pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(), pipeline.WithObservers(observer))
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorContains(t, err, "a: refused")
	case <-time.After(10 * time.Second):
		t.Fatal("the run hung: an observer calling Err waited on the result being recorded")
	}

	require.Len(t, read, 2)
}
