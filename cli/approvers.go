package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ruffel/pipeline"
)

// stdin is the reader every [StdinApprover] shares: approvers reading one
// input on their own would split its lines between them.
var stdin = newLineReader(os.Stdin) //nolint:gochecknoglobals // There is one standard input per process.

// StdinApprover returns an [pipeline.Approver] that asks on standard error, and
// approves when a line read from standard input is "yes" or "y", in any
// case. Who approved is recorded as the user the process runs as. Any other
// line asks again: to say no, stop the run, as [HandleSignals] lets Ctrl-C
// do.
//
// It is a [LineApprover] on standard input, named "stdin", and reads it as
// that does: only while a gate asks, and none of it past the answer's line,
// so the program can read standard input itself once [pipeline.Run] returns.
//
// Its question names the gate's path, not its prompt: the prompt is on the
// gate.waiting event, for the run's observers to show, so a terminal doesn't
// show it twice and a viewer using [pipeline.Follow] sees it too. Give the run an
// observer that writes to the terminal as it is called, not through an
// [pipeline.AsyncObserver], so the gate's line is written before the question.
//
// It withdraws when standard input ends or fails to read, which is what a
// lost terminal produces, and when it can't write its question. Run
// detached, with no terminal, use [pipeline.Approve] instead.
//
// Every StdinApprover reads the same standard input: if several gates are
// asking at once, each line goes to the one that has waited longest.
func StdinApprover() pipeline.Approver {
	return &lineApprover{name: "stdin", in: stdin, out: os.Stderr, who: currentUser}
}

// LineApprover returns an [pipeline.Approver] that asks on w, and approves when a
// line read from r is "yes" or "y", in any case. It is for a terminal other
// than the process's own, such as a pseudo-terminal or a socket a tool
// serves: [StdinApprover] is one on standard input. Who approved is not
// recorded, as nothing on r says who typed the answer. Any other line asks
// again: to say no, stop the run.
//
// Its question names the gate's path, as [StdinApprover]'s does. It
// withdraws, at the gate asking and at every later one, when r ends or
// fails to read, and it withdraws when it can't write its question.
//
// One LineApprover can answer any number of gates, and is safe to use from
// several at once: their questions are written to w one at a time, and a
// line goes to the gate that has waited longest. Give
// every gate that reads r the same LineApprover. Two made for one r read it
// on their own, so gates asking at once would split its lines between them.
//
// r is read only while a gate asks, a byte at a time, so nothing past the
// answer's line is taken from it: what follows is left for whoever reads r
// next. A read can't be called back once it has started, though, so when a
// gate is released some other way, as by its timeout or [pipeline.Approve], a read
// in progress is ended like this, before the approver's Wait returns:
//
//   - If r has a SetReadDeadline method, as a net.Conn and a pipe opened as
//     an [*os.File] do, a deadline in the past ends it at once. The
//     deadline is then cleared, so one set on r before is lost.
//   - Otherwise, if r is an [*os.File] on Linux or macOS, such as standard
//     input on a terminal, r is read only once it is ready, so no read
//     waits on it. The approver stops waiting for it within a twentieth of
//     a second.
//   - Otherwise the read goes on after Wait returns, until r has a byte for
//     it, and takes that byte: whoever reads r next misses it.
//
// The run waits for the approver's Wait to return before it goes on, so in
// the first two cases nothing is reading r once the run goes on past the
// gate, or [pipeline.Run] returns.
//
// A line read once no gate is asking for it is dropped, and the rest of a
// line begun for a gate that has gone asks again, so an answer typed for
// one gate never approves another. A line longer than 4 KiB can't be an
// answer: it is read to its end without being kept, and asks again.
func LineApprover(r io.Reader, w io.Writer) pipeline.Approver {
	return &lineApprover{name: "line", in: newLineReader(r), out: w, who: func() string { return "" }}
}

// lineApprover approves when a line read from in says yes.
type lineApprover struct {
	name string
	in   *lineReader
	out  io.Writer
	who  func() string
}

func (a *lineApprover) Name() string { return a.name }

