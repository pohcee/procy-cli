package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
	"github.com/pohcee/procy-cli/drive/internal/fakedevice"
)

// workers are the ones that still run: they read what a test sets.
var workers sync.WaitGroup

// onDevice makes procy service see a fake computer, and procy itself be /opt/procy/procy.
func onDevice(t *testing.T, goos string) *fakedevice.Device {
	t.Helper()
	setup(t)
	workers.Wait()
	d := fakedevice.New(t, goos)
	old, oldTerm, oldExe := deviceSystem, isTerminal, executable
	deviceSystem = d.System
	// The worker is this process, as root.
	deviceSystem.Detachers = []func(context.Context, string, ...string) error{func(_ context.Context, exe string, args ...string) error {
		workers.Add(1)
		go func() { //nolint:gosec // G118: the worker doesn't end with the one that asked
			defer workers.Done()
			out := &syncBuffer{}
			a := &app{name: exe, out: out, err: out, terminal: openTerminal}
			if err := a.run(context.Background(), args); err != nil {
				t.Errorf("the worker: %s %s", err, out)
			}
		}()
		return nil
	}}
	oldTiming, oldEvery, oldSignals, oldRoot := devicesvc.Timing, workerEvery, ignoreSignals, runsAsRoot
	devicesvc.Timing.Every, devicesvc.Timing.Stable, devicesvc.Timing.AfterError = time.Millisecond, 5*time.Millisecond, 50*time.Millisecond
	devicesvc.Timing.Start, devicesvc.Timing.Restart, devicesvc.Timing.StartsAgain = 100*time.Millisecond, 200*time.Millisecond, 10*time.Millisecond
	workerEvery, ignoreSignals, runsAsRoot = time.Millisecond, func() {}, func() bool { return false }
	isTerminal = func() bool { return false }
	executable = func() (string, error) { return "/opt/procy/procy", nil }
	t.Setenv("PROCY_NO_SUDO", "")
	t.Cleanup(func() {
		workers.Wait()
		deviceSystem, isTerminal, executable = old, oldTerm, oldExe
		devicesvc.Timing, workerEvery, ignoreSignals, runsAsRoot = oldTiming, oldEvery, oldSignals, oldRoot
	})
	return d
}

// command runs one of the commands that P8 registers in cli.go, as Main would, and returns all it printed and the
// exit status.
func command(ctx context.Context, do func(*app) func(context.Context, *params) error, args ...string) (string, int) {
	out := &syncBuffer{}
	a := &app{name: "procy", out: out, err: out, terminal: openTerminal}
	err := do(a)(ctx, &params{args: args})
	if code, ok := a.exitStatus(err); ok {
		return out.String(), code
	}
	switch {
	case err == nil:
		return out.String(), 0
	case errors.Is(err, errUsage):
		return out.String(), 2
	}
	a.note("Error: %s", err)
	return out.String(), 1
}

func service(args ...string) (string, int) {
	return command(context.Background(), func(a *app) func(context.Context, *params) error { return a.service }, args...)
}

func serviceOK(t *testing.T, args ...string) string {
	t.Helper()
	out, code := service(args...)
	require.Equal(t, 0, code, "%q:\n%s", args, out)
	return out
}

const lastUpdate = `{"status": "success", "from": "0.30.2", "to": "0.30.3", "started": "2026-12-20T10:03:00Z", "finished": "2026-12-20T10:04:10Z", "message": "updated 0.30.2 to 0.30.3"}`

