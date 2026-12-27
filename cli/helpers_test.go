package cli_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ok() pipeline.Step { return pipeline.StepFunc(nothing) }

func mustPlan(t *testing.T, elems ...pipeline.Element) *pipeline.Plan {
	t.Helper()

	plan, err := pipeline.NewPlan("p", elems...)
	require.NoError(t, err)

	return plan
}

// waitForCancel blocks until its context is done.
func waitForCancel() pipeline.Step {
	return pipeline.StepFunc(func(ctx context.Context, _ *pipeline.StepContext) error {
		<-ctx.Done()

		return ctx.Err()
	})
}

func kinds(events []pipeline.Event, kind pipeline.EventKind) []pipeline.Event {
	return slices.DeleteFunc(slices.Clone(events), func(e pipeline.Event) bool { return e.Kind != kind })
}

// recorder is an observer that keeps every event.
type recorder struct {
	mu     sync.Mutex
	events []pipeline.Event
}

func (r *recorder) OnEvent(_ context.Context, e pipeline.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.events = append(r.events, e)
}

func (r *recorder) all() []pipeline.Event {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]pipeline.Event(nil), r.events...)
}

// waitFor waits until rec has seen an event of the kind.
func waitFor(t *testing.T, rec *recorder, kind pipeline.EventKind) {
	t.Helper()

	require.Eventually(t, func() bool {
		return len(kinds(rec.all(), kind)) > 0
	}, 10*time.Second, time.Millisecond)
}

// nothing stands in for real work.
func nothing(context.Context, *pipeline.StepContext) error { return nil }

// always is an approver that approves at once, in the given name.
type always string

func (a always) Name() string { return "example" }

func (a always) Wait(context.Context, pipeline.GateInfo) (string, error) {
	return string(a), nil
}

// checked is a step with Check.
type checked struct{}

func (checked) Run(context.Context, *pipeline.StepContext) error { return nil }

func (checked) Check(context.Context, *pipeline.StepContext) (bool, error) { return false, nil }

// reversible is a step with Check and Undo.
type reversible struct{ checked }

func (reversible) Undo(context.Context, *pipeline.StepContext) error { return nil }

func replay(t *testing.T, events ...pipeline.Event) *pipeline.State {
	t.Helper()

	for i := range events {
		events[i].V = pipeline.SchemaVersion
		events[i].Seq = int64(i + 1)
	}

	s, err := pipeline.Replay(events)
	require.NoError(t, err)

	return s
}

func started(run, path string) pipeline.Event {
	return pipeline.Event{Kind: pipeline.EventStepStarted, Run: run, Path: path}
}

// running records that Run was called, in attempt r1.
func running(path string) pipeline.Event {
	return pipeline.Event{Kind: pipeline.EventStepRunning, Run: "r1", Path: path}
}

func finished(run, path string, o pipeline.Outcome, r pipeline.Reason) pipeline.Event {
	return pipeline.Event{Kind: pipeline.EventStepFinished, Run: run, Path: path, Outcome: o, Reason: r}
}

// whileLive says what comes next as it stood while the attempt's runner still
// held the journal: a state replayed from events is never live.
func whileLive(st *pipeline.State) pipeline.Next {
	live := *st
	live.Live = true

	return live.Next()
}

// outcome is a run's result, events and replayed state.
type outcome struct {
	res    *pipeline.Result
	err    error
	events []pipeline.Event
	state  *pipeline.State
}

func runPlan(t *testing.T, ctx context.Context, plan *pipeline.Plan, opts ...pipeline.Option) outcome {
	t.Helper()

	j := pipeline.MemoryJournal()
	rec := &recorder{}

	res, err := pipeline.Run(ctx, plan, j, append([]pipeline.Option{pipeline.WithObservers(rec)}, opts...)...)

	journal, jerr := j.Events()
	require.NoError(t, jerr)
	assert.Equal(t, journal, rec.all(), "observers see exactly what the journal stores")

	state, serr := j.State()
	require.NoError(t, serr)

	return outcome{res: res, err: err, events: journal, state: state}
}

// approver is an Approver made of a name and a function.
type approver struct {
	name string
	wait func(ctx context.Context, g pipeline.GateInfo) (string, error)
}

func (a approver) Name() string { return a.name }

func (a approver) Wait(ctx context.Context, g pipeline.GateInfo) (string, error) {
	return a.wait(ctx, g)
}

func putValue(s *pipeline.StepContext, key string, v any) error {
	return pipeline.Record[any]{Key: key}.Store(s, v)
}

// liveRun is a run that has started, on a journal of its own.
type liveRun struct {
	j    *pipeline.Journal
	rec  *recorder
	done chan outcome
}

// startRun starts plan, and records what its observers see.
func startRun(t *testing.T, plan *pipeline.Plan, opts ...pipeline.Option) *liveRun {
	t.Helper()

	lr := &liveRun{j: pipeline.MemoryJournal(), rec: &recorder{}, done: make(chan outcome, 1)}
	opts = append([]pipeline.Option{pipeline.WithObservers(lr.rec)}, opts...)

	go func() {
		res, err := pipeline.Run(t.Context(), plan, lr.j, opts...)
		lr.done <- outcome{res: res, err: err}
	}()

	return lr
}

func (lr *liveRun) wait(t *testing.T) outcome {
	t.Helper()

	select {
	case out := <-lr.done:
		return out
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not finish")

		return outcome{}
	}
}
