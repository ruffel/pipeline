package terminal_test

import (
	"bytes"
	"sync/atomic"
	"testing"

	"github.com/ruffel/pipeline/observers/terminal"
	"github.com/stretchr/testify/assert"
)

// colour10Palette is the default palette with every color set to c.
func colour10Palette(c terminal.Color) terminal.Palette {
	p := terminal.DefaultPalette()
	p.Primary, p.Muted, p.Output = c, c, c
	p.Success, p.Warning, p.Error, p.Info = c, c, c, c

	return p
}

// colour10Draw draws a short run in color with p, on a terminal whose
// background is dark if dark is, and returns what was drawn and how often
// the terminal was asked for its background.
func colour10Draw(t *testing.T, p terminal.Palette, dark bool) (string, int32) {
	t.Helper()

	var (
		buf   bytes.Buffer
		asked atomic.Int32
	)

	obs := terminal.New(&buf, terminal.WithTrueColor(), terminal.WithPalette(p),
		terminal.WithBackgroundQuery(func() bool {
			asked.Add(1)

			return dark
		}))

	for _, e := range runEvents() {
		obs.OnEvent(t.Context(), e)
	}

	return buf.String(), asked.Load()
}

// An adaptive color is drawn in its light or its dark form, as the
// terminal's background is.
func TestColor_AdaptsToTheBackground(t *testing.T) {
	t.Parallel()

	p := colour10Palette(terminal.Color{Light: "#010203", Dark: "#040506"})

	light, asked := colour10Draw(t, p, false)
	assert.Equal(t, int32(1), asked)
	assert.Contains(t, light, "\x1b[38;2;1;2;3m")
	assert.NotContains(t, light, "\x1b[38;2;4;5;6m")

	dark, asked := colour10Draw(t, p, true)
	assert.Equal(t, int32(1), asked)
	assert.Contains(t, dark, "\x1b[38;2;4;5;6m")
	assert.NotContains(t, dark, "\x1b[38;2;1;2;3m")
}

// A fixed color is drawn the same on either background, as a hex color or
// an ANSI code, and the terminal isn't asked for a background that changes
// nothing.
func TestColor_FixedNeedsNoBackground(t *testing.T) {
	t.Parallel()

	for c, want := range map[string]string{
		"#0A0B0C": "\x1b[38;2;10;11;12m",
		"#F00":    "\x1b[38;2;255;0;0m",
		"200":     "\x1b[38;5;200m",
		"9":       "\x1b[91m",
	} {
		out, asked := colour10Draw(t, colour10Palette(terminal.Fixed(c)), false)
		assert.Zero(t, asked, c)
		assert.Contains(t, out, want, c)
	}
}

// The zero Color leaves text in the terminal's own color.
func TestColor_ZeroIsNoColor(t *testing.T) {
	t.Parallel()

	out, asked := colour10Draw(t, colour10Palette(terminal.Color{}), false)
	assert.Zero(t, asked)
	assert.NotContains(t, out, "\x1b[3", "no foreground color of any kind")
	assert.Contains(t, out, "Pipeline passed")
}
