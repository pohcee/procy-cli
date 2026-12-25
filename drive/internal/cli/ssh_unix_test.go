//go:build !windows

package cli

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/winssh"
)

// fakeSelf stands in for this program's connect and forward (I-6). FAKE_CHECK is the status of connect --check;
// forward prints FAKE_PORT and stays until it is killed, or exits with FAKE_FORWARD.
const fakeSelf = `#!/bin/sh
echo "$*" >>"$FAKE_DIR/self.log"
case " $* " in
*" --check "*)
    [ "${FAKE_CHECK:-0}" = 0 ] || echo "Error: ${FAKE_CHECK_MSG:-There is no such device, or you don't have access to it.}" >&2
    exit "${FAKE_CHECK:-0}" ;;
*" forward "*)
    echo $$ >"$FAKE_DIR/forward.pid"
    if [ -n "$FAKE_FORWARD" ]; then echo "Error: ${FAKE_FORWARD_MSG:-refused}" >&2; exit "$FAKE_FORWARD"; fi
    echo "${FAKE_PORT:-50123}"
    exec sleep 30 ;;
esac
`

// fakeProgram records its arguments, one to a line, in DIR/NAME.args.
const fakeProgram = `#!/bin/sh
for a in "$@"; do echo "$a"; done >"$FAKE_DIR/$(basename "$0").args"
`

type devices struct {
	s   *fakeserver.Server
	api *fakeserver.API
	dir string
}

