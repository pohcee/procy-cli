//go:build !windows

package cli

// How procy ssh, scp, rsync and sshfs of Linux and macOS reach a device: through this program's connect --stdio as
// SSH's ProxyCommand, so that no port is opened on the server. Only where that can't be (no program, or a server too
// old for it) they use a tunnel for this computer's address, and say so. A refused connection is never tried another
// way. What the server says (an id, a username, an organization) never becomes an option or a command of a shell.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"golang.org/x/sys/unix"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/people"
	"github.com/pohcee/procy-cli/drive/internal/tunnel"
)

func (a *app) unixReach() map[string]func(context.Context, []string) error {
	if osName() == "windows" { // in a test
		return nil
	}
	return map[string]func(context.Context, []string) error{
		"ssh": a.unixSSH, "scp": a.unixSCP, "rsync": a.unixRsync, "sshfs": a.unixSSHFS, "rdp": a.unixRDP,
	}
}

// connectProgram is the program for connections: this one, or the one that PROCY_DRIVE_PROGRAM names.
func connectProgram() (string, error) {
	path := os.Getenv("PROCY_DRIVE_PROGRAM")
	if path == "" {
		self, err := selfProgram()
		if err != nil {
			return "", people.Failf("The path of this program isn't known: %v.", err)
		}
		// On macOS it may be the link that this command was called by, such as procy-ssh: that would run ssh again.
		if path, err = filepath.EvalSymlinks(self); err != nil {
			return "", people.Failf("The path of this program isn't known: %v.", err)
		}
		if command, _ := byName(path); command != "" {
			return "", people.Failf("%s has to be a link to procy, not a copy of it.", path)
		}
	}
	if unix.Access(path, unix.X_OK) != nil {
		return "", people.Failf("%s is not a program.", path)
	}
	return path, nil
}

// childEnv is the environment for the programs that a command starts, with the options before the command. It sets
// the wait of connections (PROCY_CONNECT_WAIT) when nothing does, so that connect --check waits too.
func childEnv(c auth.Choice) []string {
	env := waitEnv(os.Environ())
	for _, v := range []struct{ name, value string }{{"PROCY_ORG", c.Org}, {"PROCY_PROFILE", c.Profile}, {"PROCY_HOST_ARG", c.Host}} {
		if v.value != "" {
			env = setEnv(env, v.name, v.value)
		}
	}
	return env
}

func setEnv(env []string, name, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if !strings.HasPrefix(e, name+"=") {
			out = append(out, e)
		}
	}
	return append(out, name+"="+value)
}

// replaceSelf runs a program in the place of this one, so that signals, the terminal and the exit status are the
// program's. It only returns if that fails. A variable for the tests.
var replaceSelf = func(args, env []string) error {
	path, err := exec.LookPath(args[0])
	if err != nil {
		return people.FailWith(127, "%s is not installed on this computer.", args[0])
	}
	// The program in this one's place would end the daily check.
	finishUpgradeCheck()
	return people.FailWith(126, "%s can't be run: %v.", path, syscall.Exec(path, args, env)) //nolint:gosec // G204: no shell
}

// sshVia is how SSH reaches a device: with a ProxyCommand, else through a tunnel's host and port.
type sshVia struct {
	user, host string
	proxy      string
	quietProxy string // proxy without the line about the connection
	port       int
	// Through connect: the sign-in and the device, for the stored SSH keys; and their agent, when they are offered.
	login *people.Login
	id    string
	keys  *keyAgent
}

// shQuote quotes a word for the shell that runs a ProxyCommand, with % doubled, as ssh expands %h and the like.
func shQuote(s string) string {
	return strings.ReplaceAll("'"+strings.ReplaceAll(s, "'", `'\''`)+"'", "%", "%%")
}

// sshProxyCommand is the ProxyCommand for SSH to a device. org is passed on if the device was found in another
// organization of the session.
func sshProxyCommand(program, org, scheme, id string) string {
	return proxyCommandOf(program, org, scheme, id, false)
}

// quietProxyCommand is sshProxyCommand with connect's --quiet.
func quietProxyCommand(program, org, scheme, id string) string {
	return proxyCommandOf(program, org, scheme, id, true)
}

func proxyCommandOf(program, org, scheme, id string, quiet bool) string {
	s := shQuote(program)
	if org != "" {
		s += " --org " + shQuote(org)
	}
	s += " connect"
	if quiet {
		s += " --quiet"
	}
	return s + " --stdio --scheme " + scheme + " -- " + shQuote(id) + " 22"
}

