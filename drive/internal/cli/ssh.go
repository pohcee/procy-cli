package cli

// procy ssh and procy scp on Windows (elsewhere: reach_unix.go): Windows' own ssh.exe and scp.exe, with this program's
// connect --stdio as ProxyCommand, so no port is opened on the server. They use only the commands of I-6 (connect
// --check, connect --stdio, forward), run as programs, like the commands of Linux and macOS do.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"io"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/winssh"
)

const usageSSH = `Usage: NAME ssh [--] DEVICE [COMMAND...]

Opens an SSH session on a device, or runs COMMAND there, with the OpenSSH client of this computer. The connection goes
through your sign-in to Procy: no port is opened on the server. The username is the device's SSH credential.
PROCY_END_TO_END=1: only if the connection is encrypted from this computer to the device.
NAME ssh --path direct-first DEVICE goes straight to the device when the networks allow it (see NAME help connect).

While connecting, it waits up to 60 s for a server or device that is away for a moment. A short break of the way
is a pause, and the session goes on, where the server and the device's Procy client can (PROCY_RESUME=0 turns it
off). Else, after a lost connection, a shell is opened again (a new one); a command is never run twice.
PROCY_CONNECT_WAIT=0 turns both waiting and new shells off.
`

const usageSCP = `Usage: NAME scp [--] SOURCE DESTINATION

Copies files and folders between this computer and a device. One of them is DEVICE:PATH, the other a path here:

  NAME scp report.pdf web-01:/tmp/
  NAME scp web-01:/var/log/syslog .
  NAME scp --path direct-first backup.tar web-01:/srv/     straight to the device when the networks allow it

A short break of the way is a pause, and the copy goes on, where the server and the device's Procy client can. Else,
after a lost connection, it copies again from the start (3 times at most), unless a side is a pipe or a special file.
`

// usageDevices lists the commands of this file and of clients.go and rdp.go, for the help of the program.
const usageDevices = `Devices:
  clients [--json] [NAME]      List the devices.
  ssh DEVICE [COMMAND]         Open an SSH session on a device (needs the OpenSSH client).
  scp SOURCE DESTINATION       Copy files (DEVICE:PATH on one side; needs the OpenSSH client).
  rdp DEVICE [PORT] [HOST]     Open Remote Desktop on a device, or a computer it reaches.
  tunnel DEVICE [PORT] [HOST]  Open a port on the server that leads to a device, for this computer's address only.
`

// Seams for the tests.
var (
	// selfProgram is this program, for the ProxyCommand and the forward of rdp.
	selfProgram = os.Executable
	// sshProgram finds ssh or scp.
	sshProgram = winssh.Find
	// exit ends the program with the status of ssh or scp.
	exit = os.Exit
)

// Exit statuses of connect and forward (I-6).
const (
	exitServerOld   = 3
	msgServerTooOld = "This Procy server can't connect through a sign-in yet."
)

// globals are the options of this program's call, for the programs it starts.
func (a *app) globals() []string {
	var g []string
	for _, o := range []struct{ name, value string }{{"--org", a.choice.Org}, {"--profile", a.choice.Profile}, {"--host", a.choice.Host}} {
		if o.value != "" {
			g = append(g, o.name, o.value)
		}
	}
	return g
}

// deviceCommands are the commands of this file, clients.go and rdp.go.
func (a *app) deviceCommands() map[string]func(context.Context, []string) error {
	return map[string]func(context.Context, []string) error{
		"clients": a.clients, "ssh": a.ssh, "scp": a.scp, "rdp": a.rdp,
	}
}

// words reads the arguments of a device command: the global options and those in flags (with a value) until the
// first word, or "--". It returns the words, or errHelp after printing the usage.
func (a *app) words(args []string, usage string, flags map[string]*string, switches map[string]*bool) ([]string, error) {
	p := &params{args: args}
	err := p.parse(true, func(name string) (bool, error) {
		if name == "-h" || name == "--help" {
			return true, errHelp
		}
		if to, ok := flags[name]; ok {
			v, err := p.value(name)
			*to = v
			return true, err
		}
		if to, ok := switches[name]; ok {
			*to = true
			return true, nil
		}
		return a.global(p, name)
	})
	if errors.Is(err, errHelp) {
		_, _ = io.WriteString(a.out, strings.ReplaceAll(usage, "NAME", a.name))
		return nil, errHelp
	}
	return append(p.words, p.args...), err
}

// device is a device that connections go to.
type device struct {
	id, name string
	au       *auth.Auth
	s        *api.Server
}

// device finds the device, waiting for a server that is away for a moment.
func (a *app) device(ctx context.Context, name string) (*device, error) {
	var d *device
	err := waitForServer(ctx, a.err, nil, func(ctx context.Context) (err error) {
		d, err = a.findDevice(ctx, name)
		return err
	})
	return d, err
}

