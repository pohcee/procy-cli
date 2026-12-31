// Package cli is the commands of procy-drive, which is procy.exe on Windows.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/licenses"
	"github.com/pohcee/procy-cli/drive/internal/people"
)

// Version is set when a release is built.
var Version = "dev"

type app struct {
	name     string // as it was called
	called   string // the name of a command that the program was called by, such as /usr/bin/procy-ssh
	in       io.Reader
	out, err io.Writer
	choice   auth.Choice
	terminal func() (in *os.File, done func(), err error)
	unseen   bool // nobody sees this terminal or can answer: an elevated procy, or a worker
}

func (a *app) say(format string, args ...any)  { _, _ = fmt.Fprintf(a.out, format+"\n", args...) }
func (a *app) note(format string, args ...any) { _, _ = fmt.Fprintf(a.err, format+"\n", args...) }

// usageText is the help of the Bash procy, and the line about licenses. Lines that begin with @ are about drives.
const usageText = `Usage: procy [--org ORG] [--profile NAME] [--host HOST] <command> [args]

Sign in:
  login [--host HOST] [--lifetime 30d] [--no-browser]
                     Sign this computer in: confirm a code in the browser (any device).
  logout             Revoke the stored session and its organization tokens.
  whoami             Show the server, user, organization and credentials in use.
  orgs [--json]      List your organizations (* = default).
  org use ORG        Make ORG (id or name) the default organization.
  org                Show the default organization.

Commands (the procy-* commands, same arguments):
  clients            List clients.
  ssh CLIENT [cmd]   SSH to a client.
  rdp CLIENT [port] [host]
                     Open this computer's remote desktop program on a client.
  scp SRC DST        Copy files (CLIENT:path on one side).
  rsync [-d] SRC DST Sync files over SSH.
  sshfs CLIENT:path MOUNTPOINT
                     Mount a client directory.
  forward DEVICE [HOST:]PORT [--local PORT] [--end-to-end]
                     Reach a port of a device, or of a host on its network, on this computer
                     (localhost:PORT), through your sign-in, without a port on the server.
  connect --stdio DEVICE [HOST:]PORT
                     The same for one connection on stdin and stdout, e.g. as an SSH ProxyCommand.
  tunnel CLIENT [port] [host]
                     Create or reuse a tunnel.
@  mount CLIENT:path FOLDER
@                     Map a folder of a client, or a share on its network (CLIENT://nas/share), as a drive.
@  mount shared FOLDER
@                     Mount your organization's shared storage as a drive (beta).
@  unmount FOLDER     Unmap it, when all is saved.
@  mounts             List the mapped drives, and what isn't saved yet.
  storage locations|list [DEVICE]|run|pause|resume|continue COPY [--json]
                     Cloud storage: copies of devices' folders to Google Cloud Storage, and cloud drives
                     (see procy help storage).
  direct [show] | direct path|key|page|devices|device|tunnel|port|check ...
                     Direct connections: how procy connects, and the web applications that may reach devices
                     (see procy help direct).
  operator org show|set ORG ... | operator requests
                     For Procy's operators: features they turn on per organization (see procy help operator).
  status             Server status.
  status --switches  The switches of this computer: connect out, accept connections, be managed.
  service status     The Procy client of this device. Also start, stop, restart, logs, install, update and
                     uninstall: see procy help service.
  metadata CLIENT    A client's metadata.
  credentials CLIENT [--json]
                     A client's saved credentials, without their secrets.
  help [COMMAND]     This help, or a command's.
  version            Show the version of this CLI (also: procy --version).
  upgrade [--check]  Install the newest release of procy (see procy help upgrade).
  licenses           Show the licenses of what this program contains.

Options:
  --org ORG          Organization (id or name) for this command; needs a session (procy login).
                     Default: PROCY_ORG, else your default organization.
  --profile NAME     Use profile NAME from ~/.config/procy/credentials (default: PROCY_PROFILE).
  --path PATH        How connections to devices go: relay (through the Procy server), direct-first (directly
                     when the networks allow it) or direct (only directly). Default: PROCY_PATH, else what
                     your organization chose.
  --host HOST        The Procy server (default: PROCY_HOST, the profile's or the session's host).

Connections (forward, connect, and ssh, scp, rsync, sshfs and rdp built on them) are encrypted from this computer
to the device when its Procy client is up to date; --end-to-end or PROCY_END_TO_END=1 refuses any other.
Their bytes go through the Procy server or directly to the device, as --path says (see procy help connect).

Credentials, first match wins: PROCY_CREDENTIALS (user:token, HTTP basic), PROCY_TOKEN (bearer),
--profile / PROCY_PROFILE, then the session of 'procy login'.
`

// The license of WinFsp asks for this.
const winfspNotice = `
Drives use WinFsp - Windows File System Proxy, Copyright (C) Bill Zissimopoulos
https://github.com/winfsp/winfsp
`

