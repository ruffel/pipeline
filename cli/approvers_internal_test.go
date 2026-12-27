package cli

import (
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writes is a Writer that hands each write to the test.
type writes chan string

func (w writes) Write(p []byte) (int, error) {
	w <- string(p)

	return len(p), nil
}

// newLineTest returns a lineApprover reading what the test writes, and
// where it writes its questions.
func newLineTest(t *testing.T) (*lineApprover, *io.PipeWriter, writes) {
	t.Helper()

	r, w := io.Pipe()

	t.Cleanup(func() { _ = w.Close() })

	out := make(writes, 16)

	return &lineApprover{name: "stdin", in: newLineReader(r), out: out, who: func() string { return "alice" }}, w, out
}

type waited struct {
	who string
	err error
}

func waitIn(ctx context.Context, a *lineApprover, gate pipeline.GateInfo) <-chan waited {
	ch := make(chan waited, 1)

	go func() {
		who, err := a.Wait(ctx, gate)
		ch <- waited{who, err}
	}()

	return ch
}

func writeLine(t *testing.T, w io.Writer, line string) {
	t.Helper()

	_, err := io.WriteString(w, line+"\n")
	require.NoError(t, err)
}

// Only yes approves; anything else asks again. The question leaves the
// prompt to the observers.
func TestStdinApprover_AsksUntilYes(t *testing.T) {
	t.Parallel()

	a, in, out := newLineTest(t)
	done := waitIn(t.Context(), a, pipeline.GateInfo{Path: "p/go", Prompt: "Upgrade DC2?"})

	assert.Equal(t, "Type yes to approve p/go: ", <-out)

	for _, line := range []string{"no", "", "yess"} {
		writeLine(t, in, line)
		assert.Equal(t, "Type yes to approve p/go: ", <-out)
	}

	writeLine(t, in, "  YES ")

	got := <-done
	require.NoError(t, got.err)
	assert.Equal(t, "alice", got.who)
}

// The end of input withdraws every approver reading it, now and later.
func TestStdinApprover_WithdrawsAtTheEndOfInput(t *testing.T) {
	t.Parallel()

	a, in, out := newLineTest(t)
	done := waitIn(t.Context(), a, pipeline.GateInfo{Path: "p/go"})

	<-out
	require.NoError(t, in.Close())

	got := <-done
	require.ErrorIs(t, got.err, io.EOF)

	_, err := a.Wait(t.Context(), pipeline.GateInfo{Path: "p/later"})
	require.ErrorIs(t, err, io.EOF)
}

// A gate released some other way ends the question's line.
func TestStdinApprover_GivesUpWhenTheGateIsReleased(t *testing.T) {
	t.Parallel()

	a, _, out := newLineTest(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := waitIn(ctx, a, pipeline.GateInfo{Path: "p/go"})

	<-out
	cancel()

	require.ErrorIs(t, (<-done).err, context.Canceled)
	assert.Equal(t, "\n", <-out)
}

// An approver that can't ask withdraws.
func TestStdinApprover_WithdrawsIfItCannotAsk(t *testing.T) {
	t.Parallel()

	r, w := io.Pipe()

	t.Cleanup(func() { _ = w.Close() })

	a := &lineApprover{name: "stdin", in: newLineReader(r), out: failingWriter{}, who: func() string { return "" }}

	_, err := a.Wait(t.Context(), pipeline.GateInfo{Path: "p/go"})
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// A line goes to the gate that has waited longest, and only once it asks:
// until then, nothing is read.
func TestLineReader_TheLongestWaitingGetsTheLine(t *testing.T) {
	t.Parallel()

	r, w := io.Pipe()

	t.Cleanup(func() { _ = w.Close() })

	l := newLineReader(r)
	first, second := l.join(), l.join()

	defer l.leave(second)

	l.ask(second)
	assert.False(t, reading(l), "nothing is read for a gate behind one that isn't asking")

	l.ask(first)
	writeLine(t, w, "one")
	assert.Equal(t, "one", <-first.lines)
	assert.Empty(t, second.lines)

	l.leave(first)
	writeLine(t, w, "two")
	assert.Equal(t, "two", <-second.lines)
}

func reading(l *lineReader) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.reading
}

func TestYes(t *testing.T) {
	t.Parallel()

	for _, line := range []string{"yes", "y", "Y", "YES", " yes\r"} {
		assert.True(t, yes(line), line)
	}

	for _, line := range []string{"", "no", "n", "yess", "ye s", "ok"} {
		assert.False(t, yes(line), strings.TrimSpace(line))
	}
}

// An answer read just before the input ends still approves.
func TestStdinApprover_AnAnswerBeforeTheEndApproves(t *testing.T) {
	t.Parallel()

	for range 500 {
		a := &lineApprover{
			name: "stdin", in: newLineReader(strings.NewReader("no\nyes")), out: make(writes, 4),
			who: func() string { return "alice" },
		}

		who, err := a.Wait(t.Context(), pipeline.GateInfo{Path: "p/go"})
		require.NoError(t, err)
		require.Equal(t, "alice", who)
	}
}

// The first gate to ask can't lose an answer already waiting to be read.
func TestStdinApprover_TheFirstGateGetsInputAlreadyThere(t *testing.T) {
	t.Parallel()

	for range 2000 {
		out := make(writes, 1)
		a := &lineApprover{
			name: "stdin", in: newLineReader(strings.NewReader("yes\n")), out: out,
			who: func() string { return "alice" },
		}

		who, err := a.Wait(t.Context(), pipeline.GateInfo{Path: "p/go"})
		require.NoError(t, err)
		require.Equal(t, "alice", who)
	}
}

// A line too long to be an answer asks again, and doesn't end the input.
func TestStdinApprover_ALongLineAsksAgain(t *testing.T) {
	t.Parallel()

	for _, size := range []int64{maxLine, 70 << 10} {
		a, in, out := newLineTest(t)
		done := waitIn(t.Context(), a, pipeline.GateInfo{Path: "p/go"})

		assert.Equal(t, "Type yes to approve p/go: ", <-out, size)

		// A pipe's write returns once it has been read, so the long line is
		// written alongside: the approver reads it while the test waits for
		// the question it asks again. Only then is yes sent, so the answer
		// cannot arrive before the question it answers.
		wrote := make(chan error, 1)

		go func() {
			_, err := io.Copy(in, io.MultiReader(io.LimitReader(repeated('x'), size), strings.NewReader("\n")))
			wrote <- err
		}()

		select {
		case q := <-out:
			assert.Equal(t, "Type yes to approve p/go: ", q, "asked again after the long line, size %d", size)
		case got := <-done:
			t.Fatalf("withdrew after a %d-byte line instead of asking again: %v", size, got.err)
		}

		require.NoError(t, <-wrote, size)

		writeLine(t, in, "yes")

		got := <-done
		require.NoError(t, got.err, size)
		assert.Equal(t, "alice", got.who, size)
	}
}

// A line too long to be an answer never approves, whatever it starts with.
func TestStdinApprover_ALongLineIsNotYes(t *testing.T) {
	t.Parallel()

	input := io.MultiReader(
		strings.NewReader("yes"), io.LimitReader(repeated(' '), 70<<10), strings.NewReader("\n"),
		strings.NewReader("yes"), io.LimitReader(repeated(' '), 70<<10),
	)
	a := &lineApprover{name: "stdin", in: newLineReader(input), out: make(writes, 16), who: func() string { return "alice" }}

	_, err := a.Wait(t.Context(), pipeline.GateInfo{Path: "p/go"})
	require.ErrorIs(t, err, io.EOF)
}

// Lines end with "\n" or "\r\n", or with the input. A line too long to be
// kept is read as an empty line.
func TestLineReader_Lines(t *testing.T) {
	t.Parallel()

	input := io.MultiReader(
		strings.NewReader("yes\r\nno\n\n"),
		io.LimitReader(repeated('x'), 70<<10),
		strings.NewReader("\n"+strings.Repeat("y", maxLine-1)+"\n"+strings.Repeat("y", maxLine)+"\nlast"),
	)
	l := newLineReader(input)
	w := l.join()

	var lines []string

	for {
		l.ask(w)

		select {
		case line := <-w.lines:
			assert.LessOrEqual(t, len(line), maxLine)
			lines = append(lines, line)

			continue
		case <-l.done:
		}

		// The last line is handed on as the input ends, so it may be there
		// still.
		select {
		case line := <-w.lines:
			lines = append(lines, line)
		default:
		}

		require.ErrorIs(t, l.err, io.EOF)

		break
	}

	assert.Equal(t, []string{"yes", "no", "", "", strings.Repeat("y", maxLine-1), "", "last"}, lines)
	assert.LessOrEqual(t, cap(l.line), maxLine, "the line kept did not grow")
}

// A failed read ends the input with its error, and drops the line it was
// in.
func TestLineReader_ReadError(t *testing.T) {
	t.Parallel()

	for _, input := range []io.Reader{
		io.MultiReader(strings.NewReader("ye"), failingReader{}),
		io.MultiReader(io.LimitReader(repeated('x'), 70<<10), failingReader{}),
	} {
		l := newLineReader(input)
		w := l.join()
		l.ask(w)

		<-l.done
		require.ErrorIs(t, l.err, io.ErrUnexpectedEOF)
		assert.Empty(t, w.lines)
	}
}

// repeated is an endless reader of one byte.
type repeated byte

func (r repeated) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(r)
	}

	return len(p), nil
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// waitReleased has a gate wait on a, until a has started reading, and then
// releases the gate some other way. It returns once a has stopped waiting.
func waitReleased(t *testing.T, a *lineApprover) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	done := waitIn(ctx, a, pipeline.GateInfo{Path: "p/go"})

	require.Eventually(t, func() bool { return reading(a.in) }, 5*time.Second, time.Millisecond)

	// Give the read time to start waiting on its reader.
	time.Sleep(20 * time.Millisecond)
	cancel()

	require.ErrorIs(t, (<-done).err, context.Canceled)
}

