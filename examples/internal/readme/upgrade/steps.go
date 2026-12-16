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

func (b backup) Run(ctx context.Context, sc *pipeline.StepContext) error {
	archive := filepath.Join(b.c.backups, "upgrade.tar")
	if err := sc.Record("archive", archive); err != nil {
		return err
	}

	return b.c.archive(ctx, archive)
}

// Undo reads what its own Run recorded.
func (b backup) Undo(_ context.Context, sc *pipeline.StepContext) error {
	var archive string
	if found, err := sc.Recorded(sc.Path(), "archive", &archive); err != nil || !found {
		return err
	}

	return os.RemoveAll(archive)
}

// restore reads it from another step, by that step's path.
func (r restore) Run(ctx context.Context, sc *pipeline.StepContext) error {
	var archive string

	found, err := sc.Recorded("upgrade/backup", "archive", &archive)
	if err != nil {
		return err
	}

	if !found {
		return errors.New("no backup was recorded")
	}

	return r.c.restore(ctx, r.node, archive)
}
