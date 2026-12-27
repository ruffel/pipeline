// Package step is the README's "Steps": a step with a Check and an Undo.
package step

import (
	"context"
	"errors"
	"io/fs"
	"os"

	"github.com/ruffel/pipeline"
)

// folder is a step that makes a directory.
type folder string

// The compiler checks that folder has a Check and an Undo a run will call.
var (
	_ pipeline.Checker = folder("")
	_ pipeline.Undoer  = folder("")
)

func (f folder) Run(context.Context, *pipeline.StepContext) error {
	return os.MkdirAll(string(f), 0o700)
}

// Check reports whether the work is already done.
func (f folder) Check(context.Context, *pipeline.StepContext) (bool, error) {
	_, err := os.Stat(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	return err == nil, err
}

// Undo takes the work back.
func (f folder) Undo(context.Context, *pipeline.StepContext) error {
	return os.RemoveAll(string(f))
}
