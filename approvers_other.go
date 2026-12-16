//go:build !unix

package pipeline

import "os"

// openTaken opens a taken file to read. Here a symlink is followed, and
// readTaken refuses the file opened if it isn't the regular file it checked.
func openTaken(path string) (*os.File, error) {
	return os.Open(path) //nolint:gosec // The approver's own file, renamed.
}
