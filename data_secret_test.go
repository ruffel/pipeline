package pipeline_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fix11SecretData is data that holds an input secret where redaction does
// not reach it, by where it holds it.
func fix11SecretData() map[string]any {
	return map[string]any{
		"in a key":           map[string]string{"host-" + adminPassword: "db"},
		"in a nested key":    map[string]any{"hosts": []any{map[string]int{adminPassword: 1}}},
		"in a number":        map[string]json.Number{"pin": json.Number(pin)},
		"in an escaped key":  map[string]string{awkwardSecret: "x"},
		"in a raw duplicate": json.RawMessage(`{"a":"x","` + adminPassword + `":1,"a":"y"}`),
	}
}

// fix11AssertNoSecret checks that no event the run wrote holds an input
// secret.
func fix11AssertNoSecret(t *testing.T, events []pipeline.Event) {
	t.Helper()

	escaped, err := json.Marshal(awkwardSecret)
	require.NoError(t, err)

	for _, e := range events {
		line, err := json.Marshal(e)
		require.NoError(t, err)

		for _, secret := range []string{adminPassword, pin, string(escaped[1 : len(escaped)-1])} {
			assert.NotContains(t, string(line), secret, "%s event", e.Kind)
		}
	}
}

func fix11Noop(context.Context, *pipeline.StepContext) error { return nil }

// Data is redacted as a message is, but the keys of its objects and its
// numbers are not strings that redaction rewrites: an input secret there is
// refused, as Record refuses one.
func TestCustom_RefusesAnInputSecretRedactionDoesNotReach(t *testing.T) {
	t.Parallel()

	for name, data := range fix11SecretData() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out, err := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
				return s.Custom("auth.try", data)
			})

			require.ErrorIs(t, err, pipeline.ErrSecretRecorded)
			assert.Equal(t, `pipeline: refused to record a secret: custom event "auth.try" holds an input secret in a key or number`,
				err.Error())

			for _, e := range out.events {
				assert.NotEqual(t, pipeline.EventCustom, e.Kind, "nothing is sent")
			}

			fix11AssertNoSecret(t, out.events)
		})
	}
}

func TestItemsRecord_RefusesAnInputSecretRedactionDoesNotReach(t *testing.T) {
	t.Parallel()

	for name, data := range fix11SecretData() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out, err := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
				return putItem(s, "db", pipeline.ItemPassed, "", data)
			})

			require.ErrorIs(t, err, pipeline.ErrSecretRecorded)
			assert.Equal(t, `pipeline: refused to record a secret: item "db" has data that holds an input secret in a key or number`,
				err.Error())
			assertNothingRecorded(t, out)
			fix11AssertNoSecret(t, out.events)
			assert.Empty(t, out.state.Items("p/a"))
		})
	}
}

// Items.Record records through the same check, and keeps its error.
func TestItemsRecord_RefusesAnInputSecretInAKey(t *testing.T) {
	t.Parallel()

	out, err := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
		items := s.NewItems()
		items.Record("db", pipeline.ItemPassed, "", map[string]string{adminPassword: "x"})

		return items.Err()
	})

	require.ErrorIs(t, err, pipeline.ErrSecretRecorded)
	assertNothingRecorded(t, out)
}

func TestWithRunData_RefusesAnInputSecretRedactionDoesNotReach(t *testing.T) {
	t.Parallel()

	for name, data := range fix11SecretData() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(fix11Noop))),
				pipeline.WithInputs(newSecretInputs()), pipeline.WithRunData(data))

			require.ErrorIs(t, out.err, pipeline.ErrSecretRecorded)
			assert.Equal(t, "pipeline: refused to record a secret: run data holds an input secret in a key or number",
				out.err.Error())
			assert.Empty(t, out.events, "no attempt starts")
		})
	}
}

// A secret in a string is still masked rather than refused, in every kind
// of data, and one too short to be masked is not refused in a key either.
func TestData_StillMasksAnInputSecretInAString(t *testing.T) {
	t.Parallel()

	data := map[string]any{"tried": adminPassword, "an": 1, "nested": []string{"pin " + pin}}

	out, err := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
		if err := s.Custom("auth.try", data); err != nil {
			return err
		}

		return putItem(s, "db", pipeline.ItemPassed, "", data)
	})
	require.NoError(t, err)

	want := `{"tried": "[secret]", "an": 1, "nested": ["pin [secret]"]}`

	var custom json.RawMessage

	for _, e := range out.events {
		if e.Kind == pipeline.EventCustom {
			custom = e.Data
		}
	}

	assert.JSONEq(t, want, string(custom))
	assert.JSONEq(t, want, string(out.state.Items("p/a")["db"].Data))

	run := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(fix11Noop))),
		pipeline.WithInputs(newSecretInputs()), pipeline.WithRunData(data))
	require.NoError(t, run.err)
	assert.JSONEq(t, want, string(run.events[0].Data))
	fix11AssertNoSecret(t, run.events)
}

// fix11MaskInputs holds one input secret: a part of the mask itself.
type fix11MaskInputs struct {
	Token pipeline.Secret
}

// A secret that the mask happens to contain is masked in a string, as any
// is, and what is left there is the mask, not the secret: the data is
// recorded, not refused, and so are an error's details.
func TestData_MasksASecretThatTheMaskContains(t *testing.T) {
	t.Parallel()

	for _, secret := range []string{"secret", "secr", "cret", "[sec", "ret]"} {
		t.Run(secret, func(t *testing.T) {
			t.Parallel()

			inputs := fix11MaskInputs{Token: pipeline.NewSecret(secret)}
			data := map[string]any{"token": secret, "said": []string{"it was " + secret}}
			want := `{"token": "[secret]", "said": ["it was [secret]"]}`

			out, err := recordInStep(t, inputs, func(s *pipeline.StepContext) error {
				return s.Custom("auth.try", data)
			})
			if assert.NoError(t, err, "Custom") {
				assert.JSONEq(t, want, string(errDetailEvent(t, out.events, pipeline.EventCustom, "p/a").Data))
			}

			out, err = recordInStep(t, inputs, func(s *pipeline.StepContext) error {
				return putItem(s, "db", pipeline.ItemPassed, "", data)
			})
			if assert.NoError(t, err, "Record") {
				assert.JSONEq(t, want, string(out.state.Items("p/a")["db"].Data))
			}

			run := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(fix11Noop))),
				pipeline.WithInputs(inputs), pipeline.WithRunData(data))
			if assert.NoError(t, run.err, "WithRunData") {
				assert.JSONEq(t, want, string(run.events[0].Data))
			}

			info, _ := errDetailRun(t, detailedError{details: data, err: errors.New("refused")},
				pipeline.WithInputs(inputs))
			assert.JSONEq(t, want, string(info.Details), "the details are kept, masked")
		})
	}
}
