package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// callLog is what a test's steps and hooks did, in order.
type callLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *callLog) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.lines = append(l.lines, line)
}

func (l *callLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]string(nil), l.lines...)
}

// loggedFuncs is a step that logs each call of its functions, with a Check
// that finds the work not done, and an Undo, only if asked for.
func loggedFuncs(log *callLog, withCheck, withUndo bool) pipeline.Step {
	f := pipeline.StepFuncs{
		Run: func(context.Context, *pipeline.StepContext) error {
			log.add("run")

			return nil
		},
	}

	if withCheck {
		f.Check = func(context.Context, *pipeline.StepContext) (bool, error) {
			log.add("check")

			return false, nil
		}
	}

	if withUndo {
		f.Undo = func(context.Context, *pipeline.StepContext) error {
			log.add("undo")

			return nil
		}
	}

	return f.Step()
}

// loggedHooks returns hooks that log, under name, before and after calling
// next, with only the hooks asked for set.
func loggedHooks(log *callLog, name string, run, check, undo bool) pipeline.StepHooks {
	var h pipeline.StepHooks

	if run {
		h.Run = func(ctx context.Context, s *pipeline.StepContext, next pipeline.StepFunc) error {
			log.add(name + " run before")

			err := next(ctx, s)
			log.add(fmt.Sprintf("%s run after: %v", name, err))

			return err
		}
	}

	if check {
		h.Check = func(ctx context.Context, s *pipeline.StepContext,
			next func(context.Context, *pipeline.StepContext) (bool, error),
		) (bool, error) {
			log.add(name + " check before")

			done, err := next(ctx, s)
			log.add(fmt.Sprintf("%s check after: %v %v", name, done, err))

			return done, err
		}
	}

	if undo {
		h.Undo = func(ctx context.Context, s *pipeline.StepContext, next pipeline.StepFunc) error {
			log.add(name + " undo before")

			err := next(ctx, s)
			log.add(fmt.Sprintf("%s undo after: %v", name, err))

			return err
		}
	}

	return h
}

// Every kind of inner step, wrapped with every set of hooks, has exactly the
// inner step's methods, and each hook is called around the inner method, with
// it as next, only if the hook is set and the inner step has that method.
func TestWrapWith_KeepsTheInnerStepsMethodsWhateverTheHooks(t *testing.T) {
	t.Parallel()

	for _, check := range []bool{false, true} {
		for _, undo := range []bool{false, true} {
			for _, hooks := range []struct{ run, check, undo bool }{
				{},
				{run: true},
				{check: true},
				{undo: true},
				{run: true, check: true},
				{run: true, undo: true},
				{check: true, undo: true},
				{run: true, check: true, undo: true},
			} {
				name := fmt.Sprintf("inner check=%v undo=%v, hooks %+v", check, undo, hooks)

				t.Run(name, func(t *testing.T) {
					t.Parallel()

					log := &callLog{}
					step := pipeline.WrapWith(loggedFuncs(log, check, undo),
						loggedHooks(log, "hook", hooks.run, hooks.check, hooks.undo))

					_, isChecker := step.(pipeline.Checker)
					_, isUndoer := step.(pipeline.Undoer)

					assert.Equal(t, check, isChecker)
					assert.Equal(t, undo, isUndoer)

					plan := mustPlan(t, pipeline.Effect("a", step))
					spec := plan.Spec().Children[0]
					assert.Equal(t, check, spec.Check)
					assert.Equal(t, undo, spec.Undo)

					described := note(t, plan)
					assert.Equal(t, check, strings.Contains(described, "check"), "Describe: %q", described)
					assert.Equal(t, undo, strings.Contains(described, "undo"), "Describe: %q", described)

					j := pipeline.MemoryJournal()
					_, err := pipeline.Run(t.Context(), plan, j)
					require.NoError(t, err)

					_, err = pipeline.Rollback(t.Context(), plan, j)
					require.NoError(t, err)

					var want []string

					if check {
						want = append(want, aroundInner(hooks.check, "check", "false <nil>")...)
					}

					want = append(want, aroundInner(hooks.run, "run", "<nil>")...)

					if undo {
						want = append(want, aroundInner(hooks.undo, "undo", "<nil>")...)
					}

					assert.Equal(t, want, log.all())
				})
			}
		}
	}
}

// aroundInner is what a callLog holds for a call of the inner step's method,
// wrapped by a hook if hooked: the hook's lines either side of it.
func aroundInner(hooked bool, method, result string) []string {
	if !hooked {
		return []string{method}
	}

	return []string{
		"hook " + method + " before",
		method,
		"hook " + method + " after: " + result,
	}
}