func TestServiceStatus(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	d.Write(t, "/var/lib/rport-update/status.json", lastUpdate+"\n", 0o644)
	out := serviceOK(t, "status")
	for _, want := range []string{"The Procy client is running.", "rport 0.30.3", "/usr/local/bin/rport", "systemd",
		"/etc/rport/rport.conf", "success, 0.30.2 to 0.30.3, 2026-12-20 10:04 UTC"} {
		require.Contains(t, out, want)
	}
	require.NotContains(t, out, "SECRET")

	var j struct {
		Client          struct{ Version, Path, Manager string }
		Service, Config string
		LastUpdate      map[string]string `json:"last_update"`
	}
	out = serviceOK(t, "status", "--json")
	require.NoError(t, json.Unmarshal([]byte(out), &j), out)
	require.Equal(t, "0.30.3", j.Client.Version)
	require.Equal(t, "/usr/local/bin/rport", j.Client.Path)
	require.Equal(t, "systemd", j.Client.Manager)
	require.Equal(t, "running", j.Service)
	require.Equal(t, "/etc/rport/rport.conf", j.Config)
	require.Equal(t, "success", j.LastUpdate["status"])
	require.NotContains(t, out, "SECRET")

	d.Stop("systemd")
	require.Contains(t, serviceOK(t, "status"), "The Procy client is stopped.")
}

func TestServiceStatusNotADevice(t *testing.T) {
	onDevice(t, "linux")
	require.Equal(t, "This computer isn't a device. Pairing makes it one: Devices → Add device.\n", serviceOK(t, "status"))
}

func TestServiceRestartNeedsRoot(t *testing.T) {
	d := onDevice(t, "linux")
	d.Install(t, "systemd", "0.30.3")
	out, code := service("restart")
	require.Equal(t, 1, code)
	require.Contains(t, out, "Run this as root: sudo /opt/procy/procy service restart")
	require.Empty(t, d.Calls())
}

func TestElevateUsesAbsolutePath(t *testing.T) {
	d := onDevice(t, "linux")
	d.Install(t, "systemd", "0.30.3")
	isTerminal = func() bool { return true }
	out, code := service("restart")
	require.Equal(t, 0, code, out)
	require.Equal(t, []string{"sudo -- /opt/procy/procy service restart"}, d.Calls())

	d.Reset()
	d.Answer("sudo -- /opt/procy/procy service stop", fakedevice.Answer{Code: 5})
	_, code = service("stop")
	require.Equal(t, 5, code, "the status of the program run with sudo")

	d.Reset()
	out, code = service("restart", "--no-sudo")
	require.Equal(t, 1, code)
	require.Contains(t, out, "Run this as root: sudo /opt/procy/procy service restart")
	t.Setenv("PROCY_NO_SUDO", "1")
	out, code = service("restart")
	require.Equal(t, 1, code)
	require.Contains(t, out, "Run this as root")
	require.Empty(t, d.Calls())

	executable = func() (string, error) { return "procy", nil }
	t.Setenv("PROCY_NO_SUDO", "")
	_, code = service("restart")
	require.Equal(t, 1, code, "a name to look up in the PATH is never run with sudo")
	require.Empty(t, d.Calls())
}

func TestElevateWindows(t *testing.T) {
	d := onDevice(t, "windows")
	d.Install(t, "scm", "0.30.3")
	out, code := service("restart")
	require.Equal(t, 1, code)
	require.Contains(t, out, "Run this in a terminal opened as administrator.")
	require.NotContains(t, out, "sudo")
	require.Empty(t, d.Calls())

	isTerminal = func() bool { return true }
	executable = func() (string, error) { return `C:\Program Files\rport\procy.exe`, nil }
	var asked []string
	old := elevateWindows
	elevateWindows = func(_ context.Context, exe string, args []string, out io.Writer) (int, error) {
		asked = append([]string{exe}, args...)
		_, _ = io.WriteString(out, "The Procy client is running.\n")
		return 0, nil
	}
	t.Cleanup(func() { elevateWindows = old })
	out, code = service("restart")
	require.Equal(t, 0, code, out)
	require.Equal(t, []string{`C:\Program Files\rport\procy.exe`, "service", "restart"}, asked)
	require.Contains(t, out, "The Procy client is running.")
	require.Empty(t, d.Calls())
}

