package pipeline_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const secretLogValue = "s3cr3t-logged-value"

// secretLogHolder holds a Secret in an exported and an unexported field.
type secretLogHolder struct {
	Name     string
	Password pipeline.Secret
	hidden   pipeline.Secret
}

// secretLogLine logs args at Info through a handler made by newHandler and
// returns what it wrote, without the time.
func secretLogLine(
	t *testing.T, newHandler func(*bytes.Buffer, *slog.HandlerOptions) slog.Handler, args ...any,
) string {
	t.Helper()

	var b bytes.Buffer

	slog.New(newHandler(&b, &slog.HandlerOptions{ReplaceAttr: secretLogDropTime})).Info("m", args...)

	return b.String()
}

// secretLogDropTime is a ReplaceAttr that leaves out the record's time.
func secretLogDropTime(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && a.Key == slog.TimeKey {
		return slog.Attr{}
	}

	return a
}

func secretLogJSON(w *bytes.Buffer, o *slog.HandlerOptions) slog.Handler {
	return slog.NewJSONHandler(w, o)
}

func secretLogText(w *bytes.Buffer, o *slog.HandlerOptions) slog.Handler {
	return slog.NewTextHandler(w, o)
}

func TestSecret_IsMaskedByTheJSONHandler(t *testing.T) {
	t.Parallel()

	s := pipeline.NewSecret(secretLogValue)

	got := secretLogLine(t, secretLogJSON,
		"value", s, "pointer", &s, slog.Any("any", s), slog.Group("g", "nested", s))

	assert.JSONEq(t, `{
		"level": "INFO", "msg": "m",
		"value": "[secret]", "pointer": "[secret]", "any": "[secret]", "g": {"nested": "[secret]"}
	}`, got)
}

func TestSecret_IsMaskedByTheTextHandler(t *testing.T) {
	t.Parallel()

	s := pipeline.NewSecret(secretLogValue)

	got := secretLogLine(t, secretLogText,
		"value", s, "pointer", &s, slog.Any("any", s), slog.Group("g", "nested", s))

	assert.Equal(t, "level=INFO msg=m value=[secret] pointer=[secret] any=[secret] g.nested=[secret]\n", got)
}

// slog does not look for a LogValuer inside a struct: the JSON handler
// encodes the struct as JSON, where a Secret is null, and the text handler
// prints it with fmt, where an exported Secret is "[secret]" and an
// unexported one is an address. Neither shows the value.
func TestSecret_InAStructLoggedWithAnyIsNotShown(t *testing.T) {
	t.Parallel()

	h := secretLogHolder{
		Name:     "n",
		Password: pipeline.NewSecret(secretLogValue),
		hidden:   pipeline.NewSecret(secretLogValue),
	}

	jsonLine := secretLogLine(t, secretLogJSON, "h", h, "p", &h)
	assert.JSONEq(t, `{
		"level": "INFO", "msg": "m",
		"h": {"Name": "n", "Password": null}, "p": {"Name": "n", "Password": null}
	}`, jsonLine)

	textLine := secretLogLine(t, secretLogText, "h", h, "p", &h)
	assert.Contains(t, textLine, "Password:[secret]")

	for _, line := range []string{jsonLine, textLine} {
		assert.NotContains(t, line, secretLogValue)
	}
}

// A nil *Secret cannot call LogValue, which has a value receiver: slog's
// own handlers write the panic in its place, never a value.
func TestSecret_NilPointerIsNotShownBySlog(t *testing.T) {
	t.Parallel()

	var s *pipeline.Secret

	for _, newHandler := range []func(*bytes.Buffer, *slog.HandlerOptions) slog.Handler{secretLogJSON, secretLogText} {
		assert.Contains(t, secretLogLine(t, newHandler, "s", s), "LogValue panicked")
	}
}

func TestSecret_IsMaskedByEveryFmtVerb(t *testing.T) {
	t.Parallel()

	s := pipeline.NewSecret(secretLogValue)

	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%10v"} {
		assert.Equal(t, "[secret]", fmt.Sprintf(verb, s), verb)
		assert.Equal(t, "[secret]", fmt.Sprintf(verb, &s), verb)
	}

	// fmt handles %p itself, before Format: it prints an address.
	assert.NotContains(t, fmt.Sprintf("%p %p", s, &s), secretLogValue)

	h := secretLogHolder{Name: "n", Password: s, hidden: s}

	for _, verb := range []string{"%v", "%+v", "%#v"} {
		got := fmt.Sprintf(verb, h)
		assert.Contains(t, got, "[secret]", verb)
		assert.NotContains(t, got, secretLogValue, verb)
	}
}

func TestSecret_LogValueLeavesTheJournalsInputsNull(t *testing.T) {
	t.Parallel()

	type in struct {
		Password pipeline.Secret
		Token    *pipeline.Secret
	}

	token := pipeline.NewSecret(secretLogValue + "-token")

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(
		func(context.Context, *pipeline.StepContext) error { return nil }))),
		pipeline.WithInputs(in{Password: pipeline.NewSecret(secretLogValue), Token: &token}))

	require.NoError(t, out.err)
	assert.JSONEq(t, `{"Password": null, "Token": null}`, string(out.events[0].Inputs))

	encoded, err := json.Marshal(pipeline.NewSecret(secretLogValue))
	require.NoError(t, err)
	assert.Equal(t, "null", string(encoded))
}

func TestSecret_StepLoggerWritesSecretsAndNilPointers(t *testing.T) {
	t.Parallel()

	s := pipeline.NewSecret(secretLogValue)

	var none *pipeline.Secret

	_, got := logged(t, func(sc *pipeline.StepContext) {
		sc.Logger().Info("m", "value", s, "pointer", &s, "nil", none)
	})

	assert.Equal(t, []string{"info: m value=[secret] pointer=[secret] nil=<nil>"}, got)
}

func ExampleSecret_LogValue() {
	password := pipeline.NewSecret("correct-horse-battery")

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: secretLogDropTime}))
	logger.Info("connecting", "user", "admin", "password", password)

	// Output:
	// {"level":"INFO","msg":"connecting","user":"admin","password":"[secret]"}
}
