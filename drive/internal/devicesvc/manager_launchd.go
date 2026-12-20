package devicesvc

import (
	"context"
	"regexp"
	"strings"
)

// The plist that kardianos/service writes for the service rport (rport --service install).
const launchdPlist = "/Library/LaunchDaemons/rport.plist"

// launchdPID is the line of a running service in launchctl print.
var launchdPID = regexp.MustCompile(`(?m)^\s*pid = [0-9]+`)

type launchd struct{ s System }

func (launchd) Name() string { return "launchd" }

func (m launchd) Status(ctx context.Context) (string, error) {
	if !m.s.Exists(launchdPlist) {
		return Missing, nil
	}
	// Anybody may look into the system's domain with print; list shows a normal user only their own services.
	if out, err := m.s.Output(ctx, "launchctl", "print", "system/rport"); err == nil {
		if launchdPID.MatchString(out) {
			return Running, nil
		}
		return Stopped, nil
	}
	out, err := m.s.Output(ctx, "launchctl", "list", "rport")
	if err == nil && strings.Contains(out, `"PID" = `) {
		return Running, nil
	}
	return Stopped, nil
}

func (m launchd) Start(ctx context.Context) error {
	return m.s.run(ctx, "launchctl", "load", launchdPlist)
}
func (m launchd) Stop(ctx context.Context) error {
	return m.s.run(ctx, "launchctl", "unload", launchdPlist)
}

// Restart loads the service again also when unload fails: it may not have been loaded.
func (m launchd) Restart(ctx context.Context) error {
	_ = m.Stop(ctx)
	return m.Start(ctx)
}