func setupDevices(t *testing.T, dirName string) *devices {
	s, api := setup(t)
	signIn(t, s)
	s.Mux.HandleFunc("/api/v1/clients/{id}/ssh-username", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"username":"ubuntu","source":"credential"}}`))
	})
	dir := filepath.Join(t.TempDir(), dirName)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	t.Setenv("FAKE_DIR", dir)
	t.Setenv("PROCY_END_TO_END", "")
	t.Setenv("RPORT_END_TO_END", "")
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(text), 0o755)) //nolint:gosec // fake programs
		return p
	}
	self := write("procy drive's", fakeSelf)
	write("ssh", fakeProgram)
	write("scp", fakeProgram)
	write("mstsc.exe", fakeProgram) // it is looked for before anything else
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	oldSelf, oldSSH, oldExit, oldRDP, oldOS := selfProgram, sshProgram, exit, rdpProgram, osName
	t.Cleanup(func() { selfProgram, sshProgram, exit, rdpProgram, osName = oldSelf, oldSSH, oldExit, oldRDP, oldOS })
	osName = func() string { return "windows" } // elsewhere these commands are those of reach_unix.go
	selfProgram = func() (string, error) { return self, nil }
	sshProgram = func(name string) (string, error) { return filepath.Join(dir, name), nil }
	exit = func(code int) { t.Errorf("exit %d", code) }
	return &devices{s: s, api: api, dir: dir}
}

func (d *devices) read(t *testing.T, name string) string {
	b, err := os.ReadFile(filepath.Join(d.dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	require.NoError(t, err)
	return string(b)
}

func lines(s ...string) string { return strings.Join(s, "\n") + "\n" }

func TestSSHThroughConnect(t *testing.T) {
	d := setupDevices(t, "with space")
	ok(t, "ssh", "nas", "uptime")
	self := filepath.Join(d.dir, "procy drive's")
	require.Equal(t, lines("-o", "ProxyCommand="+proxyCommand("windows", []string{self, "connect", "--stdio", "--scheme", "ssh", "--", "c1", "22"}),
		"-o", "HostKeyAlias=procy-c1", "-o", "UserKnownHostsFile=/dev/null", "-o", "StrictHostKeyChecking=no", "-o", "LogLevel=quiet",
		"ubuntu@procy-c1", "uptime"), d.read(t, "ssh.args"))
	require.Equal(t, "connect --check -- c1 22\n", d.read(t, "self.log"), "checked first; no forward")
}

func TestSSHDashName(t *testing.T) {
	d := setupDevices(t, "x")
	ok(t, "ssh", "--", "-rf")
	require.Contains(t, d.read(t, "ssh.args"), "ubuntu@procy-c2\n")
	ok(t, "--org", "o1", "ssh", "--", "-rf", "ls", "-l")
	require.Contains(t, d.read(t, "ssh.args"), "ubuntu@procy-c2\nls\n-l\n")
	require.Contains(t, d.read(t, "self.log"), "--org o1 connect --check -- c2 22")
}

func TestSCPThroughConnect(t *testing.T) {
	d := setupDevices(t, "x")
	ok(t, "scp", "nas:/etc/hosts", "here")
	args := d.read(t, "scp.args")
	require.True(t, strings.HasPrefix(args, "-r\n-o\nProxyCommand="), args)
	require.Contains(t, args, "--scheme scp")
	require.True(t, strings.HasSuffix(args, "ubuntu@procy-c1:/etc/hosts\nhere\n"), args)
	ok(t, "scp", "--", "here", "-rf:/tmp/")
	require.True(t, strings.HasSuffix(d.read(t, "scp.args"), "here\nubuntu@procy-c2:/tmp/\n"))
	fails(t, "one of SOURCE and DESTINATION", "scp", "a", "b")
}

// failsWith checks the exit status and the message of a command that fails.
func failsWith(t *testing.T, status int, why string, args ...string) {
	t.Helper()
	out, got := procy(args...)
	if got != status || !strings.Contains(out, why) {
		t.Fatalf("%q: %d, not %d\n%s", args, got, status, out)
	}
}

// A refusal keeps the exit status of connect: 2 refused, 4 not encrypted to the device under end to end.
func TestSSHRefusedIsNeverTriedAnotherWay(t *testing.T) {
	for _, code := range []string{"1", "2", "4"} {
		d := setupDevices(t, "x"+code)
		t.Setenv("FAKE_CHECK", code)
		status, _ := strconv.Atoi(code)
		for _, args := range [][]string{{"ssh", "nas"}, {"scp", "nas:/etc/hosts", "here"}} {
			failsWith(t, status, "There is no such device, or you don't have access to it", args...)
		}
		require.Empty(t, d.read(t, "ssh.args"), "ssh doesn't run")
		require.NotContains(t, d.read(t, "self.log"), "forward", "no other way")
	}
}

func TestSSHDeviceRefuses(t *testing.T) {
	const why = "nas doesn't accept connections from people's procy (its [connections] accept_people setting)."
	d := setupDevices(t, "x")
	t.Setenv("FAKE_CHECK", "2")
	t.Setenv("FAKE_CHECK_MSG", why)
	for _, args := range [][]string{{"ssh", "nas"}, {"scp", "nas:/x", "y"}} {
		out, status := procy(args...)
		require.Equal(t, 2, status, out)
		require.Equal(t, "Error: "+strings.TrimSuffix(why, ".")+"\n", out, "the server's message, once")
	}
	require.Empty(t, d.read(t, "ssh.args"))
	require.Empty(t, d.read(t, "scp.args"))
	require.NotContains(t, d.read(t, "self.log"), "forward", "no tunnel")
}

// On a server that can't connect through a sign-in, a tunnel that public ports refuse ends procy ssh and rdp.
func TestOldServerPortsOff(t *testing.T) {
	const why = "This Procy server can't connect through a sign-in, and public ports are off in your organization. Ask an administrator."
	d := setupDevices(t, "x")
	t.Setenv("FAKE_CHECK", "3")
	t.Setenv("FAKE_FORWARD", "2")
	t.Setenv("FAKE_FORWARD_MSG", why)
	out, status := procy("ssh", "nas")
	require.Equal(t, 2, status, out)
	require.Contains(t, out, "This Procy server can't connect through a sign-in yet; using a tunnel.")
	require.Equal(t, 1, strings.Count(out, strings.TrimSuffix(why, ".")), "said once: %s", out)
	require.NotContains(t, out, "status 2")
	require.Empty(t, d.read(t, "ssh.args"))

	var opened bool
	rdpProgram = func(context.Context, string) error { opened = true; return nil }
	out, status = procy("rdp", "nas")
	require.Equal(t, 2, status, out)
	require.Equal(t, "Error: "+strings.TrimSuffix(why, ".")+"\n", out)
	require.NotContains(t, strings.ToLower(out), "ssh")
	require.False(t, opened)
}

func TestSSHOldServer(t *testing.T) {
	d := setupDevices(t, "x")
	t.Setenv("FAKE_CHECK", "3")
	out := ok(t, "ssh", "nas")
	require.Contains(t, out, "This Procy server can't connect through a sign-in yet; using a tunnel.")
	require.Contains(t, d.read(t, "self.log"), "forward --local 0 --print-port --scheme ssh -- c1 22")
	args := d.read(t, "ssh.args")
	require.True(t, strings.HasPrefix(args, "-p\n50123\n-o\nHostKeyAlias=procy-c1\n"), args)
	require.True(t, strings.HasSuffix(args, "ubuntu@127.0.0.1\n"), args)
	gone(t, d)

	d = setupDevices(t, "y")
	t.Setenv("FAKE_CHECK", "3")
	t.Setenv("PROCY_END_TO_END", "1")
	failsWith(t, 4, "PROCY_END_TO_END is set, so no tunnel is used", "ssh", "nas")
	failsWith(t, 4, "PROCY_END_TO_END is set, so no tunnel is used", "scp", "nas:/etc/hosts", "here")
	require.NotContains(t, d.read(t, "self.log"), "forward")
	require.Empty(t, d.read(t, "ssh.args"))

	// the legacy name counts as everywhere else (auth.Env): it never leads to a tunnel
	d = setupDevices(t, "z")
	t.Setenv("FAKE_CHECK", "3")
	t.Setenv("PROCY_END_TO_END", "")
	t.Setenv("RPORT_END_TO_END", "1")
	failsWith(t, 4, "PROCY_END_TO_END is set, so no tunnel is used", "ssh", "nas")
	require.NotContains(t, d.read(t, "self.log"), "forward")
	require.Empty(t, d.read(t, "ssh.args"))
}

// gone checks that the forward has ended.
func gone(t *testing.T, d *devices) {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(d.read(t, "forward.pid")))
	require.NoError(t, err)
	require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH, "the forward was stopped")
}

func TestSSHMissing(t *testing.T) {
	d := setupDevices(t, "x")
	sshProgram = func(string) (string, error) { return "", winssh.ErrMissingWindows }
	fails(t, "Settings → System → Optional features → OpenSSH Client", "ssh", "nas")
	fails(t, "OpenSSH Client", "scp", "nas:/x", "y")
	require.Empty(t, d.read(t, "self.log"), "nothing is asked of the server")

	// rdp doesn't need it
	var address string
	rdpProgram = func(_ context.Context, a string) error { address = a; return nil }
	ok(t, "rdp", "nas")
	require.Equal(t, "127.0.0.1:50123", address)
}

func TestRDP(t *testing.T) {
	d := setupDevices(t, "x")
	d.api.Change(func() {
		d.api.Credentials = []map[string]any{{"id": 3, "type": "rdp", "username": "jo", "domain": "CORP", "default": true}}
	})
	var address string
	rdpProgram = func(_ context.Context, a string) error {
		address = a
		pid, err := strconv.Atoi(strings.TrimSpace(d.read(t, "forward.pid")))
		require.NoError(t, err)
		require.NoError(t, syscall.Kill(pid, 0), "the forward runs while Remote Desktop is open")
		return nil
	}
	t.Setenv("FAKE_PORT", "50999")
	out := ok(t, "rdp", "nas")
	require.Equal(t, "127.0.0.1:50999", address, "Remote Desktop connects to the random port of the forward")
	require.Contains(t, out, `Sign in as: CORP\jo`)
	require.Equal(t, "forward --local 0 --print-port --scheme rdp -- c1 3389\n", d.read(t, "self.log"))
	gone(t, d)

	ok(t, "rdp", "-u", "admin", "--", "-rf", "3390", "192.168.1.50")
	require.Contains(t, d.read(t, "self.log"), "forward --local 0 --print-port --scheme rdp -- c2 192.168.1.50:3390")

	address = ""
	t.Setenv("FAKE_FORWARD", "2")
	out, status := procy("rdp", "nas")
	require.Equal(t, 2, status, out)
	require.Equal(t, "Error: refused\n", out, "what the forward said, once")
	require.Empty(t, address, "a refused forward opens no Remote Desktop")
	t.Setenv("FAKE_FORWARD", "1")
	out, status = procy("rdp", "nas")
	require.Equal(t, 1, status, out)
	fails(t, "isn't a port", "rdp", "nas", "x")
}

// fakeLost stands in for ssh and scp of Windows: its first run loses its connection (as connect --stdio reports it),
// the next ones end well. It logs its runs, and whether it was told that it runs a command.
const fakeLost = `#!/bin/sh
echo "run cmd=${PROCY_SSH_COMMAND:-}" >>"$FAKE_DIR/runs.log"
if [ ! -e "$FAKE_DIR/lost" ]; then
    : >"$FAKE_DIR/lost"
    printf 'open\nend passing device_gone\n' >>"$PROCY_CONNECTION_REPORT"
    exit 255