func (a *lineApprover) Wait(ctx context.Context, gate pipeline.GateInfo) (string, error) {
	w := a.in.join()
	defer a.in.leave(w)

	// The prompt is the observers' to show, on the gate's waiting line.
	question := "Type yes to approve " + gate.Path + ": "

	for {
		if err := a.write(question); err != nil {
			return "", fmt.Errorf("pipeline: %s: %w", a.name, err)
		}

		a.in.ask(w)

		select {
		case line := <-w.lines:
			if yes(line) {
				return a.who(), nil
			}
		case <-a.in.done:
			// A line read just before the input ended still counts.
			select {
			case line := <-w.lines:
				if yes(line) {
					return a.who(), nil
				}
			default:
			}

			return "", fmt.Errorf("pipeline: %s: %w", a.name, a.in.err)
		case <-ctx.Done():
			// End the unanswered question's line.
			_ = a.write("\n")

			return "", ctx.Err()
		}
	}
}

// write writes s to the approver's writer. Gates asking at once write one
// at a time, as do all the approvers reading one input, which share their
// writer too.
func (a *lineApprover) write(s string) error {
	a.in.outMu.Lock()
	defer a.in.outMu.Unlock()

	_, err := io.WriteString(a.out, s)

	return err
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

// maxLine is the longest line a [lineReader] keeps, ending included.
const maxLine = 4 << 10

// lineReader reads lines from r for the approvers waiting on it. It reads
// only while the longest waiting of them asks for a line, and gives each
// line it reads to that one. It reads a byte at a time, so it never takes
// anything from r past the line it was asked for, and it ends a read in
// progress, as far as r lets it, once nobody is asking.
type lineReader struct {
	r io.Reader

	mu      sync.Mutex
	in      input // Chosen for r when first read.
	waiters []*lineWaiter
	reading bool          // A goroutine is reading r.
	settled chan struct{} // Closed once an interrupted read has returned.
	line    []byte        // What has been read of the next line.
	long    bool          // The line is longer than maxLine.
	stale   bool          // The line was begun for a gate that has gone.

	// outMu serialises the questions of the approvers reading r.
	outMu sync.Mutex

	// done is closed when r is through, with err saying why.
	done chan struct{}
	err  error
}

// lineWaiter is an approver waiting on a lineReader.
type lineWaiter struct {
	lines  chan string // Holds the line it asked for, once read.
	asking bool
}

func newLineReader(r io.Reader) *lineReader {
	return &lineReader{r: r, done: make(chan struct{})}
}

// join adds a waiter, after those already waiting.
func (l *lineReader) join() *lineWaiter {
	w := &lineWaiter{lines: make(chan string, 1)}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.waiters = append(l.waiters, w)

	return w
}

// ask asks for the next line, which arrives on w.lines once w is the
// longest waiting.
func (l *lineReader) ask(w *lineWaiter) {
	l.mu.Lock()
	defer l.mu.Unlock()

	w.asking = true

	l.start()
}

// leave removes a waiter. A read in progress goes on if the next waiting
// is asking for a line. If nobody is, the read is ended, and leave returns
// once it has, so nothing reads r after it, unless r's read can't be ended.
func (l *lineReader) leave(w *lineWaiter) {
	l.mu.Lock()

	l.waiters = slices.DeleteFunc(l.waiters, func(x *lineWaiter) bool { return x == w })

	var settled chan struct{}

	if l.reading && !l.wanted() && l.in.interrupt() {
		if l.settled == nil {
			l.settled = make(chan struct{})
		}

		settled = l.settled
	}

	l.start()
	l.mu.Unlock()

	if settled != nil {
		<-settled
	}
}

// start starts reading, if a line is wanted and nothing is reading. l.mu
// must be held.
func (l *lineReader) start() {
	if l.reading || !l.wanted() {
		return
	}

	select {
	case <-l.done:
		return
	default:
	}

	if l.in == nil {
		l.in = inputFor(l.r)
	}

	l.reading = true
	l.in.arm()

	go l.read()
}

// wanted reports whether the longest waiting waiter is asking for a line.
// l.mu must be held.
func (l *lineReader) wanted() bool {
	return len(l.waiters) > 0 && l.waiters[0].asking
}

// isWanted is wanted, for a read waiting for r to be ready.
func (l *lineReader) isWanted() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.wanted()
}

// read reads r while a line is wanted.
func (l *lineReader) read() {
	var b [1]byte

	for {
		n, err := l.in.read(b[:], l.isWanted)

		l.mu.Lock()

		if n > 0 {
			l.add(b[0])
		}

		if err != nil && !errors.Is(err, errNotWanted) {
			l.end(err)
			l.settle()
			l.mu.Unlock()

			return
		}

		if !l.wanted() {
			// A line begun for a gate that has gone is no other's answer:
			// what is left of it, when its end is read, asks again.
			if len(l.line) > 0 || l.long {
				l.stale = true
			}

			l.line, l.long = l.line[:0], false
			l.reading = false
			l.in.disarm()
			l.settle()
			l.mu.Unlock()

			return
		}

		l.in.arm()
		l.settle()
		l.mu.Unlock()
	}
}

