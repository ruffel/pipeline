//go:build linux || darwin

package cli

import (
	"io"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A file with no deadlines, as standard input on a terminal usually is, is
// read only once it is ready, so a gate released some other way leaves
// nothing waiting on it, and takes nothing from it.
func TestLineApprover_LetsGoOfAFileWithNoDeadlines(t *testing.T) {
	t.Parallel()

	pr, w, err := os.Pipe()
	require.NoError(t, err)

	// A file made from a blocking descriptor has no deadlines, as
	// os.Stdin hasn't.
	fd, err := syscall.Dup(int(pr.Fd()))
	require.NoError(t, err)

	r := os.NewFile(uintptr(fd), "stdin")

	t.Cleanup(func() {
		_ = pr.Close()
		_ = r.Close()
		_ = w.Close()
	})

	require.ErrorIs(t, r.SetReadDeadline(time.Time{}), os.ErrNoDeadline)

	a, ok := LineApprover(r, io.Discard).(*lineApprover)
	require.True(t, ok)

	// It approves as any other.
	done := waitIn(t.Context(), a, pipeline.GateInfo{Path: "p/go"})
	writeLine(t, w, "yes")
	require.NoError(t, (<-done).err)
	assert.IsType(t, readyInput{}, a.in.in)

	waitReleased(t, a)
	require.Eventually(t, func() bool { return !reading(a.in) }, 5*time.Second, time.Millisecond)

	writeLine(t, w, "next")

	got := make([]byte, 5)
	_, err = io.ReadFull(r, got)
	require.NoError(t, err)
	assert.Equal(t, "next\n", string(got))
}

// The rest of a line begun for a gate released some other way is not an
// answer for the next gate, on a file with no deadlines either.
func TestLineApprover_TheRestOfALineIsNotTheNextGatesAnswerOnAFile(t *testing.T) {
	t.Parallel()

	pr, w, err := os.Pipe()
	require.NoError(t, err)

	fd, err := syscall.Dup(int(pr.Fd()))
	require.NoError(t, err)

	r := os.NewFile(uintptr(fd), "stdin")

	t.Cleanup(func() {
		_ = pr.Close()
		_ = r.Close()
		_ = w.Close()
	})

	testRestOfALine(t, r, w)
}
