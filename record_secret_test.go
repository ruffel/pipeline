package pipeline_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// awkwardSecret has characters JSON escapes inside a string: a quote, a
// backslash, and the HTML characters Go escapes as \u003c and so on.
const awkwardSecret = `p"w\d<&>x` //nolint:gosec // A made-up secret for the test.

// secretInputs holds secrets of several shapes.
type secretInputs struct {
	Password pipeline.Secret
	Awkward  pipeline.Secret
	PIN      pipeline.Secret
	Key      pipeline.Secret
	Short    pipeline.Secret
}

const (
	pin      = "8675309"
	keyLine  = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"
	shortPIN = "an"
)

func newSecretInputs() secretInputs {
	return secretInputs{
		Password: pipeline.NewSecret(adminPassword),
		Awkward:  pipeline.NewSecret(awkwardSecret),
		PIN:      pipeline.NewSecret(pin),
		Key:      pipeline.NewSecret("-----BEGIN KEY-----\n" + keyLine + "\n-----END KEY-----\n"),
		Short:    pipeline.NewSecret(shortPIN),
	}
}

// recordInStep runs a plan of one step that calls do, with inputs, and
// returns what the run wrote and what do returned.
func recordInStep(t *testing.T, inputs any, do func(*pipeline.StepContext) error) (outcome, error) {
	t.Helper()

	var got error

	opts := []pipeline.Option{}
	if inputs != nil {
		opts = append(opts, pipeline.WithInputs(inputs))
	}

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(
		func(_ context.Context, s *pipeline.StepContext) error {
			got = do(s)

			return nil
		}))), opts...)
	require.NoError(t, out.err)

	return out, got
}

// assertNothingRecorded checks that the run wrote no value and no item, and
// no secret anywhere.
func assertNothingRecorded(t *testing.T, out outcome) {
	t.Helper()

	for _, e := range out.events {
		assert.NotEqual(t, pipeline.EventValue, e.Kind, "no value is recorded")
		assert.NotEqual(t, pipeline.EventItem, e.Kind, "no item is recorded")

		line, err := json.Marshal(e)
		require.NoError(t, err)

		for _, secret := range []string{adminPassword, pin, keyLine, "BEGIN KEY"} {
			assert.NotContains(t, string(line), secret, "%s event", e.Kind)
		}
	}
}

func TestRecord_RefusesAnInputSecret(t *testing.T) {
	t.Parallel()

	type login struct {
		User     string
		Password string
	}

	for name, value := range map[string]any{
		"the secret itself":            adminPassword,
		"inside a longer string":       "postgres://admin:" + adminPassword + "@db",
		"in a struct field":            login{User: "admin", Password: adminPassword},
		"in a map value":               map[string]any{"nested": []any{1, map[string]string{"pw": adminPassword}}},
		"as a map key":                 map[string]int{adminPassword: 1},
		"one JSON escapes":             map[string]string{"awkward": awkwardSecret},
		"one JSON escapes, in a field": login{Password: "was " + awkwardSecret},
		"as a number":                  struct{ Code int }{Code: 8675309},
		"a line of a multi-line one":   []string{"line: " + keyLine},
		"a pointer to one":             new(adminPassword),
		"behind a repeated JSON key": json.RawMessage(
			`{"token":"` + adminPassword + `","token":"safe"}`),
		"as a repeated JSON key": json.RawMessage(
			`{"` + adminPassword + `":1,"` + adminPassword + `":2}`),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out, err := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
				return putValue(s, "conn", value)
			})

			require.ErrorIs(t, err, pipeline.ErrSecretRecorded)
			assert.Equal(t, `pipeline: refused to record a secret: record "conn" holds an input secret`, err.Error())
			assertNothingRecorded(t, out)

			_, ok := out.state.Value("p/a", "conn")
			assert.False(t, ok)
		})
	}
}

// The raw JSON of a string escapes some characters, so a search of the
// encoded bytes alone would miss such a secret.
func TestRecord_FindsASecretHoweverJSONEscapesIt(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(awkwardSecret)
	require.NoError(t, err)
	require.NotContains(t, string(raw), awkwardSecret, "the secret is escaped in JSON")

	out, err := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
		return putValue(s, "v", json.RawMessage(raw))
	})

	require.ErrorIs(t, err, pipeline.ErrSecretRecorded)

	for _, e := range out.events {
		assert.NotEqual(t, pipeline.EventValue, e.Kind)
	}
}

func TestRecord_RefusesAKeyThatHoldsAnInputSecret(t *testing.T) {
	t.Parallel()

	out, err := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
		return putValue(s, "token-"+adminPassword, "fine")
	})

	require.ErrorIs(t, err, pipeline.ErrSecretRecorded)
	assert.Equal(t, `pipeline: refused to record a secret: record key "token-[secret]" holds an input secret`,
		err.Error())
	assertNothingRecorded(t, out)
}

