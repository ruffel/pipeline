package deploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/ruffel/pipeline"
)

// fleet is a stub of what the plan deploys to.
type fleet struct {
	hosts   []string
	backups string
}

func (f *fleet) archive(context.Context, string) error { return nil }

func (f *fleet) compare(context.Context, string) error { return nil }

// The steps the plan names. Those the guide shows in full are below these
// stubs.

type (
	diskSpace struct{ f *fleet }
	healthy   struct{ f *fleet }
	verify    struct{ f *fleet }
	backup    struct{ f *fleet }
	drain     struct {
		f    *fleet
		host string
	}
	packages struct {
		f    *fleet
		host string
	}
	restart struct {
		f    *fleet
		host string
	}
	collectLogs struct {
		f    *fleet
		host string
	}
)

func (diskSpace) Run(context.Context, *pipeline.StepContext) error   { return nil }
func (healthy) Run(context.Context, *pipeline.StepContext) error     { return nil }
func (drain) Run(context.Context, *pipeline.StepContext) error       { return nil }
func (packages) Run(context.Context, *pipeline.StepContext) error    { return nil }
func (restart) Run(context.Context, *pipeline.StepContext) error     { return nil }
func (collectLogs) Run(context.Context, *pipeline.StepContext) error { return nil }

// Passing values between steps.

// archive is where the backup step put its archive: declared once, with its
// type, for every step and command that stores or reads it.
var archive = pipeline.Record[string]{Step: "deploy/backup", Key: "archive"}

func (b backup) Run(ctx context.Context, sc *pipeline.StepContext) error {
	path := filepath.Join(b.f.backups, "deploy.tar")
	if err := archive.Store(sc, path); err != nil {
		return err
	}

	return b.f.archive(ctx, path)
}

func (b backup) Undo(_ context.Context, sc *pipeline.StepContext) error {
	path, found, err := archive.Load(sc)
	if err != nil || !found {
		return err
	}

	return os.RemoveAll(path)
}

func (v verify) Run(ctx context.Context, sc *pipeline.StepContext) error {
	path, found, err := archive.Load(sc)
	if err != nil {
		return err
	}

	if !found {
		return errors.New("no backup was recorded")
	}

	return v.f.compare(ctx, path)
}
