package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
	"github.com/pohcee/procy-server/share/switches"
)

const usageService = `Usage: NAME service <command> [options]

Manages the Procy client of this device (the rport service). It only exists after pairing: installing procy and
signing in never make a computer a device.

  NAME service status [--json]
      The client, its service, its switches and the last update.
  NAME service start | stop | restart
      The service.
  NAME service logs [-f] [-n LINES]
      The client's log.
  NAME service install --pairing-code CODE --server URL [-- INSTALLER OPTIONS]
      Pair this computer: run the server's installer.
  NAME service install --config FILE
      Install the service of a client set up by hand, with a paired config.
  NAME service update [--unstable] [--server URL] [--wait|--no-wait] [-- UPDATE OPTIONS]
      Update the client through the server's supervised update.
  NAME service update --status [--json]
      The result of the last update.
  NAME service uninstall [--server URL] [--yes]
      Remove the client. Your own sign-in to Procy stays.

All but status, logs and update --status need root (Windows: administrator). On a terminal, NAME runs itself again
with sudo (Windows: asks for elevation); --no-sudo or PROCY_NO_SUDO=1 turns that off.

Options:
  --config FILE    The client's rport.conf, if not the usual one.

Exit status: 0 done (update --status: success), 1 error, 2 usage, 10 an update is running, 11 rolled back,
12 the rollback failed, 13 no update recorded.
`

var (
	// deviceSystem is the computer, for tests.
	deviceSystem = devicesvc.Host
	// isTerminal tells whether a person is at the terminal.
	isTerminal = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd())) }
	// executable is the absolute path of this program.
	executable = os.Executable
	// followEvery is how often logs -f looks for new lines.
	followEvery = 500 * time.Millisecond
)

// exitError ends a command with a status; what it had to say is printed already.
type exitError struct{ code int }

func (e *exitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

// exitStatus is the status of an exitError. Main calls it for every command (P8).
func (a *app) exitStatus(err error) (int, bool) {
	var e *exitError
	if errors.As(err, &e) {
		return e.code, true
	}
	return 0, false
}

func exitWith(code int) error {
	if code == 0 {
		return nil
	}
	return &exitError{code}
}

// serviceArgs are the options of procy service.
type serviceArgs struct {
	sub          string
	args         []string // all of them, to run procy again with sudo
	pass         []string // after --: for the installer or the update script
	config       string
	noSudo       bool
	json         bool
	follow       bool
	lines        int
	server       string
	pairingCode  string
	unstable     bool
	wait, noWait bool
	status       bool
	yes          bool
	output       string // elevated on Windows: where the output goes
}

func (a *app) parseService(p *params) (*serviceArgs, error) {
	o := &serviceArgs{args: append([]string(nil), p.args...), lines: 10}
	for i, x := range p.args {
		if x == "--" {
			o.pass, p.args = p.args[i+1:], p.args[:i]
			break
		}
	}
	var lines string
	err := p.parse(false, func(name string) (ok bool, err error) {
		flags := map[string]*bool{"--no-sudo": &o.noSudo, "--json": &o.json, "-f": &o.follow, "--follow": &o.follow,
			"--unstable": &o.unstable, "--wait": &o.wait, "--no-wait": &o.noWait, "--status": &o.status, "--yes": &o.yes, "-y": &o.yes}
		values := map[string]*string{"--config": &o.config, "-n": &lines, "--lines": &lines, "--server": &o.server,
			"--pairing-code": &o.pairingCode, "--output": &o.output}
		switch {
		case name == "-h" || name == "--help":
			return true, errHelp
		case flags[name] != nil:
			*flags[name] = true
			return true, nil
		case values[name] != nil:
			*values[name], err = p.value(name)
			return true, err
		}
		return a.global(p, name)
	})
	if err != nil {
		return nil, err
	}
	if lines != "" {
		n, err := strconv.Atoi(lines)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("-n %s isn't a number of lines", lines)
		}
		o.lines = n
	}
	if len(p.words) != 1 {
		return nil, errUsage
	}
	o.sub = p.words[0]
	return o, nil
}

