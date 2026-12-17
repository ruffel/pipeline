package pipeline

import (
	"context"
	"errors"
	"sync"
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

// stillClock is a clock whose time the test sets, and whose waits never
// fall due: only its reading can tell a context that its time is up.
type stillClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *stillClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (*stillClock) After(time.Duration) <-chan time.Time { return nil }

func (c *stillClock) set(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = now
}

func TestClockTimeout_EndsOnTheClocksReading(t *testing.T) {
	t.Parallel()

	clock := &stillClock{now: time.Unix(0, 0)}

	ctx, cancel := clockTimeout(t.Context(), clock, time.Hour)
	defer cancel()

	clock.set(time.Unix(0, 0).Add(time.Hour - time.Nanosecond))
	require.NoError(t, ctx.Err())

	// Its wait has not fallen due, but the clock reads past the timeout:
	// the context has ended, at once.
	clock.set(time.Unix(0, 0).Add(time.Hour))
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)

	select {
	case <-ctx.Done():
	default:
		t.Fatal("Done is open once Err has reported the timeout")
	}
}

func TestClockTimeout_ItsCauseIsItsOwnTimeout(t *testing.T) {
	t.Parallel()

	// As for every run, the parent can be cancelled with a cause, and has
	// not been.
	parent, cancelParent := context.WithCancelCause(t.Context())
	defer cancelParent(nil)

	clock := dueClock{due: make(chan time.Time)}

	ctx, cancel := clockTimeout(parent, clock, time.Hour)
	defer cancel()

	child, stop := context.WithCancel(ctx)
	defer stop()

	close(clock.due)
	<-ctx.Done()
	<-child.Done()

	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	assert.Equal(t, context.DeadlineExceeded, context.Cause(ctx), "the timeout's cause, not the parent's")
	assert.Equal(t, context.DeadlineExceeded, child.Err())
	assert.Equal(t, context.DeadlineExceeded, context.Cause(child))

	// A cancel of the parent afterwards changes nothing.
	cancelParent(errors.New("too late"))
	assert.Equal(t, context.DeadlineExceeded, ctx.Err())
	assert.Equal(t, context.DeadlineExceeded, context.Cause(ctx))
}

func TestClockTimeout_ItsParentsCauseWhenTheParentEndsFirst(t *testing.T) {
	t.Parallel()

	cause := errors.New("operator pressed ctrl-c")
	parent, cancelParent := context.WithCancelCause(t.Context())
	clock := dueClock{due: make(chan time.Time)}

	ctx, cancel := clockTimeout(parent, clock, time.Hour)
	defer cancel()

	cancelParent(cause)
	<-ctx.Done()

	// The timeout falling due afterwards changes nothing.
	close(clock.due)

	assert.Equal(t, context.Canceled, ctx.Err())
	assert.Equal(t, cause, context.Cause(ctx))
}

func TestClockTimeout_CancelHasNoTimeoutCause(t *testing.T) {
	t.Parallel()

	parent, cancelParent := context.WithCancelCause(t.Context())
	defer cancelParent(nil)

	ctx, cancel := clockTimeout(parent, dueClock{due: make(chan time.Time)}, time.Hour)
	cancel()

	assert.Equal(t, context.Canceled, ctx.Err())
	assert.Equal(t, context.Canceled, context.Cause(ctx))
	require.NoError(t, parent.Err())
}
