//go:build unix

package pipeline

import (
	"os"
	"syscall"
)

// openTaken opens a taken file to read, failing if it is a symlink. It
// doesn't block if the file is a named pipe, which readTaken then refuses.
func openTaken(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // The approver's own file, renamed.
}
