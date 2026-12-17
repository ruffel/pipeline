//go:build linux || darwin

package pipeline_test

import (
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A LineApprover on a file with no deadlines, as standard input on a
// terminal usually is, waits for it a twentieth of a second at a time: the
// gate waits for that to end too, so the program's own read once Run
// returns gets all of the next line.
func TestGate_ALineApproverHasLetGoOfAFileWithNoDeadlinesWhenRunReturns(t *testing.T) {
	t.Parallel()

	pr, w, err := os.Pipe()
	require.NoError(t, err)

	// A file made from a blocking descriptor has no deadlines, as os.Stdin
	// hasn't.
	fd, err := syscall.Dup(int(pr.Fd()))
	require.NoError(t, err)

	r := os.NewFile(uintptr(fd), "stdin")

	t.Cleanup(func() {
		_ = pr.Close()
		_ = r.Close()
		_ = w.Close()
	})

	require.ErrorIs(t, r.SetReadDeadline(time.Time{}), os.ErrNoDeadline)

	awaitApproversLetGoOf(t, r, w)
}