const usageMount = `Usage: NAME mount [options] DEVICE:FOLDER WHERE
       NAME mount [options] shared WHERE
       NAME mount

  NAME mount web-01:/var/www ~/www             a folder of a device
  NAME mount pc:C:\Data P:                     a folder of Windows (for its administrators)
  NAME mount web-01://nas/projects P:          a share that the device can reach
  NAME mount web-01://localhost/data P:        a share of the device itself
  NAME mount shared S:                         your organization's shared storage (beta)

WHERE is a folder on Linux and a drive letter on Windows. DEVICE is a name or an id in Procy.
Changes are kept on this computer until the device has them. If somebody else changed a file too, both versions are kept.
Without arguments, it lists the drives, as NAME mounts does, and says if shared storage can be mounted.

Shared storage is set up by an administrator on the website (Settings, Cloud storage). Its files go straight between
this computer and Google Cloud Storage. What you may change is set by your user groups: folders that you may only read
are read only. Access is checked again every few minutes, so a change of the rules takes effect within 15 minutes.

Options:
  --as ACCOUNT    Sign in with this account, such as 'DOMAIN\user'. Its saved password is used if there is one.
  --read-only     Change nothing on the device, or in shared storage.
  --at-login      Map the drive again at each sign-in to this computer.
  --cache-size SIZE
                  Shared storage: how much of what was only read is kept on this computer, such as 20GB
                  (default 10GiB; GB is 1000 MB, GiB 1024 MiB).
  --              What follows aren't options, for a device whose name begins with "-".
`

const usageUnmount = `Usage: NAME unmount [options] WHERE|DEVICE:FOLDER
       NAME unmount [options] --all

Waits until all changes are saved on the device.

Options:
  --now       Don't wait: what isn't saved stays on this computer until the drive is mapped again.
  --forget    Also delete what is kept for the drive on this computer, and don't map it at sign-in any more.
  --all       All drives.
`

const usageMounts = `Usage: NAME mounts [--json]

Lists the mapped drives, how they are, and how many files aren't saved on the device yet.
`

// errUsage has the usage printed already.
var errUsage = errors.New("")

// Main runs a command and returns the exit status.
func Main(args []string, stdout, stderr io.Writer) int { return run(args, os.Stdin, stdout, stderr) }

// stopSignals are those that end a command. Ctrl-C isn't if it is ignored, as in a background job of a script: it has
// to stay so also for the program that is run in the place of this one, such as ssh.
func stopSignals() []os.Signal {
	if signal.Ignored(os.Interrupt) {
		return []os.Signal{syscall.SIGTERM}
	}
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals()...)
	defer stop()
	return runContext(ctx, args, stdin, stdout, stderr)
}

func runContext(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	prepareTerminal()
	a := newApp(stdin, stdout, stderr)
	return a.exitCode(ctx, a.run(ctx, args))
}

func newApp(stdin io.Reader, stdout, stderr io.Writer) *app {
	return &app{name: "procy", in: stdin, out: stdout, err: stderr, terminal: openTerminal}
}

// runApp is run for an app that is set up already.
func runApp(a *app, args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals()...)
	defer stop()
	prepareTerminal()
	return a.exitCode(ctx, a.run(ctx, args))
}

// exitCode says what went wrong, and returns the exit status.
func (a *app) exitCode(ctx context.Context, err error) int {
	if code, ok := a.exitStatus(err); ok { // procy service: its message is shown already
		return code
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errUsage):
		return 2
	case ctx.Err() != nil:
		return 130
	}
	if code, ok := a.peopleFail(err); ok {
		return code
	}
	a.note("Error: %s", plain(err.Error())) // it may carry a text of the server
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Exit
	}
	return 1
}

// global takes the options that all commands have. It returns false for any other one.
func (a *app) global(p *params, name string) (bool, error) {
	var to *string
	switch name {
	case "--org":
		to = &a.choice.Org
	case "--profile":
		to = &a.choice.Profile
	case "--host":
		to = &a.choice.Host
	case "--path": // for this program and those that it starts
		v, err := p.value(name)
		if err != nil {
			return true, err
		}
		return true, connect.SetPath(v)
	default:
		return false, nil
	}
	v, err := p.value(name)
	*to = v
	return true, err
}

// params reads arguments: options may stand anywhere before a "--", with their value after a space or "=".
type params struct {
	args     []string
	words    []string
	stuck    string // the value after "="
	hasStuck bool
}

func (p *params) value(name string) (string, error) {
	if p.hasStuck {
		p.hasStuck = false
		if p.stuck == "" {
			return "", fmt.Errorf("%s needs a value", name)
		}
		return p.stuck, nil
	}
	if len(p.args) == 0 || p.args[0] == "" {
		return "", fmt.Errorf("%s needs a value", name)
	}
	v := p.args[0]
	p.args = p.args[1:]
	return v, nil
}

