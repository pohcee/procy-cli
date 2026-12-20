// Package fakedevice is a computer for tests of procy service: a temporary root with the device client's files and
// service managers and programs that only record what they are asked.
package fakedevice

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
)

// PairedConf is an rport.conf as the Linux installer writes it, with a credential that must never be shown.
const PairedConf = `[client]
  server = "https://connect.procy.example"
  auth = "ci_abc:SECRET-PASSWORD"
  use_system_id = true
  use_hostname = true
  tunnel_allowed = ['127.0.0.1:22', '127.0.0.1:11112']
[logging]
  log_file = "/var/log/rport/rport.log"
[remote-commands]
  enabled = true
[remote-scripts]
  enabled = false
[file-reception]
  enabled = true
`

// Answer is what a program prints and its exit status.
type Answer struct {
	Out  string
	Code int
	// Do runs too, before the answer: for a program that changes files.
	Do func(c devicesvc.Cmd) error
}

// Device is a computer.
type Device struct {
	System   devicesvc.System
	Root     string
	Admin    bool
	Programs map[string]bool // on the PATH
	Owners   map[string]int  // owner of a file, by path; root (0) if not there

	mu      sync.Mutex
	calls   []string
	answers map[string]Answer
}

type exitErr int

func (e exitErr) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitErr) ExitCode() int { return int(e) }

// New is a computer of the given system with nothing of Procy on it. On Windows, only Windows: its files can't have the
// owners and modes that the others go by.
func New(t *testing.T, goos string) *Device {
	if runtime.GOOS == "windows" && goos != "windows" {
		t.Skip("a computer with " + goos + " needs files with modes")
	}
	d := &Device{Root: t.TempDir(), Programs: map[string]bool{}, Owners: map[string]int{}, answers: map[string]Answer{}}
	d.System = devicesvc.System{
		GOOS:    goos,
		Root:    d.Root,
		Run:     d.run,
		Has:     func(name string) bool { return d.Programs[name] },
		SCM:     func() devicesvc.Manager { return scm{d} },
		IsAdmin: func() bool { return d.Admin },
		Owner:   func(path string) int { return d.Owners[path] },
	}
	return d
}

// Calls returns the programs run, as typed.
func (d *Device) Calls() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.calls...)
}

// Reset forgets the programs run.
func (d *Device) Reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = nil
}

// Answer sets what a program answers: the command line as typed, or its beginning.
func (d *Device) Answer(command string, a Answer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.answers[command] = a
}

func (d *Device) run(_ context.Context, c devicesvc.Cmd) error {
	line := c.String()
	d.mu.Lock()
	d.calls = append(d.calls, line)
	a, ok := d.answers[line]
	if !ok {
		best := ""
		for k, v := range d.answers {
			if strings.HasPrefix(line, k) && len(k) > len(best) {
				best, a, ok = k, v, true
			}
		}
	}
	d.mu.Unlock()
	if !ok {
		return nil
	}
	if a.Do != nil {
		if err := a.Do(c); err != nil {
			return err
		}
	}
	if c.Stdout != nil {
		_, _ = io.WriteString(c.Stdout, a.Out)
	}
	if a.Code != 0 {
		return exitErr(a.Code)
	}
	return nil
}

// Write puts a file on the computer.
func (d *Device) Write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	p := d.System.Path(path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// Mkdir makes a folder on the computer.
func (d *Device) Mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(d.System.Path(path), 0o755); err != nil {
		t.Fatal(err)
	}
}

// Read returns a file of the computer, "" if it isn't there.
func (d *Device) Read(path string) string {
	b, _ := os.ReadFile(d.System.Path(path))
	return string(b)
}

// Install puts a paired client on the computer as the installer does, with the service manager (systemd, init.d,
// service, launchd, rc.d, scm) running it, and makes rport --version answer.
func (d *Device) Install(t *testing.T, manager, version string) devicesvc.Paths {
	t.Helper()
	p := d.System.Paths()
	d.Write(t, p.Client, "#!/bin/sh\n", 0o755)
	d.Write(t, p.Config, PairedConf, 0o640)
	d.Answer(p.Client+" --version", Answer{Out: "version " + version + "\n"})
	switch manager {
	case "systemd":
		d.Programs["systemctl"] = true
		d.Mkdir(t, "/run/systemd/system")
		d.Answer("systemctl is-active --quiet rport", Answer{})
	case "init.d":
		d.Write(t, "/etc/init.d/rport", "#!/sbin/openrc-run\n", 0o755)
		d.Answer("pidof rport", Answer{Out: "123\n"})
	case "service":
		d.Write(t, "/etc/init/rport.conf", "exec /usr/local/bin/rport\n", 0o644)
		d.Answer("pidof rport", Answer{Out: "123\n"})
	case "launchd":
		d.Write(t, "/Library/LaunchDaemons/rport.plist", "<plist/>", 0o644)
		d.Answer("launchctl print system/rport", Answer{Out: "system/rport = {\n\tstate = running\n\tpid = 123\n}\n"})
	case "rc.d":
		d.Write(t, "/usr/local/etc/rc.d/rport", "#!/bin/sh\n", 0o755)
		d.Answer("service rport status", Answer{Out: "rport is running as pid 123.\n"})
	case "scm":
		d.Answer("scm status", Answer{Out: devicesvc.Running})
	}
	return d.System.Paths()
}

// Stop makes the service answer that it is stopped.
func (d *Device) Stop(manager string) {
	switch manager {
	case "systemd":
		d.Answer("systemctl is-active --quiet rport", Answer{Code: 3})
	case "init.d", "service":
		d.Answer("pidof rport", Answer{Code: 1})
	case "launchd":
		d.Answer("launchctl print system/rport", Answer{Out: "system/rport = {\n\tstate = not running\n}\n"})
	case "rc.d":
		d.Answer("service rport status", Answer{Code: 1})
	case "scm":
		d.Answer("scm status", Answer{Out: devicesvc.Stopped})
	}
}

// scm is a Windows service control manager that records its calls as "scm <action>".
type scm struct{ d *Device }

func (scm) Name() string { return "Windows services" }

func (m scm) Status(ctx context.Context) (string, error) {
	var out strings.Builder
	if err := m.d.run(ctx, devicesvc.Cmd{Name: "scm", Args: []string{"status"}, Stdout: &out}); err != nil {
		return "", err
	}
	if out.Len() == 0 {
		return devicesvc.Missing, nil
	}
	return out.String(), nil
}

func (m scm) do(ctx context.Context, action string) error {
	return m.d.run(ctx, devicesvc.Cmd{Name: "scm", Args: []string{action}})
}

func (m scm) Start(ctx context.Context) error   { return m.do(ctx, "start") }
func (m scm) Stop(ctx context.Context) error    { return m.do(ctx, "stop") }
func (m scm) Restart(ctx context.Context) error { return m.do(ctx, "restart") }
