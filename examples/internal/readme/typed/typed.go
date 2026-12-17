// Package typed is the README's typed recorded value, in "Passing values
// between steps": a Record declared once, which one step stores, another
// loads and a status command reads from the journal. Making and restoring
// the archive are stubs.
package typed

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/ruffel/pipeline"
)

type (
	backup  struct{ dir string }
	restore struct{ restored *string }
)

func newPlan(dir string, restored *string) (*pipeline.Plan, error) {
	return pipeline.NewPlan("upgrade",
		pipeline.Effect("backup", backup{dir}),
		pipeline.Effect("restore", restore{restored}),
	)
}

// archive is where the backup step put its archive: declared once, with its
// type, for every step and command that stores or reads it.
var archive = pipeline.Record[string]{Step: "upgrade/backup", Key: "archive"}

func (b backup) Run(ctx context.Context, sc *pipeline.StepContext) error {
	path := filepath.Join(b.dir, "upgrade.tar")
	if err := archive.Store(sc, path); err != nil {
		return err
	}

	return b.archive(ctx, path)
}

func (r restore) Run(ctx context.Context, sc *pipeline.StepContext) error {
	path, found, err := archive.Load(sc)
	if err != nil {
		return err
	}

	if !found {
		return errors.New("no backup was recorded")
	}

	return r.restore(ctx, path)
}

// lastArchive is a status command's: it reads the same Record from the
// journal.
func lastArchive(journal string) (string, error) {
	st, err := pipeline.Inspect(journal)
	if err != nil {
		return "", err
	}

	path, _, err := archive.FromState(st)

	return path, err
}

func (backup) archive(context.Context, string) error { return nil }

func (r restore) restore(_ context.Context, path string) error {
	*r.restored = path

	return nil
}