func TestServiceStartStop(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	d.Reset()
	require.Equal(t, "The Procy client is running.\n", serviceOK(t, "start"))
	require.Equal(t, "The Procy client is stopped.\n", serviceOK(t, "stop"))
	require.Equal(t, "The Procy client is running.\n", serviceOK(t, "restart"))
	require.Equal(t, []string{"systemctl start rport", "systemctl stop rport", "systemctl restart rport"},
		filter(d.Calls(), "start rport", "stop rport"))

	d.Answer("systemctl restart rport", fakedevice.Answer{Out: "Job for rport.service failed because the control process exited.", Code: 1})
	out, code := service("restart")
	require.Equal(t, 1, code)
	require.Contains(t, out, "Job for rport.service failed because the control process exited.")

	_, code = service("start", "extra")
	require.Equal(t, 2, code)
}

func TestServiceNotInstalled(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	out, code := service("restart")
	require.Equal(t, 1, code)
	require.Contains(t, out, "isn't installed")
}

func TestServiceLogs(t *testing.T) {
	d := onDevice(t, "linux")
	d.Install(t, "systemd", "0.30.3")
	var lines []string
	for i := 1; i <= 100; i++ {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	d.Write(t, "/var/log/rport/rport.log", strings.Join(lines, "\n")+"\n", 0o644)
	require.Equal(t, strings.Join(lines[50:], "\n")+"\n", serviceOK(t, "logs", "-n", "50"))
	require.Equal(t, strings.Join(lines[90:], "\n")+"\n", serviceOK(t, "logs"), "10 lines by default")

	old := followEvery
	followEvery = 10 * time.Millisecond
	t.Cleanup(func() { followEvery = old })
	ctx, cancel := context.WithCancel(context.Background())
	out := &syncBuffer{}
	done := make(chan struct{})
	go func() {
		a := &app{name: "procy", out: out, err: out}
		_ = a.service(ctx, &params{args: []string{"logs", "-f", "-n", "1"}})
		close(done)
	}()
	require.Eventually(t, func() bool { return out.String() == "line 100\n" }, 5*time.Second, time.Millisecond)
	f, err := os.OpenFile(d.System.Path("/var/log/rport/rport.log"), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("line 101\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Eventually(t, func() bool { return out.String() == "line 100\nline 101\n" }, 5*time.Second, time.Millisecond)
	cancel() // Ctrl+C
	<-done

	// Without log_file: the journal
	d.Write(t, "/etc/rport/rport.conf", strings.Replace(fakedevice.PairedConf, `log_file = "/var/log/rport/rport.log"`, "", 1), 0o640)
	d.Reset()
	serviceOK(t, "logs", "-n", "50")
	serviceOK(t, "logs", "-f")
	require.Equal(t, []string{"journalctl -u rport -n 50 --no-pager", "journalctl -u rport -n 10 --no-pager -f"}, d.Calls())
}

func TestServiceLogsWindows(t *testing.T) {
	d := onDevice(t, "windows")
	d.Install(t, "scm", "0.30.3")
	d.Write(t, `C:\Program Files\rport\rport.conf`, strings.Replace(fakedevice.PairedConf, `log_file = "/var/log/rport/rport.log"`, "", 1), 0o640)
	d.Write(t, `C:\Program Files\rport\rport.log`, "a\nb\n", 0o644)
	require.Equal(t, "a\nb\n", serviceOK(t, "logs"))
}

func TestServiceHelp(t *testing.T) {
	onDevice(t, "linux")
	out := serviceOK(t, "--help")
	for _, sub := range []string{"status", "start | stop | restart", "logs", "install", "update", "uninstall"} {
		require.Contains(t, out, "service "+sub)
	}
	_, code := service("frobnicate")
	require.Equal(t, 2, code)
	_, code = service()
	require.Equal(t, 2, code)
}

var _ = devicesvc.Running
