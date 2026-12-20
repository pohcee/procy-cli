package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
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
  NAME service start | stop | restart [--yes]
      The service. A restart is finished also when the connection breaks off that it was asked over. A stop that
      would take away the connection it is asked over needs a yes, or --yes.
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
  --config FILE    The client's rport.conf, if not the usual one (status, logs and install).

Exit status: 0 done (update --status: success), 1 error, 2 usage, 10 an update is running, 11 rolled back,
12 the rollback failed, 13 no update recorded.
`

var (
	// deviceSystem is the computer, for tests.
	deviceSystem = devicesvc.Host
	// isTerminal tells whether a person is at the terminal.
	isTerminal = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd())) }
	// elevatedOutput opens what the elevated procy writes to; only on Windows.
	elevatedOutput = openElevatedOutput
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
	output       string // elevated on Windows: who reads the output, and where (elevate.go)
	worker       string // started to go on by itself: its folder (service_detached.go)
}

func (a *app) parseService(p *params) (*serviceArgs, error) {
	o := &serviceArgs{lines: 10}
	// Between procy and itself, only as the first argument; see elevatedArgs and detached.
	if len(p.args) > 1 {
		switch {
		case p.args[0] == workerOption:
			o.worker, p.args = p.args[1], p.args[2:]
		case p.args[0] == outputOption && deviceSystem.GOOS == "windows":
			o.output, p.args = p.args[1], p.args[2:]
		}
	}
	o.args = append([]string(nil), p.args...)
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
			"--pairing-code": &o.pairingCode}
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
		f, err := elevatedOutput(o.output)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		a.out, a.err, a.unseen = f, f, true
		// The messages for an error, too
		return exitWith(a.exitCode(ctx, a.serviceCommand(ctx, o)))
	}
	return a.serviceCommand(ctx, o)
}

func (a *app) serviceCommand(ctx context.Context, o *serviceArgs) error {
	s := deviceSystem
	paths := s.Paths().WithConfig(o.config)
	if o.worker != "" {
		return a.work(ctx, s, paths, o)
	}
	if o.config != "" && o.sub != "status" && o.sub != "logs" && o.sub != "install" {
		return a.usageError("--config is for status, logs and install: there is one service of the Procy client, with its own config.")
	}
	switch o.sub {
	case "status":
		return a.serviceStatus(ctx, s, paths, o)
	case "start", "stop", "restart":
		return a.serviceControl(ctx, s, paths, o)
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

// serviceControl is start, stop and restart.
func (a *app) serviceControl(ctx context.Context, s devicesvc.System, paths devicesvc.Paths, o *serviceArgs) error {
	if o.pass != nil {
		return a.serviceUsage()
	}
	if o.sub == "stop" && a.mayAct(s, o) {
		if err := a.askOffline(s, o, "Stopping the Procy client takes this device offline, and nobody can start it again through Procy."); err != nil {
			return err
		}
	}
	if !isAdmin(s) {
		return a.elevate(ctx, s, o)
	}
	m := s.Detect(paths)
	if m.Name() == "none" {
		return devicesvc.ErrNotInstalled
	}
	if st, err := m.Status(ctx); err == nil && st == devicesvc.Missing {
		return devicesvc.ErrNoService
	}
	if o.sub != "start" {
		if o.sub == "restart" && origin(s) != devicesvc.Elsewhere {
			a.note("This connection may break off now. The restart is finished without it.")
		}
		return a.detached(ctx, s, o)
	}
	if err := devicesvc.StartRunning(ctx, m); err != nil {
		return err
	}
	a.say("The Procy client is running.")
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
		// The client (0.34.0+) writes its switches, without credentials, where every user may read them. Only for
		// the service's own config, and only from the installed client's version: another file says nothing of it.
		if info.Version != "" && paths.Config == s.Paths().Config {
			if r, err := switches.ReadReport(s.Path(switches.ReportPath(dataDirOf(s))), info.Version); err == nil {
				d := r.Device()
				info.Device, info.Partial = &d, false
			}
		}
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
	if errors.Is(err, fs.ErrPermission) && !isAdmin(s) {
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
	if errors.Is(err, fs.ErrPermission) && !isAdmin(s) {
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

// dataDirOf is the client's default data_dir on this system (as switches.ReportPath(""), for the system s).
func dataDirOf(s devicesvc.System) string {
	if s.GOOS == "windows" {
		return `C:\Program Files\rport`
	}
	return "/var/lib/rport"
}
