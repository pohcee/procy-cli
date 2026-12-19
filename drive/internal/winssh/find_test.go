package winssh

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFind(t *testing.T) {
	root := `C:\Windows`
	system := filepath.Join(root, "System32", "OpenSSH", "ssh.exe")
	onPath := func(found string) func(string) (string, error) {
		return func(name string) (string, error) {
			if found == "" {
				return "", errors.New("not found")
			}
			return found + "/" + name, nil
		}
	}
	has := func(paths ...string) func(string) bool {
		return func(p string) bool {
			for _, x := range paths {
				if x == p {
					return true
				}
			}
			return false
		}
	}

	path, err := find("ssh", "windows", root, has(system), onPath("git"))
	require.NoError(t, err)
	require.Equal(t, system, path, "Windows' own ssh.exe comes first")

	path, err = find("scp", "windows", root, has(system), onPath("git"))
	require.NoError(t, err)
	require.Equal(t, "git/scp.exe", path, "else the one on PATH")

	_, err = find("ssh", "windows", root, has(), onPath(""))
	require.ErrorIs(t, err, ErrMissingWindows)
	require.Contains(t, err.Error(), "Settings → System → Optional features → OpenSSH Client")
	require.Contains(t, err.Error(), "procy rdp and procy forward don't")

	path, err = find("ssh", "linux", "", has(), onPath("/usr/bin"))
	require.NoError(t, err)
	require.Equal(t, "/usr/bin/ssh", path)
	_, err = find("ssh", "linux", "", has(), onPath(""))
	require.ErrorContains(t, err, "needs the OpenSSH client")
}
