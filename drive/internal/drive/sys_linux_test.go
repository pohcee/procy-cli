package drive

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCleanUpAfterACrash(t *testing.T) {
	place, bin := filepath.Join(t.TempDir(), "drive"), t.TempDir()
	require.NoError(t, os.Mkdir(place, 0o700))
	done := filepath.Join(bin, "done")
	script := "#!/bin/sh\necho \"$@\" > '" + done + "'\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fusermount3"), []byte(script), 0o700)) //nolint:gosec // G306: a program
	t.Setenv("PATH", bin)
	s := &Spec{Mount: place, Made: true}
	require.False(t, CleanUp(s))
	require.DirExists(t, place)

	statMount = func(path string) (os.FileInfo, error) {
		return nil, &os.PathError{Op: "stat", Path: path, Err: syscall.ENOTCONN}
	}
	t.Cleanup(func() { statMount = os.Stat })
	require.True(t, CleanUp(s))
	args, err := os.ReadFile(done) //nolint:gosec // G304: a test
	require.NoError(t, err)
	require.Equal(t, "-u -z -- "+place+"\n", string(args))
	require.NoDirExists(t, place)
}

// A drive for all accounts needs the folders on the way to it open to all; others are only for this account.
func TestPrepareMakesFolders(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o022))
	base := t.TempDir()
	path, made, err := prepare(filepath.Join(base, "team", "drive"), 0o755)
	require.NoError(t, err)
	require.True(t, made)
	st, err := os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), st.Mode().Perm())

	path, _, err = Prepare(filepath.Join(base, "mine", "drive"))
	require.NoError(t, err)
	st, err = os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), st.Mode().Perm())
}
