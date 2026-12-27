package pipeline_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The shorthands build the same step as the long form: the same kind, the
// same plan, and the same function run.
func TestStepFuncShorthands_AreTheLongForm(t *testing.T) {
	t.Parallel()

	run := func(context.Context, *pipeline.StepContext) error { return nil }

	short := mustPlan(t,
		pipeline.Effect("effect", pipeline.StepFunc(run)),
		pipeline.Ensure("ensure", pipeline.StepFunc(run)),
		pipeline.Observe("observe", pipeline.StepFunc(run)),
	)
	long := mustPlan(t,
		pipeline.Effect("effect", pipeline.StepFunc(run)),
		pipeline.Ensure("ensure", pipeline.StepFunc(run)),
		pipeline.Observe("observe", pipeline.StepFunc(run)),
	)

	assert.Equal(t, long.Spec(), short.Spec())
	assert.Equal(t, long.Fingerprint(), short.Fingerprint())
	assert.Equal(t, cli.Describe(long.Spec()), cli.Describe(short.Spec()))
}

func TestStepFuncShorthands_RunTheFunction(t *testing.T) {
	t.Parallel()

	var ran []string

	step := func(_ context.Context, s *pipeline.StepContext) error {
		ran = append(ran, s.Path())

		return nil
	}

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("effect", pipeline.StepFunc(step)),
		pipeline.Ensure("ensure", pipeline.StepFunc(step)),
		pipeline.Observe("observe", pipeline.StepFunc(step)),
	))

	require.NoError(t, out.err)
	assert.Equal(t, []string{"p/effect", "p/ensure", "p/observe"}, ran)
}

func TestStepFuncShorthands_RefuseANilFunction(t *testing.T) {
	t.Parallel()

	_, err := pipeline.NewPlan("p",
		pipeline.Effect("effect", pipeline.StepFunc(nil)),
		pipeline.Ensure("ensure", pipeline.StepFunc(nil)),
		pipeline.Observe("observe", pipeline.StepFunc(nil)),
	)

	require.ErrorContains(t, err, "p/effect: step is nil")
	require.ErrorContains(t, err, "p/ensure: step is nil")
	assert.ErrorContains(t, err, "p/observe: step is nil")
}

// Load reads what the step itself recorded, in an earlier attempt as well as
// in this one.
func TestRecord_LoadReadsTheStepsOwnValue(t *testing.T) {
	t.Parallel()

	type progress struct {
		Done int `json:"done"`
	}

	var (
		loaded []progress
		found  []bool
	)

	fails := true
	plan := mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
		var p progress

		ok, err := getValue(s, "", "progress", &p)
		if err != nil {
			return err
		}

		loaded, found = append(loaded, p), append(found, ok)

		if err := putValue(s, "progress", progress{Done: p.Done + 1}); err != nil {
			return err
		}

		if fails {
			return errors.New("boom")
		}

		return nil
	})))
	j := pipeline.MemoryJournal()

	out := resumeOn(t, j, plan)
	require.ErrorContains(t, out.err, "boom")

	fails = false
	out = resumeOn(t, j, plan)

	require.NoError(t, out.err)
	assert.Equal(t, []bool{false, true}, found, "nothing on the first attempt, the first attempt's value on the second")
	assert.Equal(t, []progress{{Done: 0}, {Done: 1}}, loaded)
}

func TestRecord_LoadReportsAValueItCannotDecode(t *testing.T) {
	t.Parallel()

	var (
		found bool
		err   error
	)

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
		if rerr := putValue(s, "count", "three"); rerr != nil {
			return rerr
		}

		var n int

		found, err = getValue(s, "", "count", &n)

		return nil
	}))))

	require.NoError(t, out.err)
	assert.True(t, found, "there is a value, of the wrong type")
	require.Error(t, err)
	assert.ErrorContains(t, err, `pipeline: decode recorded p/a "count"`)
}

func TestRecord_LoadAfterTheStepReturned(t *testing.T) {
	t.Parallel()

	var s pipeline.StepContext

	found, err := getValue(&s, "", "k", new(int))
	assert.False(t, found)
	require.ErrorIs(t, err, pipeline.ErrStepReturned)
}

// Recorded refuses a path that is not a step of the plan, so a mistyped path
// is not taken for a value not recorded yet.
func TestRecord_LoadRefusesAPathOutsideThePlan(t *testing.T) {
	t.Parallel()

	paths := map[string]string{
		"a mistyped step": "p/bakup",
		"another plan":    "q/backup",
		"a group":         "p/g",
		"the plan":        "p",
	}

	for name, path := range paths {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				found bool
				err   error
			)

			out := runPlan(t, t.Context(), mustPlan(t,
				pipeline.Effect("backup", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
					return putValue(s, "dir", "/var/backups/42")
				})),

				pipeline.Group("g",
					pipeline.Effect("restore", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
						var dir string

						found, err = getValue(s, path, "dir", &dir)

						return err
					})),
				),
			))

			assert.False(t, found)
			require.ErrorIs(t, err, pipeline.ErrUnknownPath)
			require.ErrorIs(t, out.err, pipeline.ErrUnknownPath, "the step fails with it")
			assert.ErrorContains(t, err, "pipeline: no step in the plan has the path: "+path)
		})
	}
}

// A step of the plan that has recorded nothing under the key, or has not run
// yet, reads as not found, without an error.
func TestRecord_LoadReadsAStepInThePlan(t *testing.T) {
	t.Parallel()

	type read struct {
		found bool
		value string
		err   error
	}

	var got []read

	readAt := func(s *pipeline.StepContext, path, key string) {
		var v string

		found, err := getValue(s, path, key, &v)
		got = append(got, read{found: found, value: v, err: err})
	}

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Effect("backup", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
			return putValue(s, "dir", "/var/backups/42")
		})),

		pipeline.Effect("restore", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
			readAt(s, "p/backup", "dir")
			readAt(s, "p/backup", "nope")
			readAt(s, "p/later", "dir")

			return nil
		})),

		pipeline.Effect("later", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return nil })),
	))

	require.NoError(t, out.err)
	assert.Equal(t, []read{
		{found: true, value: "/var/backups/42"},
		{},
		{},
	}, got)
}

// A failure handler is a step of the plan, so a value it records can be read.
func TestRecord_LoadReadsAFailureHandler(t *testing.T) {
	t.Parallel()

	var (
		found bool
		err   error
	)

	plan, perr := pipeline.NewPlanFromGroup(pipeline.Group("p",
		pipeline.Group("g",
			pipeline.Effect("fails", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return errors.New("boom") })),
		).OnFailure(pipeline.Effect("cleanup", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
			return putValue(s, "cleaned", true)
		}))),
		pipeline.Effect("after", pipeline.StepFunc(func(_ context.Context, s *pipeline.StepContext) error {
			var cleaned bool

			found, err = getValue(s, "p/g/cleanup", "cleaned", &cleaned)

			return err
		})),
	).ContinueOnError())
	require.NoError(t, perr)

	out := runPlan(t, t.Context(), plan)

	require.ErrorContains(t, out.err, "boom")
	require.NoError(t, err)
	assert.True(t, found)
}
