package pipeline

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// defaultFilePoll is how often a [FileApprover] looks for its file when it
// is given no interval.
const defaultFilePoll = time.Second

// FileApprover returns an [Approver] that approves when a file exists at
// path, looking for it every poll (every second if poll is not positive).
// It is for tools that already approve by creating a flag file.
//
// The file approves whenever it is there, including if it was created
// before the gate started waiting. The approver removes the file when it
// approves, so one file approves one gate, even if several gates watch it
// at once. The file's first line, if any, is recorded as who approved.
//
// The file is not tied to a gate. When a gate is released some other way, by
// its timeout or by [Approve], a file created for it afterwards is still
// there for the next gate that watches the path, and approves that one at
// once. When an approval must be for one particular gate, give each gate a
// path of its own, named for the operation and the gate, so a late file for
// one gate is never another's. An Ensure step before a gate that removes the
// file clears only a file that is already there: one that arrives after it
// still approves that gate.
//
// Whoever can create a file at path can approve, so keep path in a
// directory only approvers can write to. Only a regular file approves: a
// symlink, even to a regular file, does not.
//
// If the file isn't a regular file, or can't be removed or read, the
// approver withdraws and leaves the file where it was. The run logs that as
// a warning, and the gate goes on waiting for its other approvers.
func FileApprover(path string, poll time.Duration) Approver {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}

	if poll <= 0 {
		poll = defaultFilePoll
	}

	return &fileApprover{path: path, poll: poll}
}

type fileApprover struct {
	path string
	poll time.Duration
}

func (a *fileApprover) Name() string { return "file" }

func (a *fileApprover) Wait(ctx context.Context, _ GateInfo) (string, error) {
	tick := time.NewTicker(a.poll)
	defer tick.Stop()

	for {
		// A gate released some other way leaves the file for the next one.
		if err := ctx.Err(); err != nil {
			return "", err
		}

		who, ok, err := a.take()
		if err != nil || ok {
			return who, err
		}

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-tick.C:
		}
	}
}

// take takes the file, if it is there, and returns its first line. The
// file is taken by renaming it away: of approvers racing for one file, only
// one rename succeeds, and only that one approves.
func (a *fileApprover) take() (string, bool, error) {
	// Lstat, so a symlink is not followed to a file it names.
	info, err := os.Lstat(a.path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("pipeline: file approver: %w", err)
	}

	if !info.Mode().IsRegular() {
		return "", false, a.notRegular()
	}

	taken := filepath.Join(filepath.Dir(a.path), "."+filepath.Base(a.path)+".taken-"+rand.Text())

	if err := os.Rename(a.path, taken); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil // Another approver took it.
		}

		return "", false, fmt.Errorf("pipeline: file approver: %w", err)
	}

	data, err := readTaken(taken)
	if err != nil {
		// Put it back: a file that wasn't read hasn't approved anything.
		_ = os.Rename(taken, a.path)

		if errors.Is(err, errNotRegular) {
			return "", false, a.notRegular()
		}

		return "", false, fmt.Errorf("pipeline: file approver: read %s: %w", a.path, err)
	}

	_ = os.Remove(taken)

	first, _, _ := strings.Cut(string(data), "\n")

	return strings.TrimSpace(first), true, nil
}

func (a *fileApprover) notRegular() error {
	return fmt.Errorf("pipeline: file approver: %s is not a regular file", a.path)
}

// errNotRegular is what readTaken returns for a file that is not a regular
// file.
var errNotRegular = errors.New("not a regular file")

// readTaken reads a taken file, if it is still a regular file. What was at
// the path may have been replaced between the approver's check and its
// rename, so the file is checked again, and opened without following a
// symlink. The file opened must be the one checked.
func readTaken(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() {
		return nil, errNotRegular
	}

	f, err := openTaken(path)
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}

	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, errNotRegular
	}

	return io.ReadAll(io.LimitReader(f, maxControlRequest))
}

// lineBacklog is how many lines a waiting [StdinApprover] holds before it
// has taken them.
const lineBacklog = 16

// stdin is the reader every [StdinApprover] shares: only one reader can own
// standard input, as a read of it can't be cancelled.
var stdin = newLineReader(os.Stdin) //nolint:gochecknoglobals // There is one standard input per process.

