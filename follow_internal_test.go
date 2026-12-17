//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func appendLine(t *testing.T, path, line string) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, journalFileMode) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)

	_, err = f.WriteString(line + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// A new runner can take the journal just after Follow sees it unlocked, and
// write run.started before Follow's last read. That runner is alive: Follow
// must look again, not report it gone.
func TestFollow_ARunnerThatStartsDuringTheLastCheckIsNotReportedGone(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "test.journal")
	appendLine(t, path, `{"v":1,"seq":1,"kind":"run.started","run":"r1"}`)
	appendLine(t, path, `{"v":1,"seq":2,"kind":"run.finished","run":"r1","outcome":"failed"}`)

	var (
		mu     sync.Mutex
		seen   []Event
		checks int
		live   atomic.Bool
	)

	f := &follower{
		reader: journalReader{path: path},
		state:  newState(),
		opts:   FollowOptions{Poll: time.Millisecond},
		observers: []Observer{ObserverFunc(func(_ context.Context, e Event) {
			mu.Lock()
			defer mu.Unlock()

			seen = append(seen, e)
		})},
		locked: func(string) bool {
			checks++
			if checks == 1 {
				// The journal is free at this instant; the new runner takes
				// it and starts its attempt right afterwards.
				appendLine(t, path, `{"v":1,"seq":3,"kind":"run.started","run":"r2"}`)
				live.Store(true)

				return false
			}

			return live.Load()
		},
	}

	done := make(chan error, 1)

	go func() { done <- f.run(t.Context()) }()

	count := func() int {
		mu.Lock()
		defer mu.Unlock()

		return len(seen)
	}

	require.Eventually(t, func() bool { return count() == 3 }, 10*time.Second, time.Millisecond)

	select {
	case err := <-done:
		t.Fatalf("Follow returned %v while the new runner holds the journal", err)
	case <-time.After(20 * time.Millisecond):
	}

	// The new runner finishes and lets go.
	appendLine(t, path, `{"v":1,"seq":4,"kind":"run.finished","run":"r2","outcome":"passed"}`)
	live.Store(false)

	require.NoError(t, <-done)
	assert.Equal(t, 4, count())
}

// HistoryInclude decodes the old events of the kinds it lists, and only
// those: the others are still passed over unread. The lines here are
// recognised from their envelopes, but their values are not valid JSON, so
// decoding one is an error.
func TestFollow_HistoryIncludeDecodesOnlyTheKindsItLists(t *testing.T) {
	t.Parallel()

	const ts = `"ts":"2026-11-11T09:00:00Z"`

	path := filepath.Join(t.TempDir(), "test.journal")
	appendLine(t, path, `{"v":1,"seq":1,`+ts+`,"kind":"run.started","run":"r1"}`)
	appendLine(t, path, `{"v":1,"seq":2,`+ts+`,"kind":"output","path":"p/a","line":not-json}`)
	appendLine(t, path, `{"v":1,"seq":3,`+ts+`,"kind":"message","path":"p/a","message":not-json}`)
	appendLine(t, path, `{"v":1,"seq":4,`+ts+`,"kind":"custom","path":"p/a","type":"x.y","data":{"n":1}}`)
	appendLine(t, path, `{"v":1,"seq":5,`+ts+`,"kind":"step.retry","path":"p/a","attempt":2}`)
	appendLine(t, path, `{"v":1,"seq":6,`+ts+`,"kind":"run.finished","run":"r1","outcome":"passed"}`)

	for _, line := range []string{
		`{"v":1,"seq":2,` + ts + `,"kind":"output","path":"p/a","line":not-json}`,
		`{"v":1,"seq":3,` + ts + `,"kind":"message","path":"p/a","message":not-json}`,
	} {
		env, ok := peekEvent([]byte(line))
		require.True(t, ok, "the fast path recognises %s", line)
		require.True(t, env.chatter)

		_, err := decodeEvent([]byte(line))
		require.Error(t, err, "a decode fails on %s", line)
	}

	var seen []EventKind

	opts := FollowOptions{
		History:        HistoryLifecycle,
		HistoryInclude: []EventKind{EventCustom, EventStepRetry},
		Poll:           time.Millisecond,
	}

	_, err := Follow(t.Context(), path, opts, ObserverFunc(func(_ context.Context, e Event) {
		seen = append(seen, e.Kind)
	}))
	require.NoError(t, err, "the output and the message are passed over, not decoded")
	assert.Equal(t, []EventKind{EventRunStarted, EventCustom, EventStepRetry, EventRunFinished}, seen)

	opts.HistoryInclude = []EventKind{EventOutput}

	_, err = Follow(t.Context(), path, opts)
	require.ErrorIs(t, err, ErrJournalCorrupt, "output that is asked for is decoded")
	require.ErrorContains(t, err, "line 2")
}