// viaConnect tells how SSH reaches a device through connect. scheme is ssh, scp, rsync or sshfs, for the activity.
// Without an error and a way, the caller is to use a tunnel, in the organization of the choice that is returned.
func (a *app) viaConnect(ctx context.Context, to said, name, scheme string) (*sshVia, auth.Choice, error) {
	c := a.choice
	l, err := to.signIn(ctx, c)
	if err != nil {
		return nil, c, err
	}
	id, err := l.ResolveClient(ctx, name)
	if err != nil {
		return nil, c, err
	}
	// The device may be in another organization of the session: the program, and the tunnel, must look there too.
	org, err := otherOrg(l)
	if err != nil {
		return nil, c, err
	}
	var why string
	program, err := connectProgram()
	switch {
	case err != nil:
		why = err.Error()
	case strings.ContainsFunc(program, unicode.IsControl):
		return nil, c, people.Failf("The path of procy-drive has a control character: %s.", people.Printable(program))
	default:
		status, why, err := checkDevice(ctx, to, program, org, id, name, childEnv(c))
		if err != nil {
			return nil, c, err
		}
		switch status {
		case 0:
			v, err := proxyVia(ctx, l, program, org, scheme, id, name)
			return v, c, err
		case connect.ExitOldServer:
			return nil, withOrg(c, org), useTunnel(to, msgServerTooOld, connect.ExitNotE2E)
		case connect.ExitRefused, connect.ExitNotE2E, connect.ExitNoDirect:
		default: // an error: never another way either
			status = 1
		}
		return nil, c, people.FailWith(status, "%s", why)
	}
	return nil, withOrg(c, org), useTunnel(to, why, connect.ExitNotE2E)
}

func withOrg(c auth.Choice, org string) auth.Choice {
	if org != "" {
		c.Org = org
	}
	return c
}

// otherOrg is the organization of the sign-in if it is neither the default one nor one that was asked for.
func otherOrg(l *people.Login) (string, error) {
	if l.From != auth.FromSession || l.OrgAsked || l.Org == "" {
		return "", nil
	}
	s, err := people.LoadSession()
	if err != nil || l.Org == people.DefaultOrg(s) {
		return "", err
	}
	return l.Org, nil
}

// useTunnel says that a tunnel is used, and why. It is an error if the connection has to be encrypted to the device.
func useTunnel(to said, why string, status int) error {
	if no := connect.NoTunnel(); no != "" {
		return people.FailWith(status, "%s %s", why, no)
	}
	_, err := fmt.Fprintf(to.errs, "%s; using a tunnel.\n", strings.TrimSuffix(why, "."))
	return err
}

// checkDevice runs connect --check, and returns its status and, unless that is 0, the reason it gave.
func checkDevice(ctx context.Context, to said, program, org, id, name string, env []string) (int, string, error) {
	var args []string
	if org != "" {
		args = []string{"--org", org}
	}
	cmd := exec.CommandContext(ctx, program, append(args, "connect", "--check", "--", id, "22")...) //nolint:gosec // G204: our own program
	var errs bytes.Buffer
	cmd.Stderr, cmd.Env = &errs, env
	err := cmd.Run()
	if ctx.Err() != nil {
		return 0, "", ctx.Err()
	}
	if err == nil {
		return 0, "", nil
	}
	status := exitOf(err)
	var why string
	for line := range strings.Lines(errs.String()) {
		line = strings.TrimSuffix(line, "\n")
		rest, isError := strings.CutPrefix(strings.TrimPrefix(line, "❌ "), "Error: ")
		switch {
		case isError:
			why = rest
		case line != "" && !strings.Contains(line, "Error: ") && status != connect.ExitOldServer:
			_, _ = fmt.Fprintln(to.errs, line)
		}
	}
	if why == "" {
		why = fmt.Sprintf("Can't connect to %s (procy-drive exit %d).", name, status)
	}
	return status, why, nil
}

// exitOf is the exit status that a shell has for a program that failed.
func exitOf(err error) int {
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case !errors.As(err, &ee):
		return 126 // it didn't start
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ee.ExitCode()
}

func proxyVia(ctx context.Context, l *people.Login, program, org, scheme, id, name string) (*sshVia, error) {
	user, err := l.SSHUsername(ctx, id, name)
	if err != nil {
		return nil, err
	}
	if strings.ContainsFunc(org, unicode.IsControl) {
		return nil, people.Failf("The organization has a control character: %s.", people.Printable(org))
	}
	if strings.ContainsFunc(id, unicode.IsControl) {
		return nil, people.Failf("The id of %s has a control character: %s.", name, people.Printable(id))
	}
	return &sshVia{user: user, host: (&device{id: id}).hostAlias(), proxy: sshProxyCommand(program, org, scheme, id),
		quietProxy: quietProxyCommand(program, org, scheme, id), login: l, id: id}, nil
}