// service is procy service.
func (a *app) service(ctx context.Context, p *params) error {
	o, err := a.parseService(p)
	if errors.Is(err, errHelp) {
		_, err = io.WriteString(a.out, strings.ReplaceAll(usageService, "NAME", a.name))
		return err
	}
	if errors.Is(err, errUsage) {
		_, _ = io.WriteString(a.err, strings.ReplaceAll(usageService, "NAME", a.name))
		return errUsage
	}
	if err != nil {
		return err
	}
	if o.output != "" {
		f, err := os.OpenFile(o.output, os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		a.out, a.err = f, f
	}
	s := deviceSystem
	paths := s.Paths().WithConfig(o.config)
	switch o.sub {
	case "status":
		return a.serviceStatus(ctx, s, paths, o)
	case "start", "stop", "restart":
		if o.pass != nil {
			return a.serviceUsage()
		}
		if s.IsAdmin == nil || !s.IsAdmin() {
			return a.elevate(ctx, s, o)
		}
		return a.serviceControl(ctx, s, paths, o.sub)
	case "logs":
		return a.serviceLogs(ctx, s, paths, o)
	case "install":
		return a.serviceInstall(ctx, s, paths, o)
	case "update":
		return a.serviceUpdate(ctx, s, paths, o)
	case "uninstall":
		return a.serviceUninstall(ctx, s, paths, o)
	}
	return a.serviceUsage()
}

func (a *app) serviceUsage() error {
	_, _ = io.WriteString(a.err, strings.ReplaceAll(usageService, "NAME", a.name))
	return errUsage
}

// elevate runs procy again as root (sudo, with the absolute path of this program) or elevated on Windows, if a
// person is at the terminal; else it says how.
func (a *app) elevate(ctx context.Context, s devicesvc.System, o *serviceArgs) error {
	exe, err := executable()
	if err == nil && !filepath.IsAbs(exe) && !(s.GOOS == "windows" && isWindowsAbs(exe)) {
		err = fmt.Errorf("%s isn't an absolute path", exe)
	}
	if exe == "" || err != nil {
		exe = a.name
	}
	args := append([]string{"service"}, o.args...)
	allowed := err == nil && !o.noSudo && os.Getenv("PROCY_NO_SUDO") != "1" && isTerminal()
	if s.GOOS == "windows" {
		if !allowed {
			a.note("Run this in a terminal opened as administrator.")
			return exitWith(devicesvc.ExitError)
		}
		var out bytes.Buffer
		code, err := elevateWindows(ctx, exe, args, &out)
		_, _ = a.out.Write(out.Bytes())
		if err != nil {
			return err
		}
		return exitWith(code)
	}
	command := "sudo " + strings.Join(append([]string{exe}, args...), " ")
	if !allowed {
		a.note("Run this as root: %s", command)
		return exitWith(devicesvc.ExitError)
	}
	a.note("Running it as root: %s", command)
	err = s.Run(ctx, devicesvc.Cmd{Name: "sudo", Args: append([]string{"--", exe}, args...), Stdin: os.Stdin, Stdout: a.out, Stderr: a.err})
	if code := devicesvc.ExitCode(err); code > 0 {
		return exitWith(code)
	}
	return err
}

func isWindowsAbs(p string) bool {
	return len(p) > 2 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') || strings.HasPrefix(p, `\\`)
}

func (a *app) serviceControl(ctx context.Context, s devicesvc.System, paths devicesvc.Paths, action string) error {
	m := s.Detect(paths)
	var err error
	switch action {
	case "start":
		err = m.Start(ctx)
	case "stop":
		err = m.Stop(ctx)
	default:
		err = m.Restart(ctx)
	}
	if err != nil {
		return err
	}
	if action == "stop" {
		a.say("The Procy client is stopped.")
	} else {
		a.say("The Procy client is running.")
	}
	return nil
}

// deviceInfo is what procy service status and procy status --switches show of the device.
type deviceInfo struct {
	Installed   bool
	Service     string // running, stopped, missing, unknown
	Manager     string
	Paths       devicesvc.Paths
	Version     string
	Device      *switches.Device // nil when rport.conf can't be read
	ConfigError string           // why it can't be read; never with a value of the file
	Partial     bool             // rport.conf exists but this user can't read it
	Update      *devicesvc.UpdateStatus
	UpdateRaw   json.RawMessage
}

func readDevice(ctx context.Context, s devicesvc.System, paths devicesvc.Paths) *deviceInfo {
	m := s.Detect(paths)
	info := &deviceInfo{Paths: paths, Manager: m.Name()}
	st, err := m.Status(ctx)
	if err != nil {
		st = "unknown"
	}
	info.Service = st
	info.Installed = m.Name() != "none"
	if !info.Installed {
		return info
	}
	info.Version = s.ClientVersion(ctx, paths)
	d, err := switches.Read(s.Path(paths.Config))
	switch {
	case err == nil:
		info.Device = &d
	case errors.Is(err, fs.ErrPermission):
		info.Partial = true
	case errors.Is(err, fs.ErrNotExist):
		info.ConfigError = paths.Config + " is missing"
	default:
		// switches.Read never quotes the file; the path is the one of the computer, not of a test root
		info.ConfigError = strings.ReplaceAll(err.Error(), s.Path(paths.Config), paths.Config)
	}
	if u, raw, err := s.ReadUpdateStatus(paths); err == nil {
		info.Update, info.UpdateRaw = &u, raw
	}
	return info
}

func (a *app) serviceStatus(ctx context.Context, s devicesvc.System, paths devicesvc.Paths, o *serviceArgs) error {
	if o.pass != nil {
		return a.serviceUsage()
	}
	info := readDevice(ctx, s, paths)
	if o.json {
		return a.printJSON(info.serviceJSON())
	}
	if !info.Installed {
		a.say("This computer isn't a device. Pairing makes it one: Devices → Add device.")
		return nil
	}
	switch info.Service {
	case devicesvc.Running:
		a.say("The Procy client is running.")
	case devicesvc.Stopped:
		a.say("The Procy client is stopped.")
	case devicesvc.Missing:
		a.say("The Procy client is installed, but not as a service.")
	default:
		a.say("The state of the Procy client is unknown.")
	}
	version := info.Version
	if version == "" {
		version = "(version unknown)"
	}
	a.say("  %-21s%s", "Client", fmt.Sprintf("rport %s (%s)", version, paths.Client))
	a.say("  %-21s%s", "Service", info.Manager)
	a.say("  %-21s%s", "Config", paths.Config)
	switch {
	case paths.Stage == "":
	case info.Update != nil:
		a.say("  %-21s%s", "Last update", info.Update)
	default:
		a.say("  %-21s%s", "Last update", "none recorded")
	}
	name, _ := hostname()
	info.printSwitches(a, name)
	return nil
}

func (info *deviceInfo) serviceJSON() map[string]any {
	j := map[string]any{
		"device":  info.Installed,
		"service": info.Service,
		"client":  map[string]any{"version": info.Version, "path": info.Paths.Client, "manager": info.Manager},
		"config":  info.Paths.Config,
	}
	if info.UpdateRaw != nil {
		j["last_update"] = info.UpdateRaw
	} else {
		j["last_update"] = nil
	}
	name, _ := hostname()
	j["accept_connections"], j["be_managed"] = info.switchesJSON(name)
	j["details"] = "full"
	if info.Partial {
		j["details"] = "partial"
	}
	return j
}

func (a *app) printJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	a.say("%s", b)
	return nil
}