// parse calls option for each option, until the first word if first is set.
func (p *params) parse(first bool, option func(name string) (bool, error)) error {
	for len(p.args) > 0 {
		x := p.args[0]
		if x == "--" {
			p.words = append(p.words, p.args[1:]...)
			p.args = nil
			return nil
		}
		if !strings.HasPrefix(x, "-") || x == "-" {
			if first {
				return nil
			}
			p.words = append(p.words, x)
			p.args = p.args[1:]
			continue
		}
		p.args = p.args[1:]
		name := x
		if strings.HasPrefix(x, "--") {
			name, p.stuck, p.hasStuck = strings.Cut(x, "=")
		}
		ok, err := option(name)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("unknown option %s (if a name begins with -, write -- before it)", name)
		}
		if p.hasStuck {
			return fmt.Errorf("%s has no value", name)
		}
	}
	return nil
}

// usage is the help of the program: without drives where they aren't built.
func usage() string {
	var b strings.Builder
	for line := range strings.Lines(usageText) {
		rest, ofDrives := strings.CutPrefix(line, "@")
		if !ofDrives || drivesBuilt {
			b.WriteString(rest)
		}
	}
	if runtime.GOOS != "windows" {
		return b.String()
	}
	return strings.Replace(b.String(), "~/.config/procy/credentials", `%APPDATA%\Procy\credentials`, 1) + winfspNotice
}

func (a *app) help(command string) error {
	helps := map[string]string{"": usage(), "connect": usageConnect, "forward": usageForward, "service": usageService,
		"upgrade": usageUpgrade, "storage": usageStorage, "operator": usageOperator, "direct": usageDirect}
	if drivesBuilt {
		helps["mount"], helps["unmount"], helps["mounts"] = usageMount, usageUnmount, usageMounts
	}
	text, ok := helps[command]
	if !ok {
		return unknownCommand(command)
	}
	if command != "" { // the NAME in that one is the profile's
		text = strings.ReplaceAll(text, "NAME", a.name)
	}
	_, err := io.WriteString(a.out, text)
	return err
}

func unknownCommand(name string) error {
	return people.Failf("Unknown command: %s (see procy help)", name)
}

var errHelp = errors.New("help")

func (a *app) run(ctx context.Context, args []string) error {
	args, done, err := a.globalOptions(args) // account.go
	if done || err != nil {
		return err
	}
	if len(args) == 0 {
		_ = a.help("")
		return exitWith(1)
	}
	command, rest := args[0], args[1:]
	if storageInternal(command, rest) { // storage_device.go: started by the device's Procy client, never by a person
		return a.storageDevice(ctx, rest[0], rest[1:])
	}
	check := a.startUpgradeCheck(command) // upgrade.go
	defer check.finish()
	if hiddenCommand(command) {
		return a.hidden(ctx, command, rest)
	}

	if command == "help" {
		if len(rest) == 0 {
			return a.help("")
		}
		for _, commands := range []map[string]func(context.Context, []string) error{a.peopleCommands(), a.deviceCommands()} {
			if do, ok := commands[rest[0]]; ok {
				return do(ctx, []string{"--help"})
			}
		}
		if rest[0] == "" {
			return unknownCommand("")
		}
		return a.help(rest[0])
	}
	switch command { // those that read their options themselves
	case "ssh", "scp", "rsync", "sshfs", "rdp":
		if rest, err = takePath(rest); err != nil {
			return err
		}
	}
	if do, ok := a.peopleCommands()[command]; ok { // people.go
		return do(ctx, rest)
	}
	if do, ok := a.deviceCommands()[command]; ok { // ssh, scp and rdp: ssh.go
		return do(ctx, rest)
	}
	if command == "licenses" {
		_, err := io.WriteString(a.out, licenses.Text)
		return err
	}
	commands := map[string]func(context.Context, *params) error{"connect": a.connect, "forward": a.forward, "service": a.service,
		"upgrade": a.upgrade, "storage": a.storage, "operator": a.operator, "direct": a.direct}
	for name, do := range a.driveCommands() {
		commands[name] = do
	}
	do, ok := commands[command]
	if !ok {
		return unknownCommand(command)
	}
	err = do(ctx, &params{args: rest})
	if errors.Is(err, errHelp) {
		return a.help(command)
	}
	return err
}

// options reads the arguments of a command that has only flags besides the global options.
func (a *app) options(p *params, flags map[string]*bool) error {
	return p.parse(false, func(name string) (bool, error) {
		if name == "-h" || name == "--help" {
			return true, errHelp
		}
		if to, ok := flags[name]; ok {
			*to = true
			return true, nil
		}
		return a.global(p, name)
	})
}