// A gate released some other way ends a read of a reader with deadlines,
// such as a pipe, at once, and clears the deadline it set.
func TestLineApprover_EndsAReadWithADeadline(t *testing.T) {
	t.Parallel()

	r, w, err := os.Pipe()
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})

	a, ok := LineApprover(r, io.Discard).(*lineApprover)
	require.True(t, ok)

	waitReleased(t, a)
	assert.IsType(t, deadlineInput{}, a.in.in)
	require.Eventually(t, func() bool { return !reading(a.in) }, 5*time.Second, time.Millisecond)

	_, err = io.WriteString(w, "next\n")
	require.NoError(t, err)

	got := make([]byte, 5)
	_, err = io.ReadFull(r, got)
	require.NoError(t, err)
	assert.Equal(t, "next\n", string(got), "the deadline is cleared, and nothing was taken")
}

// A reader whose read can't be ended keeps one read waiting once the gate
// is released, which takes one byte, and no more: the rest is left.
func TestLineApprover_APlainReaderLosesOnlyOneByte(t *testing.T) {
	t.Parallel()

	r, w := io.Pipe()

	t.Cleanup(func() { _ = w.Close() })

	a, ok := LineApprover(r, io.Discard).(*lineApprover)
	require.True(t, ok)

	waitReleased(t, a)
	assert.IsType(t, plainInput{}, a.in.in)

	wrote := make(chan error, 1)

	go func() {
		_, err := io.WriteString(w, "next\n")
		wrote <- err
	}()

	require.Eventually(t, func() bool { return !reading(a.in) }, 5*time.Second, time.Millisecond)

	got := make([]byte, 4)
	_, err := io.ReadFull(r, got)
	require.NoError(t, err)
	assert.Equal(t, "ext\n", string(got))
	require.NoError(t, <-wrote)
}

