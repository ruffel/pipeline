package plain_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nothing stands in for real work.
func nothing(context.Context, *pipeline.StepContext) error { return nil }

func ok() pipeline.Step { return pipeline.StepFunc(nothing) }

func fail(msg string) pipeline.Step {
	return pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return errors.New(msg) })
}

func mustPlan(t *testing.T, elems ...pipeline.Element) *pipeline.Plan {
	t.Helper()

	plan, err := pipeline.NewPlan("p", elems...)
	require.NoError(t, err)

	return plan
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
