//go:build !windows

package cli

// The SSH keys stored on the person's Procy account, for procy ssh, scp and rsync through connect: an ssh-agent of
// this program offers them to ssh (IdentityAgent), followed by the keys of the person's own agent. The server signs
// with them; their private keys never come here. Then ssh runs as a child of this program, which waits for it and has
// its exit status. Wherever that can't be (a server without the capability, no keys, an API token, PROCY_SSH_KEYS=0,
// or any error), ssh runs in the place of this program as it always has. Not on Windows (ssh.go).

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/term"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/people"
	"github.com/pohcee/procy-cli/drive/internal/sshkeys"
)

// envSSHKeys is 0 for no stored keys.
const envSSHKeys = "PROCY_SSH_KEYS"

// keyAgent is the agent of the stored keys while ssh runs.
type keyAgent struct {
	running  *sshkeys.Running
	upstream net.Conn
}

func (k *keyAgent) socket() string { return k.running.Socket }

func (k *keyAgent) close() {
	k.running.Close()
	if k.upstream != nil {
		_ = k.upstream.Close()
	}
}

// safeSocket is a path that ssh takes as it is in IdentityAgent (no %, ~, $ or space), and that rsync's -e keeps one
// word; short enough for a socket on macOS too.
var safeSocket = regexp.MustCompile(`^[A-Za-z0-9/._+-]{1,100}$`)

// verboseTo writes what the stored keys do, if verbose: to stderr, as ssh may be writing to stdout.
func verboseTo(w io.Writer, verbose bool) func(format string, args ...any) {
	return func(format string, args ...any) {
		if verbose {
			_, _ = fmt.Fprintf(w, "[verbose] "+format+"\n", args...)
		}
	}
}

// offerKeys starts the agent of the stored keys for a way through connect, if there are any to offer. Nothing that
// goes wrong here is an error: ssh then runs as before.
func (a *app) offerKeys(ctx context.Context, v *sshVia, verbose bool) {
	tell := verboseTo(a.err, verbose)
	if v.login == nil || v.id == "" || v.proxy == "" {
		return
	}
	if os.Getenv(envSSHKeys) == "0" { // not even said, so that all is as before
		return
	}
	if v.login.From != auth.FromSession {
		tell("SSH keys stored in Procy: only with a sign-in of procy login")
		return
	}
	server := sshkeys.Server{Login: v.login}
	switch can, err := server.CanSign(ctx); {
	case err != nil:
		tell("SSH keys stored in Procy: the server's capabilities aren't known: %v", err)
		return
	case !can:
		tell("SSH keys stored in Procy: this server can't sign with them")
		return
	}
	keys, bad, err := server.Keys(ctx)
	for _, k := range bad {
		tell("SSH key %q stored in Procy: its public key can't be read", k.Name)
	}
	switch {
	case err != nil:
		tell("SSH keys stored in Procy: can't list them: %v", err)
		return
	case len(keys) == 0:
		tell("SSH keys stored in Procy: none for the CLI")
		return
	}
	k := &keyAgent{}
	ag := &sshkeys.Agent{
		Keys: keys, Log: tell, Prompt: askPassphrase, Context: context.WithoutCancel(ctx),
		SignWith: func(ctx context.Context, key sshkeys.Key, data []byte, flags uint32, passphrase string) (*ssh.Signature, error) {
			return server.Sign(ctx, key, v.id, data, flags, passphrase)
		},
	}
	if socket := upstreamAgent(ctx, v, tell); socket != "" {
		up, conn, err := sshkeys.Dial(socket)
		if err != nil {
			tell("Your own SSH agent (%s) can't be reached: %v", socket, err)
		} else {
			ag.Upstream, k.upstream = up, conn
			tell("Your own SSH agent's keys are offered after those stored in Procy")
		}
	}
	// x/crypto's agent server writes each refused request (a wrong passphrase, a key no longer for the CLI) to the
	// standard logger, on stderr with a timestamp; tell has already said what happened, if verbose.
	log.SetOutput(io.Discard)
	if k.running, err = sshkeys.Listen(ag); err != nil {
		tell("SSH keys stored in Procy: no agent for them: %v", err)
		k.closeUpstream()
		return
	}
	if !safeSocket.MatchString(k.running.Socket) {
		tell("SSH keys stored in Procy: the path of the agent can't be given to ssh: %s", people.Printable(k.running.Socket))
		k.close()
		return
	}
	for _, key := range keys {
		with := ""
		if key.HasPassphrase {
			with = ", with a passphrase"
		}
		tell("Offering SSH key %q stored in Procy (%s%s)", key.Name, key.Fingerprint, with)
	}
	v.keys = k
}

func (k *keyAgent) closeUpstream() {
	if k.upstream != nil {
		_ = k.upstream.Close()
	}
}

// upstreamAgent is the socket of the agent that ssh would use for the device (its IdentityAgent, else
// SSH_AUTH_SOCK), or "" for none.
func upstreamAgent(ctx context.Context, v *sshVia, tell func(string, ...any)) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", join([]string{"-G"}, v.options("-p"), []string{"--", v.target()})...) //nolint:gosec // G204: no shell
	out, err := cmd.Output()
	if err != nil {
		return os.Getenv("SSH_AUTH_SOCK")
	}
	socket := os.Getenv("SSH_AUTH_SOCK")
	for line := range strings.Lines(string(out)) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch {
		case key == "identitiesonly" && value == "yes":
			tell("IdentitiesOnly is set for this host in your SSH config: ssh may not use the keys stored in Procy")
		case key != "identityagent":
		case value == "none":
			socket = ""
		case value != "SSH_AUTH_SOCK":
			socket = value
		}
	}
	return socket
}

// askPassphrase asks on the terminal, without echo.
func askPassphrase(question string) (string, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", fmt.Errorf("no terminal: %w", err)
	}
	defer func() { _ = tty.Close() }()
	if _, err := io.WriteString(tty, question); err != nil {
		return "", err
	}
	b, err := term.ReadPassword(int(tty.Fd())) //nolint:gosec // G115: a file descriptor
	_, _ = io.WriteString(tty, "\r\n")
	return string(b), err
}

// runChild runs a program as a child of this one, with this one's terminal, and ends with its exit status. Ctrl+C
// and Ctrl+\ are for the program (the terminal sends them to both); a signal that ends programs, sent to this one
// only, is passed on. A variable for the tests.
var runChild = func(args, env []string) error {
	path, err := exec.LookPath(args[0])
	if err != nil {
		return people.FailWith(127, "%s is not installed on this computer.", args[0])
	}
	finishUpgradeCheck()
	cmd := exec.Command(path, args[1:]...) //nolint:gosec // G204: no shell
	cmd.Args[0] = args[0]
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	var caught []os.Signal
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(s) { // an ignored one stays so, for the program too
			caught = append(caught, s)
		}
	}
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, caught...)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		return people.FailWith(126, "%s can't be run: %v.", path, err)
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-signals:
				if s == syscall.SIGTERM || s == syscall.SIGHUP {
					_ = cmd.Process.Signal(s)
				}
			case <-done:
				return
			}
		}
	}()
	err = cmd.Wait()
	close(done)
	return exitWith(exitOf(err))
}