// Gates sharing a LineApprover write their questions to its writer one at
// a time.
func TestLineApprover_GatesShareTheWriter(t *testing.T) {
	t.Parallel()

	r, w := io.Pipe()

	t.Cleanup(func() { _ = w.Close() })

	var out strings.Builder

	a, ok := LineApprover(r, &out).(*lineApprover)
	require.True(t, ok)

	ctx, cancel := context.WithCancel(t.Context())

	var wg sync.WaitGroup

	for range 8 {
		wg.Go(func() {
			_, err := a.Wait(ctx, pipeline.GateInfo{Path: "p/go"})
			assert.ErrorIs(t, err, context.Canceled)
		})
	}

	cancel()
	wg.Wait()

	assert.Equal(t, 8, strings.Count(out.String(), "Type yes to approve p/go: "))
	assert.Equal(t, 8, strings.Count(out.String(), "\n"))
}

// The rest of a line begun for a gate released some other way is not an
// answer for the next gate.
func TestLineApprover_TheRestOfALineIsNotTheNextGatesAnswer(t *testing.T) {
	t.Parallel()

	r, w, err := os.Pipe()
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})

	testRestOfALine(t, r, w)
}

// testRestOfALine has a gate read part of a line from r, written to w,
// releases it some other way, and checks that the line's rest doesn't
// approve the next gate.
func testRestOfALine(t *testing.T, r io.Reader, w io.Writer) {
	t.Helper()

	out := make(writes, 16)
	a := &lineApprover{name: "line", in: newLineReader(r), out: out, who: func() string { return "alice" }}

	ctx, cancel := context.WithCancel(t.Context())
	first := waitIn(ctx, a, pipeline.GateInfo{Path: "p/first"})

	assert.Equal(t, "Type yes to approve p/first: ", <-out)

	_, err := io.WriteString(w, "no")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		a.in.mu.Lock()
		defer a.in.mu.Unlock()

		return len(a.in.line) == 2
	}, 5*time.Second, time.Millisecond)

	cancel()
	require.ErrorIs(t, (<-first).err, context.Canceled)
	assert.Equal(t, "\n", <-out)

	second := waitIn(t.Context(), a, pipeline.GateInfo{Path: "p/second"})

	assert.Equal(t, "Type yes to approve p/second: ", <-out)
	writeLine(t, w, "yes")

	select {
	case q := <-out:
		assert.Equal(t, "Type yes to approve p/second: ", q, "the rest of noyes asks again")
	case got := <-second:
		t.Fatalf("the rest of a line approved the next gate: %+v", got)
	}

	writeLine(t, w, "yes")
	require.NoError(t, (<-second).err)
}

// Once Wait returns from a gate released some other way, the deadline that
// ended its read is cleared: the caller can read the pipe at once.
func TestLineApprover_ClearsTheDeadlineBeforeWaitReturns(t *testing.T) {
	t.Parallel()

	r, w, err := os.Pipe()
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})

	a, ok := LineApprover(r, io.Discard).(*lineApprover)
	require.True(t, ok)

	for range 200 {
		ctx, cancel := context.WithCancel(t.Context())
		done := waitIn(ctx, a, pipeline.GateInfo{Path: "p/go"})

		require.Eventually(t, func() bool { return reading(a.in) }, 5*time.Second, 10*time.Microsecond)
		cancel()
		require.ErrorIs(t, (<-done).err, context.Canceled)

		_, err := io.WriteString(w, "x")
		require.NoError(t, err)

		n, err := r.Read(make([]byte, 1))
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}
}
