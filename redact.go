package pipeline

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// redactionFailed replaces a string the redactor could not process. The
// original is never written in its place.
const redactionFailed = "[redaction failed]"

// redactor applies a consumer's redaction function, safely.
//
// It replaces exact substrings. A secret written in another form, such as
// URL-encoded ("%40" for "@") or escaped inside a JSON string in free text
// ("\"" for a quote), is not found in a message or an output line. In the
// data of an event each string is decoded before it is redacted, so JSON
// escaping there does not hide a secret, but the keys of objects in that
// data are not redacted at all.
type redactor struct {
	fn func(string) string
	// secrets are the values of the run's input secrets, longest first. They
	// are masked wherever they appear, before fn is applied.
	secrets []string
}

// active reports whether there is anything to redact with.
func (r *redactor) active() bool {
	return r != nil && (r.fn != nil || len(r.secrets) > 0)
}

// text redacts s. If the function panics, s is replaced whole: a string that
// could not be checked must not be written.
func (r *redactor) text(s string) string {
	if !r.active() || s == "" {
		return s
	}

	for _, secret := range r.secrets {
		s = strings.ReplaceAll(s, secret, secretMask)
	}

	if r.fn == nil {
		return s
	}

	out := redactionFailed

	func() {
		defer func() { _ = recover() }()

		out = r.fn(s)
	}()

	return out
}

// event redacts the free text in e: messages, output lines, errors, and the
// strings inside the data of a custom event, an item or an attempt. Names,
// paths, labels, keys and recorded values are left alone: they are the
// plan's and the step's own data, which must not be secret. Record and Item
// refuse a value or ID that holds an input secret, rather than redact it,
// and Custom, Items.Record and WithRunData refuse data that holds one where
// this does not reach: see keepsJSON.
func (r *redactor) event(e Event) Event {
	if !r.active() {
		return e
	}

	e.Message = r.text(e.Message)
	e.Line = r.text(e.Line)

	if e.Error != nil {
		info := *e.Error
		info.Message = r.text(info.Message)
		info.Stack = r.text(info.Stack)
		r.errorExtras(&info)
		e.Error = &info
	}

	if e.Kind == EventCustom || e.Kind == EventItem || e.Kind == EventRunStarted {
		if len(e.Data) > 0 {
			e.Data = r.json(e.Data)
		}
	}

	return e
}

// json redacts every string value in raw, leaving keys, numbers and
// structure as they are: a secret used as a key is kept. If raw can't be
// rewritten it is replaced whole.
func (r *redactor) json(raw json.RawMessage) json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var v any

	if err := dec.Decode(&v); err != nil {
		return failedJSON()
	}

	out, err := json.Marshal(r.value(v))
	if err != nil {
		return failedJSON()
	}

	return out
}

func (r *redactor) value(v any) any {
	switch x := v.(type) {
	case string:
		return r.text(x)
	case []any:
		for i := range x {
			x[i] = r.value(x[i])
		}

		return x
	case map[string]any:
		for k := range x {
			x[k] = r.value(x[k])
		}

		return x
	default:
		return v
	}
}

// holds reports whether s contains one of the run's input secrets: one
// that text would mask.
func (r *redactor) holds(s string) bool {
	if r == nil {
		return false
	}

	for _, secret := range r.secrets {
		if strings.Contains(s, secret) {
			return true
		}
	}

	return false
}

// holdsJSON reports whether raw holds one of the run's input secrets, in a
// string, an object key or a number. Strings are compared as decoded, so a
// secret is found however the encoding escaped it. Every token is checked,
// not a decoded value, so a key that repeats cannot hide an earlier value.
func (r *redactor) holdsJSON(raw json.RawMessage) bool {
	if r == nil || len(r.secrets) == 0 {
		return false
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return false
		}

		if err != nil {
			// It was encoded by this package, so this should not happen. Look
			// at the bytes as they are.
			return r.holds(string(raw))
		}

		switch x := tok.(type) {
		case string:
			if r.holds(x) {
				return true
			}
		case json.Number:
			if r.holds(x.String()) {
				return true
			}
		}
	}
}

// keepsJSON reports whether raw holds one of the run's input secrets where
// redaction does not reach it: in an object key or a number. Strings are
// left out: redaction masks a secret in them, and the mask it leaves, which
// may hold a short secret such as "cret", is not the secret. Keys are
// compared as decoded, as holdsJSON compares strings, and every one is
// checked, a key that repeats included.
func (r *redactor) keepsJSON(raw json.RawMessage) bool {
	if r == nil || len(r.secrets) == 0 || len(raw) == 0 {
		return false
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var w jsonPlace

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return false
		}

		if err != nil {
			// It was encoded by this package, so this should not happen. Look
			// at the bytes as they are.
			return r.holds(string(raw))
		}

		switch x := tok.(type) {
		case json.Delim:
			w.delim(x)
		case string:
			if !w.key() {
				w.ended()
			} else if r.holds(x) {
				return true
			}
		case json.Number:
			if r.holds(x.String()) {
				return true
			}

			w.ended()
		default:
			w.ended()
		}
	}
}

// jsonPlace follows where a json.Decoder's tokens are, so that an object's
// keys can be told from its string values.
type jsonPlace struct {
	// in holds the objects and arrays the tokens are in, innermost last.
	in []jsonContainer
}

// jsonContainer is an object or an array that a jsonPlace is in: whether
// it is an object, and if so whether a key is next.
type jsonContainer struct{ object, keyNext bool }

// delim enters or leaves an object or an array.
func (p *jsonPlace) delim(d json.Delim) {
	switch d {
	case '{':
		p.in = append(p.in, jsonContainer{object: true, keyNext: true})
	case '[':
		p.in = append(p.in, jsonContainer{})
	default:
		p.in = p.in[:len(p.in)-1]
		p.ended()
	}
}

// key reports whether the next string is an object's key, and if it is,
// notes that the key's value comes after it.
func (p *jsonPlace) key() bool {
	n := len(p.in)
	if n == 0 || !p.in[n-1].keyNext {
		return false
	}

	p.in[n-1].keyNext = false

	return true
}

// ended notes that a value has ended: in an object, a key comes next.
func (p *jsonPlace) ended() {
	if n := len(p.in); n > 0 && p.in[n-1].object {
		p.in[n-1].keyNext = true
	}
}

// failedJSON is redactionFailed as a JSON string.
func failedJSON() json.RawMessage {
	return json.RawMessage(`"` + redactionFailed + `"`)
}

// redactedError is an error whose message has been redacted. It still
// unwraps to the original, so errors.Is and errors.As work on it.
type redactedError struct {
	text string
	err  error
}

func (e *redactedError) Error() string {
	return e.text
}

func (e *redactedError) Unwrap() error {
	return e.err
}

// err returns err with its message redacted.
func (r *redactor) err(err error) error {
	if !r.active() || err == nil {
		return err
	}

	return &redactedError{text: r.text(err.Error()), err: err}
}
