package pipelinetest

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ruffel/pipeline"
)

// UpdateEnv is the environment variable that makes [Golden] write what a
// test got to its golden file, instead of comparing the two:
//
//	PIPELINETEST_UPDATE=1 go test ./...
//
// It is a variable, not a flag, so that it can't clash with a test's own
// -update flag, and so that one go test over many packages can set it for
// all of them, including those that define no such flag. Its value is read
// with [strconv.ParseBool]; a value that isn't a boolean fails the test.
const UpdateEnv = "PIPELINETEST_UPDATE"

// ReadJournal reads the journal file at path, such as a recording checked in
// under testdata, and returns its events, in journal order. It reads with
// [pipeline.ReadEvents], so it refuses what a run would refuse: a path that
// is not a regular file, a damaged line, or a journal from a newer release.
// A half-written last line is left out. Any of these fails the test at once.
//
// Reading needs no lock, so it works on every platform, file journals or
// not.
func ReadJournal(tb testing.TB, path string) []pipeline.Event {
	tb.Helper()

	events, _, err := pipeline.ReadEvents(path)
	if err != nil {
		tb.Fatalf("pipelinetest: reading %s: %v", path, err)
	}

	return events
}

// Attempts splits events into one slice for each attempt, by their
// [pipeline.Event.Run], in the order the attempts first appear. A rollback
// is an attempt of its own. The events keep their order within each.
//
// An observer is given one attempt's events by the run that writes them:
// give each attempt to a fresh observer with [Play] to see what it showed.
func Attempts(events []pipeline.Event) [][]pipeline.Event {
	var attempts [][]pipeline.Event

	index := map[string]int{}

	for _, e := range events {
		i, ok := index[e.Run]
		if !ok {
			i = len(attempts)
			index[e.Run] = i

			attempts = append(attempts, nil)
		}

		attempts[i] = append(attempts[i], e)
	}

	return attempts
}

// Play delivers events to the observers in order, each event to every
// observer before the next, as a run delivers them, with the test's
// context. It then waits for each observer that is a [pipeline.Flusher],
// such as a [pipeline.AsyncObserver], to deliver what it was given, for up
// to [pipeline.DefaultFlushTimeout] in all, and fails the test if one can't.
//
// The events are those the journal recorded, which are those a run's
// observers are given, so an observer shows what it would have shown live.
// Unlike a run, Play doesn't recover an observer's panic: the test fails
// with it.
func Play(tb testing.TB, events []pipeline.Event, observers ...pipeline.Observer) {
	tb.Helper()

	ctx := tb.Context()

	for _, e := range events {
		for _, o := range observers {
			o.OnEvent(ctx, e)
		}
	}

	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pipeline.DefaultFlushTimeout)
	defer cancel()

	for _, o := range observers {
		if f, ok := o.(pipeline.Flusher); ok {
			if err := f.Flush(flushCtx); err != nil {
				tb.Fatalf("pipelinetest: flushing an observer: %v", err)
			}
		}
	}
}

// Golden compares got with the file testdata/<name>.golden of the test's
// package, and fails the test with a line diff, -want +got, if they differ
// or the file is missing. The bytes must match exactly: give the golden
// files a .gitattributes line such as "*.golden -text", so that a checkout
// on Windows does not turn their line ends into CRLF. The name may have
// slashes, to keep goldens in directories under testdata, but may not
// leave it.
//
// With the environment variable named by [UpdateEnv] set to a true value,
// Golden writes got to the file instead, making its directory if need be,
// and passes. It leaves a file that already holds got untouched.
func Golden(tb testing.TB, name string, got []byte) {
	tb.Helper()

	if name == "" || !filepath.IsLocal(name) {
		tb.Fatalf("pipelinetest: golden name %q is not a path inside testdata", name)
	}

	path := filepath.Join("testdata", filepath.FromSlash(name)+".golden")

	update, err := updating()
	if err != nil {
		tb.Fatalf("pipelinetest: %v", err)
	}

	want, err := os.ReadFile(path) //nolint:gosec // A file under the test's own testdata.

	switch {
	case update:
		if err == nil && bytes.Equal(want, got) {
			return
		}

		if err := writeGolden(path, got); err != nil {
			tb.Fatalf("pipelinetest: %v", err)
		}

		tb.Logf("pipelinetest: wrote %s", path)
	case errors.Is(err, fs.ErrNotExist):
		tb.Errorf("pipelinetest: %s does not exist; run the test with %s=1 to write it", path, UpdateEnv)
	case err != nil:
		tb.Fatalf("pipelinetest: %v", err)
	case !bytes.Equal(want, got):
		tb.Errorf("pipelinetest: %s differs from what the test got (-want +got):\n%s"+
			"Run the test with %s=1 to accept what it got.",
			path, lineDiff(string(want), string(got)), UpdateEnv)
	}
}

// updating reports whether the environment asks Golden to write.
func updating() (bool, error) {
	v, ok := os.LookupEnv(UpdateEnv)
	if !ok || v == "" {
		return false, nil
	}

	update, err := strconv.ParseBool(v)
	if err != nil {
		return false, errors.New(UpdateEnv + "=" + strconv.Quote(v) + " is not a boolean")
	}

	return update, nil
}

// Golden files are checked in and read by others: they are not secret.
const (
	goldenDirMode  = 0o755
	goldenFileMode = 0o644
)

func writeGolden(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), goldenDirMode); err != nil {
		return err
	}

	return os.WriteFile(path, data, goldenFileMode)
}
