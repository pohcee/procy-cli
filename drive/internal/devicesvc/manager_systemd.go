package devicesvc

import "context"

type systemd struct{ s System }

func (systemd) Name() string { return "systemd" }

func (m systemd) Status(ctx context.Context) (string, error) {
	if _, err := m.s.Output(ctx, "systemctl", "is-active", "--quiet", "rport"); err == nil {
		return Running, nil
	}
	// without --value: systemd 219 (CentOS 7) doesn't have it
	if out, _ := m.s.Output(ctx, "systemctl", "show", "-p", "LoadState", "rport"); out == "LoadState=not-found" {
		return Missing, nil
	}
	return Stopped, nil
}

func (m systemd) Start(ctx context.Context) error { return m.s.run(ctx, "systemctl", "start", "rport") }
func (m systemd) Stop(ctx context.Context) error  { return m.s.run(ctx, "systemctl", "stop", "rport") }
func (m systemd) Restart(ctx context.Context) error {
	return m.s.run(ctx, "systemctl", "restart", "rport")
}
