package pipeline_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/plain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// warn11Tries is a step whose Run records, on each try, the warnings that
// try is given, and fails while the try is before passOn. Its Check records
// checked, if set, and finds the work done from the try doneOn, if set.
type warn11Tries struct {
	tries   *int
	said    map[int][]string
	passOn  int
	checked string
	doneOn  int
}

func (w warn11Tries) Check(_ context.Context, s *pipeline.StepContext) (bool, error) {
	*w.tries++

	if w.checked != "" {
		if err := s.RecordWarning(w.checked); err != nil {
			return false, err
		}
	}

	return w.doneOn > 0 && *w.tries >= w.doneOn, nil
}

func (w warn11Tries) Run(_ context.Context, s *pipeline.StepContext) error {
	for _, msg := range w.said[*w.tries] {
		if err := s.RecordWarning(msg); err != nil {
			return err
		}
	}

	if *w.tries < w.passOn {
		return errors.New("boom")
	}

	return nil
}

// warn11Plan is a plan of one step, p/a, tried three times without a wait.
func warn11Plan(t *testing.T, step warn11Tries) *pipeline.Plan {
	t.Helper()

	return mustPlan(t, pipeline.Effect("a", step).Tries(3, 0))
}

// What a try that failed recorded no longer stands once the next try calls
// Run: that try says afresh what is wrong. The state and the attempt's
// closing list agree.
func TestRecordWarning_ATryThatFailedLeavesNoneOnceTheNextRuns(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		step warn11Tries
		want []string
	}{
		"a failed try warned, and the next passed with none": {
			step: warn11Tries{said: map[int][]string{1: {"the mirror is slow"}}, passOn: 2},
		},
		"every try said the same": {
			step: warn11Tries{said: map[int][]string{
				1: {"the mirror is slow"}, 2: {"the mirror is slow"}, 3: {"the mirror is slow"},
			}, passOn: 3},
			want: []string{"p/a: the mirror is slow"},
		},
		"the try that passed warned": {
			step: warn11Tries{said: map[int][]string{1: {"the mirror timed out"}, 2: {"the mirror is slow"}}, passOn: 2},
			want: []string{"p/a: the mirror is slow"},
		},
		"each try's Check warned, and the last try's stands with its Run's": {
			step: warn11Tries{said: map[int][]string{1: {"first"}, 2: {"second"}}, passOn: 2, checked: "the clock is out"},
			want: []string{"p/a: the clock is out", "p/a: second"},
		},
		"no try passed": {
			step: warn11Tries{said: map[int][]string{1: {"first"}, 2: {"second"}, 3: {"third"}}, passOn: 4},
			want: []string{"p/a: third"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				tries int
				buf   bytes.Buffer
			)

			tc.step.tries = &tries
			j := pipeline.MemoryJournal()

			out := resumeOn(t, j, warn11Plan(t, tc.step), pipeline.WithObservers(plain.New(&buf)))
			assert.Equal(t, tc.step.passOn <= 3, out.err == nil, "the step passes on a try it has")

			assert.Equal(t, tc.want, warn11NilIfEmpty(warned(stateOf(t, j))))

			listed := ""
			if _, list, ok := strings.Cut(buf.String(), "\n! "); ok {
				listed = list
			}

			if len(tc.want) == 0 {
				assert.Empty(t, listed, "the closing list has none")
			} else {
				assert.True(t, strings.HasPrefix(listed, warn11Count(len(tc.want))), "the closing list agrees: %q", listed)
			}
		})
	}
}

// warn11NilIfEmpty returns nil for an empty slice, so an expectation of none can
// be left out.
func warn11NilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}

	return s
}

// warn11Count is how the plain observer's closing list counts n warnings.
func warn11Count(n int) string {
	if n == 1 {
		return "1 warning\n"
	}

	return fmt.Sprintf("%d warnings\n", n)
}

