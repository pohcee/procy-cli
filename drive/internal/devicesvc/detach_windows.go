package devicesvc

import (
	"context"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

var hostDetachers = []func(context.Context, string, ...string) error{breakaway, ownConsole}

// breakaway also leaves the job of the program that started this one, if the job allows it.
func breakaway(_ context.Context, exe string, args ...string) error {
	return startHidden(windows.CREATE_BREAKAWAY_FROM_JOB, exe, args...)
}

func ownConsole(_ context.Context, exe string, args ...string) error {
	return startHidden(0, exe, args...)
}

// startHidden starts a program with a console of its own that isn't shown: closing this one, or Ctrl+C in it,
// doesn't reach it.
func startHidden(flags uint32, exe string, args ...string) error {
	cmd := exec.Command(exe, args...) //nolint:gosec // G204: procy itself
	if dir, err := windows.GetSystemDirectory(); err == nil {
		cmd.Dir = dir // not the client's folder, which an uninstall deletes
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags | windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
