package pipelinetest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLineDiff(t *testing.T) {
	t.Parallel()

	lines := func(from, to int) string {
		var b strings.Builder
		for i := from; i <= to; i++ {
			fmt.Fprintf(&b, "%d\n", i)
		}

		return b.String()
	}

	for _, tc := range []struct {
		name, want, got, diff string
	}{
		{
			name: "same",
			want: "a\nb\n", got: "a\nb\n",
			diff: "",
		},
		{
			name: "a changed line, with context",
			want: "a\nb\nc\n", got: "a\nB\nc\n",
			diff: "@@ -1,3 +1,3 @@\n a\n-b\n+B\n c\n",
		},
		{
			name: "from nothing",
			want: "", got: "a\n",
			diff: "@@ -0,0 +1,1 @@\n+a\n",
		},
		{
			name: "to nothing",
			want: "a\n", got: "",
			diff: "@@ -1,1 +0,0 @@\n-a\n",
		},
		{
			name: "a lost last newline",
			want: "a\nb\n", got: "a\nb",
			diff: "@@ -1,2 +1,2 @@\n a\n-b\n+b\n\\ No newline at end of file\n",
		},
		{
			name: "changes far apart are two hunks",
			want: lines(1, 20),
			got:  strings.Replace(strings.Replace(lines(1, 20), "2\n", "two\n", 1), "19\n", "nineteen\n", 1),
			diff: "@@ -1,5 +1,5 @@\n 1\n-2\n+two\n 3\n 4\n 5\n" +
				"@@ -16,5 +16,5 @@\n 16\n 17\n 18\n-19\n+nineteen\n 20\n",
		},
		{
			name: "changes close together are one hunk",
			want: lines(1, 10),
			got:  strings.Replace(strings.Replace(lines(1, 10), "3\n", "three\n", 1), "8\n", "eight\n", 1),
			diff: "@@ -1,10 +1,10 @@\n 1\n 2\n-3\n+three\n 4\n 5\n 6\n 7\n-8\n+eight\n 9\n 10\n",
		},
		{
			name: "a line moved keeps the most lines",
			want: "a\nb\nc\nd\n", got: "b\nc\nd\na\n",
			diff: "@@ -1,4 +1,4 @@\n-a\n b\n c\n d\n+a\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.diff, lineDiff(tc.want, tc.got))
		})
	}
}

// Past diffCells, the lines between the first and last change are shown
// removed and then added, rather than matched.
func TestLineDiff_TooManyChangesToMatch(t *testing.T) {
	t.Parallel()

	var want, got strings.Builder

	n := 2100 // n*n > diffCells
	for i := range n {
		fmt.Fprintf(&want, "w%d\n", i)
		fmt.Fprintf(&got, "g%d\n", i)
	}

	diff := lineDiff("same\n"+want.String(), "same\n"+got.String())

	assert.True(t, strings.HasPrefix(diff, fmt.Sprintf("@@ -1,%d +1,%d @@\n same\n-w0\n", n+1, n+1)), diff[:40])
	assert.Equal(t, n, strings.Count(diff, "\n-"))
	assert.Equal(t, n, strings.Count(diff, "\n+"))
	assert.Less(t, strings.Index(diff, "-w2099\n"), strings.Index(diff, "+g0\n"))
}
