package pipeline_test

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The README's code is compiled and linted in examples/internal/readme, with
// what each block needs around it. These tests hold the README to that code.
//
// They live in this module, not the examples one, because go test reuses a
// passing result unless a file it read has changed, and it only looks again at
// files inside the test's own module: README.md is outside the examples one.

// readmeBlock is a fenced block of README.md, and the line its fence opens on.
type readmeBlock struct {
	line  int
	lang  string
	lines []string
}

// Every ```go block in the README must appear, as written, in a .go file of
// the examples module, where it is compiled and linted, or in a test of
// examples/internal/readme, where it is also run. There are no
// exemptions: a block that can't be compiled as it stands goes in a package of
// examples/internal/readme with what it needs around it.
func TestReadme_GoBlocksAreCompiled(t *testing.T) {
	t.Parallel()
	needExamples(t)

	sources := exampleSources(t)
	checked := 0

	for _, b := range readmeBlocks(t) {
		if b.lang != "go" {
			continue
		}

		checked++
		want := normaliseCode(b.lines)

		assert.True(t, containsCode(sources, want),
			"README.md:%d: this ```go block is in no .go file of examples/, so nothing compiles it:\n\n%s\n\n"+
				"Change the README and the code in examples/internal/readme together.",
			b.line, strings.Join(want, "\n"))
	}

	require.NotZero(t, checked, "found no ```go blocks in README.md")
}

// The tree the README says Describe prints for the upgrade plan is the one the
// examples module's test finds it prints.
func TestReadme_DescribeTreeIsTheUpgradePlans(t *testing.T) {
	t.Parallel()
	needExamples(t)

	want, err := os.ReadFile("examples/internal/readme/upgrade/testdata/describe.txt")
	require.NoError(t, err)

	for _, b := range readmeBlocks(t) {
		if b.lang == "text" && len(b.lines) > 0 && b.lines[0] == "upgrade" {
			assert.Equal(t, string(want), strings.Join(b.lines, "\n")+"\n",
				"README.md:%d: the Describe tree differs from the upgrade plan's", b.line)

			return
		}
	}

	t.Fatal("found no ```text block starting with upgrade in README.md")
}

// readmeBlocks returns README.md's fenced blocks, in order.
func readmeBlocks(t *testing.T) []readmeBlock {
	t.Helper()

	f, err := os.Open("README.md")
	require.NoError(t, err)

	defer func() { _ = f.Close() }()

	var (
		blocks []readmeBlock
		open   *readmeBlock
		n      int
	)

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		n++
		line := sc.Text()

		switch {
		case open == nil && strings.HasPrefix(line, "```"):
			open = &readmeBlock{line: n, lang: strings.TrimPrefix(line, "```")}
		case open != nil && line == "```":
			blocks = append(blocks, *open)
			open = nil
		case open != nil:
			open.lines = append(open.lines, line)
		}
	}

	require.NoError(t, sc.Err())

	if open != nil {
		t.Fatalf("README.md:%d: the block is never closed", open.line)
	}

	return blocks
}

// needExamples skips the test where the examples module is not beside this
// one: in the module as downloaded, which leaves out the modules nested in
// it, so that go test all in another module does not fail on it.
func needExamples(t *testing.T) {
	t.Helper()

	if _, err := os.Stat(filepath.Join("examples", "go.mod")); errors.Is(err, fs.ErrNotExist) {
		t.Skip("examples/ is not here: this is the module without its nested ones")
	}
}

// exampleSources returns the .go files that the README's code may be in,
// normalised.
func exampleSources(t *testing.T) [][]string {
	t.Helper()

	var sources [][]string

	err := filepath.WalkDir("examples", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !isExampleSource(path) {
			return err
		}

		src, err := os.ReadFile(path) //nolint:gosec // A file of this repository.
		if err != nil {
			return err
		}

		sources = append(sources, normaliseCode(strings.Split(string(src), "\n")))

		return nil
	})
	require.NoError(t, err)

	return sources
}

// isExampleSource reports whether path is a .go file that the README's code
// may be in: any of the examples module's but its tests, and the tests of
// examples/internal/readme, which hold the README's own tests.
func isExampleSource(path string) bool {
	path = filepath.ToSlash(path)

	if !strings.HasSuffix(path, ".go") {
		return false
	}

	return !strings.HasSuffix(path, "_test.go") || strings.HasPrefix(path, "examples/internal/readme/")
}

// normaliseCode makes code comparable however it is laid out around it: it
// drops //nolint directives, trailing spaces, leading, trailing and repeated
// blank lines, and the indentation common to every line.
func normaliseCode(lines []string) []string {
	var out []string

	for _, line := range lines {
		bare := line
		if i := strings.Index(bare, "//nolint"); i >= 0 {
			bare = bare[:i]
		}

		bare = strings.TrimRight(bare, " \t")

		switch {
		case bare == "" && strings.TrimSpace(line) != "":
			continue // A line that was only a directive.
		case bare == "" && (len(out) == 0 || out[len(out)-1] == ""):
			continue
		}

		out = append(out, bare)
	}

	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}

	var (
		indent string
		seen   bool
	)

	for _, line := range out {
		if line == "" {
			continue
		}

		lead := indentation(line)
		if !seen {
			indent, seen = lead, true
		}

		for !strings.HasPrefix(lead, indent) {
			indent = indent[:len(indent)-1]
		}
	}

	for i := range out {
		out[i] = strings.TrimPrefix(out[i], indent)
	}

	return out
}