func TestWrapWith_HooksDecideWhatTheStepReturns(t *testing.T) {
	t.Parallel()

	unreachable := errors.New("host unreachable")
	explained := errors.New("can't tell whether the config is written")
	undoFailed := errors.New("undo failed")

	t.Run("check explains an error", func(t *testing.T) {
		t.Parallel()

		inner := pipeline.StepFuncs{
			Run: nothing,
			Check: func(context.Context, *pipeline.StepContext) (bool, error) {
				return false, unreachable
			},
		}.Step()

		step := pipeline.WrapWith(inner, pipeline.StepHooks{
			Check: func(ctx context.Context, s *pipeline.StepContext,
				next func(context.Context, *pipeline.StepContext) (bool, error),
			) (bool, error) {
				done, err := next(ctx, s)
				if err != nil {
					return false, fmt.Errorf("%w: %w", explained, err)
				}

				return done, nil
			},
		})

		out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", step)))
		require.ErrorIs(t, out.err, explained)
		require.ErrorIs(t, out.err, unreachable)
		assert.Equal(t, pipeline.StatusFailed, out.state.Element("p/a").Status)
	})

	t.Run("check finds the work done without asking", func(t *testing.T) {
		t.Parallel()

		log := &callLog{}
		step := pipeline.WrapWith(loggedFuncs(log, true, false), pipeline.StepHooks{
			Check: func(context.Context, *pipeline.StepContext,
				func(context.Context, *pipeline.StepContext) (bool, error),
			) (bool, error) {
				return true, nil
			},
		})

		out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", step)))
		require.NoError(t, out.err)
		assert.Equal(t, pipeline.StatusSkipped, out.state.Element("p/a").Status)
		assert.Empty(t, log.all())
	})

	t.Run("undo fails", func(t *testing.T) {
		t.Parallel()

		log := &callLog{}
		step := pipeline.WrapWith(loggedFuncs(log, false, true), pipeline.StepHooks{
			Undo: func(ctx context.Context, s *pipeline.StepContext, next pipeline.StepFunc) error {
				return errors.Join(next(ctx, s), undoFailed)
			},
		})

		plan := mustPlan(t, pipeline.Effect("a", step))
		j := pipeline.MemoryJournal()

		_, err := pipeline.Run(t.Context(), plan, j)
		require.NoError(t, err)

		_, err = pipeline.Rollback(t.Context(), plan, j)
		require.ErrorIs(t, err, undoFailed)
		assert.Equal(t, []string{"run", "undo"}, log.all())
	})
}

// A hook for a method the inner step hasn't got neither adds the method nor
// has the plan refuse the step, so one StepHooks can wrap any step.
func TestWrapWith_AHookForAMissingMethodAddsNothing(t *testing.T) {
	t.Parallel()

	log := &callLog{}
	hooks := loggedHooks(log, "hook", true, true, true)

	// An observe step may not have a Check or an Undo: it has neither.
	_, err := pipeline.NewPlan("p", pipeline.Observe("a", pipeline.WrapWith(noop(), hooks)))
	require.NoError(t, err)

	// A strict rollback finds no Undo on a step whose inner step has none.
	plan := mustPlan(t, pipeline.Effect("a", pipeline.WrapWith(loggedFuncs(log, false, false), hooks)))
	j := pipeline.MemoryJournal()

	_, err = pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)

	_, err = pipeline.Rollback(t.Context(), plan, j, pipeline.WithStrictUndo())
	require.ErrorIs(t, err, pipeline.ErrNoUndo)
	assert.Equal(t, []string{"hook run before", "run", "hook run after: <nil>"}, log.all())
}

// A strict rollback undoes a wrapped step whose inner step has an Undo, through
// the hook.
func TestWrapWith_StrictRollbackUndoesThroughTheHook(t *testing.T) {
	t.Parallel()

	log := &callLog{}
	plan := mustPlan(t, pipeline.Effect("a",
		pipeline.WrapWith(loggedFuncs(log, false, true), loggedHooks(log, "hook", false, false, true))))
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)

	_, err = pipeline.Rollback(t.Context(), plan, j, pipeline.WithStrictUndo())
	require.NoError(t, err)
	assert.Equal(t, []string{"run", "hook undo before", "undo", "hook undo after: <nil>"}, log.all())
}

// Hooks nest: the outer wrapper's hook is called first, with the inner
// wrapper's method as next.
func TestWrapWith_Nests(t *testing.T) {
	t.Parallel()

	log := &callLog{}
	inner := pipeline.WrapWith(loggedFuncs(log, true, true), loggedHooks(log, "inner", true, true, true))
	outer := pipeline.WrapWith(pipeline.Wrap(inner, passOn), loggedHooks(log, "outer", true, true, true))

	plan := mustPlan(t, pipeline.Effect("a", outer))
	assert.Contains(t, note(t, plan), "a (effect, check, undo)")

	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)

	_, err = pipeline.Rollback(t.Context(), plan, j)
	require.NoError(t, err)

	want := make([]string, 0, 15)

	for _, method := range []struct{ name, result string }{
		{"check", "false <nil>"}, {"run", "<nil>"}, {"undo", "<nil>"},
	} {
		want = append(want,
			"outer "+method.name+" before",
			"inner "+method.name+" before",
			method.name,
			"inner "+method.name+" after: "+method.result,
			"outer "+method.name+" after: "+method.result,
		)
	}

	assert.Equal(t, want, log.all())
}

