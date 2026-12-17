package pipeline

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// DetailsJSON is an error's details as JSON text, as [ErrorInfo.Details]
// holds them. It is a string, so that ErrorInfo can be compared with ==,
// and it is written in the journal as the JSON value it holds, not as a
// string: {"details":{"host":"node7"}}. The empty DetailsJSON is no
// details.
type DetailsJSON string

// MarshalJSON returns the JSON value d holds, or null if d is empty.
func (d DetailsJSON) MarshalJSON() ([]byte, error) {
	if d == "" {
		return []byte("null"), nil
	}

	return []byte(d), nil
}

// UnmarshalJSON keeps the JSON value data as d. Null leaves d as it is.
func (d *DetailsJSON) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		return nil
	}

	*d = DetailsJSON(data)

	return nil
}

// Raw returns the JSON value d holds, or nil if d is empty.
func (d DetailsJSON) Raw() json.RawMessage {
	if d == "" {
		return nil
	}

	return json.RawMessage(d)
}

// Decode decodes the details into v, as [json.Unmarshal] does. If d is
// empty, there are no details: Decode leaves v as it is and returns nil.
func (d DetailsJSON) Decode(v any) error {
	if d == "" {
		return nil
	}

	return json.Unmarshal([]byte(d), v)
}

// Limits on what a failure records of an error's code and details.
const (
	// MaxErrorCodeBytes is the longest code an [ErrorCoder] can give.
	MaxErrorCodeBytes = 64
	// MaxErrorDetailsBytes caps the encoded details an [ErrorDetailer] can
	// give, as [MaxItemDataBytes] caps an item's data.
	MaxErrorDetailsBytes = 4 << 10
)

// ErrorCoder is an error with a stable code of its own, such as
// "SSH_AUTH_FAILED", for an operator or a tool to act on without parsing the
// message. A step's error, an Undo's, or one given to [Items.Add] that is or
// wraps an ErrorCoder has its code recorded in [ErrorInfo.Code].
//
// A code is up to [MaxErrorCodeBytes] bytes of ASCII letters, digits and the
// characters "_", "-", ".", ":" and "/". One that is not, or that the run's
// redaction would change, such as one that holds the value of an input
// [Secret], is left out: a code is an identifier, and one partly masked
// identifies nothing. A [LevelWarn] message at the same path, just before
// the event that records the failure, then says why, without the code.
type ErrorCoder interface {
	ErrorCode() string
}

// ErrorDetailer is an error with structured details of its own, such as
// what was checked and what an operator might do about it. An error that is
// or wraps an ErrorDetailer has its details recorded, as JSON, in
// [ErrorInfo.Details], durably with the failure.
//
// The details are encoded when the failure is recorded, and redacted as an
// item's data is: every string in them is redacted as a message is. They
// are left out, and the failure recorded without them, if they can't be
// encoded, are larger than [MaxErrorDetailsBytes] encoded, or hold the
// value of an input [Secret] where redaction does not reach, in an object's
// key or a number. A [LevelWarn] message at the same path, just before the
// event that records the failure, then says why, such as "error details
// dropped: 5120 bytes encoded, over the 4096 limit", without the details.
type ErrorDetailer interface {
	ErrorDetails() any
}

// errorExtras fills in info's code, details and permanence from err, and
// notes why a code or details err gave were left out.
func errorExtras(info *ErrorInfo, err error) {
	// Whether the code, the details and a PermanentError have been found.
	var code, details, perm bool

	walkOwnErrors(err, func(e error) bool {
		if c, is := errorAs[ErrorCoder](e); is && !code {
			code = info.takeCode(c)
		}

		if d, is := errorAs[ErrorDetailer](e); is && !details {
			details = info.takeDetails(d)
		}

		if _, is := errorAs[*PermanentError](e); is {
			perm = true
		}

		return code && details && perm
	})

	info.Permanent = perm
}

// takeCode records c's code in info, or why it is left out, and reports
// whether c decided: it gave a code, one that can't be recorded, or
// panicked. An empty code does not decide.
func (info *ErrorInfo) takeCode(c ErrorCoder) bool {
	code, why := safeCode(c)
	if why == "" && code == "" {
		return false
	}

	if why == "" {
		why = codeProblem(code)
	}

	if why == "" {
		info.Code = code
	}

	info.codeDropped = why

	return true
}

// takeDetails records d's details in info, or why they are left out, and
// reports whether d decided, as takeCode does. Nil details do not decide.
func (info *ErrorInfo) takeDetails(d ErrorDetailer) bool {
	details, why := safeDetails(d)
	if why == "" && details == nil {
		return false
	}

	if why == "" {
		info.Details, why = encodeDetails(details)
	}

	info.detailsDropped = why

	return true
}

// walkOwnErrors calls visit with err and each error it wraps, depth first,
// until visit returns true, and does not go beneath a [*StepError].
func walkOwnErrors(err error, visit func(error) bool) bool {
	if err == nil {
		return false
	}

	if visit(err) {
		return true
	}

	if _, ok := err.(*StepError); ok { //nolint:errorlint // Only err itself: a StepError beneath it is reached in turn.
		return false
	}

	switch x := err.(type) { //nolint:errorlint // Each layer is looked at in turn, unlike errors.As.
	case interface{ Unwrap() error }:
		return walkOwnErrors(x.Unwrap(), visit)
	case interface{ Unwrap() []error }:
		for _, e := range x.Unwrap() {
			if walkOwnErrors(e, visit) {
				return true
			}
		}
	}

	return false
}

