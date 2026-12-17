//go:build !linux && !darwin

package pipeline

import "io"

// readyInputFor returns false: here, a file with no deadlines is read as it
// is, and a read in progress can't be ended.
func readyInputFor(io.Reader) (input, bool) { return nil, false }
