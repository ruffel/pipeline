//go:build unix

package command

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
)

// A step that times out takes everything its program started with it: a
// process the program left in the background must not go on changing the
// system once the run has moved on.
func TestCommand_ATimeoutStopsWhatTheProgramStarted(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "marker")

	// The shell starts a child that writes the marker a second later, then
	// waits for it, so the step is still running when its timeout passes.
	script := "(sleep 1; echo changed > " + marker + ") & wait"

	plan, err := pipeline.NewPlan("p",
		pipeline.Effect("sh", command{"sh", []string{"-c", script}}).Timeout(200*time.Millisecond),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pipeline.Run(context.Background(), plan, pipeline.MemoryJournal()); err == nil {
		t.Fatal("the step passed; it should have failed with its timeout")
	}

	// Long enough for the child to have written the marker, had it lived.
	time.Sleep(2 * time.Second)

	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a process the program started ran on after the step's timeout (marker: %v)", err)
	}
}
