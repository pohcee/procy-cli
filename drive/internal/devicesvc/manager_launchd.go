package devicesvc

import (
	"context"
	"strings"
)

// The plist that kardianos/service writes for the service rport (rport --service install).
const launchdPlist = "/Library/LaunchDaemons/rport.plist"

type launchd struct{ s System }

func (launchd) Name() string { return "launchd" }

func (m launchd) Status(ctx context.Context) (string, error) {
	if !m.s.Exists(launchdPlist) {
		return Missing, nil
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

func (m launchd) Restart(ctx context.Context) error {
	if st, _ := m.Status(ctx); st == Running {
		if err := m.Stop(ctx); err != nil {
			return err
		}
	}
	return m.Start(ctx)
}
