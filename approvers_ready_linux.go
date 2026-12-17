package pipeline

import (
	"syscall"
	"time"
)

// readable waits up to wait for fd to be ready to read.
func readable(fd int, wait time.Duration) (bool, error) {
	set := readySet(fd)
	tv := syscall.NsecToTimeval(wait.Nanoseconds())

	n, err := syscall.Select(fd+1, &set, nil, nil, &tv)

	return err == nil && n > 0 && isSet(&set, fd), err
}
