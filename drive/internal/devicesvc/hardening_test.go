package devicesvc

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOriginOf(t *testing.T) {
	ours := func(ip net.IP) bool { return ip.Equal(net.ParseIP("10.1.2.3")) }
	for _, c := range []struct {
		name      string
		ancestors []process
		ssh       string
		want      Origin
	}{
		{"a local terminal", []process{{name: "bash"}, {name: "gnome-terminal-"}}, "", Elsewhere},
		{"a remote command", []process{{name: "sh"}, {name: "sudo"}, {name: "rport"}}, "", ClientCommand},
		{"a remote command on Windows", []process{{name: "powershell.exe"}, {name: "rport.exe"}}, "", ClientCommand},
		{"SSH through the client", []process{{name: "bash"}, {name: "sshd"}}, "127.0.0.1 50000 127.0.0.1 22", ClientConnection},
		{"the same with sudo", []process{{name: "sudo"}, {"bash", "::1 50000 ::1 22"}, {name: "sshd-session"}}, "", ClientConnection},
		{"to this computer's own address", []process{{name: "sshd"}}, "10.1.2.3 50000 10.1.2.3 22", ClientConnection},
		{"SSH from elsewhere", []process{{name: "sshd"}}, "10.9.9.9 50000 10.1.2.3 22", Elsewhere},
		{"SSH from nobody knows where", []process{{name: "sudo"}, {name: "sshd"}}, "", MaybeClient},
		{"the server isn't the client", []process{{name: "rportd"}}, "", Elsewhere},
	} {
		require.Equal(t, c.want, originOf(c.ancestors, c.ssh, ours), c.name)
	}
	hostOrigin() // reads the real ones
}

// With systemd the worker is a unit of its own: stopping the client's service ends all that belongs to it.
func TestSystemdRun(t *testing.T) {
	root := t.TempDir()
	var calls []string
	s := System{GOOS: "linux", Root: root, Has: func(string) bool { return true },
		Run: func(_ context.Context, c Cmd) error {
			calls = append(calls, c.String())
			if strings.Contains(c.String(), "--collect") {
				return errors.New("unknown option") // an old systemd
			}
			return nil
		}}
	require.ErrorIs(t, s.systemdRun(context.Background(), "/p", "x"), os.ErrNotExist, "systemd doesn't run")
	require.Empty(t, calls)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "run/systemd/system"), 0o700))
	require.NoError(t, s.systemdRun(context.Background(), "/p", "service", "stop"))
	require.Len(t, calls, 2)
	require.Regexp(t, `^systemd-run --collect --quiet --unit=procy-service-\w+ -- /p service stop$`, calls[0])
	require.Regexp(t, `^systemd-run --quiet --unit=procy-service-\w+ -- /p service stop$`, calls[1])
}

func TestRootOwned(t *testing.T) {
	if Host.GOOS == "windows" {
		t.Skip("owners of Unix")
	}
	root := t.TempDir()
	owners := map[string]int{}
	s := System{GOOS: "linux", Root: root, Owner: func(p string) int { return owners[p] }}
	require.NoError(t, os.Chmod(root, 0o755))                                     //nolint:gosec // a folder
	require.NoError(t, os.MkdirAll(filepath.Join(root, "root/share/cli"), 0o755)) //nolint:gosec // a folder
	require.NoError(t, os.WriteFile(filepath.Join(root, "root/share/cli/x"), nil, 0o600))
	require.NoError(t, s.RootOwned("/root/share/cli/x"))
	for _, p := range []string{"/root/share/cli/x", "/root/share/cli", "/root", "/"} {
		owners[p] = 1000
		require.ErrorContains(t, s.RootOwned("/root/share/cli/x"), p)
		delete(owners, p)
	}
	require.NoError(t, os.Chmod(filepath.Join(root, "root/share"), 0o777)) //nolint:gosec // what is refused
	require.ErrorContains(t, s.RootOwned("/root/share/cli/x"), "/root/share")
}

// A file that somebody has put there isn't written to: they could change it before it runs.
func TestScriptIsANewFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "x.sh")
	require.NoError(t, os.WriteFile(file, []byte("theirs"), 0o600))
	srv := scriptServer(t, "#!/bin/sh\n")
	err := (&Fetcher{}).once(context.Background(), System{GOOS: "linux"}, srv, file, 5e9)
	require.ErrorIs(t, err, os.ErrExist)
	require.False(t, transient(err))
	b, _ := os.ReadFile(file) //nolint:gosec // a test file
	require.Equal(t, "theirs", string(b))
}

func TestLaunchdStatusAsANormalUser(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "Library/LaunchDaemons"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, launchdPlist), nil, 0o600))
	system := "system/rport = {\n\tactive count = 1\n\tpath = /Library/LaunchDaemons/rport.plist\n\tstate = running\n\n\tpid = 9942\n}"
	s := System{GOOS: "darwin", Root: root, Run: func(_ context.Context, c Cmd) error {
		if c.Args[0] == "list" { // only the person's own services
			return errors.New("exit status 113")
		}
		_, err := io.WriteString(c.Stdout, system)
		return err
	}}
	st, err := launchd{s}.Status(context.Background())
	require.NoError(t, err)
	require.Equal(t, Running, st)
	system = "system/rport = {\n\tstate = not running\n\tlast exit code = 1\n}"
	st, _ = launchd{s}.Status(context.Background())
	require.Equal(t, Stopped, st)
}
