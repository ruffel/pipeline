module github.com/ruffel/pipeline/observers/terminal

go 1.26.0

// Published before the API was ready to be kept: use a v0 release.
//
// v1.0.1 exists only to retract both. The go command reads retractions from
// the highest version alone, so v0.12.0, the next release, could not.
retract [v1.0.0, v1.0.1]

require (
	github.com/charmbracelet/lipgloss v1.1.1
	github.com/muesli/termenv v0.16.0
	github.com/ruffel/pipeline v0.12.0
	github.com/stretchr/testify v1.12.1
)

require (
	github.com/aymanbagabas/go-osc52/v2 v2.0.1 // indirect
	github.com/charmbracelet/colorprofile v0.2.3-0.20250311203215-f60798e515dc // indirect
	github.com/charmbracelet/x/ansi v0.8.0 // indirect
	github.com/charmbracelet/x/cellbuf v0.0.13-0.20250311204145-2c3ea96c31dd // indirect
	github.com/charmbracelet/x/term v0.2.2 // indirect
	github.com/lucasb-eyer/go-colorful v1.2.0 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/mattn/go-runewidth v0.0.16 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	github.com/xo/terminfo v0.0.0-20220910002029-abceb7e1c41e // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/sys v0.51.0 // indirect
)
