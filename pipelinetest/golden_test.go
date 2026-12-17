package pipelinetest_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// goldenTB records what a helper reports through a test, and ends the
// goroutine on Fatalf, as testing.T does.
type goldenTB struct {
	testing.TB

	mu     sync.Mutex
	errors []string
	fatal  string
	logs   []string
}

func (g *goldenTB) Helper() {}

func (g *goldenTB) Errorf(format string, args ...any) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.errors = append(g.errors, fmt.Sprintf(format, args...))
}

func (g *goldenTB) Fatalf(format string, args ...any) {
	g.mu.Lock()
	g.fatal = fmt.Sprintf(format, args...)
	g.mu.Unlock()

	runtime.Goexit()
}

func (g *goldenTB) Logf(format string, args ...any) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.logs = append(g.logs, fmt.Sprintf(format, args...))
}

// report calls fn with a goldenTB on its own goroutine, so that a Fatalf
// ends only fn, and returns what it reported.
func report(t *testing.T, fn func(tb *goldenTB)) *goldenTB {
	t.Helper()

	g := &goldenTB{TB: t}
	done := make(chan struct{})

	go func() {
		defer close(done)

		fn(g)
	}()

	<-done

	return g
}

// inTestdata makes the test's working directory a fresh one, whose
// testdata holds files, so that Golden reads and writes there.
func inTestdata(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	t.Chdir(dir)

	for name, data := range files {
		path := filepath.Join(dir, "testdata", filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	}

	return filepath.Join(dir, "testdata")
}

// The checked-in recording replays through the plain observer, attempt by
// attempt, and into DescribeState, as the goldens say. The same goldens hold
// a fresh recording of its plan, on platforms with file journals.
func TestGolden_ARecordedJournalReplays(t *testing.T) {
	t.Parallel()

	events := pipelinetest.ReadJournal(t, filepath.Join("testdata", "deploy.jsonl"))

	var plain bytes.Buffer

	for _, attempt := range pipelinetest.Attempts(events) {
		pipelinetest.Play(t, attempt, pipeline.NewPlainObserver(&plain))
	}

	pipelinetest.Golden(t, "deploy-plain", plain.Bytes())

	st, err := pipeline.Replay(events)
	require.NoError(t, err)
	pipelinetest.Golden(t, "deploy-state", []byte(pipeline.DescribeState(st)))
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
	g := report(t, func(tb *goldenTB) { pipelinetest.ReadJournal(tb, missing) })
	assert.Contains(t, g.fatal, "pipelinetest: reading "+missing)
	assert.Contains(t, g.fatal, pipeline.ErrNoJournal.Error())

	g = report(t, func(tb *goldenTB) { pipelinetest.ReadJournal(tb, dir) })
	assert.Contains(t, g.fatal, "pipelinetest: reading "+dir)

	damaged := filepath.Join(dir, "damaged.jsonl")
	require.NoError(t, os.WriteFile(damaged, []byte("not json\n"), 0o600))

	g = report(t, func(tb *goldenTB) { pipelinetest.ReadJournal(tb, damaged) })
	assert.Contains(t, g.fatal, pipeline.ErrJournalCorrupt.Error())
}

func TestAttempts_GroupsEventsByRunInTheOrderRunsAppear(t *testing.T) {
	t.Parallel()

	assert.Empty(t, pipelinetest.Attempts(nil))

	ev := func(seq int64, run string) pipeline.Event {
		return pipeline.Event{Seq: seq, Run: run}
	}

	events := []pipeline.Event{ev(1, "b"), ev(2, "b"), ev(3, "a"), ev(4, "c"), ev(5, "a")}

	assert.Equal(t, [][]pipeline.Event{
		{ev(1, "b"), ev(2, "b")},
		{ev(3, "a"), ev(5, "a")},
		{ev(4, "c")},
	}, pipelinetest.Attempts(events))
}

func TestAttempts_SplitsARecordingIntoItsAttempts(t *testing.T) {
	t.Parallel()

	attempts := pipelinetest.Attempts(pipelinetest.ReadJournal(t, filepath.Join("testdata", "deploy.jsonl")))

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

	g := report(t, func(tb *goldenTB) { pipelinetest.Play(tb, []pipeline.Event{{Seq: 1}}, failingFlusher{}) })

	assert.Equal(t, "pipelinetest: flushing an observer: socket closed", g.fatal)
}

// The Golden tests that change the working directory and the environment
// don't run in parallel.
func TestGolden_PassesWhenTheFileMatches(t *testing.T) {
	inTestdata(t, map[string]string{"views/plain.golden": "a\nb\n"})
	t.Setenv(pipelinetest.UpdateEnv, "")

	g := report(t, func(tb *goldenTB) { pipelinetest.Golden(tb, "views/plain", []byte("a\nb\n")) })

	assert.Empty(t, g.errors)
	assert.Empty(t, g.fatal)
}

func TestGolden_FailsWithADiffWhenTheFileDiffers(t *testing.T) {
	inTestdata(t, map[string]string{"plain.golden": "one\ntwo\nthree\nfour\nfive\nsix\nseven\n"})
	t.Setenv(pipelinetest.UpdateEnv, "0")

	g := report(t, func(tb *goldenTB) {
		pipelinetest.Golden(tb, "plain", []byte("one\ntwo\nthree\n4\nfive\nsix\nseven\neight"))
	})

	require.Len(t, g.errors, 1)
	assert.Empty(t, g.fatal)
	assert.Equal(t, filepath.Join("testdata", "plain.golden")+` differs from what the test got (-want +got):
@@ -1,7 +1,8 @@
 one
 two
 three
-four
+4
 five
 six
 seven
+eight
\ No newline at end of file
Run the test with PIPELINETEST_UPDATE=1 to accept what it got.`, strings.TrimPrefix(g.errors[0], "pipelinetest: "))
}

func TestGolden_FailsWhenTheFileIsMissing(t *testing.T) {
	inTestdata(t, nil)
	t.Setenv(pipelinetest.UpdateEnv, "")

	g := report(t, func(tb *goldenTB) { pipelinetest.Golden(tb, "plain", []byte("a\n")) })

	require.Len(t, g.errors, 1)
	assert.Equal(t, "pipelinetest: "+filepath.Join("testdata", "plain.golden")+
		" does not exist; run the test with PIPELINETEST_UPDATE=1 to write it", g.errors[0])
}

func TestGolden_UpdateWritesTheFile(t *testing.T) {
	dir := inTestdata(t, map[string]string{"old.golden": "old\n"})
	t.Setenv(pipelinetest.UpdateEnv, "1")

	g := report(t, func(tb *goldenTB) {
		pipelinetest.Golden(tb, "old", []byte("new\n"))
		pipelinetest.Golden(tb, "views/state", []byte("state\n"))
	})

	assert.Empty(t, g.errors)
	assert.Empty(t, g.fatal)
	assert.Equal(t, []string{
		"pipelinetest: wrote " + filepath.Join("testdata", "old.golden"),
		"pipelinetest: wrote " + filepath.Join("testdata", "views", "state.golden"),
	}, g.logs)

	got, err := os.ReadFile(filepath.Join(dir, "old.golden")) //nolint:gosec // A file the test made.
	require.NoError(t, err)
	assert.Equal(t, "new\n", string(got))

	got, err = os.ReadFile(filepath.Join(dir, "views", "state.golden")) //nolint:gosec // A file the test made.
	require.NoError(t, err)
	assert.Equal(t, "state\n", string(got))
}

// A golden file that already holds what the test got is not written, so
// its modification time, which go test's cache goes by, stays.
func TestGolden_UpdateLeavesAMatchingFileAlone(t *testing.T) {
	dir := inTestdata(t, map[string]string{"same.golden": "same\n"})
	t.Setenv(pipelinetest.UpdateEnv, "true")

	path := filepath.Join(dir, "same.golden")
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, old, old))

	g := report(t, func(tb *goldenTB) { pipelinetest.Golden(tb, "same", []byte("same\n")) })

	assert.Empty(t, g.logs)

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.True(t, info.ModTime().Equal(old), "modified at %v", info.ModTime())
}

func TestGolden_RefusesAnUpdateValueThatIsNotABoolean(t *testing.T) {
	inTestdata(t, map[string]string{"plain.golden": "a\n"})
	t.Setenv(pipelinetest.UpdateEnv, "yes please")

	g := report(t, func(tb *goldenTB) { pipelinetest.Golden(tb, "plain", []byte("b\n")) })

	assert.Equal(t, `pipelinetest: PIPELINETEST_UPDATE="yes please" is not a boolean`, g.fatal)
}

func TestGolden_RefusesANameOutsideTestdata(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"", "../plain", "/tmp/plain", "views/../../plain"} {
		g := report(t, func(tb *goldenTB) { pipelinetest.Golden(tb, name, nil) })

		assert.Equal(t, fmt.Sprintf("pipelinetest: golden name %q is not a path inside testdata", name), g.fatal)
	}
}
