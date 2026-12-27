package main

import (
	"errors"
	"io"
	"os"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/plain"
)

// These tests run the commands on site.jsonl in a directory of their own, as
// the tool does in the directory it is run from, so none of them is parallel.

func rdmExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// run publishes, a second run is refused as already published, status reads
// the journal, and rollback undoes it all.
func TestCommands_RunStatusRollback(t *testing.T) {
	t.Chdir(t.TempDir())

	plan, err := newPlan()
	if err != nil {
		t.Fatal(err)
	}

	view := plain.New(io.Discard)

	if err := status(); err == nil {
		t.Error("status found a journal before anything ran")
	}

	if err := rollback(t.Context(), plan, view); err == nil || rdmExists(journal) {
		t.Errorf("rollback with no journal: %v, and it made one: %t", err, rdmExists(journal))
	}

	if err := run(t.Context(), plan, view); err != nil {
		t.Fatal(err)
	}

	if !rdmExists("style.css") || !rdmExists("index.html") {
		t.Error("the run did not write both files")
	}

	if err := run(t.Context(), plan, view); err == nil || errors.Is(err, pipeline.ErrAlreadyComplete) {
		t.Errorf("a second run: %v, want the tool's own message", err)
	}

	if err := status(); err != nil {
		t.Error(err)
	}

	if err := rollback(t.Context(), plan, view); err != nil {
		t.Fatal(err)
	}

	if rdmExists("style.css") || rdmExists("index.html") {
		t.Error("the rollback left a file")
	}

	if err := rollback(t.Context(), plan, view); err == nil {
		t.Error("a second rollback found something to roll back")
	}
}
