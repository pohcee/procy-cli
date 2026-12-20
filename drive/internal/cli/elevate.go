package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
)

// Options between procy and itself. Each is only known as the first argument of procy service, so that it never mixes
// with the options of the person, or with those after -- for the server's scripts.
const (
	outputOption = "--output" // Windows: who reads the output of the elevated procy, and in which folder
	workerOption = "--worker" // the folder of a procy that goes on by itself
)

// elevatedArgs are the arguments of the procy that Windows runs as administrator. args are those of the person, from
// "service" on.
func elevatedArgs(args []string, output string) []string {
	return append([]string{args[0], outputOption, output}, args[1:]...)
}

func isAdmin(s devicesvc.System) bool { return s.IsAdmin != nil && s.IsAdmin() }

// interactive tells whether a person can answer questions.
func (a *app) interactive() bool { return !a.unseen && isTerminal() }

// self is the absolute path of this program, if procy may run it as root: a person is at the terminal, and didn't
// turn it off.
func (a *app) self(s devicesvc.System, o *serviceArgs) (exe string, ok bool) {
	exe, err := executable()
	if err != nil || exe == "" {
		return a.name, false
	}
	abs := filepath.IsAbs(exe) || s.GOOS == "windows" && isWindowsAbs(exe)
	return exe, abs && !o.noSudo && os.Getenv("PROCY_NO_SUDO") != "1" && a.interactive()
}

// mayAct tells whether the command gets further than to say how to run it as root.
func (a *app) mayAct(s devicesvc.System, o *serviceArgs) bool {
	_, ok := a.self(s, o)
	return ok || isAdmin(s)
}

// elevate runs procy again as root (sudo, with the absolute path of this program) or elevated on Windows, if a
// person is at the terminal; else it says how.
func (a *app) elevate(ctx context.Context, s devicesvc.System, o *serviceArgs) error {
	exe, ok := a.self(s, o)
	if s.GOOS == "windows" {
		if !ok || o.sub == "logs" && o.follow { // Ctrl+C may not reach an elevated procy
			a.note("Run this in a terminal opened as administrator.")
			return exitWith(devicesvc.ExitError)
		}
		args := append([]string{"service"}, o.args...)
		if o.sub == "update" && !o.wait && !o.noWait && !o.status {
			args = append([]string{"service", "--wait"}, o.args...) // as on this terminal
		}
		code, err := elevateWindows(ctx, exe, args, a.out)
		if err != nil {
			return err
		}
		return exitWith(code)
	}
	args := append([]string{exe, "service"}, o.args...)
	command := "sudo " + shellWords(args)
	if !ok {
		a.note("Run this as root: %s", command)
		return exitWith(devicesvc.ExitError)
	}
	a.note("Running it as root: %s", command)
	err := s.Run(ctx, devicesvc.Cmd{Name: "sudo", Args: append([]string{"--"}, args...), Stdin: os.Stdin, Stdout: a.out, Stderr: a.err})
	if code := devicesvc.ExitCode(err); code > 0 {
		return exitWith(code)
	}
	if errors.Is(err, errNoProgram) {
		a.note("There is no sudo here. Run this as root: %s", shellWords(args))
		return exitWith(devicesvc.ExitError)
	}
	return err
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellWords writes a command so that a shell takes each word as it is.
func shellWords(words []string) string {
	quoted := make([]string, len(words))
	for i, w := range words {
		if !plainWord.MatchString(w) {
			w = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
		quoted[i] = w
	}
	return strings.Join(quoted, " ")
}

func isWindowsAbs(p string) bool {
	return len(p) > 2 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') || strings.HasPrefix(p, `\\`)
}

// origin is how the person reached this computer.
func origin(s devicesvc.System) devicesvc.Origin {
	if s.Origin == nil {
		return devicesvc.Elsewhere
	}
	return s.Origin()
}

// sayYes answers the questions for the procy that does it.
func (o *serviceArgs) sayYes() {
	o.yes = true
	o.args = append([]string{"--yes"}, o.args...)
}

// askOffline needs a yes if the command came, or may have come, over the client that it takes away.
func (a *app) askOffline(s devicesvc.System, o *serviceArgs, what string) error {
	from := origin(s)
	if o.yes || from == devicesvc.Elsewhere {
		return nil
	}
	how := map[devicesvc.Origin]string{
		devicesvc.ClientCommand:    "This command came through that client.",
		devicesvc.ClientConnection: "This connection comes through that client.",
		devicesvc.MaybeClient:      "This connection may come through that client.",
	}[from]
	a.note("%s %s", what, how)
	if !a.interactive() {
		a.note("Nothing changed. To do it anyway, add --yes.")
		return exitWith(devicesvc.ExitError)
	}
	if !a.confirm("Go on? [y/N] ") {
		a.note("Nothing changed.")
		return exitWith(devicesvc.ExitError)
	}
	o.sayYes()
	return nil
}

// errNoProgram is the error for a program that isn't there.
var errNoProgram = exec.ErrNotFound
