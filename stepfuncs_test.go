package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// funcCalls counts the calls that a StepFuncs step's functions get.
type funcCalls struct{ run, check, undo atomic.Int32 }

// funcs returns a StepFuncs that counts its funcCalls, with a Check that reports
// done, and an Undo, only if asked for.
func (c *funcCalls) funcs(withCheck, done, withUndo bool) pipeline.StepFuncs {
	f := pipeline.StepFuncs{
		Run: func(context.Context, *pipeline.StepContext) error {
			c.run.Add(1)

			return nil
		},
	}

	if withCheck {
		f.Check = func(context.Context, *pipeline.StepContext) (bool, error) {
			c.check.Add(1)

			return done, nil
		}
	}

	if withUndo {
		f.Undo = func(context.Context, *pipeline.StepContext) error {
			c.undo.Add(1)

			return nil
		}
	}

	return f
}

// once is the number of calls a function gets in one run if it is set.
func once(set bool) int32 {
	if set {
		return 1
	}

	return 0
}

// note returns the notes Describe gives a plan's only step.
func note(t *testing.T, plan *pipeline.Plan) string {
	t.Helper()

	lines := strings.Split(strings.TrimSpace(pipeline.Describe(plan)), "\n")
	require.Len(t, lines, 2)

	return lines[1]
}

func TestStepFuncs_HasOnlyTheFunctionsGiven(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name            string
		check, undo     bool
		wantInDescribed []string
	}{
		{name: "run only"},
		{name: "check", check: true, wantInDescribed: []string{"check"}},
		{name: "undo", undo: true, wantInDescribed: []string{"undo"}},
		{name: "check and undo", check: true, undo: true, wantInDescribed: []string{"check", "undo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := &funcCalls{}
			step := c.funcs(tc.check, false, tc.undo).Step()

			_, isChecker := step.(pipeline.Checker)
			_, isUndoer := step.(pipeline.Undoer)

			assert.Equal(t, tc.check, isChecker)
			assert.Equal(t, tc.undo, isUndoer)

			plan := mustPlan(t, pipeline.Effect("a", step))
			spec := plan.Spec().Children[0]
			assert.Equal(t, tc.check, spec.Check)
			assert.Equal(t, tc.undo, spec.Undo)

			described := note(t, plan)
			for _, word := range []string{"check", "undo"} {
				assert.Equal(t, strings.Contains(strings.Join(tc.wantInDescribed, " "), word),
					strings.Contains(described, word), "Describe: %q", described)
			}

			j := pipeline.MemoryJournal()
			_, err := pipeline.Run(t.Context(), plan, j)
			require.NoError(t, err)
			assert.EqualValues(t, 1, c.run.Load())
			assert.Equal(t, once(tc.check), c.check.Load())

			_, err = pipeline.Rollback(t.Context(), plan, j)
			require.NoError(t, err)
			assert.Equal(t, once(tc.undo), c.undo.Load())
		})
	}
}

func TestStepFuncs_CheckThatFindsTheWorkDoneSkipsRun(t *testing.T) {
	t.Parallel()

	c := &funcCalls{}
	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", c.funcs(true, true, true).Step())))
	require.NoError(t, out.err)
	assert.EqualValues(t, 1, c.check.Load())
	assert.EqualValues(t, 0, c.run.Load())
	assert.Equal(t, pipeline.StatusSkipped, out.state.Element("p/a").Status)
}

func TestStepFuncs_ObserveStepWithCheckIsRefused(t *testing.T) {
	t.Parallel()

	c := &funcCalls{}

	_, err := pipeline.NewPlan("p", pipeline.Observe("a", c.funcs(true, false, false).Step()))
	require.ErrorContains(t, err, "p/a: an observe step may not have Check or Undo")

	_, err = pipeline.NewPlan("p", pipeline.Observe("a", c.funcs(false, false, false).Step()))
	require.NoError(t, err)
}

