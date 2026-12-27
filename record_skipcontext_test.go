package pipeline_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordSkipRead is what a condition read of a Record with FromSkipContext.
type recordSkipRead[T any] struct {
	value T
	found bool
	err   error
}

// recordSkipReader returns a condition that reads rec into *got, on every
// attempt, and never skips.
func recordSkipReader[T any](rec pipeline.Record[T], got *[]recordSkipRead[T]) func(*pipeline.SkipContext) (string, bool) {
	return func(c *pipeline.SkipContext) (string, bool) {
		v, found, err := rec.FromSkipContext(c)
		*got = append(*got, recordSkipRead[T]{value: v, found: found, err: err})

		return "", false
	}
}

// recordSkipFailOnce returns a step that fails the first time it runs, and
// passes after.
func recordSkipFailOnce() pipeline.StepFunc {
	failed := false

	return func(context.Context, *pipeline.StepContext) error {
		if failed {
			return nil
		}

		failed = true

		return errors.New("mirror unreachable")
	}
}

// A condition reads a Record that an earlier step stored in the same
// attempt, typed.
func TestRecordFromSkipContext_ReadsWhatThisAttemptRecorded(t *testing.T) {
	t.Parallel()

	prior := pipeline.Record[version]{Step: "p/prepare", Key: "prior"}

	var got []recordSkipRead[version]

	plan := mustPlan(t,
		pipeline.Effect("prepare", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
			return prior.Store(sc, version{Major: 7, Tag: "v7.2"})
		})),

		pipeline.Observe("check", ok()).SkipWhen(recordSkipReader(prior, &got)),
	)

	out := runPlan(t, t.Context(), plan)
	require.NoError(t, out.err)

	require.Len(t, got, 1)
	require.NoError(t, got[0].err)
	assert.True(t, got[0].found)
	assert.Equal(t, version{Major: 7, Tag: "v7.2"}, got[0].value)
}

// On a resume, a condition reads what an earlier attempt recorded, and can
// skip on it: before the step that records it has run, the condition finds
// nothing.
func TestRecordFromSkipContext_ReadsWhatAnEarlierAttemptRecorded(t *testing.T) {
	t.Parallel()

	stopped := pipeline.Record[bool]{Step: "p/node7/stop", Key: "stopped"}

	var got []recordSkipRead[bool]

	read := recordSkipReader(stopped, &got)
	skipped := func(c *pipeline.SkipContext) (string, bool) {
		read(c)

		last := got[len(got)-1]

		return "node7 was stopped", last.err == nil && last.found && last.value
	}

	plan := mustPlan(t,
		pipeline.Group("prechecks", pipeline.Observe("ring", ok())).SkipWhen(skipped),
		pipeline.Group("node7",
			pipeline.Effect("stop", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
				return stopped.Store(sc, true)
			})),

			pipeline.Effect("upgrade", recordSkipFailOnce()),
		),
	)

	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), plan, j)
	require.ErrorContains(t, err, "mirror unreachable")

	rec := &recorder{}

	_, err = pipeline.Run(t.Context(), plan, j, pipeline.WithObservers(rec))
	require.NoError(t, err)

	require.Len(t, got, 2)
	require.NoError(t, got[0].err)
	assert.False(t, got[0].found, "the first attempt had not stopped node7 yet")
	require.NoError(t, got[1].err)
	assert.True(t, got[1].found, "the resume reads what the first attempt recorded")
	assert.True(t, got[1].value)
	assert.Contains(t, trace(rec.all()), "group.finished p/prechecks skipped/condition")
}

// A Step that is no step of the plan is an error matching ErrUnknownPath,
// as it is for Load, and not a value never recorded.
func TestRecordFromSkipContext_RefusesAnUnknownStep(t *testing.T) {
	t.Parallel()

	stopped := pipeline.Record[bool]{Step: "p/node7/halt", Key: "stopped"}

	var got []recordSkipRead[bool]

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("stop", pipeline.StepFunc(nothing)),
		pipeline.Observe("check", ok()).SkipWhen(recordSkipReader(stopped, &got)),
	))
	require.NoError(t, out.err)

	require.Len(t, got, 1)
	require.ErrorIs(t, got[0].err, pipeline.ErrUnknownPath)
	assert.False(t, got[0].found)
}