// StdinApprover returns an [Approver] that asks on standard error, and
// approves when a line read from standard input is "yes" or "y", in any
// case. Who approved is recorded as the user the process runs as. Any other
// line asks again: to say no, stop the run, as [HandleSignals] lets Ctrl-C
// do.
//
// Its question names the gate's path, not its prompt: the prompt is on the
// gate.waiting event, for the run's observers to show, so a terminal doesn't
// show it twice and a viewer using [Follow] sees it too. Give the run an
// observer that writes to the terminal as it is called, not through an
// [AsyncObserver], so the gate's line is written before the question.
//
// It withdraws when standard input ends or fails to read, which is what a
// lost terminal produces, and when it can't write its question. Run
// detached, with no terminal, use [Approve] instead.
//
// Once a gate has asked, standard input is read for the rest of the
// process. A line read while no gate is asking is ignored. If several gates
// are asking at once, each line goes to the one that has waited longest.
func StdinApprover() Approver {
	return &lineApprover{name: "stdin", in: stdin, out: os.Stderr, who: currentUser}
}

// lineApprover approves when a line read from in says yes.
type lineApprover struct {
	name string
	in   *lineReader
	out  io.Writer
	who  func() string
}

func (a *lineApprover) Name() string { return a.name }

func (a *lineApprover) Wait(ctx context.Context, gate GateInfo) (string, error) {
	lines, leave := a.in.join()
	defer leave()

	// The prompt is the observers' to show, on the gate's waiting line.
	question := "Type yes to approve " + gate.Path + ": "

	for {
		if _, err := io.WriteString(a.out, question); err != nil {
			return "", fmt.Errorf("pipeline: %s: %w", a.name, err)
		}

		select {
		case line := <-lines:
			if yes(line) {
				return a.who(), nil
			}
		case <-a.in.done:
			// Lines read before the input ended still count.
			if a.drain(lines) {
				return a.who(), nil
			}

			return "", fmt.Errorf("pipeline: %s: %w", a.name, a.in.err)
		case <-ctx.Done():
			// End the unanswered question's line.
			_, _ = io.WriteString(a.out, "\n")

			return "", ctx.Err()
		}
	}
}

// drain reports whether any line already delivered says yes.
func (a *lineApprover) drain(lines <-chan string) bool {
	for {
		select {
		case line := <-lines:
			if yes(line) {
				return true
			}
		default:
			return false
		}
	}
}

func yes(line string) bool {
	line = strings.TrimSpace(line)

	return strings.EqualFold(line, "yes") || strings.EqualFold(line, "y")
}

func currentUser() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}

	return u.Username
}

// lineReader reads lines from r and hands each to the longest waiting of
// those that joined, once the first of them joins. A line read while none
// are waiting is dropped. A line longer than maxLine can't be an answer: it
// is read to its end without being kept, and handed on as an empty line, so
// it asks again.
type lineReader struct {
	r    io.Reader
	once sync.Once

	mu      sync.Mutex
	waiters []chan string

	// done is closed when r is through, with err saying why.
	done chan struct{}
	err  error
}

func newLineReader(r io.Reader) *lineReader {
	return &lineReader{r: r, done: make(chan struct{})}
}

// join waits for lines, and returns where they arrive and a function to
// stop waiting.
func (l *lineReader) join() (<-chan string, func()) {
	// A few lines can wait to be taken, so none typed ahead is lost while
	// the waiter asks again.
	ch := make(chan string, lineBacklog)

	l.mu.Lock()
	l.waiters = append(l.waiters, ch)
	l.mu.Unlock()

	// Reading starts once someone waits, so the first line has somewhere
	// to go.
	l.once.Do(func() { go l.read() })

	return ch, func() {
		l.mu.Lock()
		defer l.mu.Unlock()

		l.waiters = slices.DeleteFunc(l.waiters, func(w chan string) bool { return w == ch })
	}
}

// maxLine is the longest line a [lineReader] keeps, ending included.
const maxLine = 4 << 10

func (l *lineReader) read() {
	br := bufio.NewReaderSize(l.r, maxLine)

	for {
		line, err := readLine(br)
		if err != nil {
			l.err = err

			break
		}

		l.deliver(line)
	}

	close(l.done)
}

// readLine reads the next line from br, without its ending. A line too long
// for br's buffer is skipped to its end and read as an empty line. A last
// line with no ending is read before io.EOF.
func readLine(br *bufio.Reader) (string, error) {
	line, err := br.ReadSlice('\n')

	long := false
	for errors.Is(err, bufio.ErrBufferFull) {
		long = true
		line, err = br.ReadSlice('\n')
	}

	if err != nil && (!errors.Is(err, io.EOF) || (len(line) == 0 && !long)) {
		return "", err
	}

	if long {
		return "", nil
	}

	line = bytes.TrimSuffix(line, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))

	return string(line), nil
}

// deliver hands line to the longest waiting waiter, or drops it.
func (l *lineReader) deliver(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.waiters) == 0 {
		return
	}

	select {
	case l.waiters[0] <- line:
	default:
		// The waiter is that many lines behind; this one is dropped.
	}
}
