package pipeline_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// droppedIndex returns the index of the one event of this kind about the
// step "p/a", and about item if it is not empty.
func droppedIndex(t *testing.T, events []pipeline.Event, kind pipeline.EventKind, item string) int {
	t.Helper()

	const path = "p/a"

	found := -1

	for i, e := range events {
		if e.Kind == kind && e.Path == path && e.Item == item {
			require.Equal(t, -1, found, "more than one %s about %s", kind, path)

			found = i
		}
	}

	require.NotEqual(t, -1, found, "no %s about %s", kind, path)

	return found
}

// droppedNotesBefore returns the warnings at the path of events[i] written
// just before it.
func droppedNotesBefore(events []pipeline.Event, i int) []string {
	var notes []string

	for j := i - 1; j >= 0; j-- {
		e := events[j]
		if e.Kind != pipeline.EventMessage || e.Level != pipeline.LevelWarn || e.Path != events[i].Path {
			break
		}

		notes = append([]string{e.Message}, notes...)
	}

	return notes
}

// droppedWarnings returns every warning about the step "p/a".
func droppedWarnings(events []pipeline.Event) []string {
	var notes []string

	for _, e := range events {
		if e.Kind == pipeline.EventMessage && e.Level == pipeline.LevelWarn && e.Path == "p/a" {
			notes = append(notes, e.Message)
		}
	}

	return notes
}

// droppedStepNotes runs a step, "p/a", that fails with err, and returns
// the warnings written just before its step.finished, checking that the
// step has no others.
func droppedStepNotes(t *testing.T, err error, opts ...pipeline.Option) ([]string, outcome) {
	t.Helper()

	_, out := errDetailRun(t, err, opts...)

	notes := droppedNotesBefore(out.events, droppedIndex(t, out.events, pipeline.EventStepFinished, ""))
	assert.Equal(t, notes, droppedWarnings(out.events), "every warning is just before the finish")

	return notes, out
}

func TestErrorInfo_SaysWhyACodeOrDetailsWereDropped(t *testing.T) {
	t.Parallel()

	inputs := pipeline.WithInputs(struct{ Password pipeline.Secret }{pipeline.NewSecret(adminPassword)})
	redactor := pipeline.WithRedactor(func(s string) string { return strings.ReplaceAll(s, "TOKEN", "***") })
	boom := errors.New("boom")

	for name, tc := range map[string]struct {
		err  error
		opts []pipeline.Option
		want string
	}{
		"a code too long": {
			err:  codedError{code: strings.Repeat("A", pipeline.MaxErrorCodeBytes+1), err: boom},
			want: "error code dropped: 65 bytes, over the 64 limit",
		},
		"a code that is not one": {
			err:  codedError{code: "SSH AUTH", err: boom},
			want: "error code dropped: not a valid code (must be at most 64 bytes of A-Z a-z 0-9 _-.:/)",
		},
		"ErrorCode panics": {
			err:  panickyError{inCode: true},
			want: "error code dropped: ErrorCode panicked: no code",
		},
		"a code redaction changes": {
			err:  codedError{code: "TOKEN_EXPIRED", err: boom},
			opts: []pipeline.Option{redactor},
			want: "error code dropped: would be changed by redaction",
		},
		"a code holding a secret": {
			err:  codedError{code: "BAD_" + adminPassword, err: boom},
			opts: []pipeline.Option{inputs},
			want: "error code dropped: would show an input secret",
		},
		"details too large": {
			err:  detailedError{details: strings.Repeat("x", pipeline.MaxErrorDetailsBytes), err: boom},
			want: "error details dropped: 4098 bytes encoded, over the 4096 limit",
		},
		"details that can't be encoded": {
			err:  detailedError{details: make(chan int), err: boom},
			want: "error details dropped: could not be encoded: json: unsupported type: chan int",
		},
		"details whose encoding panics": {
			err:  detailedError{details: panicJSON{}, err: boom},
			want: "error details dropped: could not be encoded: panic: cannot encode",
		},
		"details whose encoding error panics": {
			err:  detailedError{details: droppedFaultyJSON{}, err: boom},
			want: "error details dropped: could not be encoded: panic: no message",
		},
		"ErrorDetails panics": {
			err:  panickyError{inDetails: true},
			want: "error details dropped: ErrorDetails panicked: no details",
		},
		"details with a secret in a key": {
			err:  detailedError{details: map[string]any{adminPassword: "key"}, err: boom},
			opts: []pipeline.Option{inputs},
			want: "error details dropped: would show an input secret",
		},
		"details with a secret in a number": {
			err:  detailedError{details: []any{json.Number("12345")}, err: boom},
			opts: []pipeline.Option{pipeline.WithInputs(struct{ PIN pipeline.Secret }{pipeline.NewSecret("12345")})},
			want: "error details dropped: would show an input secret",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			notes, out := droppedStepNotes(t, tc.err, tc.opts...)

			assert.Equal(t, []string{tc.want}, notes)

			for _, e := range out.events {
				line, err := json.Marshal(e)
				require.NoError(t, err)
				assert.NotContains(t, string(line), adminPassword, "%s event", e.Kind)
				assert.NotContains(t, string(line), "BAD_", "the code is not shown")
			}
		})
	}
}

