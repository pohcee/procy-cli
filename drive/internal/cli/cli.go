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
	"github.com/pohcee/procy-cli/drive/internal/drive"
	"github.com/pohcee/procy-cli/drive/internal/licenses"
)

// Version is set when a release is built.
var Version = "dev"

type app struct {
	name     string // as it was called
	out, err io.Writer
	choice   auth.Choice
	terminal func() (in *os.File, done func(), err error)
}

func (a *app) say(format string, args ...any)  { _, _ = fmt.Fprintf(a.out, format+"\n", args...) }
func (a *app) note(format string, args ...any) { _, _ = fmt.Fprintf(a.err, format+"\n", args...) }

const usage = `Usage: NAME [--org ORG] [--profile NAME] [--host HOST] <command> [args]

Drives:
  mount DEVICE:FOLDER WHERE    Map a folder of a device, or a share on its network, to this computer.
  unmount WHERE                Unmap it, when all is saved.
  mounts                       List the mapped drives, and what isn't saved yet.

Sign in:
  login [--host HOST]          Sign this computer in: confirm a code in the browser.
  logout                       End the session.
  whoami                       Show the server, the user and the organization.

  help [COMMAND]               This help, or that of a command.
  version                      Show the version.
  licenses                     Show the licenses of what this program contains.

Options:
  --org ORG                    Organization (id or name); else PROCY_ORG, or your default one.
  --profile NAME               A profile with an API token; else PROCY_PROFILE.
  --host HOST                  The Procy server; else PROCY_HOST, or that of the session.
`

// The license of WinFsp asks for this.
const winfspNotice = `
Drives use WinFsp - Windows File System Proxy, Copyright (C) Bill Zissimopoulos
https://github.com/winfsp/winfsp
`

const usageMount = `Usage: NAME mount [options] DEVICE:FOLDER WHERE

  NAME mount web-01:/var/www ~/www             a folder of a device
  NAME mount pc:C:\Data P:                     a folder of Windows (for its administrators)
  NAME mount web-01://nas/projects P:          a share that the device can reach
  NAME mount web-01://localhost/data P:        a share of the device itself

WHERE is a folder on Linux and a drive letter on Windows. DEVICE is a name or an id in Procy.
Changes are kept on this computer until the device has them. If somebody else changed a file too, both versions are kept.

Options:
  --as ACCOUNT    Sign in with this account, such as 'DOMAIN\user'. Its saved password is used if there is one.
  --read-only     Change nothing on the device.
  --at-login      Map the drive again at each sign-in to this computer.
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
func Main(args []string, stdout, stderr io.Writer) int {
	prepareTerminal()
	a := &app{name: "procy", out: stdout, err: stderr, terminal: openTerminal}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := a.run(ctx, args)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errUsage):
		return 2
	case ctx.Err() != nil:
		return 130
	}
	a.note("Error: %s", err)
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

func (a *app) help(command string) error {
	text, ok := map[string]string{
		"": usage, "mount": usageMount, "unmount": usageUnmount, "mounts": usageMounts, "login": usageLogin,
		"logout": "Usage: NAME logout\n\nEnds the session of this computer on the server, and deletes it here.\n",
		"whoami": "Usage: NAME whoami\n\nShows the server, the user and the organization.\n",
	}[command]
	if !ok {
		return fmt.Errorf("unknown command %s (see %s help)", command, a.name)
	}
	if command == "" && runtime.GOOS == "windows" {
		text += winfspNotice
	}
	_, err := io.WriteString(a.out, strings.ReplaceAll(text, "NAME", a.name))
	return err
}

var errHelp = errors.New("help")

func (a *app) run(ctx context.Context, args []string) error {
	p := &params{args: args}
	version := false
	err := p.parse(true, func(name string) (bool, error) {
		switch name {
		case "-h", "--help":
			return true, errHelp
		case "--version":
			version = true
			return true, nil
		}
		return a.global(p, name)
	})
	if errors.Is(err, errHelp) {
		return a.help("")
	}
	if err != nil {
		return err
	}
	if version {
		a.say("%s", Version)
		return nil
	}
	rest := append(p.words, p.args...)
	if len(rest) == 0 {
		_ = a.help("")
		return errUsage
	}
	command, rest := rest[0], rest[1:]
	if do, ok := a.deviceCommands()[command]; ok { // clients, ssh, scp and rdp: ssh.go
		return do(ctx, rest)
	} else if do, ok := a.deviceCommands()[strings.Join(rest, " ")]; ok && command == "help" {
		return do(ctx, []string{"--help"})
	}
	switch command {
	case drive.Command:
		return a.background(ctx, rest)
	case "__start":
		if len(rest) != 1 {
			return errUsage
		}
		return drive.Start(rest[0], "", false)
	case "help":
		if len(rest) == 0 {
			return a.help("")
		}
		return a.help(rest[0])
	case "version":
		a.say("%s", Version)
		return nil
	case "licenses":
		_, err := io.WriteString(a.out, licenses.Text)
		return err
	}
	do, ok := map[string]func(context.Context, *params) error{
		"mount": a.mount, "unmount": a.unmount, "umount": a.unmount, "mounts": a.mounts,
		"login": a.login, "logout": a.logout, "whoami": a.whoami,
	}[command]
	if !ok {
		return fmt.Errorf("unknown command %s (see %s help)", command, a.name)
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

// background is the program of one drive.
func (a *app) background(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	o := drive.RunOptions{App: "procy-drive/" + Version, Attended: len(args) > 1 && args[1] == "attended"}
	if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeNamedPipe != 0 {
		o.Secret = drive.ReadSecret(os.Stdin)
	}
	log, err := drive.OpenLog(args[0])
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()
	o.Log = log
	o.Quick = os.Getenv("PROCY_TEST_QUICK") != ""
	err = drive.Run(ctx, args[0], o)
	if errors.Is(err, drive.ErrMounted) && !o.Attended {
		return nil // else systemd would try until the person unmounts it, and mount it again then
	}
	return err
}
