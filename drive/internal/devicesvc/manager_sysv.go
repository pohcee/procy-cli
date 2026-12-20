package devicesvc

import "context"

// sysv is /etc/init.d/rport (OpenRC and SysV init) or, without it, the service command.
type sysv struct {
	s      System
	script string
}

func (m sysv) Name() string {
	if m.script == "" {
		return "service"
	}
	return "init.d"
}

func (m sysv) Status(ctx context.Context) (string, error) {
	if _, err := m.s.Output(ctx, "pidof", "rport"); err == nil {
		return Running, nil
	}
	// where rport --service install puts it: init.d, or a job of upstart
	if !m.s.Exists("/etc/init.d/rport") && !m.s.Exists("/etc/init/rport.conf") {
		return Missing, nil
	}
	return Stopped, nil
}

func (m sysv) do(ctx context.Context, action string) error {
	if m.script == "" {
		return m.s.run(ctx, "service", "rport", action)
	}
	return m.s.run(ctx, m.script, action)
}

func (m sysv) Start(ctx context.Context) error   { return m.do(ctx, "start") }
func (m sysv) Stop(ctx context.Context) error    { return m.do(ctx, "stop") }
func (m sysv) Restart(ctx context.Context) error { return m.do(ctx, "restart") }