func TestStepFuncs_NoRunIsRefused(t *testing.T) {
	t.Parallel()

	undo := func(context.Context, *pipeline.StepContext) error { return nil }

	for name, step := range map[string]pipeline.Step{
		"empty":                      pipeline.StepFuncs{}.Step(),
		"undo only":                  pipeline.StepFuncs{Undo: undo}.Step(),
		"wrap no run":                pipeline.Wrap(noop(), nil),
		"wrap of a step with no run": pipeline.Wrap(pipeline.StepFuncs{Undo: undo}.Step(), passOn),
		"wrap of a wrap of a step with no run": pipeline.Wrap(
			pipeline.Wrap(pipeline.StepFuncs{}.Step(), passOn), passOn),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := pipeline.NewPlan("p", pipeline.Effect("a", step))
			require.ErrorContains(t, err, "p/a: step has no Run function")
		})
	}
}

// passOn is a wrapper that only calls the step it wraps.
func passOn(ctx context.Context, s *pipeline.StepContext, next pipeline.StepFunc) error {
	return next(ctx, s)
}

func TestWrap_NilInnerIsRefused(t *testing.T) {
	t.Parallel()

	wrapped := pipeline.Wrap(nil, func(ctx context.Context, s *pipeline.StepContext, next pipeline.StepFunc) error {
		return next(ctx, s)
	})

	_, err := pipeline.NewPlan("p", pipeline.Effect("a", wrapped))
	require.ErrorContains(t, err, "p/a: step is nil")
}

// around wraps a step, noting what happens before and after its Run.
func around(inner pipeline.Step, log *[]string) pipeline.Step {
	return pipeline.Wrap(inner, func(ctx context.Context, s *pipeline.StepContext, next pipeline.StepFunc) error {
		*log = append(*log, "before")
		err := next(ctx, s)
		*log = append(*log, fmt.Sprintf("after: %v", err))

		return err
	})
}

func TestWrap_KeepsTheInnerStepsCheckAndUndo(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		inner       pipeline.Step
		check, undo bool
	}{
		{name: "neither", inner: noop()},
		{name: "check", inner: checked{}, check: true},
		{name: "check and undo", inner: reversible{}, check: true, undo: true},
		{name: "undo from funcs", inner: (&funcCalls{}).funcs(false, false, true).Step(), undo: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var log []string

			step := around(tc.inner, &log)

			_, isChecker := step.(pipeline.Checker)
			_, isUndoer := step.(pipeline.Undoer)

			assert.Equal(t, tc.check, isChecker)
			assert.Equal(t, tc.undo, isUndoer)

			plan := mustPlan(t, pipeline.Effect("a", step))
			spec := plan.Spec().Children[0]
			assert.Equal(t, tc.check, spec.Check)
			assert.Equal(t, tc.undo, spec.Undo)

			out := runPlan(t, t.Context(), plan)
			require.NoError(t, out.err)
			assert.Equal(t, []string{"before", "after: <nil>"}, log)
		})
	}
}

func TestWrap_CallsInnerCheckAndUndoButWrapsOnlyRun(t *testing.T) {
	t.Parallel()

	c := &funcCalls{}

	var log []string

	plan := mustPlan(t, pipeline.Effect("a", around(c.funcs(true, false, true).Step(), &log)))
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)

	_, err = pipeline.Rollback(t.Context(), plan, j)
	require.NoError(t, err)

	assert.EqualValues(t, 1, c.check.Load())
	assert.EqualValues(t, 1, c.run.Load())
	assert.EqualValues(t, 1, c.undo.Load())
	assert.Equal(t, []string{"before", "after: <nil>"}, log)
}

func TestWrap_WrapperDecidesWhetherInnerRuns(t *testing.T) {
	t.Parallel()

	c := &funcCalls{}
	refused := errors.New("not allowed")

	step := pipeline.Wrap(c.funcs(false, false, false).Step(),
		func(context.Context, *pipeline.StepContext, pipeline.StepFunc) error { return refused })

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", step)))
	require.ErrorIs(t, out.err, refused)
	assert.EqualValues(t, 0, c.run.Load())
}

// fakeFile is a system for the pipelinetest helpers: one file that may exist.
type fakeFile struct{ exists atomic.Bool }