func TestRecordOnce_RefusesAnInputSecret(t *testing.T) {
	t.Parallel()

	var recorded bool

	out, err := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
		var err error

		recorded, err = putValueOnce(s, "before", "was "+adminPassword)

		return err
	})

	require.ErrorIs(t, err, pipeline.ErrSecretRecorded)
	assert.False(t, recorded)
	assertNothingRecorded(t, out)
}

// A Secret records as null, so it would come back empty. Record refuses it
// whether or not the run has inputs, and whether or not it is set.
func TestRecord_RefusesASecret(t *testing.T) {
	t.Parallel()

	type config struct {
		Host  string
		Token pipeline.Secret
	}

	type hidden struct {
		Name  string
		Token *pipeline.Secret `json:"-"`
	}

	type keyed struct {
		pipeline.Secret

		Name string
	}

	token := pipeline.NewSecret("tok-1234")
	other := pipeline.NewSecret("tok-5678")

	for name, value := range map[string]any{
		"a Secret":                   token,
		"a pointer to one":           &token,
		"an empty one":               pipeline.Secret{},
		"a field":                    config{Host: "db", Token: token},
		"an unset field":             config{Host: "db"},
		"a field JSON leaves out":    hidden{Name: "db", Token: &token},
		"in a slice":                 []any{"x", token},
		"a map key":                  map[pipeline.Secret]int{token: 1},
		"a pointer as a map key":     map[*pipeline.Secret]int{&token: 1, &other: 2},
		"in a struct map key":        map[keyed]int{{Name: "db", Secret: token}: 1},
		"a map value through a type": map[string]config{"db": {Token: token}},
	} {
		for _, inputs := range []any{nil, newSecretInputs()} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				out, err := recordInStep(t, inputs, func(s *pipeline.StepContext) error {
					return putValue(s, "cfg", value)
				})

				require.ErrorIs(t, err, pipeline.ErrSecretRecorded)
				assert.Equal(t, `pipeline: refused to record a secret: record "cfg" holds a Secret, which is never stored`,
					err.Error())
				assertNothingRecorded(t, out)
			})
		}
	}
}

func TestItem_RefusesAnIDThatHoldsAnInputSecret(t *testing.T) {
	t.Parallel()

	for name, do := range map[string]func(*pipeline.StepContext, string) error{
		"Item": func(s *pipeline.StepContext, id string) error {
			return putItem(s, id, pipeline.ItemPassed, "ok", nil)
		},
		"Record": func(s *pipeline.StepContext, id string) error {
			return putItem(s, id, pipeline.ItemPassed, "ok", map[string]string{"host": "db"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out, err := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
				return do(s, "host-"+adminPassword)
			})

			require.ErrorIs(t, err, pipeline.ErrSecretRecorded)
			assert.Equal(t, `pipeline: refused to record a secret: item "host-[secret]" holds an input secret`,
				err.Error())
			assertNothingRecorded(t, out)
			assert.Empty(t, out.state.Items("p/a"))
		})
	}
}

// Item data is redacted, as a message is, so a secret in it is masked
// rather than refused.
func TestItemsRecord_StillRedactsASecretInItsData(t *testing.T) {
	t.Parallel()

	out, err := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
		return putItem(s, "db", pipeline.ItemFailed, "rejected "+adminPassword,
			map[string]string{"tried": adminPassword})
	})

	require.NoError(t, err)

	item := out.state.Items("p/a")["db"]
	assert.Equal(t, "rejected [secret]", item.Message)
	assert.JSONEq(t, `{"tried": "[secret]"}`, string(item.Data))
}

// A secret shorter than the run masks in text is not looked for either:
// refusing every value with "an" in it would refuse almost anything.
func TestRecord_AcceptsWhatOnlySharesAShortSecret(t *testing.T) {
	t.Parallel()

	out, err := recordInStep(t, newSecretInputs(), func(s *pipeline.StepContext) error {
		if err := putValue(s, "fruit", map[string]string{"an": "banana"}); err != nil {
			return err
		}

		// Part of a longer secret is not the secret.
		if err := putValue(s, "partial", "correct-horse"); err != nil {
			return err
		}

		return putItem(s, "banana", pipeline.ItemPassed, "", nil)
	})

	require.NoError(t, err)

	v, ok := out.state.Value("p/a", "fruit")
	require.True(t, ok)
	assert.JSONEq(t, `{"an": "banana"}`, string(v))

	v, ok = out.state.Value("p/a", "partial")
	require.True(t, ok)
	assert.JSONEq(t, `"correct-horse"`, string(v))

	assert.Contains(t, out.state.Items("p/a"), "banana")
}
