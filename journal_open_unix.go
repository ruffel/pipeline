//go:build unix

package pipeline

import (
	"os"
	"syscall"
)

// openJournalRead opens a journal file to read, failing if it is a symlink.
// It doesn't block if the file is a named pipe, which openJournalToRead then
// refuses.
func openJournalRead(path string) (*os.File, error) {
	//nolint:gosec // The journal path is the caller's to choose.
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
