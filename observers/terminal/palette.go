package terminal

import "github.com/charmbracelet/lipgloss"

// Color is a color for text, given once for a terminal with a light
// background and once for one with a dark background. The observer uses the
// one that suits the terminal it writes to.
//
// Each is either a hex color, such as "#73F59F" or "#F00", or an ANSI color
// code from "0" to "255", such as "63". On a terminal with fewer colors, a
// color is drawn as the nearest it has. An empty string, or one that is
// neither, leaves the text in the terminal's own color, so the zero Color is
// no color at all.
//
// Use [Fixed] for a color that is the same on either background.
type Color struct {
	Light string
	Dark  string
}

// Fixed returns a Color that is c on a light background and on a dark one.
func Fixed(c string) Color {
	return Color{Light: c, Dark: c}
}

// adaptive reports whether c differs between a light background and a
// dark one.
func (c Color) adaptive() bool {
	return c.Light != c.Dark
}

// terminalColor returns c as lipgloss has it.
func (c Color) terminalColor() lipgloss.TerminalColor {
	switch {
	case c.adaptive():
		return lipgloss.AdaptiveColor{Light: c.Light, Dark: c.Dark}
	case c.Light == "":
		return lipgloss.NoColor{}
	default:
		return lipgloss.Color(c.Light)
	}
}

// Palette is the colors and icons an [Observer] uses, so its output can be
// re-branded without changing its layout.
//
// The icons are those of the three commonest outcomes: passed, failed and
// skipped. The rest of the marks, such as a group starting, a stop, a gate
// waiting, an undo and a retry, are part of the layout and stay as they are.
type Palette struct {
	// Primary colors the run's boxes and the mark of a group starting or a
	// gate released.
	Primary Color
	// Muted dims what is secondary: guides, durations, descriptions.
	Muted Color
	// Output colors a step's stdout.
	Output Color

	// Success, Warning and Error color outcomes and what led to them: a
	// stop, a retry, a gate waiting, stderr. Info colors info messages and
	// undone steps.
	Success Color
	Warning Color
	Error   Color
	Info    Color

	// Icons.
	SuccessIcon string
	ErrorIcon   string
	SkipIcon    string
}

// DefaultPalette returns the palette an [Observer] uses unless given another
// with [WithPalette].
func DefaultPalette() Palette {
	return Palette{
		Primary: Fixed("63"),
		Muted:   Color{Light: "#999999", Dark: "#6C6C6C"},
		Output:  Color{Light: "#666666", Dark: "#999999"},
		Success: Color{Light: "#43BF6D", Dark: "#73F59F"},
		Warning: Fixed("#FFC72C"),
		Error:   Fixed("196"),
		Info:    Fixed("63"),

		SuccessIcon: "✓",
		ErrorIcon:   "✗",
		SkipIcon:    "⊘",
	}
}

// adaptive reports whether any of p's colors differs between a light
// background and a dark one, so the terminal's background matters.
func (p Palette) adaptive() bool {
	for _, c := range []Color{p.Primary, p.Muted, p.Output, p.Success, p.Warning, p.Error, p.Info} {
		if c.adaptive() {
			return true
		}
	}

	return false
}
