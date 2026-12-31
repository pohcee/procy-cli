//go:build !windows

package cli

// procy rdp of Linux and macOS opens this computer's own remote desktop program on a device. The username is the one
// of the device's default remote desktop credential, if it has one; saved passwords aren't used: the program asks.
//
// The program connects to 127.0.0.1:PORT, a random port of this computer where procy forward listens while it runs: no
// port is opened on the server. Only without the program for connections, or on a server too old for them, a tunnel
// for this computer's address is used.

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/people"
	"github.com/pohcee/procy-cli/drive/internal/tunnel"
)

const usageUnixRDP = `Usage: $0 [-u USER] <client_name> [remote_port] [remote_host]
  Open this computer's remote desktop program on a Procy client, through a random port of this computer that
  procy forward listens on while it runs (no port on the server). On a Procy server too old for that, through a
  tunnel open to this computer's address only. PROCY_END_TO_END=1: only if encrypted to the device.

  remote_port defaults to 3389. With remote_host, connect through the client to another host reachable on its network.

  -u, --user USER  Sign in as USER (DOMAIN\USER works too). Default: the username of the client's default remote
                   desktop credential. The remote desktop program asks for the password.
  --path PATH      How the connection goes, first of the options: relay, direct-first or direct (see procy help connect).
  -h, --help       Show this help message.

  Uses the first one found: Remote Desktop Connection (Windows, also from WSL), FreeRDP, Remmina, KRDC, rdesktop, or
  the app for .rdp files on macOS (Windows App).
`

// rdpArgs are the arguments of procy rdp.
type rdpArgs struct {
	user      string
	userGiven bool
	words     []string
}

func readRDPArgs(args []string) (o rdpArgs, help bool, err error) {
	for len(args) > 0 {
		x := args[0]
		user, isUser := strings.CutPrefix(x, "--user=")
		switch {
		case x == "-h" || x == "--help":
			return o, true, nil
		case x == "-u" || x == "--user":
			if len(args) < 2 || args[1] == "" {
				return o, false, people.Failf("%s needs a value.", x)
			}
			o.user, o.userGiven = args[1], true
			args = args[1:]
		case isUser:
			o.user, o.userGiven = user, true
		case x == "--":
			o.words = args[1:]
			return o, false, nil
		case strings.HasPrefix(x, "-"):
			return o, false, people.Failf("Unknown option: %s", x)
		default:
			o.words = args
			return o, false, nil
		}
		args = args[1:]
	}
	return o, false, nil
}