fi
exit 0
`

// On Windows too, a shell is opened again after a lost connection, a command never runs twice, and scp copies again.
func TestWindowsSSHAfterLostConnection(t *testing.T) {
	d := setupDevices(t, "lost")
	require.NoError(t, os.WriteFile(filepath.Join(d.dir, "ssh"), []byte(fakeLost), 0o755)) //nolint:gosec // G306: programs
	require.NoError(t, os.WriteFile(filepath.Join(d.dir, "scp"), []byte(fakeLost), 0o755)) //nolint:gosec // G306: programs
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	old := interactive
	t.Cleanup(func() { interactive = old })
	interactive = func() bool { return true }
	out := ok(t, "ssh", "nas")
	require.Contains(t, out, "Connecting to nas again (1 of 3). This is a new shell, not the one before.")
	require.Equal(t, "run cmd=\nrun cmd=\n", d.read(t, "runs.log"))

	require.NoError(t, os.Remove(filepath.Join(d.dir, "lost")))
	require.NoError(t, os.Remove(filepath.Join(d.dir, "runs.log")))
	var code int
	exit = func(c int) { code = c }
	ok(t, "ssh", "nas", "uptime")
	require.Equal(t, 255, code)
	require.Equal(t, "run cmd=1\n", d.read(t, "runs.log"), "a command never runs twice")

	require.NoError(t, os.Remove(filepath.Join(d.dir, "lost")))
	require.NoError(t, os.Remove(filepath.Join(d.dir, "runs.log")))
	code = 0
	src := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(src, []byte("x"), 0o600))
	out = ok(t, "scp", src, "nas:/tmp/")
	require.Zero(t, code)
	require.Contains(t, out, "copying again from the start (1 of 3)")
	require.Equal(t, "run cmd=\nrun cmd=\n", d.read(t, "runs.log"))
}
