package devicesvc_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
)

// said is a service manager whose service has one status after the other, and then keeps the last.
type said struct {
	status     []string
	restartErr error
	starts     int
}

func (*said) Name() string { return "said" }
func (m *said) Status(context.Context) (string, error) {
	st := m.status[0]
	if len(m.status) > 1 {
		m.status = m.status[1:]
	}
	return st, nil
}
func (m *said) Start(context.Context) error   { m.starts++; return nil }
func (*said) Stop(context.Context) error      { return nil }
func (m *said) Restart(context.Context) error { return m.restartErr }

// While a restart watches the new client, somebody may stop or uninstall it: the restart doesn't undo that.
func TestRestartRunningLeavesWhatOthersDo(t *testing.T) {
	old := devicesvc.Timing
	defer func() { devicesvc.Timing = old }()
	devicesvc.Timing.Every, devicesvc.Timing.Stable, devicesvc.Timing.AfterError = time.Millisecond, time.Second, 5*time.Millisecond
	devicesvc.Timing.Restart, devicesvc.Timing.StartsAgain = 50*time.Millisecond, time.Millisecond
	const running, stopped, missing = devicesvc.Running, devicesvc.Stopped, devicesvc.Missing

	m := &said{status: []string{running, running, running, stopped}}
	require.ErrorContains(t, devicesvc.RestartRunning(context.Background(), m), "isn't running")
	require.Zero(t, m.starts, "stopped by somebody")

	m = &said{status: []string{running, running, running, missing}}
	require.ErrorIs(t, devicesvc.RestartRunning(context.Background(), m), devicesvc.ErrNoService)
	require.Zero(t, m.starts)

	m = &said{status: []string{stopped}}
	require.Error(t, devicesvc.RestartRunning(context.Background(), m))
	require.NotZero(t, m.starts, "it never ran")

	m = &said{status: []string{running, running, stopped, stopped, stopped, stopped, stopped, stopped, running}, restartErr: errors.New("too slow")}
	require.ErrorContains(t, devicesvc.RestartRunning(context.Background(), m), "but it runs now")
	require.NotZero(t, m.starts, "it was the old one that ran")
}
