//go:build !unix

package pipeline

import "os"

// rmdir removes dir if it is empty. removeControl has checked it is a
// directory.
func rmdir(dir string) error {
	return os.Remove(dir)
}