// serviceLogs shows the client's log: its log_file, else the journal.
func (a *app) serviceLogs(ctx context.Context, s devicesvc.System, paths devicesvc.Paths, o *serviceArgs) error {
	if o.pass != nil {
		return a.serviceUsage()
	}
	if !s.Exists(paths.Config) {
		return devicesvc.ErrNotInstalled
	}
	d, err := switches.Read(s.Path(paths.Config))
	if errors.Is(err, fs.ErrPermission) && (s.IsAdmin == nil || !s.IsAdmin()) {
		return a.elevate(ctx, s, o)
	}
	if err != nil {
		return err
	}
	file := d.LogFile
	if file == "" && s.GOOS == "windows" {
		file = `C:\Program Files\rport\rport.log`
	}
	if file == "" {
		if s.GOOS != "linux" {
			return errors.New("the client has no log_file in its config; its output goes to the service manager")
		}
		args := []string{"-u", "rport", "-n", strconv.Itoa(o.lines), "--no-pager"}
		if o.follow {
			args = append(args, "-f")
		}
		err := s.Run(ctx, devicesvc.Cmd{Name: "journalctl", Args: args, Stdout: a.out, Stderr: a.err})
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	f, err := os.Open(s.Path(file))
	if errors.Is(err, fs.ErrPermission) && (s.IsAdmin == nil || !s.IsAdmin()) {
		return a.elevate(ctx, s, o)
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	offset, err := tail(f, o.lines, a.out)
	if err != nil || !o.follow {
		return err
	}
	return follow(ctx, s.Path(file), offset, a.out)
}

// tail writes the last lines of a file (from its last 4 MiB) and returns where it ended.
func tail(f *os.File, lines int, out io.Writer) (int64, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := st.Size()
	start := max(0, size-4<<20)
	buf := make([]byte, size-start)
	if _, err := f.ReadAt(buf, start); err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	i := len(buf)
	if i > 0 && buf[i-1] == '\n' {
		i--
	}
	for n := 0; i > 0 && lines > 0; i-- {
		if buf[i-1] == '\n' {
			if n++; n == lines {
				break
			}
		}
	}
	if lines == 0 {
		i = len(buf)
	}
	_, err = out.Write(buf[i:])
	return size, err
}

// follow writes what is added to a file until the context ends; a file that gets shorter was rotated.
func follow(ctx context.Context, path string, offset int64, out io.Writer) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(followEvery):
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		st, err := f.Stat()
		if err == nil && st.Size() < offset {
			offset = 0
		}
		if err == nil && st.Size() > offset {
			if _, err = f.Seek(offset, io.SeekStart); err == nil {
				r := bufio.NewReader(io.LimitReader(f, st.Size()-offset))
				n, _ := io.Copy(out, r)
				offset += n
			}
		}
		_ = f.Close()
	}
}
