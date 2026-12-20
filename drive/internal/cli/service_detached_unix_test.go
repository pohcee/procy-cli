//go:build !windows

package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
)

// onDeviceRoot makes this process procy on the computer in root, with its real programs; see TestMain.
func onDeviceRoot(root string) {
	host := deviceSystem
	deviceSystem = devicesvc.System{
		GOOS: "linux",
		Root: root,
		Run: func(ctx context.Context, c devicesvc.Cmd) error {
			if c.Name == "pidof" {
				_, err := os.Stat(filepath.Join(root, "running")) //nolint:gosec // G703: a test folder
				return err
			}
			if strings.HasPrefix(c.Name, "/etc/") {
				c.Name = root + c.Name
			}
			return host.Run(ctx, c)
		},
		Has:       func(string) bool { return false },
		IsAdmin:   func() bool { return true },
		Owner:     func(string) int { return 0 },
		Detachers: host.Detachers[len(host.Detachers)-1:], // newSession
	}
	devicesvc.Timing.Every, devicesvc.Timing.Stable = 10*time.Millisecond, 50*time.Millisecond
}

// The restart is asked for over the client's own connection: when the client stops, the connection, its terminal and
// all programs in it are gone. The client starts nevertheless.
func TestRestartOverTheClientsOwnConnection(t *testing.T) {
	root := t.TempDir()
	write := func(name, text string) {
		p := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(text), 0o755)) //nolint:gosec // a script
	}
	write("etc/rport/rport.conf", "[client]\n")
	write("running", "")
	write("etc/init.d/rport", `#!/bin/sh
root='`+root+`'
case "$1" in
stop) echo stop >>"$root/log"; rm "$root/running"; kill -KILL "-$(cat "$root/group")"; sleep 0.2 ;;
start) : >"$root/running"; echo start >>"$root/log" ;;
restart) "$0" stop; "$0" start ;;
esac
`)
	self, err := os.Executable()
	require.NoError(t, err)
	// The shell of the connection: the group that its end kills
	cmd := exec.Command("sh", "-c", `echo $$ >"$0/group"; "$1" service restart; echo "never here"`, root, self)
	cmd.Env = append(os.Environ(), "PROCY_TEST_DEVICE_ROOT="+root)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	var ee *exec.ExitError
	require.True(t, errors.As(err, &ee), "%v %s", err, out.String())
	require.Equal(t, syscall.SIGKILL, ee.Sys().(syscall.WaitStatus).Signal(), "the connection broke off: %s", out.String())
	log := func() string { b, _ := os.ReadFile(filepath.Join(root, "log")); return string(b) }
	require.Eventually(t, func() bool { return log() == "stop\nstart\n" }, 10*time.Second, 10*time.Millisecond, "%s", log())
	require.FileExists(t, filepath.Join(root, "running"))
}
