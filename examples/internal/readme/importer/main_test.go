package main

import (
	"errors"
	"io/fs"
	"os"
	"testing"

	"github.com/ruffel/pipeline"
)

// What the README has its reader do: a run that fails, the fix, and a run that
// does only what is left.
func TestRun_CarriesOnOnceTheOrdersAreThere(t *testing.T) {
	t.Chdir(t.TempDir())

	if err := run(t.Context()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("with no orders.csv, the run returned %v", err)
	}

	if err := os.WriteFile("orders.csv", []byte("1,tea\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := run(t.Context()); err != nil {
		t.Fatal(err)
	}

	st, err := pipeline.Inspect("import.jsonl")
	if err != nil {
		t.Fatal(err)
	}

	if got := st.Element("import/prepare"); got.Status != pipeline.StatusSkipped {
		t.Errorf("the second run left prepare %s, not skipped", got.Status)
	}

	if got, _ := os.ReadFile("warehouse/orders.csv"); string(got) != "1,tea\n" {
		t.Errorf("the warehouse holds %q", got)
	}

	if err := run(t.Context()); !errors.Is(err, pipeline.ErrAlreadyComplete) {
		t.Errorf("a third run returned %v, not ErrAlreadyComplete", err)
	}
}
