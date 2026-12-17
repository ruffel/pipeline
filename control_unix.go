//go:build unix

package pipeline

import "syscall"

// rmdir removes dir if it is an empty directory. Unlike os.Remove, it never
// unlinks a file or a symlink put in its place.
func rmdir(dir string) error {
	return syscall.Rmdir(dir)
}