func (a *app) findDevice(ctx context.Context, name string) (*device, error) {
	au, err := auth.Resolve(ctx, a.choice)
	if err != nil {
		return nil, err
	}
	s, _, err := a.signedIn(ctx, au)
	if err != nil {
		return nil, err
	}
	d, err := connect.FindDevice(ctx, au, s, name)
	if err != nil {
		return nil, err
	}
	return &device{id: d.ID, name: name, au: au, s: s}, nil
}

// sshUsername is the username for SSH that the server picks for the device.
func (d *device) sshUsername(ctx context.Context) (string, error) {
	var answer struct {
		Username string `json:"username"`
	}
	err := d.s.Get(ctx, "/clients/"+url.PathEscape(d.id)+"/ssh-username", &answer)
	if status := api.Status(err); status == 404 || status == 405 {
		return "", errors.New("this Procy server can't tell the SSH username of a device yet; it has to be updated")
	}
	if err != nil {
		return "", err
	}
	if answer.Username == "" {
		return "", fmt.Errorf("no SSH username is saved for %s. Add an SSH credential to it in Procy", d.name)
	}
	if strings.HasPrefix(answer.Username, "-") || strings.ContainsFunc(answer.Username, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", fmt.Errorf("the SSH username of %s can't be used", d.name)
	}
	return answer.Username, nil
}

// hostAlias is the name of the device for SSH: its known host key, and the host in user@host.
func (d *device) hostAlias() string {
	return "procy-" + regexp.MustCompile(`[^A-Za-z0-9._-]`).ReplaceAllString(d.id, "-")
}

// child runs this program with args and returns its exit status and what it said on stderr.
func (a *app) child(ctx context.Context, args ...string) (int, string, error) {
	self, err := selfProgram()
	if err != nil {
		return 0, "", err
	}
	var errs strings.Builder
	cmd := exec.CommandContext(ctx, self, append(a.globals(), args...)...)
	cmd.Stderr, cmd.Env = &errs, waitEnv(os.Environ())
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), errs.String(), nil
	}
	return 0, errs.String(), err
}

// childError is the reason a child gave: its last line with "Error: ", else its last line.
func childError(status int, said string) error {
	var last string
	for line := range strings.Lines(said) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "Error: "); ok {
			last = rest
		} else if last == "" || !strings.HasPrefix(last, "Error") {
			last = line
		}
	}
	if last == "" {
		last = fmt.Sprintf("the connection failed (status %d)", status)
	}
	last = strings.TrimSuffix(last, ".")
	switch status {
	case connect.ExitRefused, connect.ExitNotE2E, connect.ExitNoDirect: // keeps the status of connect, as ssh and scp of the Bash commands do
		return &connect.Error{Exit: status, Code: "child", Message: last}
	}
	return errors.New(last)
}

// way is how SSH reaches a device: through connect --stdio (proxy), else through a local forward on a server too
// old for that (port).
type way struct {
	proxy string // the ProxyCommand
	port  int
	stop  func()
}

// reach checks that the device can be reached, and how. A refusal is never tried another way.
func (a *app) reach(ctx context.Context, d *device, scheme string) (*way, error) {
	status, said, err := a.child(ctx, "connect", "--check", "--", d.id, "22")
	if err != nil {
		return nil, err
	}
	switch status {
	case 0:
		self, err := selfProgram()
		if err != nil {
			return nil, err
		}
		if err := proxySafe(osName(), d.id, a.choice); err != nil {
			return nil, err
		}
		args := append([]string{self}, a.globals()...)
		args = append(args, "connect", "--stdio", "--scheme", scheme, "--", d.id, "22")
		return &way{proxy: proxyCommand(osName(), args)}, nil
	case exitServerOld:
		if no := connect.NoTunnel(); no != "" {
			return nil, &connect.Error{Exit: connect.ExitNotE2E, Code: connect.CodeOldServer, Message: msgServerTooOld + " " + no}
		}
		a.note("%s", strings.TrimSuffix(msgServerTooOld, ".")+"; using a tunnel.")
		f, err := a.startForward(ctx, scheme, d.id, "22")
		if err != nil {
			return nil, err
		}
		return &way{port: f.port, stop: f.stop}, nil
	}
	return nil, statusError(status, childError(status, said))
}

// statusError keeps the exit status of connect or forward that says what the caller may do: 2 refused, 4 not
// encrypted to the device with end to end. Others are 1.
func statusError(status int, err error) error {
	if status != connect.ExitRefused && status != connect.ExitNotE2E && status != connect.ExitNoDirect {
		return err
	}
	return &connect.Error{Exit: status, Code: "child", Message: err.Error()}
}

