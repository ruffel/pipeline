//go:build linux || darwin

package pipeline

import (
	"errors"
	"io"
	"syscall"
	"time"
)

// readyPoll is how long a [readyInput] waits for its file to be ready
// before it looks again whether its byte is still wanted.
const readyPoll = 50 * time.Millisecond

// fdSetSize is how many descriptors a syscall.FdSet holds, and fdBits how
// many each of its words does.
const (
	fdSetSize = 1024
	fdBits    = fdSetSize / len(syscall.FdSet{}.Bits)
)

// readyInput reads a file, such as standard input on a terminal, that has
// no deadlines: it reads only once select says the file is ready, so a
// read never waits on the file, and waiting for it stops soon after its
// byte is no longer wanted.
type readyInput struct {
	r  io.Reader
	fd int
}

// readyInputFor returns a readyInput for r, if r is a file.
func readyInputFor(r io.Reader) (input, bool) {
	sc, ok := r.(syscall.Conn)
	if !ok {
		return nil, false
	}

	rc, err := sc.SyscallConn()
	if err != nil {
		return nil, false
	}

	fd := -1
	if err := rc.Control(func(u uintptr) { fd = int(u) }); err != nil || fd < 0 || fd >= fdSetSize {
		return nil, false
	}

	return readyInput{r: r, fd: fd}, true
}

func (p readyInput) read(b []byte, wanted func() bool) (int, error) {
	for {
		if !wanted() {
			return 0, errNotWanted
		}

		ready, err := readable(p.fd, readyPoll)
		if errors.Is(err, syscall.EINTR) {
			continue
		}

		if err != nil {
			return 0, err
		}

		if !ready {
			continue
		}

		// Ready, so this read doesn't wait. It reads only if the byte is
		// still wanted, so as not to take one typed for whoever reads next.
		if !wanted() {
			return 0, errNotWanted
		}

		return readSome(p.r, b)
	}
}

func (readyInput) arm()            {}
func (readyInput) interrupt() bool { return true }
func (readyInput) disarm()         {}

// readySet returns the set holding only fd.
func readySet(fd int) syscall.FdSet {
	var set syscall.FdSet

	set.Bits[fd/fdBits] |= 1 << (fd % fdBits)

	return set
}

// isSet reports whether set holds fd.
func isSet(set *syscall.FdSet, fd int) bool {
	return set.Bits[fd/fdBits]&(1<<(fd%fdBits)) != 0
}
