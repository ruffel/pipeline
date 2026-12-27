package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/observers/plain"
	"github.com/ruffel/pipeline/pipelinetest"
)

// The README's "Testing" shows the first of these tests whole, and
// docs/reference.md the other two.

func TestFile_WritesTheFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "index.html")

	r := pipelinetest.RunStep(t, pipeline.Effect("index.html", file{path, "<h1>hello</h1>\n"}))
	if r.Err != nil {
		t.Fatal(r.Err)
	}

	if got := r.Messages(); !slices.Equal(got, []string{"writing " + path}) {
		t.Errorf("messages %q", got)
	}

	if got, _ := os.ReadFile(path); string(got) != "<h1>hello</h1>\n" { //nolint:gosec // A file the test made.
		t.Errorf("index.html holds %q", got)
	}
}

func TestFile_SurvivesACrash(t *testing.T) {
	t.Parallel()

	pipelinetest.CheckIdempotent(t, func(t *testing.T) string {
		t.Helper()

		dir := t.TempDir()

		// Once the resumed run has passed, the file is as it should be.
		t.Cleanup(func() {
			if got, _ := os.ReadFile(filepath.Join(dir, "index.html")); string(got) != "<h1>hello</h1>\n" { //nolint:gosec // A file the test made.
				t.Errorf("index.html holds %q", got)
			}
		})

		return dir
	}, func(dir string) pipeline.StepNode {
		return pipeline.Effect("index.html", file{filepath.Join(dir, "index.html"), "<h1>hello</h1>\n"})
	})
}

func TestPublish_ShowsARecordedJournal(t *testing.T) {
	t.Parallel()

	events := pipelinetest.ReadJournal(t, "testdata/site.jsonl")

	// What the plain view showed of each attempt: a run, then a rollback.
	var view bytes.Buffer
	for _, attempt := range pipeline.SplitAttempts(events) {
		pipelinetest.Play(t, attempt, plain.New(&view))
	}

	pipelinetest.Golden(t, "view", view.Bytes())

	// What the status command says of the journal.
	st, err := pipeline.Replay(events)
	if err != nil {
		t.Fatal(err)
	}

	pipelinetest.Golden(t, "status", []byte(cli.DescribeState(st)))
}
