//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dirNames lists the names in dir.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}

	return names
}

// A rollback at a mistyped path must not leave an empty journal there.
func TestOpenExistingJournal_CreatesNothingWhereThereIsNoJournal(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other"), nil, 0o600))

	before := dirNames(t, dir)
	path := filepath.Join(dir, "missing.journal")

	j, err := pipeline.OpenExistingJournal(path)
	require.ErrorIs(t, err, pipeline.ErrNoJournal)
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.ErrorContains(t, err, "pipeline: open journal: ")
	require.ErrorContains(t, err, path)
	assert.Nil(t, j)

	assert.NoFileExists(t, path)
	assert.Equal(t, before, dirNames(t, dir), "the directory is as it was")
}

func TestOpenExistingJournal_AMissingDirectoryIsNoJournal(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "below", "a.journal")

	_, err := pipeline.OpenExistingJournal(path)
	require.ErrorIs(t, err, pipeline.ErrNoJournal)
	require.ErrorIs(t, err, fs.ErrNotExist)

	assert.NoDirExists(t, filepath.Join(dir, "below"))
	assert.Empty(t, dirNames(t, dir))
}

func TestOpenExistingJournal_OpensAnEmptyJournal(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	j, err := pipeline.OpenExistingJournal(path)
	require.NoError(t, err)

	state, err := j.State()
	require.NoError(t, err)
	assert.Empty(t, state.Attempts, "an empty journal has no attempts yet")
	require.NoError(t, j.Close())
}

func TestOpenExistingJournal_OpensAJournalWithAttempts(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	plan := mustPlan(t, pipeline.Effect("a", chatty("hello")))
	runToFile(t, path, plan)

	j, err := pipeline.OpenExistingJournal(path)
	require.NoError(t, err)

	state, err := j.State()
	require.NoError(t, err)
	assert.Len(t, state.Attempts, 1)

	_, err = pipeline.Run(t.Context(), plan, j)
	require.ErrorIs(t, err, pipeline.ErrAlreadyComplete, "the attempt on disk is seen")
	require.NoError(t, j.Close())
}

func TestOpenExistingJournal_RepairsAHalfWrittenLine(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	runToFile(t, path, mustPlan(t, pipeline.Effect("a", chatty("hello"))))

	whole, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)

	appendBytes(t, path, `{"half":`)

	j, err := pipeline.OpenExistingJournal(path)
	require.NoError(t, err)
	require.NoError(t, j.Close())

	repaired, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)
	assert.Equal(t, string(whole), string(repaired))
}

func TestOpenExistingJournal_MakesAnExistingJournalPrivate(t *testing.T) {
	t.Parallel()

	path := journalPath(t)
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.Chmod(path, 0o644)) //nolint:gosec // Loosened on purpose, to be made private.

	j, err := pipeline.OpenExistingJournal(path)
	require.NoError(t, err)
	require.NoError(t, j.Close())

	assert.Equal(t, os.FileMode(0o600), mode(t, path))
}

func TestOpenExistingJournal_HasOneWriterAtATime(t *testing.T) {
	t.Parallel()

	path := journalPath(t)

	first, err := pipeline.OpenJournal(path)
	require.NoError(t, err)

	t.Cleanup(func() { _ = first.Close() })

	_, err = pipeline.OpenExistingJournal(path)
	require.ErrorIs(t, err, pipeline.ErrJournalBusy)
	require.NotErrorIs(t, err, pipeline.ErrNoJournal)

	var busy *pipeline.JournalBusyError
	require.ErrorAs(t, err, &busy)
}

func TestOpenExistingJournal_RefusesASymlink(t *testing.T) {
	t.Parallel()

	target := filepath.Join(t.TempDir(), "elsewhere.txt")
	require.NoError(t, os.WriteFile(target, []byte("precious data with no newline"), 0o600))

	link := symlinkTo(t, target)

	j, err := pipeline.OpenExistingJournal(link)
	if j != nil {
		_ = j.Close()
	}

	require.ErrorContains(t, err, "pipeline: open journal: "+link+" is a symbolic link")
	require.NotErrorIs(t, err, pipeline.ErrNoJournal)

	data, err := os.ReadFile(target) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)
	assert.Equal(t, "precious data with no newline", string(data))
}

// A symlink to nothing is a symlink, not a missing journal.
func TestOpenExistingJournal_RefusesASymlinkToNothing(t *testing.T) {
	t.Parallel()

	target := filepath.Join(t.TempDir(), "nothing.journal")
	link := symlinkTo(t, target)

	_, err := pipeline.OpenExistingJournal(link)
	require.ErrorContains(t, err, link+" is a symbolic link")
	require.NotErrorIs(t, err, pipeline.ErrNoJournal)
	assert.NoFileExists(t, target, "nothing is created at the symlink's target")
}

func TestOpenExistingJournal_RefusesANamedPipeAtOnce(t *testing.T) {
	t.Parallel()

	path := fifo(t)

	err := promptly(t, func() error {
		j, err := pipeline.OpenExistingJournal(path)
		if j != nil {
			_ = j.Close()
		}

		return err
	})
	require.ErrorContains(t, err, "pipeline: open journal: "+path+" is not a regular file")
}

func TestOpenExistingJournal_RefusesADirectory(t *testing.T) {
	t.Parallel()

	_, err := pipeline.OpenExistingJournal(t.TempDir())
	require.ErrorContains(t, err, "is not a regular file")
	require.NotErrorIs(t, err, pipeline.ErrNoJournal)
}

// Only root can give a file to another user; elsewhere checkJournal's own
// test covers the refusal, which OpenJournal and OpenExistingJournal share.
func TestOpenExistingJournal_RefusesAnotherUsersJournal(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("only root can give a file to another user")
	}

	path := journalPath(t)
	require.NoError(t, os.WriteFile(path, nil, 0o644)) //nolint:gosec // Another user's file, as it might be.

	if err := os.Chown(path, 12345, -1); err != nil {
		t.Skipf("can't give the file to another user: %v", err)
	}

	for name, open := range map[string]func(string) (*pipeline.Journal, error){
		"OpenJournal":         pipeline.OpenJournal,
		"OpenExistingJournal": pipeline.OpenExistingJournal,
	} {
		j, err := open(path)
		if j != nil {
			_ = j.Close()
		}

		require.ErrorContains(t, err, "belongs to user 12345", name)
		assert.Equal(t, os.FileMode(0o644), mode(t, path), "%s leaves another user's file as it was", name)
	}
}
