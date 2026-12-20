package devicesvc

import "context"

// The rc.d script that kardianos/service writes on FreeBSD.
const rcdScript = "/usr/local/etc/rc.d/rport"

type rcd struct{ s System }

func (rcd) Name() string { return "rc.d" }

func (m rcd) Status(ctx context.Context) (string, error) {
	if !m.s.Exists(rcdScript) {
		return Missing, nil
	}
	if _, err := m.s.Output(ctx, "service", "rport", "status"); err == nil {
		return Running, nil
	}
	return Stopped, nil
}

func (m rcd) Start(ctx context.Context) error   { return m.s.run(ctx, "service", "rport", "start") }
func (m rcd) Stop(ctx context.Context) error    { return m.s.run(ctx, "service", "rport", "stop") }
func (m rcd) Restart(ctx context.Context) error { return m.s.run(ctx, "service", "rport", "restart") }