// fileFuncs writes and removes a fakeFile.
func fileFuncs(f *fakeFile) pipeline.StepFuncs {
	return pipeline.StepFuncs{
		Run: func(context.Context, *pipeline.StepContext) error {
			f.exists.Store(true)

			return nil
		},
		Check: func(context.Context, *pipeline.StepContext) (bool, error) {
			return f.exists.Load(), nil
		},
		Undo: func(context.Context, *pipeline.StepContext) error {
			f.exists.Store(false)

			return nil
		},
	}
}

func TestStepFuncsAndWrap_WorkWithPipelinetest(t *testing.T) {
	t.Parallel()

	steps := map[string]func(*fakeFile) pipeline.Step{
		"funcs": func(f *fakeFile) pipeline.Step { return fileFuncs(f).Step() },
		"wrap": func(f *fakeFile) pipeline.Step {
			return pipeline.Wrap(fileFuncs(f).Step(),
				func(ctx context.Context, s *pipeline.StepContext, next pipeline.StepFunc) error {
					s.Info("wrapped")

					return next(ctx, s)
				})
		},
	}

	for name, build := range steps {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeFile{}
			run := pipelinetest.RunStep(t, pipeline.Effect("write", build(f)))
			require.NoError(t, run.Err)
			assert.True(t, f.exists.Load())

			f = &fakeFile{}
			undo := pipelinetest.RunUndo(t, pipeline.Effect("write", build(f)))
			require.NoError(t, undo.Err)
			assert.False(t, f.exists.Load())

			newSystem := func(*testing.T) *fakeFile { return &fakeFile{} }
			newStep := func(f *fakeFile) pipeline.StepNode { return pipeline.Effect("write", build(f)) }

			pipelinetest.CheckIdempotent(t, newSystem, newStep)
			pipelinetest.CheckUndoIdempotent(t, newSystem, newStep)
		})
	}
}

// A step can be built from closures. It has a Check, or an Undo, only if
// that function is set.
func ExampleStepFuncs() {
	disk := map[string]string{}

	write := pipeline.StepFuncs{
		Run: func(_ context.Context, sc *pipeline.StepContext) error {
			sc.Info("writing app.conf")

			disk["app.conf"] = "port = 8080"

			return nil
		},
		Check: func(context.Context, *pipeline.StepContext) (bool, error) {
			_, ok := disk["app.conf"]

			return ok, nil
		},
	}

	plan, err := pipeline.NewPlan("configure", pipeline.Effect("app.conf", write.Step()))
	if err != nil {
		fmt.Println(err)

		return
	}

	fmt.Print(pipeline.Describe(plan))

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(), shown()...)
	fmt.Println("error:", err)

	// Output:
	// configure
	// └── app.conf (effect, check)
	// ▶ configure
	//     │ app.conf: [INFO] writing app.conf
	//   ✓ app.conf
	// ✓ configure passed
	// error: <nil>
}

// Wrap adds something around a step's Run, here a message before and after
// it. The wrapped step keeps the inner one's Check and Undo.
func ExampleWrap() {
	disk := map[string]string{}

	logged := func(inner pipeline.Step) pipeline.Step {
		return pipeline.Wrap(inner, func(ctx context.Context, sc *pipeline.StepContext, next pipeline.StepFunc) error {
			sc.Info("starting")

			err := next(ctx, sc)
			sc.Info(fmt.Sprintf("finished: %v", err))

			return err
		})
	}

	plan, err := pipeline.NewPlan("publish",
		pipeline.Effect("index.html", logged(file{disk, "index.html", "<h1>hello</h1>"})),
	)
	if err != nil {
		fmt.Println(err)

		return
	}

	fmt.Print(pipeline.Describe(plan))

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(), shown()...)
	fmt.Println("error:", err)

	// Output:
	// publish
	// └── index.html (effect, check, undo)
	// ▶ publish
	//     │ index.html: [INFO] starting
	//     │ index.html: [INFO] writing index.html
	//     │ index.html: [INFO] finished: <nil>
	//   ✓ index.html
	// ✓ publish passed
	// error: <nil>
}
