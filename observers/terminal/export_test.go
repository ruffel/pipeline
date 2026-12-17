package terminal

import (
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// WithBackgroundQuery has the observer ask ask, in place of the terminal,
// whether the background is dark.
func WithBackgroundQuery(ask func() bool) Option {
	return func(o *Observer) {
		o.askBackground = func(*lipgloss.Renderer) bool { return ask() }
	}
}

// WithTrueColor has the observer draw in color, as on a terminal that
// supports it.
func WithTrueColor() Option {
	return func(o *Observer) { o.r.SetColorProfile(termenv.TrueColor) }
}
