package pipeline_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sshAuthError is an error that says what it is, and what was checked.
type sshAuthError struct {
	host string
}

func (e *sshAuthError) Error() string { return "ssh: handshake failed with " + e.host }

func (e *sshAuthError) ErrorCode() string { return "SSH_AUTH_FAILED" }

func (e *sshAuthError) ErrorDetails() any {
	return map[string]any{"host": e.host, "checked": []string{"publickey", "password"}}
}

// codedError gives a code and wraps an error.
type codedError struct {
	code string
	err  error
}

func (e codedError) Error() string     { return e.err.Error() }
func (e codedError) Unwrap() error     { return e.err }
func (e codedError) ErrorCode() string { return e.code }

// detailedError gives details and wraps an error.
type detailedError struct {
	details any
	err     error
}

func (e detailedError) Error() string     { return e.err.Error() }
func (e detailedError) Unwrap() error     { return e.err }
func (e detailedError) ErrorDetails() any { return e.details }

// panickyError panics in the methods it has been told to.
type panickyError struct {
	inCode, inDetails bool
}

func (e panickyError) Error() string { return "panicky" }

func (e panickyError) ErrorCode() string {
	if e.inCode {
		panic("no code")
	}

	return "PANICKY"
}

func (e panickyError) ErrorDetails() any {
	if e.inDetails {
		panic("no details")
	}

	return "some"
}

// panicJSON panics when it is encoded.
type panicJSON struct{}

func (panicJSON) MarshalJSON() ([]byte, error) { panic("cannot encode") }

// asCoderError is not an ErrorCoder itself, but its As method gives one.
type asCoderError struct{}

func (asCoderError) Error() string { return "as" }

func (asCoderError) As(target any) bool {
	if p, ok := target.(*pipeline.ErrorCoder); ok {
		*p = codedError{code: "FROM_AS", err: errors.New("as")}

		return true
	}

	return false
}

// errDetailRun runs a plan of one step, "p/a", that fails with err, and
// returns the error its step.finished recorded.
func errDetailRun(t *testing.T, err error, opts ...pipeline.Option) (*pipeline.ErrorInfo, outcome) {
	t.Helper()

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(
		func(context.Context, *pipeline.StepContext) error { return err }))), opts...)
	require.Error(t, out.err)

	finished := errDetailEvent(t, out.events, pipeline.EventStepFinished, "p/a")
	require.NotNil(t, finished.Error)

	return finished.Error, out
}

// errDetailEvent returns the one event of this kind about path.
func errDetailEvent(t *testing.T, events []pipeline.Event, kind pipeline.EventKind, path string) pipeline.Event {
	t.Helper()

	var found []pipeline.Event

	for _, e := range events {
		if e.Kind == kind && e.Path == path {
			found = append(found, e)
		}
	}

	require.Len(t, found, 1, "%s events about %s", kind, path)

	return found[0]
}

func TestErrorInfo_RecordsTheCodeAndDetailsOfAStepsError(t *testing.T) {
	t.Parallel()

	info, out := errDetailRun(t, fmt.Errorf("connect: %w", &sshAuthError{host: "node7"}))

	assert.Equal(t, pipeline.ErrorPlain, info.Kind)
	assert.Equal(t, "connect: ssh: handshake failed with node7", info.Message)
	assert.Equal(t, "SSH_AUTH_FAILED", info.Code)
	assert.JSONEq(t, `{"host":"node7","checked":["publickey","password"]}`, string(info.Details))
	assert.False(t, info.Permanent)

	assert.Equal(t, info, out.state.Element("p/a").Error, "the state has it too")
}

// A group's and a run's errors are their steps': the step's own event says
// what its error has, and they don't repeat it.
func TestErrorInfo_NotRepeatedOnTheGroupOrTheRun(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Group("g", pipeline.Effect("a", pipeline.StepFunc(
		func(context.Context, *pipeline.StepContext) error {
			return pipeline.Permanent(&sshAuthError{host: "h"})
		})))))
	require.Error(t, out.err)

	assert.Equal(t, "SSH_AUTH_FAILED", errDetailEvent(t, out.events, pipeline.EventStepFinished, "p/g/a").Error.Code)

	for _, e := range []pipeline.Event{
		errDetailEvent(t, out.events, pipeline.EventGroupFinished, "p/g"),
		errDetailEvent(t, out.events, pipeline.EventRunFinished, "p"),
	} {
		require.NotNil(t, e.Error, "%s", e.Kind)
		assert.Contains(t, e.Error.Message, "ssh: handshake failed", "%s", e.Kind)
		assert.Empty(t, e.Error.Code, "%s", e.Kind)
		assert.Empty(t, e.Error.Details, "%s", e.Kind)
		assert.False(t, e.Error.Permanent, "%s", e.Kind)
	}
}