// settle tells those waiting for an interrupted read that it has returned,
// and that r is as it was found, once reading has stopped. l.mu must be
// held.
func (l *lineReader) settle() {
	if l.settled != nil {
		close(l.settled)
		l.settled = nil
	}
}

// add adds b to the line, and hands the line on at its end. l.mu must be
// held.
func (l *lineReader) add(b byte) {
	if b != '\n' {
		if len(l.line) < maxLine-1 && !l.long {
			l.line = append(l.line, b)
		} else {
			l.long = true
		}

		return
	}

	l.deliver()
}

// deliver hands the line read to the longest waiting waiter, if it is
// asking for one, or drops it. A line too long to be an answer is handed on
// as an empty line, so it asks again, as is the end of a line begun for a
// gate that has gone: that is no answer to this one. l.mu must be held.
func (l *lineReader) deliver() {
	line := ""
	if !l.long && !l.stale {
		line = string(bytes.TrimSuffix(l.line, []byte("\r")))
	}

	l.line, l.long, l.stale = l.line[:0], false, false

	if !l.wanted() {
		return
	}

	w := l.waiters[0]

	w.asking = false
	w.lines <- line // It asked for one line, so has room for it.
}

// end ends the input with err. A last line with no ending is read before
// io.EOF. l.mu must be held.
func (l *lineReader) end(err error) {
	if errors.Is(err, io.EOF) && (len(l.line) > 0 || l.long) {
		l.deliver()
	}

	l.err = err
	l.reading = false
	l.in.disarm()
	close(l.done)
}

// errNotWanted is what an input's read returns when it stops reading
// because nobody wants its byte any more.
var errNotWanted = errors.New("not wanted")

// input is how a lineReader reads its reader, one byte at a time. arm,
// interrupt and disarm are called with the lineReader's lock held.
type input interface {
	// read reads into p, and may return errNotWanted without reading once
	// wanted reports false.
	read(p []byte, wanted func() bool) (int, error)
	// arm readies a read.
	arm()
	// interrupt ends a read in progress soon, and reports whether it can.
	interrupt() bool
	// disarm leaves the reader as it was found, when reading stops.
	disarm()
}

// inputFor returns the best input r allows: one whose read can be ended by
// a deadline, or by waiting for r to be ready, or else a plain one.
func inputFor(r io.Reader) input {
	type deadliner interface {
		SetReadDeadline(t time.Time) error
	}

	if d, ok := r.(deadliner); ok && d.SetReadDeadline(time.Time{}) == nil {
		return deadlineInput{r: r, d: d}
	}

	if in, ok := readyInputFor(r); ok {
		return in
	}

	return plainInput{r: r}
}

// plainInput reads r, and can't end a read in progress.
type plainInput struct {
	r io.Reader
}

func (p plainInput) read(b []byte, _ func() bool) (int, error) { return readSome(p.r, b) }
func (plainInput) arm()                                        {}
func (plainInput) interrupt() bool                             { return false }
func (plainInput) disarm()                                     {}

// deadlineInput ends a read in progress with a deadline in the past.
type deadlineInput struct {
	r io.Reader
	d interface{ SetReadDeadline(t time.Time) error }
}

func (p deadlineInput) read(b []byte, _ func() bool) (int, error) {
	n, err := readSome(p.r, b)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return n, errNotWanted
	}

	return n, err
}

func (p deadlineInput) arm()            { _ = p.d.SetReadDeadline(time.Time{}) }
func (p deadlineInput) interrupt() bool { return p.d.SetReadDeadline(time.Unix(1, 0)) == nil }
func (p deadlineInput) disarm()         { _ = p.d.SetReadDeadline(time.Time{}) }

// maxEmptyReads is how many reads in a row may return nothing, and no
// error, before a reader is taken to be broken.
const maxEmptyReads = 100

// readSome reads r into b until it reads something or fails.
func readSome(r io.Reader, b []byte) (int, error) {
	for range maxEmptyReads {
		n, err := r.Read(b)
		if n > 0 || err != nil {
			return n, err
		}
	}

	return 0, io.ErrNoProgress
}