func TestWrapWith_NilInnerIsRefused(t *testing.T) {
	t.Parallel()

	var nilStep *reversible

	for name, step := range map[string]pipeline.Step{
		"nil":            pipeline.WrapWith(nil, pipeline.StepHooks{}),
		"nil with hooks": pipeline.WrapWith(nil, loggedHooks(&callLog{}, "hook", true, true, true)),
		"typed nil":      pipeline.WrapWith(nilStep, pipeline.StepHooks{}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			assert.Nil(t, step)

			_, err := pipeline.NewPlan("p", pipeline.Effect("a", step))
			require.ErrorContains(t, err, "p/a: step is nil")
		})
	}
}

// A wrapper around a step that NewPlan refuses is refused too, through any
// number of wrappers of either kind, but WrapWith with no Run hook is not a
// step with no Run.
func TestWrapWith_InvalidInnerIsRefused(t *testing.T) {
	t.Parallel()

	undo := func(context.Context, *pipeline.StepContext) error { return nil }
	hooks := loggedHooks(&callLog{}, "hook", true, true, true)

	for name, step := range map[string]pipeline.Step{
		"funcs with no run":          pipeline.WrapWith(pipeline.StepFuncs{Undo: undo}.Step(), hooks),
		"no run hooks":               pipeline.WrapWith(pipeline.StepFuncs{}.Step(), pipeline.StepHooks{}),
		"wrap with no run":           pipeline.WrapWith(pipeline.Wrap(noop(), nil), hooks),
		"wrap of a wrapwith":         pipeline.Wrap(pipeline.WrapWith(pipeline.StepFuncs{}.Step(), hooks), passOn),
		"wrapwith of a wrapwith":     pipeline.WrapWith(pipeline.WrapWith(pipeline.StepFuncs{}.Step(), hooks), hooks),
		"wrapwith of a wrap of none": pipeline.WrapWith(pipeline.Wrap(pipeline.StepFuncs{}.Step(), passOn), hooks),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := pipeline.NewPlan("p", pipeline.Effect("a", step))
			require.ErrorContains(t, err, "p/a: step has no Run function")
		})
	}

	_, err := pipeline.NewPlan("p", pipeline.Effect("a", pipeline.WrapWith(noop(), pipeline.StepHooks{})))
	require.NoError(t, err, "a nil Run hook calls the inner step's Run")
}

// A wrapper writes the step's messages, which a hook adds around the inner
// step's Undo as well as its Run.
func TestWrapWith_WorksWithPipelinetest(t *testing.T) {
	t.Parallel()

	hooks := pipeline.StepHooks{
		Run: func(ctx context.Context, s *pipeline.StepContext, next pipeline.StepFunc) error {
			s.Info("running")

			return next(ctx, s)
		},
		Undo: func(ctx context.Context, s *pipeline.StepContext, next pipeline.StepFunc) error {
			s.Info("undoing")

			return next(ctx, s)
		},
	}

	f := &fakeFile{}
	run := pipelinetest.RunStep(t, pipeline.Effect("write", pipeline.WrapWith(fileFuncs(f).Step(), hooks)))
	require.NoError(t, run.Err)
	assert.True(t, f.exists.Load())
	assert.Contains(t, messageTexts(run.Events()), "running")

	f = &fakeFile{}
	undo := pipelinetest.RunUndo(t, pipeline.Effect("write", pipeline.WrapWith(fileFuncs(f).Step(), hooks)))
	require.NoError(t, undo.Err)
	assert.False(t, f.exists.Load())
	assert.Contains(t, messageTexts(undo.Events()), "undoing")
}

// messageTexts returns the text of the messages among events.
func messageTexts(events []pipeline.Event) []string {
	var out []string

	for _, e := range events {
		if e.Kind == pipeline.EventMessage {
			out = append(out, e.Message)
		}
	}

	return out
}

// WrapWith adds something around a step's Check and Undo as well as its
// Run: here, an explanation of an error from Check, and a message before
// Undo. The wrapped step has the same Check and Undo as the inner one.
func ExampleWrapWith() {
	unreachable := errors.New("connection refused")

	inner := pipeline.StepFuncs{
		Run: nothing,
		Check: func(context.Context, *pipeline.StepContext) (bool, error) {
			return false, unreachable
		},
	}.Step()

	explained := pipeline.WrapWith(inner, pipeline.StepHooks{
		Check: func(ctx context.Context, sc *pipeline.StepContext,
			next func(context.Context, *pipeline.StepContext) (bool, error),
		) (bool, error) {
			done, err := next(ctx, sc)
			if err != nil {
				return false, fmt.Errorf("couldn't tell whether it was done, so changed nothing: %w", err)
			}

			return done, nil
		},
		Undo: func(ctx context.Context, sc *pipeline.StepContext, next pipeline.StepFunc) error {
			sc.Info("never called: the inner step has no Undo")

			return next(ctx, sc)
		},
	})

	plan, err := pipeline.NewPlan("enrol", pipeline.Effect("register", explained))
	if err != nil {
		fmt.Println(err)

		return
	}

	fmt.Print(pipeline.Describe(plan))

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal())
	fmt.Println("error:", err)

	// Output:
	// enrol
	// └── register (effect, check)
	// error: enrol/register: couldn't tell whether it was done, so changed nothing: connection refused
}