func TestErrorInfo_NoneForAPlainError(t *testing.T) {
	t.Parallel()

	info, _ := errDetailRun(t, errors.New("boom"))

	assert.Equal(t, &pipeline.ErrorInfo{Kind: pipeline.ErrorPlain, Message: "boom"}, info)

	line, err := json.Marshal(info)
	require.NoError(t, err)
	assert.JSONEq(t, `{"kind":"error","message":"boom"}`, string(line), "nothing new is written")
}

func TestErrorInfo_FoundThroughJoin(t *testing.T) {
	t.Parallel()

	info, _ := errDetailRun(t, errors.Join(errors.New("first"), fmt.Errorf("second: %w", &sshAuthError{host: "h"})))

	assert.Equal(t, "SSH_AUTH_FAILED", info.Code)
	assert.JSONEq(t, `{"host":"h","checked":["publickey","password"]}`, string(info.Details))
}

func TestErrorInfo_TheOutermostWins(t *testing.T) {
	t.Parallel()

	inner := codedError{code: "INNER", err: detailedError{details: "inner", err: errors.New("x")}}
	outer := codedError{code: "OUTER", err: fmt.Errorf("wrapped: %w", inner)}

	info, _ := errDetailRun(t, outer)

	assert.Equal(t, "OUTER", info.Code, "the outer code wins")
	assert.JSONEq(t, `"inner"`, string(info.Details), "and details are looked for on their own")

	info, _ = errDetailRun(t, errors.Join(codedError{code: "LEFT", err: errors.New("l")},
		codedError{code: "RIGHT", err: errors.New("r")}))
	assert.Equal(t, "LEFT", info.Code, "a join's errors in order")
}

func TestErrorInfo_AnEmptyCodeOrNilDetailsAreNone(t *testing.T) {
	t.Parallel()

	err := codedError{code: "", err: detailedError{details: nil, err: &sshAuthError{host: "h"}}}

	info, _ := errDetailRun(t, err)

	assert.Equal(t, "SSH_AUTH_FAILED", info.Code, "the search goes on past an empty code")
	assert.Contains(t, string(info.Details), `"host":"h"`, "and past nil details")
}

func TestErrorInfo_AsMethodGivesACode(t *testing.T) {
	t.Parallel()

	info, _ := errDetailRun(t, fmt.Errorf("w: %w", asCoderError{}))

	assert.Equal(t, "FROM_AS", info.Code, "as errors.As finds it")
}

func TestErrorInfo_AnInvalidCodeIsLeftOut(t *testing.T) {
	t.Parallel()

	for name, code := range map[string]string{
		"a space":   "SSH AUTH",
		"a newline": "SSH\nAUTH",
		"non-ASCII": "SSH_É",
		"too long":  strings.Repeat("A", pipeline.MaxErrorCodeBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			info, _ := errDetailRun(t, codedError{code: code, err: &sshAuthError{host: "h"}})

			assert.Empty(t, info.Code, "a code that can't be recorded decides: there is none")
			assert.NotEmpty(t, info.Details)
		})
	}

	longest := strings.Repeat("a", pipeline.MaxErrorCodeBytes-8) + "_-.:/AZ9"
	info, _ := errDetailRun(t, codedError{code: longest, err: errors.New("x")})
	assert.Equal(t, longest, info.Code)
}

func TestErrorInfo_DetailsThatCantBeRecorded(t *testing.T) {
	t.Parallel()

	for name, details := range map[string]any{
		"too large":       strings.Repeat("x", pipeline.MaxErrorDetailsBytes),
		"not encodable":   make(chan int),
		"panics encoding": panicJSON{},
		"a nil pointer":   (*struct{})(nil),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			info, out := errDetailRun(t, codedError{code: "C", err: detailedError{details: details, err: errors.New("boom")}})

			assert.Equal(t, "boom", info.Message, "the failure is recorded")
			assert.Equal(t, "C", info.Code)
			assert.Empty(t, info.Details)
			assert.Equal(t, pipeline.StatusFailed, out.state.Element("p/a").Status)
		})
	}

	fits := strings.Repeat("x", pipeline.MaxErrorDetailsBytes-2)
	info, _ := errDetailRun(t, detailedError{details: fits, err: errors.New("boom")})
	assert.Len(t, info.Details, pipeline.MaxErrorDetailsBytes, "details at the limit are kept")
}

