// Command undoable is the README's "Make it undoable": the file step with an
// Undo, and an argument that chooses between Run and Rollback.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/plain"
)

func main() {
	plan, err := pipeline.NewPlan("publish",
		pipeline.Effect("style.css", file{"style.css", "h1 { color: teal }\n"}),
		pipeline.Effect("index.html", file{"index.html", "<h1>hello</h1>\n"}),
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	j, err := pipeline.OpenJournal("site.jsonl")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	do := pipeline.Run
	if len(os.Args) > 1 && os.Args[1] == "rollback" {
		do = pipeline.Rollback
	}

	_, err = do(context.Background(), plan, j,
		pipeline.WithObservers(plain.New(os.Stdout)))
	j.Close()

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// file is a step that writes one file.
type file struct{ path, content string }

func (f file) Run(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("writing " + f.path)

	return os.WriteFile(f.path, []byte(f.content), 0o600)
}

// Check reports whether the file is already as it should be.
func (f file) Check(context.Context, *pipeline.StepContext) (bool, error) {
	got, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	return string(got) == f.content, err
}

// Undo removes the file. A file already gone is not an error: Undo can be
// called twice.
func (f file) Undo(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("removing " + f.path)

	err := os.Remove(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}
