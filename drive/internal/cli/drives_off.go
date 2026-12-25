//go:build !(linux && (amd64 || arm64)) && !windows

package cli

import (
	"context"
	"errors"
)

// drivesBuilt: this program has no drives here.
const drivesBuilt = false

var errNoDrives = errors.New("Drives work on Linux (64-bit) and Windows. Use procy sshfs instead.") //nolint:staticcheck // ST1005: a sentence for people

var errNoShared = errors.New("Shared storage can be mounted on Linux (64-bit) and Windows, not here.") //nolint:staticcheck // ST1005: a sentence for people

func (a *app) driveCommands() map[string]func(context.Context, *params) error {
	none := func(context.Context, *params) error { return errNoDrives }
	mount := func(_ context.Context, p *params) error {
		for _, w := range p.args {
			if isShared(w) {
				return errNoShared
			}
		}
		return errNoDrives
	}
	mounts := func(_ context.Context, p *params) error {
		var asJSON bool
		if err := a.options(p, map[string]*bool{"--json": &asJSON}); err != nil {
			return err
		}
		if !asJSON || len(p.words) > 0 {
			return errNoDrives
		}
		a.say("[]") // a script that asks on every computer gets the true answer
		return nil
	}
	return map[string]func(context.Context, *params) error{"mount": mount, "unmount": none, "umount": none, "mounts": mounts}
}

func hiddenCommand(string) bool { return false }

func (a *app) hidden(context.Context, string, []string) error { return errUsage }

func deleteDriveReads() {}