func TestErrorInfo_SaysWhyDetailsOverTheLimitOnceMaskedWereDropped(t *testing.T) {
	t.Parallel()

	const secret = "abcd"

	inputs := pipeline.WithInputs(struct{ Token pipeline.Secret }{pipeline.NewSecret(secret)})
	fits := strings.Repeat(secret+" ", (pipeline.MaxErrorDetailsBytes-16)/len(secret+" "))

	masked, err := json.Marshal(strings.ReplaceAll(fits, secret, "[secret]"))
	require.NoError(t, err)

	notes, _ := droppedStepNotes(t, detailedError{details: fits, err: errors.New("boom")}, inputs)

	assert.Equal(t, []string{fmt.Sprintf("error details dropped: %d bytes once masked, over the 4096 limit", len(masked))},
		notes)
}

func TestErrorInfo_SaysWhyBothWereDropped(t *testing.T) {
	t.Parallel()

	notes, _ := droppedStepNotes(t, panickyError{inCode: true, inDetails: true})

	assert.Equal(t, []string{
		"error code dropped: ErrorCode panicked: no code",
		"error details dropped: ErrorDetails panicked: no details",
	}, notes, "one for each, the code first")
}

func TestErrorInfo_NoWarningWhenNothingIsDropped(t *testing.T) {
	t.Parallel()

	for name, err := range map[string]error{
		"a plain error":        errors.New("boom"),
		"a code and details":   &sshAuthError{host: "h"},
		"an empty code":        codedError{code: "", err: errors.New("boom")},
		"nil details":          detailedError{details: nil, err: errors.New("boom")},
		"details that are nil": detailedError{details: (*struct{})(nil), err: errors.New("boom")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			notes, out := droppedStepNotes(t, err)

			assert.Empty(t, notes)

			for _, e := range out.events {
				assert.False(t, e.Kind == pipeline.EventMessage && e.Level == pipeline.LevelWarn, "%+v", e)
			}
		})
	}
}

func TestErrorInfo_SaysWhyAnUndosCodeWasDropped(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t, pipeline.Effect("a", pipeline.StepFuncs{
		Run: func(context.Context, *pipeline.StepContext) error { return nil },
		Undo: func(context.Context, *pipeline.StepContext) error {
			return codedError{code: "NOT VALID", err: errors.New("undo failed")}
		},
	}.Step()))
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)

	_, err = pipeline.Rollback(t.Context(), plan, j)
	require.Error(t, err)

	events, err := j.Events()
	require.NoError(t, err)

	i := droppedIndex(t, events, pipeline.EventUndoFinished, "")
	assert.Empty(t, events[i].Error.Code)
	assert.Equal(t, []string{"error code dropped: not a valid code (must be at most 64 bytes of A-Z a-z 0-9 _-.:/)"},
		droppedNotesBefore(events, i))
	assert.Len(t, droppedWarnings(events), 1)
}

func TestErrorInfo_SaysWhyAFailedItemsDetailsWereDropped(t *testing.T) {
	t.Parallel()

	inputs := pipeline.WithInputs(struct{ Password pipeline.Secret }{pipeline.NewSecret(adminPassword)})

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(
		func(_ context.Context, s *pipeline.StepContext) error {
			items := s.NewItems()
			items.Add("node1", nil, "upgraded")
			items.Add("node2", detailedError{details: map[string]any{adminPassword: 1}, err: errors.New("down")}, "")

			return nil // The step passes: only the item's error has details.
		}))), inputs)
	require.NoError(t, out.err)

	i := droppedIndex(t, out.events, pipeline.EventItem, "node2")
	assert.Empty(t, out.events[i].Error.Details)
	assert.Equal(t, []string{`item "node2": error details dropped: would show an input secret`},
		droppedNotesBefore(out.events, i))
	assert.Len(t, droppedWarnings(out.events), 1, "none for the item that passed")

	for _, e := range out.events {
		line, err := json.Marshal(e)
		require.NoError(t, err)
		assert.NotContains(t, string(line), adminPassword, "%s event", e.Kind)
	}
}

func TestErrorInfo_SaysWhyOnEachTry(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(
		func(context.Context, *pipeline.StepContext) error {
			return codedError{code: "NOT VALID", err: errors.New("boom")}
		})).Tries(2, 0)))
	require.Error(t, out.err)

	const want = "error code dropped: not a valid code (must be at most 64 bytes of A-Z a-z 0-9 _-.:/)"

	retry := droppedIndex(t, out.events, pipeline.EventStepRetry, "")
	finished := droppedIndex(t, out.events, pipeline.EventStepFinished, "")

	assert.Equal(t, []string{want}, droppedNotesBefore(out.events, retry), "the retry's error was recorded too")
	assert.Equal(t, []string{want}, droppedNotesBefore(out.events, finished))
	assert.Len(t, droppedWarnings(out.events), 2)
}

// droppedFaultyJSON fails to encode with an error whose Error method panics.
type droppedFaultyJSON struct{}

func (droppedFaultyJSON) MarshalJSON() ([]byte, error) { return nil, droppedPanickyError{} }

// droppedPanickyError panics when it is formatted.
type droppedPanickyError struct{}

func (droppedPanickyError) Error() string { panic("no message") }
