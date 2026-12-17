package pipeline

import (
	"bytes"
	"encoding/json"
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
// identifies nothing.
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
// key or a number.
type ErrorDetailer interface {
	ErrorDetails() any
}

// errorExtras fills in info's code, details and permanence from err.
func errorExtras(info *ErrorInfo, err error) {
	// Whether the code, the details and a PermanentError have been found.
	var code, details, perm bool

	walkOwnErrors(err, func(e error) bool {
		if c, is := errorAs[ErrorCoder](e); is && !code {
			// A panic decides as a code would, leaving none.
			s, ok := safeCode(c)
			if !ok || s != "" {
				code, info.Code = true, validCode(s)
			}
		}

		if d, is := errorAs[ErrorDetailer](e); is && !details {
			v, ok := safeDetails(d)
			if !ok || v != nil {
				details = true

				if ok {
					info.Details = encodeDetails(v)
				}
			}
		}

		if _, is := errorAs[*PermanentError](e); is {
			perm = true
		}

		return code && details && perm
	})

	info.Permanent = perm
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

// safeCode returns c's code, and false if ErrorCode panics.
func safeCode(c ErrorCoder) (string, bool) {
	var code string

	ok := recovered(func() bool {
		code = c.ErrorCode()

		return true
	})

	return code, ok
}

// safeDetails returns d's details, and false if ErrorDetails panics.
func safeDetails(d ErrorDetailer) (any, bool) {
	var v any

	ok := recovered(func() bool {
		v = d.ErrorDetails()

		return true
	})

	return v, ok
}

// validCode returns code if it may be recorded, and "" if not.
func validCode(code string) string {
	if len(code) > MaxErrorCodeBytes {
		return ""
	}

	for i := range len(code) {
		switch c := code[i]; {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case c == '_', c == '-', c == '.', c == ':', c == '/':
		default:
			return ""
		}
	}

	return code
}

// encodeDetails encodes details, or returns nil if they can't be
// recorded. A panic in a MarshalJSON method is a failure to encode.
func encodeDetails(details any) DetailsJSON {
	var raw json.RawMessage

	ok := recovered(func() bool {
		var err error

		raw, err = json.Marshal(details)

		return err == nil
	})

	// The size limit keeps the details far from JSON's depth limit, which
	// they would otherwise have to be checked against inside an event.
	if !ok || len(raw) > MaxErrorDetailsBytes || bytes.Equal(raw, []byte("null")) {
		return ""
	}

	return DetailsJSON(raw)
}

// errorExtras redacts info's code and details, which are dropped if they
// can't be redacted, would be changed by it, or, for details, are over
// MaxErrorDetailsBytes once masked.
func (r *redactor) errorExtras(info *ErrorInfo) {
	if info.Code != "" && r.text(info.Code) != info.Code {
		info.Code = ""
	}

	if info.Details == "" {
		return
	}

	// Masking can lengthen details, so the limit is checked again after it.
	details := r.json(info.Details.Raw())
	if len(details) > MaxErrorDetailsBytes || bytes.Equal(details, failedJSON()) || r.holdsJSON(details) {
		info.Details = ""

		return
	}

	info.Details = DetailsJSON(details)
}