func (a *app) unixRDP(ctx context.Context, args []string) error {
	o, help, err := readRDPArgs(args)
	if err != nil {
		return err
	}
	if help || len(o.words) < 1 || len(o.words) > 3 {
		return a.peopleUsage(a.err, "rdp", usageUnixRDP, help)
	}
	words := append(append([]string{}, o.words...), "", "")
	name, port, host := words[0], words[1], words[2]
	if port == "" {
		port = "3389"
	}
	program := findRDPProgram() // before anything is opened
	if program == "" {
		return people.Failf("No remote desktop program found on this computer. Install FreeRDP or Remmina, for example.")
	}
	to := sayTo(a.err)
	var l *people.Login
	var id string
	err = waitSaid(ctx, to, func(ctx context.Context, to said) (err error) {
		if l, err = to.signIn(ctx, a.choice); err != nil {
			return err
		}
		id, err = l.ResolveClient(ctx, name)
		return err
	})
	if err != nil {
		return err
	}
	// The device may be in another organization: the forward and the tunnel must look there too, without asking again.
	c := a.choice
	if l.From == auth.FromSession {
		c = withOrg(c, l.Org)
	}
	user := o.user
	if !o.userGiven && host == "" { // the saved username is for the device itself, not for hosts behind it
		if user, err = savedRDPUsername(ctx, l, id); err != nil {
			return err
		}
	}
	if strings.HasPrefix(user, "-") || strings.ContainsFunc(user, unicode.IsControl) {
		return people.Failf("The username '%s' can't be used.", people.Printable(user))
	}
	target := port
	if strings.Contains(host, ":") {
		target = "[" + host + "]:" + port
	} else if host != "" {
		target = host + ":" + port
	}

	f, err := a.rdpForward(ctx, to, id, target, childEnv(c))
	if err != nil {
		return err
	}
	if f != nil {
		defer f.stop()
		if err := a.openRDP(ctx, program, user, "127.0.0.1:"+f.port, childEnv(c)); err != nil {
			return err
		}
		if program == "open" { // the app reads the file after open has returned, and its session needs the forward
			a.note("rdp: the connection to \"%s\" stays open until Ctrl+C.", name)
			select {
			case <-f.done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}

	if host == "" {
		host = "127.0.0.1" // with a host, no SSH username is needed
	}
	t, err := a.openTunnel(ctx, c, to, tunnel.Asked{Device: name, Host: host, Fallback: true}, port)
	if err != nil {
		return err
	}
	address := t.Host + ":" + strconv.Itoa(t.Port)
	a.note("rdp: connecting to \"%s\" via %s", name, address)
	if program == "open" { // its error is explained
		return a.openRDP(ctx, program, user, address, childEnv(c))
	}
	args, env, err := a.rdpCommand(program, user, address, childEnv(c))
	if err != nil {
		return err
	}
	return replaceSelf(args, env)
}

// findRDPProgram is the remote desktop program of this computer, or "".
func findRDPProgram() string {
	for _, program := range []string{"mstsc.exe", "xfreerdp3", "xfreerdp", "remmina", "krdc", "rdesktop"} {
		if _, err := exec.LookPath(program); err == nil {
			return program
		}
	}
	if osName() == "darwin" {
		if _, err := exec.LookPath("open"); err == nil {
			return "open"
		}
	}
	return ""
}

// savedRDPUsername is the username of the device's default remote desktop credential (DOMAIN\user with a domain), or
// "": it only saves typing, so a server without credentials or a person who may not list them is no error.
func savedRDPUsername(ctx context.Context, l *people.Login, id string) (string, error) {
	a, err := l.Raw(ctx, http.MethodGet, "/clients/"+url.PathEscape(id)+"/credentials")
	if err != nil || !a.OK() {
		return "", err
	}
	var all []struct {
		Type, Username, Domain string
		Default                bool
	}
	_ = a.Data(&all)
	for _, c := range all {
		if c.Type != "rdp" || !c.Default || c.Username == "" {
			continue
		}
		if c.Domain != "" {
			return c.Domain + `\` + c.Username, nil
		}
		return c.Username, nil
	}
	return "", nil
}

// rdpCommand is the command line of the remote desktop program for an address, and its environment.
func (a *app) rdpCommand(program, user, address string, env []string) ([]string, []string, error) {
	uri := "rdp://" + address
	if user != "" {
		uri = "rdp://" + people.URI(user) + "@" + address
	}
	args := []string{program}
	switch program {
	case "mstsc.exe":
		// A .rdp file could carry the username, but Windows warns about files from an unknown publisher.
		if user != "" {
			a.note("Sign in as: %s", user)
		}
		args = append(args, "/v:"+address)
		env = setEnv(env, "MSYS2_ARG_CONV_EXCL", "*") // Git Bash would turn /v: into a path
	case "xfreerdp3", "xfreerdp":
		// In the foreground: it asks for the password and about an unknown certificate in this terminal.
		args = append(args, "/v:"+address, "/dynamic-resolution", "+clipboard")
		if user != "" {
			args = append(args, "/u:"+user)
		}
	case "remmina":
		args = append(args, "-c", uri)
	case "krdc":
		args = append(args, uri)
	case "rdesktop":
		if user != "" {
			args = append(args, "-u", user)
		}
		args = append(args, address)
	case "open":
		file, err := rdpFile(user, address)
		if err != nil {
			return nil, nil, err
		}
		args = append(args, file)
	}
	return args, env, nil
}

// openRDP runs the remote desktop program on an address, until it has ended. Its exit status is that of procy rdp.
func (a *app) openRDP(ctx context.Context, program, user, address string, env []string) error {
	args, env, err := a.rdpCommand(program, user, address, env)
	if err != nil {
		return err
	}
	cmd := exec.Command(args[0], args[1:]...) //nolint:gosec // G204: no shell
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, os.Stdin, a.out, a.err
	err = cmd.Run() // Ctrl+C is for the program too: this one waits until it has ended
	if err != nil {
		select { // the program may end on Ctrl+C before this one has read the same signal
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil && program == "open":
		return people.Failf("No app opens .rdp files. Install Windows App (by Microsoft), or connect to %s yourself.", address)
	case err != nil:
		return exitWith(exitOf(err))
	}
	return nil
}

// rdpFile writes a .rdp file. It isn't removed here: the app reads it after open has returned. It holds no password.
func rdpFile(user, address string) (string, error) {
	dir, err := os.MkdirTemp("", "tmp.")
	if err != nil {
		return "", err
	}
	text := "full address:s:" + address + "\r\n"
	if user != "" {
		text += "username:s:" + user + "\r\n"
	}
	file := filepath.Join(dir, "procy.rdp")
	return file, os.WriteFile(file, []byte(text+"prompt for credentials:i:1\r\n"), 0o600)
}

// rdpForwarding is a procy forward that runs.
type rdpForwarding struct {
	port string
	cmd  *exec.Cmd
	done chan struct{} // it has ended
}

func (f *rdpForwarding) stop() {
	_ = f.cmd.Process.Signal(syscall.SIGTERM)
	<-f.done
}

var portLine = regexp.MustCompile(`^[0-9]{1,5}\n$`)

// rdpForward starts procy forward to target ([HOST:]PORT behind the device), and returns when it listens; nil when a
// tunnel is to be used. When the connection is refused, nothing else is tried: the forward has said why.
func (a *app) rdpForward(ctx context.Context, to said, id, target string, env []string) (*rdpForwarding, error) {
	program, err := connectProgram()
	if err != nil {
		return nil, useTunnel(to, err.Error(), 1)
	}
	cmd := exec.Command(program, "forward", "--local", "0", "--print-port", "--scheme", "rdp", "--", id, target) //nolint:gosec // G204: our own program
	cmd.Env, cmd.Stderr = env, a.err
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = w
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		_ = r.Close()
		a.note("%v", err)
		return nil, people.Failf("Can't connect to the remote desktop of the client.")
	}
	f := &rdpForwarding{cmd: cmd, done: make(chan struct{})}
	go func() {
		err = cmd.Wait()
		close(f.done)
	}()
	line := make(chan string, 1)
	go func() {
		defer func() { _ = r.Close() }()
		out := bufio.NewReader(r)
		s, _ := out.ReadString('\n')
		line <- s
		_, _ = io.Copy(io.Discard, out)
	}()
	select {
	case s := <-line:
		if portLine.MatchString(s) {
			f.port = strings.TrimSuffix(s, "\n")
			return f, nil
		}
		if s != "" {
			f.stop()
		}
		<-f.done
	case <-ctx.Done():
		f.stop()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	switch exitOf(err) {
	case connect.ExitRefused:
		return nil, people.FailWith(connect.ExitRefused, "Can't connect to the remote desktop of the client.")
	case connect.ExitOldServer:
		return nil, useTunnel(to, msgServerTooOld, 1)
	}
	return nil, people.Failf("Can't connect to the remote desktop of the client.")
}
