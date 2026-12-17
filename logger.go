package pipeline

import (
	"context"
	"encoding"
	"fmt"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Logger returns a logger whose records are the step's messages, for a
// library that logs to a [*slog.Logger]. A record is a message as
// [StepContext.Info] and [StepContext.Warn] write one: best-effort,
// redacted, and dropped once the step has returned.
//
// The level picks the message's level:
//
//   - below [slog.LevelInfo], such as Debug: dropped.
//   - from [slog.LevelInfo] up to [slog.LevelWarn]: [LevelInfo].
//   - [slog.LevelWarn] and above, Error among them: [LevelWarn].
//
// An Error record does not fail the step, and is not a warning that
// [State.Warnings] lists: for that, the step calls
// [StepContext.RecordWarning] or returns an error.
//
// The attributes are written after the message as key=value pairs,
// separated by spaces, as [slog.TextHandler] writes them: a value is quoted
// if it is empty or holds a space, a quote, an "=" or a character that is
// not printable, so a value of several lines stays on the message's first
// line. A group's keys are prefixed with its name and a dot, and those of
// [slog.Logger.WithGroup] too. The message itself is kept as it is, as
// Info keeps it.
//
// Each key and value is redacted before it is quoted, as the message is
// afterwards, so quoting cannot hide an input [Secret] from the run's
// redactor. A Secret given as a value, or a pointer to one, is written as
// "[secret]", and a nil *Secret as "<nil>".
//
// The record's time, source and context are not used: the message is
// stamped by the run's clock, as every event is. The logger and those made
// from it are safe to use from several goroutines.
func (s *StepContext) Logger() *slog.Logger {
	return slog.New(&stepHandler{s: s})
}

// stepHandler is the [slog.Handler] of a step's Logger. It is never
// changed once made: WithAttrs and WithGroup return new handlers.
type stepHandler struct {
	s *StepContext
	// attrs are the attributes from WithAttrs, already written, each with
	// a space before it.
	attrs string
	// group is the prefix of later keys: the names given to WithGroup, each
	// followed by a dot.
	group string
}

// Enabled reports whether a record at level would be written: one at Info
// or above, while the step is running.
func (h *stepHandler) Enabled(_ context.Context, level slog.Level) bool {
	if level < slog.LevelInfo {
		return false
	}

	s := h.s

	s.mu.Lock()
	defer s.mu.Unlock()

	return !s.closed && s.r != nil
}

// Handle records r as a message of the step.
func (h *stepHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level < slog.LevelInfo {
		return nil
	}

	level := LevelInfo
	if r.Level >= slog.LevelWarn {
		level = LevelWarn
	}

	var b strings.Builder

	b.WriteString(r.Message)
	b.WriteString(h.attrs)

	r.Attrs(func(a slog.Attr) bool {
		h.writeAttr(&b, h.group, a)

		return true
	})

	// Like Info and Warn, a record the step can no longer make is dropped
	// without an error: a library has no use for one.
	_ = h.s.emit(Event{Kind: EventMessage, Level: level, Message: b.String()})

	return nil
}

// WithAttrs returns a handler that writes attrs on every record, after the
// message and before the record's own.
func (h *stepHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}

	var b strings.Builder

	b.WriteString(h.attrs)

	for _, a := range attrs {
		h.writeAttr(&b, h.group, a)
	}

	return &stepHandler{s: h.s, attrs: b.String(), group: h.group}
}

// WithGroup returns a handler that puts the keys of later attributes in the
// group name. A group with no attributes in a record is not written.
func (h *stepHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}

	return &stepHandler{s: h.s, attrs: h.attrs, group: h.group + name + "."}
}

// writeAttr writes a to b as " key=value", with prefix before the key. A
// group is written as its attributes, with its name added to the prefix,
// or inline if it has no name. An empty attribute writes nothing.
func (h *stepHandler) writeAttr(b *strings.Builder, prefix string, a slog.Attr) {
	if !nilValueLogValuer(a.Value) {
		a.Value = a.Value.Resolve()
	}

	if a.Value.Kind() == slog.KindGroup {
		if a.Key != "" {
			prefix += a.Key + "."
		}

		for _, ga := range a.Value.Group() {
			h.writeAttr(b, prefix, ga)
		}

		return
	}

	if a.Equal(slog.Attr{}) {
		return
	}

	b.WriteByte(' ')
	b.WriteString(quoteIfNeeded(h.redact(prefix + a.Key)))
	b.WriteByte('=')
	b.WriteString(quoteIfNeeded(h.redact(valueText(a.Value))))
}

// nilValueLogValuer reports whether v is a nil pointer to a type whose
// LogValue has a value receiver, such as a nil *[Secret]. Resolving one
// panics, and slog writes the panic and a stack in its place; left as it
// is, it is written "<nil>", as [slog.TextHandler] writes a nil pointer.
func nilValueLogValuer(v slog.Value) bool {
	if v.Kind() != slog.KindLogValuer {
		return false
	}

	x := reflect.ValueOf(v.LogValuer())

	return x.Kind() == reflect.Pointer && x.IsNil() &&
		x.Type().Elem().Implements(reflect.TypeFor[slog.LogValuer]())
}

// redact applies the run's redactor to s.
func (h *stepHandler) redact(s string) string {
	if h.s.r == nil {
		return s
	}

	return h.s.r.redact.text(s)
}

// valueText is how v is written, before any quoting. A value's own Error,
// MarshalText or String method that panics, as one on a nil pointer can,
// never stops the step: a nil pointer is written "<nil>", as
// [slog.TextHandler] writes it, and any other panic as "!PANIC: " and what
// it panicked with.
func valueText(v slog.Value) string {
	text := "<nil>"

	func() {
		defer func() {
			if r := recover(); r != nil {
				if x := reflect.ValueOf(v.Any()); x.Kind() != reflect.Pointer || !x.IsNil() {
					text = fmt.Sprintf("!PANIC: %v", r)
				}
			}
		}()

		text = formatValue(v)
	}()

	return text
}

// formatValue is valueText, without its guard against panics.
func formatValue(v slog.Value) string {
	switch v.Kind() { //nolint:exhaustive // The others are written by String.
	case slog.KindTime:
		return v.Time().Format(time.RFC3339Nano)
	case slog.KindAny:
		switch x := v.Any().(type) {
		case error:
			return x.Error()
		case []byte:
			return string(x)
		case encoding.TextMarshaler:
			text, err := x.MarshalText()
			if err != nil {
				return "!ERROR:" + err.Error()
			}

			return string(text)
		default:
			return fmt.Sprintf("%+v", x)
		}
	default:
		return v.String()
	}
}

// quoteIfNeeded quotes s, as Go quotes a string, if it is empty or holds a
// space, a quote, an "=", a character that is not printable or bytes that
// are not UTF-8.
func quoteIfNeeded(s string) string {
	if s == "" || !utf8.ValidString(s) {
		return strconv.Quote(s)
	}

	for _, r := range s {
		if unicode.IsSpace(r) || r == '"' || r == '=' || !unicode.IsPrint(r) {
			return strconv.Quote(s)
		}
	}

	return s
}
