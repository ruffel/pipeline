package typed

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/ruffel/pipeline"
)

// The backup step stores the archive, the restore step loads it, and the
// status command reads it from the journal.
func TestTyped_RestoreLoadsWhatBackupStored(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	journal := filepath.Join(dir, "upgrade.journal")

	var restored string

	plan, err := newPlan(dir, &restored)
	if err != nil {
		t.Fatal(err)
	}

	j, err := pipeline.OpenJournal(journal)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pipeline.Run(context.Background(), plan, j); err != nil {
		t.Fatal(err)
	}

	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(dir, "upgrade.tar")
	if restored != want {
		t.Fatalf("restored %q, want %q", restored, want)
	}

	got, err := lastArchive(journal)
	if err != nil {
		t.Fatal(err)
	}

	if got != want {
		t.Fatalf("the status command read %q, want %q", got, want)
	}
}

// Only the backup step stores the archive.
func TestTyped_OnlyBackupStoresTheArchive(t *testing.T) {
	t.Parallel()

	var refused error

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Effect("backup", backup{t.TempDir()}),
		pipeline.Effect("restore", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
			refused = archive.Store(sc, "/tmp/other.tar")

			return nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pipeline.Run(context.Background(), plan, pipeline.MemoryJournal()); err != nil {
		t.Fatal(err)
	}

	if !errors.Is(refused, pipeline.ErrNotOwner) {
		t.Fatalf("Store from another step returned %v, want ErrNotOwner", refused)
	}
}
