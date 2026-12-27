package upgrade

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/ruffel/pipeline"
)

// cluster is a stub of the system the plan upgrades.
type cluster struct {
	nodes   []string
	backups string
}

func (c *cluster) archive(context.Context, string) error { return nil }

func (c *cluster) restore(context.Context, string, string) error { return nil }

// The steps the plan names. Those the README shows in full are below these
// stubs.

type (
	diskSpace   struct{ c *cluster }
	ringHealthy struct{ c *cluster }
	verify      struct{ c *cluster }
	backup      struct{ c *cluster }
	drain       struct {
		c    *cluster
		node string
	}
	packages struct {
		c    *cluster
		node string
	}
	restart struct {
		c    *cluster
		node string
	}
	restore struct {
		c    *cluster
		node string
	}
)

func (diskSpace) Run(context.Context, *pipeline.StepContext) error   { return nil }
func (ringHealthy) Run(context.Context, *pipeline.StepContext) error { return nil }
func (verify) Run(context.Context, *pipeline.StepContext) error      { return nil }
func (drain) Run(context.Context, *pipeline.StepContext) error       { return nil }
func (packages) Run(context.Context, *pipeline.StepContext) error    { return nil }
func (restart) Run(context.Context, *pipeline.StepContext) error     { return nil }

// Passing values between steps.

// archive is where the backup step put its archive: declared once, with its
// type, for every step and command that stores or reads it.
var archive = pipeline.Record[string]{Step: "upgrade/backup", Key: "archive"}

func (b backup) Run(ctx context.Context, sc *pipeline.StepContext) error {
	path := filepath.Join(b.c.backups, "upgrade.tar")
	if err := archive.Store(sc, path); err != nil {
		return err
	}

	return b.c.archive(ctx, path)
}

func (b backup) Undo(_ context.Context, sc *pipeline.StepContext) error {
	path, found, err := archive.Load(sc)
	if err != nil || !found {
		return err
	}

	return os.RemoveAll(path)
}

func (r restore) Run(ctx context.Context, sc *pipeline.StepContext) error {
	path, found, err := archive.Load(sc)
	if err != nil {
		return err
	}

	if !found {
		return errors.New("no backup was recorded")
	}

	return r.c.restore(ctx, r.node, path)
}