func TestErrorInfo_PanickingMethods(t *testing.T) {
	t.Parallel()

	info, _ := errDetailRun(t, panickyError{inCode: true})
	assert.Equal(t, "panicky", info.Message)
	assert.Empty(t, info.Code)
	assert.JSONEq(t, `"some"`, string(info.Details), "the details don't depend on the code")

	info, _ = errDetailRun(t, panickyError{inDetails: true})
	assert.Equal(t, "PANICKY", info.Code)
	assert.Empty(t, info.Details)

	// A panic decides: an inner error's code is not taken in its place.
	info, _ = errDetailRun(t, fmt.Errorf("w: %w", errors.Join(panickyError{inCode: true, inDetails: true},
		&sshAuthError{host: "h"})))
	assert.Empty(t, info.Code)
	assert.Empty(t, info.Details)
}

func TestErrorInfo_DetailsAndCodeAreRedacted(t *testing.T) {
	t.Parallel()

	inputs := pipeline.WithInputs(struct{ Password pipeline.Secret }{pipeline.NewSecret(adminPassword)})

	info, out := errDetailRun(t, codedError{code: "AUTH", err: detailedError{
		details: map[string]any{"tried": "password " + adminPassword, "list": []any{adminPassword, 3}},
		err:     errors.New("boom"),
	}}, inputs)

	assert.Equal(t, "AUTH", info.Code)
	assert.JSONEq(t, `{"tried":"password [secret]","list":["[secret]",3]}`, string(info.Details))

	// A secret where redaction can't reach drops the details, and a code
	// it would change is dropped.
	info, out2 := errDetailRun(t, codedError{code: "BAD_" + adminPassword, err: detailedError{
		details: map[string]any{adminPassword: "key"},
		err:     errors.New("boom"),
	}}, inputs)

	assert.Empty(t, info.Code)
	assert.Empty(t, info.Details)

	for _, e := range append(out.events, out2.events...) {
		line, err := json.Marshal(e)
		require.NoError(t, err)
		assert.NotContains(t, string(line), adminPassword, "%s event", e.Kind)
	}
}

func TestErrorInfo_ARedactorThatChangesTheCodeDropsIt(t *testing.T) {
	t.Parallel()

	redact := pipeline.WithRedactor(func(s string) string { return strings.ReplaceAll(s, "TOKEN", "***") })

	info, _ := errDetailRun(t, codedError{code: "TOKEN_EXPIRED", err: errors.New("boom")}, redact)
	assert.Empty(t, info.Code)

	info, _ = errDetailRun(t, codedError{code: "AUTH_EXPIRED", err: errors.New("boom")}, redact)
	assert.Equal(t, "AUTH_EXPIRED", info.Code)
}

func TestErrorInfo_Permanent(t *testing.T) {
	t.Parallel()

	tries := 0

	plan := mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error {
		tries++

		return fmt.Errorf("deploy: %w", pipeline.Permanent(&sshAuthError{host: "h"}))
	})).Tries(3, 0))

	out := runPlan(t, t.Context(), plan)
	require.Error(t, out.err)
	assert.Equal(t, 1, tries)

	info := out.state.Element("p/a").Error
	require.NotNil(t, info)
	assert.True(t, info.Permanent)
	assert.Equal(t, "SSH_AUTH_FAILED", info.Code, "found through the PermanentError")

	assert.False(t, errDetailEvent(t, out.events, pipeline.EventRunFinished, "p").Error.Permanent,
		"the run's error is its step's, not its own")

	plain, _ := errDetailRun(t, errors.New("boom"))
	assert.False(t, plain.Permanent)
}

func TestErrorInfo_AnUndosFailureCarriesItsCode(t *testing.T) {
	t.Parallel()

	plan := mustPlan(t, pipeline.Effect("a", pipeline.StepFuncs{
		Run: func(context.Context, *pipeline.StepContext) error { return nil },
		Undo: func(context.Context, *pipeline.StepContext) error {
			return fmt.Errorf("undo: %w", &sshAuthError{host: "h"})
		},
	}.Step()))
	j := pipeline.MemoryJournal()

	_, err := pipeline.Run(t.Context(), plan, j)
	require.NoError(t, err)

	_, err = pipeline.Rollback(t.Context(), plan, j)
	require.Error(t, err)

	events, err := j.Events()
	require.NoError(t, err)

	info := errDetailEvent(t, events, pipeline.EventUndoFinished, "p/a").Error
	require.NotNil(t, info)
	assert.Equal(t, "SSH_AUTH_FAILED", info.Code)
	assert.Contains(t, string(info.Details), `"host":"h"`)

	st, err := j.State()
	require.NoError(t, err)
	assert.Equal(t, info, st.Element("p/a").UndoError)
	assert.Contains(t, pipeline.DescribeState(st), "undo failed: undo: ssh: handshake failed with h [SSH_AUTH_FAILED]")
}

