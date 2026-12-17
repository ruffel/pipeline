//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A journal another user made stays theirs whatever its mode, so it is
// refused, and its mode is left alone.
func TestCheckJournal_RefusesAnotherUsersFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "test.journal")
	require.NoError(t, os.WriteFile(path, nil, journalFileMode))
	require.NoError(t, os.Chmod(path, 0o644)) //nolint:gosec // Loosened on purpose, to be made private.

	f, err := os.OpenFile(path, os.O_WRONLY, 0) //nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, err)

	t.Cleanup(func() { _ = f.Close() })

	info, err := f.Stat()
	require.NoError(t, err)

	uid := fileUID(info)
	if uid == nil {
		t.Skip("files have no owning user here")
	}

	require.ErrorContains(t, checkJournal(path, f, *uid+1), "belongs to user")

	info, err = os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "another user's file is not changed")

	require.NoError(t, checkJournal(path, f, *uid))

	info, err = os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(journalFileMode), info.Mode().Perm())
}
