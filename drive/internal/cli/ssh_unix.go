//go:build !windows

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/people"
)

const usageUnixSSH = `Usage: $0 [-v|--verbose] [--copy-key] [-h|--help] [--] clientName [command]
  Open an SSH session (or run a command) on a Procy client, through procy connect (no port on the server).
  On a Procy server too old for that, through a tunnel open to this computer's address only.
  PROCY_END_TO_END=1: only if encrypted from this computer to the device.
  With your SSH keys stored in Procy, a session at a terminal offers to add them to a device that asks for a
  password instead, as ssh-copy-id does, so that the password isn't asked again.
  --copy-key     Only add your SSH keys stored in Procy to the device (asks for its password once).
  --path PATH    How the connection goes, first of the options: relay, direct-first or direct (see procy help connect).
  -v, --verbose  Show verbose diagnostics.
  -h, --help     Show this help message.
`

func (a *app) unixSSH(ctx context.Context, args []string) error {
	s := &sshSession{app: a}
	copyKey := false
options:
	for len(args) > 0 {
		switch args[0] {
		case "-v", "--verbose":
			s.verbose = true
		case "--copy-key":
			copyKey = true
		case "-h", "--help":
			return a.peopleUsage(a.out, "ssh", usageUnixSSH, true)
		case "--":
			args = args[1:]
			break options
		default:
			break options
		}
		args = args[1:]
	}
	if len(args) == 0 {
		return a.peopleUsage(a.out, "ssh", usageUnixSSH, false)
	}
	name, command := args[0], args[1:]
	if copyKey && len(command) > 0 {
		return a.peopleUsage(a.err, "ssh", usageUnixSSH, false)
	}
	options := append([]string{}, noHostKeys...)
	if s.verbose {
		options[len(options)-1] = "LogLevel=verbose"
	}

	s.tell("Connecting to client: %s", name)
	var v *sshVia
	c := a.choice
	err := s.step(ctx, "procy_ssh_via", "", func(to said) error {
		return waitSaid(ctx, to, func(ctx context.Context, to said) (err error) {
			v, c, err = a.viaConnect(ctx, to, name, "ssh")
			return err
		})
	})
	if err != nil {
		return err
	}
	if v != nil {
		s.tell("ProxyCommand: %s", v.proxy)
		a.offerKeys(ctx, v, s.verbose)
		if copyKey {
			return a.copyKeyCommand(ctx, name, v, childEnv(c))
		}
		if len(command) == 0 && interactive() {
			a.offerCopy(ctx, name, v, childEnv(c), s.verbose)
		}
		return a.runUnixSSH(ctx, name, v, join([]string{"ssh"}, v.options("-p"), options, []string{v.target()}, command), childEnv(c), len(command) > 0)
	}

	if copyKey {
		return people.Failf("Your SSH keys stored in Procy can be added only through a connection of procy, not a tunnel.")
	}
	// A server too old for connections through a sign-in: a tunnel for this computer's address.
	s.tell("Getting tunnel for client: %s", name)
	// the first line is the one that release tooling looks for
	err = s.step(ctx, "procy-tunnel.sh", "Error: Failed to establish tunnel for client '"+name+"'", func(to said) (err error) {
		v, err = a.viaTunnel(ctx, to, c, name)
		return err
	})
	if err != nil {
		return err
	}
	s.tell("Tunnel established: %s|%s|%d", v.user, v.host, v.port)
	path := fmt.Sprintf("ssh://%s:%d", v.target(), v.port)
	s.tell("SSH path: %s", path)
	s.tell("User: %s, Host: %s, Port: %d", v.user, v.host, v.port)
	a.note("ssh: connecting to %s via %s", name, path)
	return replaceSelf(join([]string{"ssh"}, options, []string{path}, command), childEnv(c))
}

// runUnixSSH runs ssh through connect. A shell for a person at a terminal is opened again, as a new one, after a
// connection that was lost on its way (repeat.go); ssh runs as a child of procy then. Else ssh runs once (sshVia.run),
// and a command is never run twice: connect says that the connection was lost, and that the command may or may not
// have finished.
func (a *app) runUnixSSH(ctx context.Context, name string, v *sshVia, args, env []string, command bool) error {
	if command {
		env = setEnv(env, commandEnv, "1")
	}
	if command || !repeats() || !interactive() {
		return v.run(args, env)
	}
	status, err := v.repeat(repeater{ctx: ctx, notes: a.err, again: newShells(name)}, args, env)
	if err != nil {
		return err
	}
	return exitWith(status)
}

func join(parts ...[]string) []string {
	var all []string
	for _, p := range parts {
		all = append(all, p...)
	}
	return all
}

// sshSession is what procy ssh says. Its errors go to standard output, where scripts look for them.
type sshSession struct {
	*app
	verbose bool
}

func (s *sshSession) tell(format string, args ...any) {
	if s.verbose {
		s.say("[verbose] "+format, args...)
	}
}

// step runs a part of procy ssh, whose messages are kept apart: passed on when it succeeds, and else only the reason
// is shown, with everything if verbose. Only that something is tried again is said at once. failed is said first; a
// step without it keeps the exit status of procy connect, and others have 1, or 2 for a refusal.
func (s *sshSession) step(ctx context.Context, name, failed string, do func(said) error) error {
	var errs bytes.Buffer
	err := do(said{errs: &errs, notice: s.err})
	if err == nil {
		_, err := s.err.Write(errs.Bytes())
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	status := 1
	var f *people.Fail
	if errors.As(err, &f) && (failed == "" || f.Status == connect.ExitRefused) {
		status = f.Status
	}
	if failed != "" {
		s.say("%s", failed)
	}
	if s.verbose {
		s.tell("%s exit code: %d", name, max(status, 1))
		s.tell("%s output: %s%s%s", name, errs.String(), failPrefix(), strings.TrimRight(err.Error(), "\n"))
	} else {
		s.say("%s%s", failPrefix(), err)
	}
	return exitWith(status)
}