// errorAs returns err as a T, if it is one or its As method, as errors.As
// calls it, gives one. It looks at err alone, not at what err wraps.
func errorAs[T any](err error) (T, bool) {
	if t, ok := err.(T); ok {
		return t, true
	}

	var t T

	if x, ok := err.(interface{ As(target any) bool }); ok && recovered(func() bool { return x.As(&t) }) {
		return t, true
	}

	return t, false
}

// recovered calls fn, and reports what it returns, or false if it panics.
func recovered(fn func() bool) bool {
	ok := false

	func() {
		defer func() { _ = recover() }()

		ok = fn()
	}()

	return ok
}

// catch calls fn, and returns what it panicked with, and whether it did.
func catch(fn func()) (any, bool) {
	var v any

	panicked := true

	func() {
		defer func() {
			if panicked {
				v = recover()
			}
		}()

		fn()

		panicked = false
	}()

	return v, panicked
}

// safeCode returns c's code, or why there is none if ErrorCode panics.
func safeCode(c ErrorCoder) (string, string) {
	var code string

	if v, panicked := catch(func() { code = c.ErrorCode() }); panicked {
		return "", fmt.Sprintf("ErrorCode panicked: %v", v)
	}

	return code, ""
}

// safeDetails returns d's details, or why there are none if ErrorDetails
// panics.
func safeDetails(d ErrorDetailer) (any, string) {
	var details any

	if v, panicked := catch(func() { details = d.ErrorDetails() }); panicked {
		return nil, fmt.Sprintf("ErrorDetails panicked: %v", v)
	}

	return details, ""
}

// codeProblem returns why code may not be recorded, or "" if it may.
func codeProblem(code string) string {
	if len(code) > MaxErrorCodeBytes {
		return fmt.Sprintf("%d bytes, over the %d limit", len(code), MaxErrorCodeBytes)
	}

	for i := range len(code) {
		switch c := code[i]; {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case c == '_', c == '-', c == '.', c == ':', c == '/':
		default:
			return fmt.Sprintf("not a valid code (must be at most %d bytes of A-Z a-z 0-9 _-.:/)", MaxErrorCodeBytes)
		}
	}

	return ""
}

// encodeDetails encodes details, or returns why they can't be recorded. A
// panic in a MarshalJSON method is a failure to encode. Details that encode
// as null are none, and no failure.
func encodeDetails(details any) (DetailsJSON, string) {
	var (
		raw    json.RawMessage
		failed string
	)

	// The error is formatted inside catch too: it may wrap a MarshalJSON
	// method's own error, whose Error method may panic.
	if v, panicked := catch(func() {
		var err error
		if raw, err = json.Marshal(details); err != nil {
			failed = "could not be encoded: " + err.Error()
		}
	}); panicked {
		return "", fmt.Sprintf("could not be encoded: panic: %v", v)
	}

	switch {
	case failed != "":
		return "", failed
	// The size limit keeps the details far from JSON's depth limit, which
	// they would otherwise have to be checked against inside an event.
	case len(raw) > MaxErrorDetailsBytes:
		return "", fmt.Sprintf("%d bytes encoded, over the %d limit", len(raw), MaxErrorDetailsBytes)
	case bytes.Equal(raw, []byte("null")):
		return "", ""
	}

	return DetailsJSON(raw), ""
}

// errorExtras redacts info's code and details, which are dropped if they
// can't be redacted, would be changed by it, or, for details, are over
// MaxErrorDetailsBytes once masked. Why one is dropped is noted in info.
func (r *redactor) errorExtras(info *ErrorInfo) {
	if info.Code != "" && r.text(info.Code) != info.Code {
		info.codeDropped = "would be changed by redaction"
		if r.holds(info.Code) {
			info.codeDropped = "would show an input secret"
		}

		info.Code = ""
	}

	if info.Details == "" {
		return
	}

	// Masking can lengthen details, so the limit is checked again after it.
	details := r.json(info.Details.Raw())

	switch {
	case bytes.Equal(details, failedJSON()):
		info.detailsDropped = "could not be redacted"
	case len(details) > MaxErrorDetailsBytes:
		info.detailsDropped = fmt.Sprintf("%d bytes once masked, over the %d limit", len(details), MaxErrorDetailsBytes)
	case r.holdsJSON(details):
		info.detailsDropped = "would show an input secret"
	default:
		info.Details = DetailsJSON(details)

		return
	}

	info.Details = ""
}

// takeDropped returns info without its notes of what was dropped, and
// those notes, as messages for whoever is watching.
func (info *ErrorInfo) takeDropped() (*ErrorInfo, []string) {
	if info == nil || info.codeDropped == "" && info.detailsDropped == "" {
		return info, nil
	}

	var notes []string

	if info.codeDropped != "" {
		notes = append(notes, "error code dropped: "+info.codeDropped)
	}

	if info.detailsDropped != "" {
		notes = append(notes, "error details dropped: "+info.detailsDropped)
	}

	clean := *info
	clean.codeDropped, clean.detailsDropped = "", ""

	return &clean, notes
}