func TestErrorInfo_AFailedItemCarriesItsError(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(
		func(_ context.Context, s *pipeline.StepContext) error {
			items := s.NewItems()
			items.Add("node1", nil, "upgraded")
			items.AddWith("node2", fmt.Errorf("upgrade: %w", &sshAuthError{host: "node2"}), "", map[string]int{"port": 22})
			items.Add("node3", context.DeadlineExceeded, "")
			require.NoError(t, s.Item("node4", pipeline.ItemFailed, "by hand"))

			return items.Err()
		}))))
	require.Error(t, out.err)

	items := out.state.Items("p/a")
	assert.Nil(t, items["node1"].Error, "a passed item has no error")
	assert.Nil(t, items["node4"].Error, "nor one recorded without an error")

	node2 := items["node2"]
	assert.Equal(t, pipeline.ItemFailed, node2.Status)
	assert.Equal(t, "upgrade: ssh: handshake failed with node2", node2.Message)
	assert.JSONEq(t, `{"port":22}`, string(node2.Data), "the item's own data is kept apart")
	require.NotNil(t, node2.Error)
	assert.Equal(t, "upgrade: ssh: handshake failed with node2", node2.Error.Message)
	assert.Equal(t, "SSH_AUTH_FAILED", node2.Error.Code)
	assert.JSONEq(t, `{"host":"node2","checked":["publickey","password"]}`, string(node2.Error.Details))

	require.NotNil(t, items["node3"].Error)
	assert.Equal(t, pipeline.ErrorTimeout, items["node3"].Error.Kind)

	// The step's own error joins the items', each prefixed with its id: its
	// code is found as any is, the first in the chain.
	assert.Equal(t, "SSH_AUTH_FAILED", out.state.Element("p/a").Error.Code)
}

func TestErrorInfo_RoundTripsThroughTheJournal(t *testing.T) {
	t.Parallel()

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(
		func(_ context.Context, s *pipeline.StepContext) error {
			items := s.NewItems()
			items.Add("node1", &sshAuthError{host: "node1"}, "")

			return pipeline.Permanent(items.Err())
		})).Tries(2, 0)))
	require.Error(t, out.err)

	var buf bytes.Buffer

	enc := json.NewEncoder(&buf)
	for _, e := range out.events {
		require.NoError(t, enc.Encode(e))
	}

	var read []pipeline.Event

	dec := json.NewDecoder(&buf)
	for dec.More() {
		var e pipeline.Event

		require.NoError(t, dec.Decode(&e))
		read = append(read, e)
	}

	st, err := pipeline.Replay(read)
	require.NoError(t, err)

	want := out.state.Element("p/a").Error
	require.NotNil(t, want)
	assert.True(t, want.Permanent)
	assert.Equal(t, "SSH_AUTH_FAILED", want.Code)
	assert.Equal(t, want, st.Element("p/a").Error)
	assert.Equal(t, out.state.Items("p/a"), st.Items("p/a"))
	assert.Equal(t, "SSH_AUTH_FAILED", st.Items("p/a")["node1"].Error.Code)
}

func TestErrorInfo_ShownWithTheMessage(t *testing.T) {
	t.Parallel()

	_, out := errDetailRun(t, fmt.Errorf("connect: %w", &sshAuthError{host: "node7"}))

	assert.Contains(t, pipeline.DescribeState(out.state), "connect: ssh: handshake failed with node7 [SSH_AUTH_FAILED]")

	var b strings.Builder

	plain := pipeline.NewPlainObserver(&b)
	for _, e := range out.events {
		plain.OnEvent(t.Context(), e)
	}

	assert.Contains(t, b.String(), "✗ a — connect: ssh: handshake failed with node7 [SSH_AUTH_FAILED]")
}

// ErrorInfo stays comparable: a map key must be, as == needs.
var _ = map[pipeline.ErrorInfo]bool{}