func indentation(line string) string {
	return line[:len(line)-len(strings.TrimLeft(line, " \t"))]
}

func containsCode(sources [][]string, want []string) bool {
	for _, src := range sources {
		for i := range src {
			if codeAt(src, i, want) {
				return true
			}
		}
	}

	return false
}

// codeAt reports whether want is in src from line i on, all of it indented as
// src[i] is. Its first line may also end src[i] after a return or an
// assignment, so that an expression is found where it is used.
func codeAt(src []string, i int, want []string) bool {
	if len(want) == 0 || i+len(want) > len(src) {
		return false
	}

	indent := indentation(src[i])

	if rest := src[i][len(indent):]; rest != want[0] {
		before, found := strings.CutSuffix(rest, want[0])
		if !found || !exprPrefix(before) {
			return false
		}
	}

	for k := 1; k < len(want); k++ {
		switch {
		case want[k] == "" && src[i+k] != "":
			return false
		case want[k] != "" && src[i+k] != indent+want[k]:
			return false
		}
	}

	return true
}

// exprPrefix reports whether before can come ahead of an expression that the
// README shows on its own: a return, or an assignment.
func exprPrefix(before string) bool {
	return before == "return " || strings.HasSuffix(before, " := ") || strings.HasSuffix(before, " = ")
}

func TestReadme_NormaliseCode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{
			name: "common indentation goes, relative indentation stays",
			in:   []string{"\t\tfoo(", "\t\t\tbar,", "\t\t)"},
			want: []string{"foo(", "\tbar,", ")"},
		},
		{
			name: "a directive at the end of a line goes",
			in:   []string{"x := f() //nolint:gosec // The plan names it."},
			want: []string{"x := f()"},
		},
		{
			name: "a line that was only a directive goes",
			in:   []string{"\t//nolint:errcheck // Why.", "\tfoo()"},
			want: []string{"foo()"},
		},
		{
			name: "blank lines are trimmed at the ends and collapsed between",
			in:   []string{"", "a", "", "", "b", ""},
			want: []string{"a", "", "b"},
		},
		{
			name: "trailing spaces go",
			in:   []string{"a  \t"},
			want: []string{"a"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, normaliseCode(tt.in))
		})
	}
}

func TestReadme_CodeAt(t *testing.T) {
	t.Parallel()

	block := []string{"foo(", "\tbar,", ")"}

	tests := []struct {
		name string
		src  []string
		want []string
		ok   bool
	}{
		{name: "the same lines", src: []string{"\tfoo(", "\t\tbar,", "\t)"}, want: block, ok: true},
		{name: "after a return", src: []string{"\treturn foo(", "\t\tbar,", "\t)"}, want: block, ok: true},
		{name: "after a declaration", src: []string{"x := foo()"}, want: []string{"foo()"}, ok: true},
		{name: "after an assignment", src: []string{"x = foo()"}, want: []string{"foo()"}, ok: true},
		{name: "with a blank line", src: []string{"a", "", "b"}, want: []string{"a", "", "b"}, ok: true},

		{name: "a continuation line differs", src: []string{"foo(", "\tbaz,", ")"}, want: block},
		{name: "the source ends first", src: []string{"foo(", "\tbar,"}, want: block},
		{name: "the relative indentation differs", src: []string{"foo(", "bar,", ")"}, want: block},
		{name: "a continuation line is indented further", src: []string{"foo(", "\t\tbar,", ")"}, want: block},
		{name: "after something else", src: []string{"// see foo()"}, want: []string{"foo()"}},
		{name: "inside a longer name", src: []string{"xfoo()"}, want: []string{"foo()"}},
		{name: "text where the block is blank", src: []string{"a", "c", "b"}, want: []string{"a", "", "b"}},
		{name: "an empty block", src: []string{"a"}, want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.ok, codeAt(tt.src, 0, tt.want))
		})
	}
}

func TestReadme_ContainsCodeLooksInEverySource(t *testing.T) {
	t.Parallel()

	sources := [][]string{{"a()"}, {"b(", "\tc,", ")"}}

	assert.True(t, containsCode(sources, []string{"b(", "\tc,", ")"}))
	assert.False(t, containsCode(sources, []string{"b(", "\td,", ")"}))
	assert.False(t, containsCode(sources, []string{"a()", "b("}), "a block may not run across two sources")
}

func TestReadme_IsExampleSource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		path string
		want bool
	}{
		{path: "examples/01-quickstart/main.go", want: true},
		{path: "examples/internal/readme/tool/main.go", want: true},
		{path: "examples/internal/readme/tool/main_test.go", want: true},
		{path: "examples/05-migrate/steps_test.go", want: false},
		{path: "examples/internal/readme/upgrade/testdata/describe.txt", want: false},
		{path: "examples/go.mod", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, isExampleSource(filepath.FromSlash(tt.path)))
		})
	}
}
