// Package eventtext writes parts of an event as one line of text, for what
// this module shows of a run: the plain observer and the cli package.
package eventtext

import (
	"fmt"
	"strings"

	"github.com/ruffel/pipeline"
)

// ByStopAfter is the By of a stop that [pipeline.WithStopAfter] asked for,
// whose Who is the path of an element. JOURNAL.md reserves it.
const ByStopAfter = "stop-after"

// Error is an error's message on one line, with its code, if it has one,
// after it in brackets.
func Error(e *pipeline.ErrorInfo) string {
	if e.Code == "" {
		return OneLine(e.Message)
	}

	return OneLine(e.Message) + " [" + e.Code + "]"
}

// OneLine joins the lines of s with "; ", leaving out empty ones. A joined
// error has a line per error, and a stopped run's error is joined with
// [pipeline.ErrStopped].
func OneLine(s string) string {
	if !strings.Contains(s, "\n") {
		return s
	}

	var parts []string

	for l := range strings.Lines(s) {
		if l = strings.TrimSpace(l); l != "" {
			parts = append(parts, l)
		}
	}

	return strings.Join(parts, "; ")
}

// Count says how many of something there are, such as "1 warning" or
// "2 warnings".
func Count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}

	return fmt.Sprintf("%d %ss", n, what)
}
