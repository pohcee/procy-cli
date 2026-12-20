package devicesvc

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

func isAdmin() bool { return windows.GetCurrentProcessToken().IsElevated() }

var hostSCM = func() Manager { return scm{} }

// scm is the Windows service control manager, for the service rport.
type scm struct{}

func (scm) Name() string { return "Windows services" }

func (scm) Status(context.Context) (string, error) {
	// Only the rights to look: Status works without administrator rights.
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return "", err
	}
	defer func() { _ = windows.CloseServiceHandle(m) }()
	name, _ := windows.UTF16PtrFromString("rport")
	h, err := windows.OpenService(m, name, windows.SERVICE_QUERY_STATUS)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return Missing, nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = windows.CloseServiceHandle(h) }()
	var st windows.SERVICE_STATUS
	if err := windows.QueryServiceStatus(h, &st); err != nil {
		return "", err
	}
	if st.CurrentState == windows.SERVICE_RUNNING {
		return Running, nil
	}
	return Stopped, nil
}

func open() (*mgr.Mgr, *mgr.Service, error) {
	m, err := mgr.Connect()
	if err != nil {
		return nil, nil, err
	}
	s, err := m.OpenService("rport")
	if err != nil {
		_ = m.Disconnect()
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return nil, nil, ErrNotInstalled
		}
		return nil, nil, err
	}
	return m, s, nil
}

func (scm) Start(context.Context) error {
	m, s, err := open()
	if err != nil {
		return err
	}
	defer func() { _ = m.Disconnect() }()
	defer func() { _ = s.Close() }()
	if err := s.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return err
	}
	return nil
}

func (m scm) Stop(ctx context.Context) error { return m.stop(ctx, 30*time.Second) }

func (scm) stop(ctx context.Context, most time.Duration) error {
	m, s, err := open()
	if err != nil {
		return err
	}
	defer func() { _ = m.Disconnect() }()
	defer func() { _ = s.Close() }()
	st, err := s.Control(svc.Stop)
	if errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return nil
	}
	if err != nil {
		return err
	}
	until := time.Now().Add(most)
	for st.State != svc.Stopped {
		if time.Now().After(until) {
			return fmt.Errorf("the service rport didn't stop within %s", most)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
		if st, err = s.Query(); err != nil {
			return err
		}
	}
	return nil
}

// Restart starts the service whatever happens to the stop: once Windows was asked to stop it, it may stop later.
func (m scm) Restart(ctx context.Context) error {
	stopErr := m.stop(ctx, restartStop)
	if err := m.Start(ctx); err != nil {
		return errors.Join(stopErr, err)
	}
	return stopErr
}

// restartStop is how long a restart waits for the service to stop.
const restartStop = 5 * time.Minute