// sshOptions are the options of ssh and scp for a way. Host keys aren't checked, as by the Bash commands
// (Decision 6 of the plan).
func (w *way) sshOptions(d *device, portFlag string) []string {
	o := []string{"-o", "HostKeyAlias=" + d.hostAlias(), "-o", "UserKnownHostsFile=" + os.DevNull,
		"-o", "StrictHostKeyChecking=no", "-o", "LogLevel=quiet"}
	if w.proxy != "" {
		return append([]string{"-o", "ProxyCommand=" + w.proxy}, o...)
	}
	return append([]string{portFlag, strconv.Itoa(w.port)}, o...)
}

func (w *way) host(d *device) string {
	if w.proxy != "" {
		return d.hostAlias()
	}
	return "127.0.0.1"
}

// runSSH runs ssh or scp, and ends the program with its status if that isn't 0. With again, through connect, it
// runs again after a connection that was lost on its way, as again says (repeat.go).
func (a *app) runSSH(ctx context.Context, program string, args []string, again func(ending, int, time.Duration) (bool, string), env []string) error {
	run := func(args, env []string) (int, error) {
		cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // G204: ssh or scp, without a shell
		cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.Env = os.Stdin, a.out, a.err, env
		err := cmd.Run()
		var ee *exec.ExitError
		if errors.As(err, &ee) && ctx.Err() == nil {
			return ee.ExitCode(), nil
		}
		return 0, err
	}
	all := append([]string{program}, args...)
	var status int
	var err error
	if again == nil {
		status, err = run(all, env)
	} else {
		status, err = repeater{ctx: ctx, notes: a.err, run: run, again: again}.do(all, env)
	}
	if err != nil {
		return err
	}
	if status != 0 {
		exit(status)
	}
	return nil
}

func (a *app) ssh(ctx context.Context, args []string) error {
	words, err := a.words(args, usageSSH, nil, nil)
	if err != nil || len(words) == 0 {
		return cmpErr(err, a, usageSSH)
	}
	program, err := sshProgram("ssh")
	if err != nil {
		return err
	}
	d, err := a.device(ctx, words[0])
	if err != nil {
		return err
	}
	w, err := a.reach(ctx, d, "ssh")
	if err != nil {
		return err
	}
	if w.stop != nil {
		defer w.stop()
	}
	user, err := d.sshUsername(ctx)
	if err != nil {
		return err
	}
	// A shell for a person at a terminal is opened again after a lost connection; a command is never run twice.
	env := os.Environ()
	var again func(ending, int, time.Duration) (bool, string)
	if len(words) > 1 {
		env = withEnv(env, commandEnv, "1")
	} else if w.proxy != "" && repeats() && interactive() {
		again = newShells(words[0])
	}
	return a.runSSH(ctx, program, append(append(w.sshOptions(d, "-p"), user+"@"+w.host(d)), words[1:]...), again, env)
}

