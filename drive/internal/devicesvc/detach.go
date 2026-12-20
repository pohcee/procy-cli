package devicesvc

import (
	"context"
	"crypto/rand"
)

// systemdRun starts a program as a unit of its own: stopping the client's service, or the end of a session, ends
// all that belongs to them, also what left its terminal.
func (s System) systemdRun(ctx context.Context, exe string, args ...string) error {
	if !s.Has("systemd-run") || !s.isDir("/run/systemd/system") {
		return errNotExist
	}
	run := append([]string{"--quiet", "--unit=procy-service-" + rand.Text(), "--", exe}, args...)
	if s.run(ctx, "systemd-run", append([]string{"--collect"}, run...)...) == nil {
		return nil
	}
	return s.run(ctx, "systemd-run", run...) // systemd before 236 has no --collect
}