// Each try that calls Run writes a step.running with its number, and each
// warning has the try that recorded it.
func TestRecordWarning_EventsSayTheirTry(t *testing.T) {
	t.Parallel()

	tries := 0
	out := resumeOn(t, pipeline.MemoryJournal(), warn11Plan(t, warn11Tries{
		tries: &tries, said: map[int][]string{1: {"first"}, 2: {"second"}}, passOn: 2,
	}))
	require.NoError(t, out.err)

	tryOf := func(kind pipeline.EventKind) []int {
		events := kinds(out.events, kind)
		got := make([]int, 0, len(events))

		for _, e := range events {
			got = append(got, e.Try)
		}

		return got
	}

	assert.Equal(t, []int{1, 2}, tryOf(pipeline.EventStepRunning))
	assert.Equal(t, []int{1, 2}, tryOf(pipeline.EventWarning))
}

// A try that fails, and whose next try's Check finds the work done, did the
// work: no Run is called again, and what it said stands, as for an attempt
// that was interrupted and whose work a later Check found done.
func TestRecordWarning_ATryWhoseWorkTheNextCheckFindsDoneKeepsItsWarnings(t *testing.T) {
	t.Parallel()

	tries := 0
	j := pipeline.MemoryJournal()

	out := resumeOn(t, j, warn11Plan(t, warn11Tries{
		tries: &tries, said: map[int][]string{1: {"the old packages could not be removed"}}, passOn: 3, doneOn: 2,
	}))
	require.NoError(t, out.err)
	assert.Equal(t, pipeline.ReasonRecovered, stateOf(t, j).Element("p/a").Reason)
	assert.Equal(t, []string{"p/a: the old packages could not be removed"}, warned(stateOf(t, j)))
}

// A run interrupted between two tries leaves what the try that failed
// recorded: no try has called Run since. One interrupted once the next try
// has called Run leaves none of it. Either way the attempt that resumes and
// runs the step says afresh what is wrong.
func TestRecordWarning_InterruptedBetweenTries(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		// crash reports whether the journal fails to store e, and every
		// event after it.
		crash func(e pipeline.Event) bool
		want  []string
	}{
		"before the next try called Run": {
			crash: func(e pipeline.Event) bool { return e.Kind == pipeline.EventStepRunning && e.Try == 2 },
			want:  []string{"p/a: the mirror timed out"},
		},
		"once the next try had called Run": {
			crash: func(e pipeline.Event) bool { return e.Kind == pipeline.EventWarning && e.Try == 2 },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tries := 0
			step := warn11Tries{tries: &tries, said: map[int][]string{
				1: {"the mirror timed out"}, 2: {"the mirror is slow"},
			}, passOn: 2}
			plan := warn11Plan(t, step)

			crashed := false
			j := hooked(pipeline.MemoryJournal(), func(e pipeline.Event) error {
				if crashed = crashed || tc.crash(e); crashed {
					return errors.New("crashed")
				}

				return nil
			})

			require.Error(t, resumeOn(t, j, plan).err)

			state := stateOf(t, j)
			require.True(t, state.Element("p/a").RunCalled)
			require.Equal(t, pipeline.StatusStarted, state.Element("p/a").Status, "the step never finished")
			assert.Equal(t, tc.want, warn11NilIfEmpty(warned(state)))

			hooked(j, func(pipeline.Event) error { return nil })

			tries = 1 // The resumed attempt's try passes.

			require.NoError(t, resumeOn(t, j, plan).err)
			assert.Equal(t, []string{"p/a: the mirror is slow"}, warned(stateOf(t, j)))
		})
	}
}

// A journal written before v0.11.0 numbers no try, and has one step.running
// an attempt: every try's warnings stand there, as they did.
func TestReplay_AJournalWithoutTriesKeepsEveryTrysWarnings(t *testing.T) {
	t.Parallel()

	warning := func(msg string) pipeline.Event {
		return pipeline.Event{Kind: pipeline.EventWarning, Run: "r1", Path: "p/a", Message: msg}
	}

	state := replay(t,
		runStarted("r1", 1),
		started("r1", "p/a"),
		running("p/a"),
		warning("the mirror is slow"),
		pipeline.Event{Kind: pipeline.EventStepRetry, Run: "r1", Path: "p/a", Try: 1},
		warning("the mirror is slow"),
		finished("r1", "p/a", pipeline.OutcomePassed, ""),
		runFinished("r1", pipeline.OutcomePassed),
	)

	assert.Equal(t, []string{"p/a: the mirror is slow", "p/a: the mirror is slow"}, warned(state))
}
