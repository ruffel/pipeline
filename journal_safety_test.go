//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// promptly runs fn and returns its error, failing the test if fn has not
// returned in time: opening a named pipe can block for good.
func promptly(t *testing.T, fn func() error) error {
	t.Helper()

	done := make(chan error, 1)

	go func() { done <- fn() }()

	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("still blocked after 5s")

		return nil
	}
}

// symlinkTo makes a symlink to target, or skips the test.
func symlinkTo(t *testing.T, target string) string {
	t.Helper()

	link := filepath.Join(t.TempDir(), "link.journal")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("can't make a symlink here: %v", err)
	}

	return link
}

// fifo makes a named pipe, or skips the test.
func fifo(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "fifo.journal")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("can't make a named pipe here: %v", err)
	}

	return path
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()

	info, err := os.Lstat(path)
	require.NoError(t, err)

	return info.Mode().Perm()
}

// A symlink would point the writer, and the repair of a half-written line,
// at whatever it names.
func TestOpenJournal_RefusesASymlinkAndLeavesItsTargetAlone(t *testing.T) {
	t.Parallel()

	target := filepath.Join(t.TempDir(), "elsewhere.txt")
	require.NoError(t, os.WriteFile(target, []byte("precious data with no newline"), 0o600))

	link := symlinkTo(t, target)

	j, err := pipeline.OpenJournal(link)
	if j != nil {
		_ = j.Close()
	}

	require.ErrorContains(t, err, "pipeline: open journal: ")
	require.ErrorContains(t, err, link+" is a symbolic link")

	data, err := os.ReadFile(target) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)
	assert.Equal(t, "precious data with no newline", string(data))
}

func TestOpenJournal_RefusesASymlinkToNothing(t *testing.T) {
	t.Parallel()

	target := filepath.Join(t.TempDir(), "nothing.journal")
	link := symlinkTo(t, target)

	_, err := pipeline.OpenJournal(link)
	require.ErrorContains(t, err, "is a symbolic link")
	assert.NoFileExists(t, target, "nothing is created at the symlink's target")
}

func TestOpenJournal_RefusesANamedPipeAtOnce(t *testing.T) {
	t.Parallel()

	path := fifo(t)

	err := promptly(t, func() error {
		j, err := pipeline.OpenJournal(path)
		if j != nil {
			_ = j.Close()
		}

		return err
	})
	require.ErrorContains(t, err, "pipeline: open journal: "+path+" is not a regular file")
}

// With a reader on the pipe, opening it succeeds, and the file opened is
// refused.
func TestOpenJournal_RefusesANamedPipeWithAReader(t *testing.T) {
	t.Parallel()

	path := fifo(t)

	r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // The test's own pipe.
	require.NoError(t, err)

	t.Cleanup(func() { _ = r.Close() })

	err = promptly(t, func() error {
		j, err := pipeline.OpenJournal(path)
		if j != nil {
			_ = j.Close()
		}

		return err
	})
	require.ErrorContains(t, err, path+" is not a regular file")
}

func TestOpenJournal_RefusesADirectory(t *testing.T) {
	t.Parallel()

	_, err := pipeline.OpenJournal(t.TempDir())
	require.ErrorContains(t, err, "is not a regular file")
}

func TestOpenJournal_MakesAnExistingJournalPrivate(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	runToFile(t, path, mustPlan(t, pipeline.Effect("a", chatty("hello"))))

	for _, loose := range []os.FileMode{0o644, 0o666, 0o640, 0o700} {
		require.NoError(t, os.Chmod(path, loose))

		j, err := pipeline.OpenJournal(path)
		require.NoError(t, err)
		require.NoError(t, j.Close())

		assert.Equal(t, os.FileMode(0o600), mode(t, path), "was %v", loose)
	}
}

func TestOpenJournal_MakesAnEmptyFilePrivate(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.Chmod(path, 0o644)) //nolint:gosec // Loosened on purpose, to be made private.

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)
	require.NoError(t, j.Close())

	assert.Equal(t, os.FileMode(0o600), mode(t, path))
}

func TestOpenJournal_CreatesAMissingJournalPrivate(t *testing.T) {
	t.Parallel()

	path := journalPath(t)

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)
	require.NoError(t, j.Close())

	assert.Equal(t, os.FileMode(0o600), mode(t, path))
}

// No journal at a path is not a journal that nothing has run on yet: the
// readers say which, and create nothing.
func TestInspect_AMissingJournalIsNotAnEmptyOne(t *testing.T) {
	t.Parallel()

	path := journalPath(t)

	state, err := pipeline.Inspect(path)
	require.ErrorIs(t, err, pipeline.ErrNoJournal)
	require.ErrorIs(t, err, fs.ErrNotExist)
	assert.Nil(t, state)

	events, state, err := pipeline.ReadEvents(path)
	require.ErrorIs(t, err, pipeline.ErrNoJournal)
	require.ErrorIs(t, err, fs.ErrNotExist)
	assert.Nil(t, events)
	assert.Nil(t, state)

	_, err = pipeline.Inspect(filepath.Join(path, "below", "a.journal"))
	require.ErrorIs(t, err, pipeline.ErrNoJournal, "nor is its directory")

	assert.NoFileExists(t, path)

	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)
	require.NoError(t, j.Close())

	state, err = pipeline.Inspect(path)
	require.NoError(t, err, "an empty journal is an empty state")
	assert.Empty(t, state.Attempts)
	assert.False(t, state.Live)
	assert.Equal(t, "nothing has run yet\n", cli.DescribeState(state))

	events, state, err = pipeline.ReadEvents(path)
	require.NoError(t, err)
	assert.Empty(t, events)
	assert.Empty(t, state.Attempts)
}

// The readers refuse what OpenJournal refuses, rather than follow a symlink
// or wait on a named pipe.
func TestReaders_RefuseWhatIsNotAJournal(t *testing.T) {
	t.Parallel()

	journal := journalPath(t)
	runToFile(t, journal, mustPlan(t, pipeline.Effect("a", chatty("hello"))))

	paths := map[string]func(t *testing.T) string{
		"symlink": func(t *testing.T) string {
			t.Helper()

			return symlinkTo(t, journal)
		},
		"named pipe": fifo,
		"directory": func(t *testing.T) string {
			t.Helper()

			return t.TempDir()
		},
	}

	readers := map[string]func(path string) error{
		"Inspect": func(path string) error {
			_, err := pipeline.Inspect(path)

			return err
		},
		"ReadEvents": func(path string) error {
			_, _, err := pipeline.ReadEvents(path)

			return err
		},
		"Follow": func(path string) error {
			_, err := pipeline.Follow(t.Context(), path, pipeline.FollowOptions{}, &recorder{})

			return err
		},
		"RequestStop": func(path string) error {
			return pipeline.RequestStop(t.Context(), path, pipeline.StopGraceful, "test")
		},
		"Approve": func(path string) error {
			return pipeline.Approve(t.Context(), path, "p/go", "test")
		},
	}

	for what, mk := range paths {
		for name, read := range readers {
			t.Run(what+"/"+name, func(t *testing.T) {
				t.Parallel()

				path := mk(t)

				err := promptly(t, func() error { return read(path) })
				require.ErrorContains(t, err, "pipeline: journal: "+path+" is ")
			})
		}
	}
}
