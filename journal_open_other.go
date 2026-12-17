//go:build !unix

package pipeline

import "os"

// openJournalRead opens a journal file to read. Here a symlink is followed,
// and openJournalToRead refuses the file opened if it isn't the regular file
// it checked.
func openJournalRead(path string) (*os.File, error) {
	return os.Open(path) //nolint:gosec // The journal path is the caller's to choose.
}
