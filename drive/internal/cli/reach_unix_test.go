//go:build !windows

package cli

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

// asProcy has TestMain run this test program as procy.
const asProcy = "PROCY_TEST_AS_PROCY"

func init() {
	if os.Getenv(asProcy) != "" {
		os.Exit(Program(append([]string{"procy"}, os.Args[1:]...)))
	}
}

// reached is a server with the device nas (c1), and programs that stand in for the others.
func reached(t *testing.T, programs map[string]string) (dir string, start func(args ...string) (*exec.Cmd, *strings.Builder)) {
	return reachedWith(t, programs, nil)
}

// reachedWith is reached, with more of the server.
func reachedWith(t *testing.T, programs map[string]string, more func(*fakeserver.Server, *fakeserver.API)) (dir string, start func(args ...string) (*exec.Cmd, *strings.Builder)) {
	s, api := setup(t)
	signIn(t, s)
	if more != nil {
		more(s, api)
	}
	t.Cleanup(s.Connect(api).CloseAll)
	s.Mux.HandleFunc("/api/v1/clients/{id}/ssh-username", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"username":"ubuntu"}}`))
	})
	dir = t.TempDir()
	for name, text := range programs {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0o755)) //nolint:gosec // G306: programs
	}
	return dir, func(args ...string) (*exec.Cmd, *strings.Builder) {
		self, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.Command(self, args...)
		cmd.Env = append(os.Environ(), asProcy+"=1", "FAKE_DIR="+dir, "PATH="+dir+":/usr/bin:/bin", "PROCY_END_TO_END=", "RPORT_END_TO_END=", "PROCY_DRIVE_PROGRAM=")
		if programs["self"] != "" {
			cmd.Env = append(cmd.Env, "PROCY_DRIVE_PROGRAM="+filepath.Join(dir, "self"))
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // a terminal's Ctrl+C is for the whole group
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
		return cmd, &out
	}
}

func fileOf(t *testing.T, path string) string {
	t.Helper()
	var b []byte
	require.Eventually(t, func() bool {
		var err error
		b, err = os.ReadFile(path) //nolint:gosec // G304: the test's own
		return err == nil && strings.HasSuffix(string(b), "\n")
	}, 20*time.Second, 5*time.Millisecond, path)
	return strings.TrimSpace(string(b))
}

// ssh takes the place of procy, so signals, the terminal and the exit status are its own.
func TestSSHReplacesProcy(t *testing.T) {
	dir, start := reached(t, map[string]string{
		"self": fakeSelf,
		"ssh":  "#!/bin/sh\ntrap 'exit 42' TERM\necho $$ >\"$FAKE_DIR/pid\"\nwhile :; do /bin/sleep 0.05; done\n",
	})
	cmd, out := start("ssh", "nas")
	require.Equal(t, strconv.Itoa(cmd.Process.Pid), fileOf(t, filepath.Join(dir, "pid")))
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	_ = cmd.Wait()
	require.Equal(t, 42, cmd.ProcessState.ExitCode(), out.String())
}

// Without another program, the check and the ProxyCommand are this one.
func TestSSHThroughItself(t *testing.T) {
	dir, start := reached(t, map[string]string{"ssh": fakeProgram})
	cmd, out := start("ssh", "erp-gateway", "uptime")
	_ = cmd.Wait()
	require.Equal(t, 0, cmd.ProcessState.ExitCode(), out.String())
	self, err := filepath.EvalSymlinks(cmd.Path)
	require.NoError(t, err)
	args := fileOf(t, filepath.Join(dir, "ssh.args"))
	require.Contains(t, args, "ProxyCommand='"+self+"' connect --stdio --scheme ssh -- 'p1' 22\n")
	require.Contains(t, args, "ubuntu@procy-p1\nuptime")
	require.Empty(t, out.String())
}

// The forward of procy rdp runs as long as the remote desktop program, and ends with procy whatever ends it.
func TestRDPStopsForward(t *testing.T) {
	programs := map[string]string{
		"self":     fakeSelf,
		"xfreerdp": "#!/bin/sh\ntrap 'echo asked >\"$FAKE_DIR/asked\"; exit 5' INT\necho $$ >\"$FAKE_DIR/rdp.pid\"\nuntil [ -e \"$FAKE_DIR/end\" ]; do /bin/sleep 0.05; done\nexit 7\n",
	}
	running := func(dir string) int {
		pid, err := strconv.Atoi(fileOf(t, filepath.Join(dir, "forward.pid")))
		require.NoError(t, err)
		fileOf(t, filepath.Join(dir, "rdp.pid"))
		require.NoError(t, syscall.Kill(pid, 0), "the forward runs while the program is open")
		return pid
	}
	t.Run("the program ends", func(t *testing.T) {
		dir, start := reached(t, programs)
		cmd, out := start("rdp", "nas")
		pid := running(dir)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "end"), nil, 0o600))
		_ = cmd.Wait()
		require.Equal(t, 7, cmd.ProcessState.ExitCode(), out.String())
		require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH)
	})
	t.Run("ctrl+c", func(t *testing.T) {
		dir, start := reached(t, programs)
		cmd, out := start("rdp", "nas")
		pid := running(dir)
		require.NoError(t, syscall.Kill(-cmd.Process.Pid, syscall.SIGINT))
		_ = cmd.Wait()
		require.Equal(t, 130, cmd.ProcessState.ExitCode(), out.String())
		require.Equal(t, "asked", fileOf(t, filepath.Join(dir, "asked")))
		require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH)
	})
	t.Run("a signal to procy only", func(t *testing.T) {
		dir, start := reached(t, programs)
		cmd, out := start("rdp", "nas")
		pid := running(dir)
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "end"), nil, 0o600)) // as Bash, it waits for the program
		_ = cmd.Wait()
		require.Equal(t, 130, cmd.ProcessState.ExitCode(), out.String())
		require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH)
	})
	t.Run("ctrl+c before it listens", func(t *testing.T) {
		slow := map[string]string{"self": "#!/bin/sh\necho $$ >\"$FAKE_DIR/forward.pid\"\nexec /bin/sleep 30\n", "xfreerdp": programs["xfreerdp"]}
		dir, start := reached(t, slow)
		cmd, out := start("rdp", "nas")
		pid, err := strconv.Atoi(fileOf(t, filepath.Join(dir, "forward.pid")))
		require.NoError(t, err)
		require.NoError(t, cmd.Process.Signal(syscall.SIGINT))
		_ = cmd.Wait()
		require.Equal(t, 130, cmd.ProcessState.ExitCode(), out.String())
		require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH)
		require.NoFileExists(t, filepath.Join(dir, "rdp.pid"))
	})
}

// Without PROCY_DRIVE_PROGRAM the program in the ProxyCommand is this one by its own path, not by the name of a command.
func TestConnectProgram(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "procy")
	require.NoError(t, os.WriteFile(file, nil, 0o755)) //nolint:gosec // G306: a program
	link := filepath.Join(dir, "procy-ssh")
	require.NoError(t, os.Symlink(file, link))
	old := selfProgram
	t.Cleanup(func() { selfProgram = old })
	t.Setenv("PROCY_DRIVE_PROGRAM", "")
	selfProgram = func() (string, error) { return link, nil }
	got, err := connectProgram()
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(file)
	require.NoError(t, err)
	require.Equal(t, want, got)

	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Rename(file, link))
	_, err = connectProgram()
	require.ErrorContains(t, err, "has to be a link to procy")

	t.Setenv("PROCY_DRIVE_PROGRAM", filepath.Join(dir, "none"))
	_, err = connectProgram()
	require.EqualError(t, err, filepath.Join(dir, "none")+" is not a program.")
}

// A request that the server refuses ends procy ssh with that reason, and nothing else is asked: more would get this
// address banned. (The Bash command went on, and said that there is no such device.)
func TestSSHSignInRefused(t *testing.T) {
	s, api := setup(t)
	signIn(t, s)
	api.Change(func() { delete(api.Tokens, "session") })
	out, status := procy("ssh", "nas")
	require.Equal(t, 1, status)
	require.Equal(t, "❌ Error: Authentication failed (HTTP 401): your session expired or was revoked. Run 'procy login'.\n", out)
}

// procy tunnel over real connections: the one that lets this computer in is made once, and then used again.
func TestTunnel(t *testing.T) {
	s, api := setup(t)
	signIn(t, s)
	c := s.Connect(api)
	t.Cleanup(c.CloseAll)
	first := ok(t, "tunnel", "erp-gateway", "3389")
	require.Regexp(t, `^\|\S+\|[0-9]+\n$`, first)
	require.Equal(t, first, ok(t, "tunnel", "erp-gateway", "3389"))
	require.Regexp(t, `^[^|\s]+\|[0-9]+\n$`, ok(t, "tunnel", "erp-gateway", "443", "192.0.2.5"))
	d := c.Devices["p1"]
	c.Change(func() {
		require.Len(t, d.TunnelQ, 2)
		require.Equal(t, "127.0.0.1", d.TunnelQ[0].Get("acl"))
		require.Equal(t, "192.0.2.5:443", d.TunnelQ[1].Get("remote"))
		c.PublicPorts = "off"
	})
	out, status := procy("tunnel", "erp-gateway", "8080", "192.0.2.5")
	require.Equal(t, 2, status)
	require.Equal(t, "❌ Error: Public ports are off in your organization. Use procy forward erp-gateway 192.0.2.5:8080 instead.\n", out)
}