// Details are written as the JSON value they hold, not as a string, and read
// back as they were written.
func TestDetailsJSON_IsWrittenAsItsValue(t *testing.T) {
	t.Parallel()

	info := pipeline.ErrorInfo{Kind: pipeline.ErrorPlain, Message: "m", Code: "C", Details: `{"a":[1,"<b>"]}`}

	line, err := json.Marshal(info)
	require.NoError(t, err)
	assert.JSONEq(t, `{"kind":"error","message":"m","code":"C","details":{"a":[1,"<b>"]}}`, string(line))
	assert.Contains(t, string(line), `"details":{"a":[1,"\u003cb\u003e"]}`, "the value, as json.RawMessage writes it")

	var back pipeline.ErrorInfo

	require.NoError(t, json.Unmarshal(line, &back))
	assert.JSONEq(t, string(info.Details), string(back.Details))
	assert.Equal(t, []byte(back.Details), []byte(back.Details.Raw()))

	var got struct{ A []any }

	require.NoError(t, back.Details.Decode(&got))
	assert.Equal(t, []any{1.0, "<b>"}, got.A)

	// No details: nothing is written, null reads as none, and Decode
	// leaves its value alone.
	line, err = json.Marshal(pipeline.ErrorInfo{Kind: pipeline.ErrorPlain, Message: "m"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"kind":"error","message":"m"}`, string(line))
	assert.NotContains(t, string(line), "details")

	var none pipeline.ErrorInfo

	require.NoError(t, json.Unmarshal([]byte(`{"kind":"error","message":"m","details":null}`), &none))
	assert.Empty(t, none.Details)
	assert.Nil(t, none.Details.Raw())

	untouched := map[string]int{"kept": 1}
	require.NoError(t, none.Details.Decode(&untouched))
	assert.Equal(t, map[string]int{"kept": 1}, untouched)

	bad := pipeline.DetailsJSON("{not json")
	assert.Error(t, bad.Decode(&got))
}

// JOURNAL.md names every field of an error.
func TestErrorInfo_JournalDocNamesEveryField(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("JOURNAL.md")
	require.NoError(t, err)

	for f := range reflect.TypeFor[pipeline.ErrorInfo]().Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		assert.Contains(t, string(raw), "`"+name+"`", "ErrorInfo's %q is not in JOURNAL.md", name)
	}
}

// configError is an error a step might return about its configuration.
type configError struct {
	file, key string
}

func (e *configError) Error() string { return e.file + ": " + e.key + " is not set" }

// ErrorCode is the code an operator's tool acts on.
func (e *configError) ErrorCode() string { return "CONFIG_MISSING_KEY" }

// ErrorDetails says what was checked, and what to do about it.
func (e *configError) ErrorDetails() any {
	return map[string]string{"file": e.file, "key": e.key, "fix": "set " + e.key + " in " + e.file}
}

func ExampleErrorCoder() {
	plan, err := pipeline.NewPlan("deploy", pipeline.Effect("configure", pipeline.StepFunc(
		func(context.Context, *pipeline.StepContext) error {
			return fmt.Errorf("configure: %w", &configError{file: "app.toml", key: "region"})
		})))
	if err != nil {
		fmt.Println(err)

		return
	}

	j := pipeline.MemoryJournal()
	_, _ = pipeline.Run(context.Background(), plan, j)

	st, err := j.State()
	if err != nil {
		fmt.Println(err)

		return
	}

	failure := st.Element("deploy/configure").Error
	fmt.Println(failure.Code)
	fmt.Println(failure.Details)

	var details struct{ Fix string }
	if err := failure.Details.Decode(&details); err != nil {
		fmt.Println(err)

		return
	}

	fmt.Println(details.Fix)

	// Output:
	// CONFIG_MISSING_KEY
	// {"file":"app.toml","fix":"set region in app.toml","key":"region"}
	// set region in app.toml
}

// Masking can lengthen details: ones that fit before it and not after are
// dropped, so recorded details never exceed MaxErrorDetailsBytes.
func TestErrorInfo_DetailsOverTheLimitOnceMaskedAreDropped(t *testing.T) {
	t.Parallel()

	const secret = "abcd" // The shortest secret that is masked, four bytes, as "[secret]".

	inputs := pipeline.WithInputs(struct{ Token pipeline.Secret }{pipeline.NewSecret(secret)})

	fits := strings.Repeat(secret+" ", (pipeline.MaxErrorDetailsBytes-16)/len(secret+" "))
	require.Less(t, len(fits)+2, pipeline.MaxErrorDetailsBytes, "fits before masking")

	info, _ := errDetailRun(t, detailedError{details: fits, err: errors.New("boom")}, inputs)
	assert.Empty(t, info.Details, "over the limit once masked")

	info, _ = errDetailRun(t, detailedError{details: secret + " once", err: errors.New("boom")}, inputs)
	assert.JSONEq(t, `"[secret] once"`, string(info.Details))
}
