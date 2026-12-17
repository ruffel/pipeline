package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dueClock is a clock whose one wait falls due when the test closes it.
type dueClock struct{ due chan time.Time }

func (dueClock) Now() time.Time { return time.Unix(0, 0) }

func (c dueClock) After(time.Duration) <-chan time.Time { return c.due }

func TestClockTimeout_EndsAsAContextDeadlineDoes(t *testing.T) {
	t.Parallel()

	clock := dueClock{due: make(chan time.Time)}

	ctx, cancel := clockTimeout(t.Context(), clock, time.Hour)
	defer cancel()

	// A context made from it, as a step might, ends with it.
	child, stop := context.WithCancel(ctx)
	defer stop()

	_, has := ctx.Deadline()
	assert.False(t, has, "the clock's time is not the real one")
	require.NoError(t, ctx.Err())

	close(clock.due)
	<-child.Done()

	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
	require.ErrorIs(t, child.Err(), context.DeadlineExceeded)

	// A cancel after the deadline changes nothing.
	cancel()
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
}

func TestClockTimeout_EndsWithItsParent(t *testing.T) {
	t.Parallel()

	cause := errors.New("operator pressed ctrl-c")
	parent, cancelParent := context.WithCancelCause(t.Context())

	ctx, cancel := clockTimeout(parent, dueClock{due: make(chan time.Time)}, time.Hour)
	defer cancel()

	cancelParent(cause)
	<-ctx.Done()

	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.ErrorIs(t, context.Cause(ctx), cause)
}

func TestClockTimeout_CancelEndsIt(t *testing.T) {
	t.Parallel()

	ctx, cancel := clockTimeout(t.Context(), dueClock{due: make(chan time.Time)}, time.Hour)
	cancel()

	<-ctx.Done()
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}

func TestWithTimeout_TheSystemClockGivesADeadline(t *testing.T) {
	t.Parallel()

	r := &runner{clock: systemClock{}}

	ctx, cancel := r.withTimeout(t.Context(), time.Hour)
	defer cancel()

	deadline, has := ctx.Deadline()
	require.True(t, has)
	assert.WithinDuration(t, time.Now().Add(time.Hour), deadline, time.Minute)

	same, cancel := r.withTimeout(t.Context(), 0)
	defer cancel()

	assert.Equal(t, t.Context(), same, "no timeout, no new context")
}
