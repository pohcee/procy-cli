//go:build !(linux && (amd64 || arm64)) && !windows

package cli

import (
	"context"
	"errors"
)

// drivesBuilt: this program has no drives here.
const drivesBuilt = false

var errNoDrives = errors.New("Drives work on Linux (64-bit) and Windows. Use procy sshfs instead.") //nolint:staticcheck // ST1005: a sentence for people

func (a *app) driveCommands() map[string]func(context.Context, *params) error {
	none := func(context.Context, *params) error { return errNoDrives }
	return map[string]func(context.Context, *params) error{"mount": none, "unmount": none, "umount": none, "mounts": none}
}

func hiddenCommand(string) bool { return false }

func (a *app) hidden(context.Context, string, []string) error { return errUsage }

func deleteDriveReads() {}
