//go:build !windows

package devicesvc

import (
	"context"
	"os/exec"
	"syscall"
)

// hostDetachers is set by init: it uses Host.
var hostDetachers []func(context.Context, string, ...string) error

func init() {
	if Host.GOOS == "linux" {
		Host.Detachers = append(Host.Detachers, Host.systemdRun)
	}
	Host.Detachers = append(Host.Detachers, newSession)
}

// newSession starts a program in a session without a terminal, so that no hangup reaches it.
func newSession(_ context.Context, exe string, args ...string) error {
	cmd := exec.Command(exe, args...) //nolint:gosec // G204: procy itself
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
