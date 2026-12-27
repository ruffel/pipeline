package pipelinetest_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/observers/plain"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reportTB records what a helper reports through a test, and ends the
// goroutine on Fatalf, as testing.T does.
type reportTB struct {
	testing.TB

	mu     sync.Mutex
	errors []string
	fatal  string
	logs   []string
}

func (g *reportTB) Helper() {}

func (g *reportTB) Errorf(format string, args ...any) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.errors = append(g.errors, fmt.Sprintf(format, args...))
}

func (g *reportTB) Fatalf(format string, args ...any) {
	g.mu.Lock()
	g.fatal = fmt.Sprintf(format, args...)
	g.mu.Unlock()

	runtime.Goexit()
}

func (g *reportTB) Logf(format string, args ...any) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.logs = append(g.logs, fmt.Sprintf(format, args...))
}

// report calls fn with a reportTB on its own goroutine, so that a Fatalf
// ends only fn, and returns what it reported.
func report(t *testing.T, fn func(tb *reportTB)) *reportTB {
	t.Helper()

	g := &reportTB{TB: t}
	done := make(chan struct{})

	go func() {
		defer close(done)

		fn(g)
	}()

	<-done

	return g
}

// golden compares got with testdata/<name>.golden, which a run of the tests
// with UPDATE_GOLDEN=1 writes.
func golden(t *testing.T, name string, got []byte) {
	t.Helper()

	path := filepath.Join("testdata", name+".golden")

	if os.Getenv("UPDATE_GOLDEN") != "" {
		require.NoError(t, os.WriteFile(path, got, 0o600))
	}

	want, err := os.ReadFile(path) //nolint:gosec // A file in this package's own testdata.
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))
}

// The checked-in recording replays through the plain observer, attempt by
// attempt, and into DescribeState, as the goldens say. The same goldens hold
// a fresh recording of its plan, on platforms with file journals.
func TestPlay_ARecordedJournalReplays(t *testing.T) {
	t.Parallel()

	events := pipelinetest.ReadJournal(t, filepath.Join("testdata", "deploy.jsonl"))

	var shown bytes.Buffer

	for _, attempt := range pipeline.SplitAttempts(events) {
		pipelinetest.Play(t, attempt, plain.New(&shown))
	}

	golden(t, "deploy-plain", shown.Bytes())

	st, err := pipeline.Replay(events)
	require.NoError(t, err)
	golden(t, "deploy-state", []byte(cli.DescribeState(st)))
}

func TestReadJournal_ReadsEveryEvent(t *testing.T) {
	t.Parallel()

	events := pipelinetest.ReadJournal(t, filepath.Join("testdata", "deploy.jsonl"))

	require.Len(t, events, 27)
	assert.Equal(t, pipeline.EventRunStarted, events[0].Kind)
	assert.Equal(t, pipeline.EventRunFinished, events[26].Kind)
	assert.Equal(t, int64(27), events[26].Seq)
}

// ReadJournal fails the test where ReadEvents would fail: no file, or
// something that is not a regular file.
func TestReadJournal_FailsOnWhatIsNotAJournal(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	missing := filepath.Join(dir, "missing.jsonl")
	g := report(t, func(tb *reportTB) { pipelinetest.ReadJournal(tb, missing) })
	assert.Contains(t, g.fatal, "pipelinetest: reading "+missing)
	assert.Contains(t, g.fatal, pipeline.ErrNoJournal.Error())

	g = report(t, func(tb *reportTB) { pipelinetest.ReadJournal(tb, dir) })
	assert.Contains(t, g.fatal, "pipelinetest: reading "+dir)

	damaged := filepath.Join(dir, "damaged.jsonl")
	require.NoError(t, os.WriteFile(damaged, []byte("not json\n"), 0o600))

	g = report(t, func(tb *reportTB) { pipelinetest.ReadJournal(tb, damaged) })
	assert.Contains(t, g.fatal, pipeline.ErrJournalCorrupt.Error())
}

func TestSplitAttempts_SplitsARecordingIntoItsAttempts(t *testing.T) {
	t.Parallel()

	attempts := pipeline.SplitAttempts(pipelinetest.ReadJournal(t, filepath.Join("testdata", "deploy.jsonl")))

	require.Len(t, attempts, 2)
	assert.Len(t, attempts[0], 19)
	assert.Len(t, attempts[1], 8)
	assert.Equal(t, 2, attempts[1][0].Attempt)
}

func TestPlay_GivesEachEventToEveryObserverInTurn(t *testing.T) {
	t.Parallel()

	var got []string

	observer := func(name string) pipeline.Observer {
		return pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
			got = append(got, fmt.Sprintf("%s %d", name, e.Seq))
		})
	}

	pipelinetest.Play(t, []pipeline.Event{{Seq: 1}, {Seq: 2}}, observer("a"), observer("b"))

	assert.Equal(t, []string{"a 1", "b 1", "a 2", "b 2"}, got)
}

// Play waits for an observer that delivers later, as a run does.
func TestPlay_WaitsForAnAsyncObserver(t *testing.T) {
	t.Parallel()

	var (
		mu  sync.Mutex
		got []int64
	)

	slow := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		time.Sleep(time.Millisecond)

		mu.Lock()
		defer mu.Unlock()

		got = append(got, e.Seq)
	})

	async := pipeline.NewAsyncObserver(slow, 0)

	t.Cleanup(func() { _ = async.Close(context.Background()) })

	pipelinetest.Play(t, []pipeline.Event{{Seq: 1}, {Seq: 2}, {Seq: 3}}, async)

	mu.Lock()
	defer mu.Unlock()

	assert.Equal(t, []int64{1, 2, 3}, got)
}

// failingFlusher is an observer whose Flush fails.
type failingFlusher struct{}

func (failingFlusher) OnEvent(context.Context, pipeline.Event) {}

func (failingFlusher) Flush(context.Context) error { return errors.New("socket closed") }

func TestPlay_FailsWhenAnObserverCannotFlush(t *testing.T) {
	t.Parallel()

	g := report(t, func(tb *reportTB) { pipelinetest.Play(tb, []pipeline.Event{{Seq: 1}}, failingFlusher{}) })

	assert.Equal(t, "pipelinetest: flushing an observer: socket closed", g.fatal)
}
