package devicesvc

import (
	"context"
	"errors"
	"fmt"
)

// Manager is the service manager of the device client's service, named rport everywhere.
type Manager interface {
	Name() string
	Status(ctx context.Context) (string, error) // Running, Stopped or Missing
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Restart(ctx context.Context) error
}

// Detect is Host.Detect.
func Detect(p Paths) Manager { return Host.Detect(p) }

// Detect finds the service manager in the order of svc() of the update supervisor: systemd if it runs, else
// /etc/init.d/rport, else service; launchd on macOS, rc.d on FreeBSD, the service control manager on Windows.
// Without a client and a config there is no service to manage.
func (s System) Detect(p Paths) Manager {
	if !s.Exists(p.Config) && !s.Exists(p.Client) {
		return none{}
	}
	switch s.GOOS {
	case "windows":
		if s.SCM != nil {
			return s.SCM()
		}
		return none{}
	case "darwin":
		return launchd{s}
	case "freebsd":
		return rcd{s}
	}
	switch {
	case s.Has("systemctl") && s.isDir("/run/systemd/system"):
		return systemd{s}
	case s.isExec("/etc/init.d/rport"):
		return sysv{s, "/etc/init.d/rport"}
	}
	return sysv{s, ""}
}

// ErrNotInstalled is the answer of a Manager when there is no client.
var ErrNotInstalled = errors.New("the Procy client isn't installed on this computer")

type none struct{}

func (none) Name() string                           { return "none" }
func (none) Status(context.Context) (string, error) { return Missing, nil }
func (none) Start(context.Context) error            { return ErrNotInstalled }
func (none) Stop(context.Context) error             { return ErrNotInstalled }
func (none) Restart(context.Context) error          { return ErrNotInstalled }

// run runs a command of a service manager; its output is part of the error.
func (s System) run(ctx context.Context, name string, args ...string) error {
	out, err := s.Output(ctx, name, args...)
	if err != nil {
		if out != "" {
			return fmt.Errorf("%s: %w\n%s", Cmd{Name: name, Args: args}, err, out)
		}
		return fmt.Errorf("%s: %w", Cmd{Name: name, Args: args}, err)
	}
	return nil
}