// A value that does not decode into a T is an error, and comes back as T's
// zero value.
func TestRecordFromSkipContext_ReportsAValueOfAnotherType(t *testing.T) {
	t.Parallel()

	asText := pipeline.Record[string]{Step: "p/prepare", Key: "prior"}
	asVersion := pipeline.Record[version]{Step: "p/prepare", Key: "prior"}

	var got []recordSkipRead[version]

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("prepare", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
			return asText.Store(sc, "v7.2")
		})),

		pipeline.Observe("check", ok()).SkipWhen(recordSkipReader(asVersion, &got)),
	))
	require.NoError(t, out.err)

	require.Len(t, got, 1)
	require.ErrorContains(t, got[0].err, `decode recorded p/prepare "prior"`)
	assert.True(t, got[0].found, "there was a value, of another type")
	assert.Zero(t, got[0].value)
}

// An empty Key is an error, as it is from every other method.
func TestRecordFromSkipContext_RefusesAnEmptyKey(t *testing.T) {
	t.Parallel()

	var got []recordSkipRead[bool]

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("stop", pipeline.StepFunc(nothing)),
		pipeline.Observe("check", ok()).SkipWhen(recordSkipReader(pipeline.Record[bool]{Step: "p/stop"}, &got)),
	))
	require.NoError(t, out.err)

	require.Len(t, got, 1)
	require.ErrorContains(t, got[0].err, "record key is empty")
}

// A private Record read by a step's condition is that step's own value, as
// earlier attempts left it: the condition is asked before the step starts.
func TestRecordFromSkipContext_PrivateIsTheStepsOwn(t *testing.T) {
	t.Parallel()

	baseline := pipeline.Record[int]{Key: "baseline"}

	var got []recordSkipRead[int]

	probes := 0

	plan := mustPlan(t,
		pipeline.Observe("probe", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
			probes++

			return baseline.Store(sc, 40+probes)
		})).
			SkipWhen(recordSkipReader(baseline, &got)),
		pipeline.Effect("upgrade", recordSkipFailOnce()),
	)

	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), plan, j)
	require.ErrorContains(t, err, "mirror unreachable")

	_, err = pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)

	require.Len(t, got, 2)
	require.NoError(t, got[0].err)
	assert.False(t, got[0].found, "the probe had recorded nothing before its first run")
	require.NoError(t, got[1].err)
	assert.True(t, got[1].found)
	assert.Equal(t, 41, got[1].value, "the resume reads what the probe recorded in the first attempt")
}

// A group records nothing, so a private Record read by a group's condition
// is an error matching ErrUnknownPath, which says why.
func TestRecordFromSkipContext_PrivateRefusesAGroup(t *testing.T) {
	t.Parallel()

	baseline := pipeline.Record[int]{Key: "baseline"}

	var got []recordSkipRead[int]

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Group("checks", pipeline.Observe("ring", ok())).SkipWhen(recordSkipReader(baseline, &got)),
	))
	require.NoError(t, out.err)

	require.Len(t, got, 1)
	require.ErrorIs(t, got[0].err, pipeline.ErrUnknownPath)
	require.ErrorContains(t, got[0].err, `record "baseline" has no step, and p/checks is a group`)
}

// A zero SkipContext belongs to no run, so it reads no Record, private or
// not.
func TestRecordFromSkipContext_AZeroSkipContextReadsNothing(t *testing.T) {
	t.Parallel()

	var c pipeline.SkipContext

	for _, rec := range []pipeline.Record[string]{
		{Step: "p/backup", Key: "archive"},
		{Key: "archive"},
	} {
		v, found, err := rec.FromSkipContext(&c)
		require.Error(t, err)
		assert.False(t, found)
		assert.Empty(t, v)
	}
}
