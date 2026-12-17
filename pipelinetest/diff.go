package pipelinetest

import (
	"fmt"
	"slices"
	"strings"
)

// diffContext is how many unchanged lines a hunk of lineDiff shows around
// its changes.
const diffContext = 3

// diffCells bounds the table lineDiff fills to match the lines that differ.
// Past it, which takes thousands of changed lines on both sides, the lines
// between the first and last change are shown removed, then added.
const diffCells = 4 << 20

// edit is one line of a diff: kept (' '), removed ('-') or added ('+').
type edit struct {
	op   byte
	line string
}

// lineDiff returns the lines of want and got that differ, in hunks with
// diffContext lines of context, as diff -u does. A last line without a
// newline is marked.
func lineDiff(want, got string) string {
	edits := diffLines(strings.SplitAfter(want, "\n"), strings.SplitAfter(got, "\n"))

	var b strings.Builder

	for _, h := range hunks(edits) {
		writeHunk(&b, edits, h)
	}

	return b.String()
}

// diffLines returns the edits that turn a into b, keeping as many lines as
// it can.
func diffLines(a, b []string) []edit {
	a, b = trimEmptyLast(a), trimEmptyLast(b)

	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}

	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}

	edits := make([]edit, 0, len(a)+len(b))
	for _, l := range a[:pre] {
		edits = append(edits, edit{' ', l})
	}

	edits = append(edits, middle(a[pre:len(a)-suf], b[pre:len(b)-suf])...)

	for _, l := range a[len(a)-suf:] {
		edits = append(edits, edit{' ', l})
	}

	return edits
}

// trimEmptyLast drops the empty string strings.SplitAfter leaves after a
// final newline.
func trimEmptyLast(lines []string) []string {
	if n := len(lines); n > 0 && lines[n-1] == "" {
		return lines[:n-1]
	}

	return lines
}

// middle diffs the lines between the common prefix and suffix, by their
// longest common subsequence.
func middle(a, b []string) []edit {
	edits := make([]edit, 0, len(a)+len(b))

	if len(a)*len(b) > diffCells {
		for _, l := range a {
			edits = append(edits, edit{'-', l})
		}

		for _, l := range b {
			edits = append(edits, edit{'+', l})
		}

		return edits
	}

	// lcs[i][j] is the length of the longest common subsequence of a[i:]
	// and b[j:].
	lcs := make([][]int, len(a)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(b)+1)
	}

	for i, al := range slices.Backward(a) {
		for j, bl := range slices.Backward(b) {
			if al == bl {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}

	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			edits = append(edits, edit{' ', a[i]})
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			edits = append(edits, edit{'-', a[i]})
			i++
		default:
			edits = append(edits, edit{'+', b[j]})
			j++
		}
	}

	for ; i < len(a); i++ {
		edits = append(edits, edit{'-', a[i]})
	}

	for ; j < len(b); j++ {
		edits = append(edits, edit{'+', b[j]})
	}

	return edits
}

// hunks returns the ranges of edits, [start, end), that a diff shows: each
// change with diffContext lines either side, merged where they meet.
func hunks(edits []edit) [][2]int {
	var out [][2]int

	for i, e := range edits {
		if e.op == ' ' {
			continue
		}

		start, end := max(i-diffContext, 0), min(i+1+diffContext, len(edits))
		if n := len(out); n > 0 && start <= out[n-1][1] {
			out[n-1][1] = end

			continue
		}

		out = append(out, [2]int{start, end})
	}

	return out
}

// writeHunk writes the edits of h under an @@ header that gives where they
// are in want and in got.
func writeHunk(b *strings.Builder, edits []edit, h [2]int) {
	var wantLine, gotLine int

	for _, e := range edits[:h[0]] {
		if e.op != '+' {
			wantLine++
		}

		if e.op != '-' {
			gotLine++
		}
	}

	var wantLen, gotLen int

	for _, e := range edits[h[0]:h[1]] {
		if e.op != '+' {
			wantLen++
		}

		if e.op != '-' {
			gotLen++
		}
	}

	fmt.Fprintf(b, "@@ -%s +%s @@\n", hunkRange(wantLine, wantLen), hunkRange(gotLine, gotLen))

	for _, e := range edits[h[0]:h[1]] {
		b.WriteByte(e.op)

		if line, ok := strings.CutSuffix(e.line, "\n"); ok {
			b.WriteString(line)
			b.WriteByte('\n')
		} else {
			b.WriteString(e.line)
			b.WriteString("\n\\ No newline at end of file\n")
		}
	}
}

// hunkRange gives a hunk's lines in one side as diff -u does: the first
// line, counted from 1, and how many there are; for none, the line before.
func hunkRange(before, n int) string {
	if n == 0 {
		return fmt.Sprintf("%d,0", before)
	}

	return fmt.Sprintf("%d,%d", before+1, n)
}