// viaTunnel is the way through a tunnel.
func (a *app) viaTunnel(ctx context.Context, to said, c auth.Choice, name string) (*sshVia, error) {
	t, err := a.openTunnel(ctx, c, to, tunnel.Asked{Device: name, Fallback: true}, "")
	if err != nil {
		return nil, err
	}
	return &sshVia{user: t.User, host: t.Host, port: t.Port}, nil
}

// sshWay is how scp, rsync and sshfs reach a device, with the environment for them.
func (a *app) sshWay(ctx context.Context, name, scheme string) (*sshVia, []string, error) {
	to := sayTo(a.err)
	var v *sshVia
	c := a.choice
	err := waitSaid(ctx, to, func(ctx context.Context, to said) (err error) {
		v, c, err = a.viaConnect(ctx, to, name, scheme)
		return err
	})
	if err == nil && v == nil {
		v, err = a.viaTunnel(ctx, to, c, name)
	}
	return v, childEnv(c), err
}

// target is user@host for SSH.
func (v *sshVia) target() string { return v.user + "@" + v.host }

// options are those of ssh and scp for a way; portFlag is for the port of a tunnel. Host keys aren't checked.
func (v *sshVia) options(portFlag string) []string {
	var o []string
	if v.proxy != "" {
		o = []string{"-o", "ProxyCommand=" + v.proxy, "-o", "HostKeyAlias=" + v.host}
	} else {
		o = []string{portFlag, strconv.Itoa(v.port)}
	}
	if v.keys != nil {
		o = append(o, "-o", "IdentityAgent="+v.keys.socket())
	}
	return o
}

// run runs ssh, scp or rsync for a way once: in the place of this program, or, while it offers stored keys, as its
// child.
func (v *sshVia) run(args, env []string) error {
	if v.keys == nil {
		return replaceSelf(args, env)
	}
	defer v.keys.close()
	return runChild(args, env)
}

// repeat runs ssh, scp or rsync for a way as a child, and again as r says (repeat.go). The agent of the stored keys
// stays up across the runs, and is closed at the end.
func (v *sshVia) repeat(r repeater, args, env []string) (int, error) {
	if v.keys != nil {
		defer v.keys.close()
	}
	r.run = runAttached
	return r.do(args, env)
}

// noHostKeys are the options of SSH for not checking host keys, and for saying nothing about that.
var noHostKeys = []string{"-o", "UserKnownHostsFile=/dev/null", "-o", "StrictHostKeyChecking=no", "-o", "LogLevel=quiet"}

// copying is SOURCE and DESTINATION of scp and rsync, one of them CLIENT:PATH.
type copying struct {
	client, path, local string
	toLocal             bool
}

// copyArgs reads SOURCE and DESTINATION. example is what the message shows.
func (a *app) copyArgs(src, dst, example string, usage func() error) (copying, error) {
	sc, sp, sRemote := strings.Cut(src, ":")
	dc, dp, dRemote := strings.Cut(dst, ":")
	switch {
	case sRemote && dRemote:
		a.note("Error: Both source and destination cannot be remote.")
		return copying{}, usage()
	case sRemote:
		return copying{client: sc, path: sp, local: dst, toLocal: true}, nil
	case dRemote:
		return copying{client: dc, path: dp, local: src}, nil
	}
	a.note("Error: One of source or destination must be remote (e.g., client-name:%s).", example)
	return copying{}, usage()
}

// run says what is copied, and runs the program with its options: in the place of this one, or, through connect,
// as its child, to copy again after a connection that was lost on its way (repeat.go), when that is safe.
func (c copying) run(ctx context.Context, w io.Writer, doing string, options []string, v *sshVia, env []string) error {
	remote, there := v.target()+":"+c.path, c.client+":"+c.path
	from, to, src, dst := c.local, there, c.local, remote
	if c.toLocal {
		from, to, src, dst = there, c.local, remote, c.local
	}
	_, _ = fmt.Fprintf(w, "%s: %s from %s to %s\n", options[0], doing, from, to)
	if v.proxy == "" || !repeats() {
		return v.run(append(options, src, dst), env)
	}
	status, err := v.repeat(repeater{ctx: ctx, notes: w, again: copies(doing, unrepeatable(c.local, c.path))}, append(options, src, dst), env)
	if err != nil {
		return err
	}
	return exitWith(status)
}