// cmpErr is the error of a command with missing words: the usage.
func cmpErr(err error, a *app, usage string) error {
	if errors.Is(err, errHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	_, _ = io.WriteString(a.err, strings.ReplaceAll(usage, "NAME", a.name))
	return errUsage
}

// remotePath splits DEVICE:PATH. A drive letter (C:\x, C:/x) and a path with a slash before the colon are local.
func remotePath(s string) (dev, path string, ok bool) {
	dev, path, ok = strings.Cut(s, ":")
	if !ok || dev == "" || strings.ContainsAny(dev, `/\`) || len(dev) == 1 && (path == "" || path[0] == '\\' || path[0] == '/') {
		return "", "", false
	}
	return dev, path, true
}

func (a *app) scp(ctx context.Context, args []string) error {
	words, err := a.words(args, usageSCP, nil, nil)
	if err != nil || len(words) != 2 {
		return cmpErr(err, a, usageSCP)
	}
	src, dst := words[0], words[1]
	sd, sp, sRemote := remotePath(src)
	dd, dp, dRemote := remotePath(dst)
	if sRemote == dRemote {
		return errors.New("one of SOURCE and DESTINATION is DEVICE:PATH, the other a path on this computer")
	}
	name, path := dd, dp
	if sRemote {
		name, path = sd, sp
	}
	program, err := sshProgram("scp")
	if err != nil {
		return err
	}
	d, err := a.device(ctx, name)
	if err != nil {
		return err
	}
	w, err := a.reach(ctx, d, "scp")
	if err != nil {
		return err
	}
	if w.stop != nil {
		defer w.stop()
	}
	user, err := d.sshUsername(ctx)
	if err != nil {
		return err
	}
	remote, local := user+"@"+w.host(d)+":"+path, src
	if sRemote {
		src, local = remote, dst
	} else {
		dst = remote
	}
	var again func(ending, int, time.Duration) (bool, string)
	if w.proxy != "" && repeats() {
		again = copies("copying", unrepeatable(local, path))
	}
	return a.runSSH(ctx, program, append(append([]string{"-r"}, w.sshOptions(d, "-P")...), src, dst), again, os.Environ())
}

// forwarding is a forward of this program, on a random port of this computer.
type forwarding struct {
	port int
	stop func()
}

// startForward runs this program's forward --local 0 --print-port, and returns when it listens.
func (a *app) startForward(ctx context.Context, scheme, id, target string) (*forwarding, error) {
	self, err := selfProgram()
	if err != nil {
		return nil, err
	}
	args := append(a.globals(), "forward", "--local", "0", "--print-port", "--scheme", scheme, "--", id, target)
	cmd := exec.Command(self, args...)
	// The forward writes while this program does: one at a time. Until it listens, what it says is held: if it
	// fails, its reason is the error of this command, said once.
	sw := &syncWriter{w: a.err}
	if a.out == a.err {
		a.out = sw
	}
	a.err = sw
	held := &heldWriter{w: sw}
	cmd.Stderr = held
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	stop := func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	port, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || port <= 0 || port > 65535 {
		err := cmd.Wait()
		said := held.release(false)
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if strings.Contains(said, "Error: ") {
				return nil, statusError(ee.ExitCode(), childError(ee.ExitCode(), said))
			}
			_, _ = io.WriteString(sw, said)
			return nil, statusError(ee.ExitCode(), fmt.Errorf("can't connect to %s (status %d)", id, ee.ExitCode()))
		}
		_, _ = io.WriteString(sw, said)
		return nil, fmt.Errorf("the forward to %s gave no port", id)
	}
	held.release(true)
	go func() { _, _ = io.Copy(io.Discard, out) }()
	go func() {
		<-ctx.Done()
		_ = cmd.Process.Kill()
	}()
	return &forwarding{port: port, stop: stop}, nil
}

// osName is runtime.GOOS; a variable for the tests.
var osName = func() string { return runtime.GOOS }

// proxyCommand quotes a command for ssh's ProxyCommand: for cmd.exe-style parsing on Windows, for sh elsewhere, with
// % doubled for ssh's own expansion (%h and the like).
func proxyCommand(goos string, args []string) string {
	quoted := make([]string, len(args))
	for i, s := range args {
		if goos == "windows" {
			quoted[i] = windowsQuote(s)
		} else {
			quoted[i] = "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return strings.ReplaceAll(strings.Join(quoted, " "), "%", "%%")
}

// deviceID is the form of device ids.
var deviceID = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// proxySafe refuses what can't be put in a ProxyCommand safely: a device id of another form than ids have, and on
// Windows, where ssh.exe may run the ProxyCommand through cmd.exe (which reads & | ^ % < > " even inside quotes),
// an --org, --profile or --host with one of those.
func proxySafe(goos, id string, c auth.Choice) error {
	if !deviceID.MatchString(id) {
		return fmt.Errorf("the device id %q can't be used: ids are letters, digits, '.', '_' and '-'", id)
	}
	if goos != "windows" {
		return nil
	}
	for _, o := range []struct{ name, value string }{{"--org", c.Org}, {"--profile", c.Profile}, {"--host", c.Host}} {
		if strings.ContainsAny(o.value, `&|^%<>"`) || strings.ContainsFunc(o.value, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			return fmt.Errorf("%s %q can't be used for SSH on Windows: it has one of & | ^ %% < > \" or a control character", o.name, o.value)
		}
	}
	return nil
}

// windowsQuote quotes an argument as Windows programs read their command line (as syscall.EscapeArg does).
func windowsQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			slashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, slashes+1))
			slashes = 0
		default:
			slashes = 0
		}
		b.WriteByte(c)
	}
	b.WriteString(strings.Repeat(`\`, slashes))
	b.WriteByte('"')
	return b.String()
}

// heldWriter keeps what is written until release; then it passes it on, or not, and writes through.
type heldWriter struct {
	mu   sync.Mutex
	w    io.Writer
	held strings.Builder
	open bool
}

func (h *heldWriter) Write(b []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.open {
		return h.w.Write(b)
	}
	return h.held.Write(b)
}

// release returns what was held, writes it first if pass, and lets everything after it through.
func (h *heldWriter) release(pass bool) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	said := h.held.String()
	h.held.Reset()
	if pass {
		_, _ = io.WriteString(h.w, said)
	}
	h.open = true
	return said
}

// syncWriter lets one write at a time.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(b)
}
