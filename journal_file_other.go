//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package pipeline

import (
	"errors"
	"fmt"
	"os"
)

// OpenJournal is not supported on this platform: the file journal needs
// flock. Use [MemoryJournal].
func OpenJournal(_ string) (*Journal, error) {
	return nil, fmt.Errorf("pipeline: file journals: %w", errors.ErrUnsupported)
}

// OpenExistingJournal is not supported on this platform: the file journal
// needs flock. Use [MemoryJournal].
func OpenExistingJournal(_ string) (*Journal, error) {
	return nil, fmt.Errorf("pipeline: file journals: %w", errors.ErrUnsupported)
}

// journalLocked always reports false: nothing can hold a file journal here.
func journalLocked(_ string) bool {
	return false
}

// fileUID returns nil: files have no owning user ID here.
func fileUID(_ os.FileInfo) *int {
	return nil
}
