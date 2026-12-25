//go:build !windows

package cli

import (
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

// fakeSSH stands in for ssh, scp and rsync: it runs the ProxyCommand (connect --stdio of this test program) as ssh
// does, counts its runs in DIR/runs, and ends with 0 when the connection ended well, else 255 as ssh does.
const fakeSSH = `#!/bin/sh
n=$(cat "$FAKE_DIR/runs" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" >"$FAKE_DIR/runs"
for a; do
    case "$a" in
        ProxyCommand=*) p="${a#ProxyCommand=}" ;;
        *'"ProxyCommand='*) p=$(printf '%s' "$a" | sed -n 's/.*"ProxyCommand=\(.*\)" -o HostKeyAlias.*/\1/p' | sed 's/""/"/g') ;;
    esac
done
p=$(printf '%s' "$p" | sed 's/%%/%/g')
sh -c "$p" </dev/null >"$FAKE_DIR/out.$n" 2>>"$FAKE_DIR/proxy.err" || exit 255
`

// repeating is a device erp-gateway whose port 22 holds the first connections until the test ends them, and ends the
// later ones itself; ssh, scp and rsync are fakeSSH. It returns the server's connect part and the directory.
func repeating(t *testing.T, holdFirst int) (*fakeserver.Connect, string) {
	return repeatingWith(t, holdFirst, nil)
}

// repeatingWith is repeating, with more set up on the server.
func repeatingWith(t *testing.T, holdFirst int, more func(*fakeserver.Server, *fakeserver.API)) (*fakeserver.Connect, string) {
	s, api := setup(t)
	signIn(t, s)
	useSession(t)
	if more != nil {
		more(s, api)
	}
	c := s.Connect(api)
	t.Cleanup(c.CloseAll)
	s.Mux.HandleFunc("/api/v1/clients/{id}/ssh-username", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"username":"ubuntu"}}`))
	})
	var n atomic.Int64
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	port := fakeserver.TargetServer(t, func(tc *net.TCPConn) {
		if n.Add(1) <= int64(holdFirst) {
			select {
			case <-hold:
			case <-time.After(10 * time.Second):
			}
			return
		}
		_, _ = tc.Write([]byte("bye\n"))
		_ = tc.CloseWrite()
	})
	// The device's port 22 is this target: the ProxyCommand asks for 22.
	c.Change(func() { c.Port22 = port })
	dir := t.TempDir()
	for _, name := range []string{"ssh", "scp", "rsync"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(fakeSSH), 0o755)) //nolint:gosec // G306: programs
	}
	t.Setenv("FAKE_DIR", dir)
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	t.Setenv(asProcy, "1") // the ProxyCommand is this test program, as procy
	t.Setenv("PROCY_DRIVE_PROGRAM", "")
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	t.Setenv("PROCY_END_TO_END", "")
	old := interactive
	t.Cleanup(func() { interactive = old })
	interactive = func() bool { return true }
	return c, dir
}

func runs(dir string) int {
	b, _ := os.ReadFile(filepath.Join(dir, "runs")) //nolint:gosec // the test's
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// waitRuns waits until the fake program has started n times, and its connection is open.
func waitRuns(t *testing.T, c *fakeserver.Connect, dir string, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return runs(dir) >= n && c.OpenSockets() > 0 }, 10*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
}

type procyRun struct {
	out    string
	status int
}

func goProcy(args ...string) chan procyRun {
	done := make(chan procyRun, 1)
	go func() {
		out, status := procy(args...)
		done <- procyRun{out, status}
	}()
	return done
}

func waitProcy(t *testing.T, done chan procyRun) procyRun {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(20 * time.Second):
		t.Fatal("procy still runs")
		return procyRun{}
	}
}

// An interactive procy ssh opens a new shell after a lost connection, and says that it is a new one.
func TestSSHNewShellAfterLostConnection(t *testing.T) {
	for _, how := range []string{"device_gone", "server_stopping", "break"} {
		t.Run(how, func(t *testing.T) {
			c, dir := repeating(t, 1)
			done := goProcy("ssh", "erp-gateway")
			waitRuns(t, c, dir, 1)
			if how == "break" {
				c.CloseAll()
			} else {
				c.EndAll(how)
			}
			r := waitProcy(t, done)
			require.Equal(t, 0, r.status, r.out)
			require.Equal(t, 2, runs(dir))
			require.Contains(t, r.out, "Connecting to erp-gateway again (1 of 3). This is a new shell, not the one before.")
		})
	}
}

// A shell that ends, or a connection that is refused, isn't opened again.
func TestSSHNoNewShell(t *testing.T) {
	c, dir := repeating(t, 0)
	r := waitProcy(t, goProcy("ssh", "erp-gateway"))
	require.Equal(t, 0, r.status, r.out)
	require.Equal(t, 1, runs(dir))

	c2, dir2 := repeating(t, 1)
	done := goProcy("ssh", "erp-gateway")
	waitRuns(t, c2, dir2, 1)
	c2.EndAll("signed_out")
	r = waitProcy(t, done)
	require.Equal(t, 255, r.status, r.out)
	require.Equal(t, 1, runs(dir2))
	require.NotContains(t, r.out, "again")
	_ = c
}

// New shells are opened only a few times in a row.
func TestSSHNewShellsLimited(t *testing.T) {
	c, dir := repeating(t, 100)
	done := goProcy("ssh", "erp-gateway")
	for n := 1; n <= 4; n++ {
		waitRuns(t, c, dir, n)
		c.EndAll("device_gone")
		require.Eventually(t, func() bool { return c.OpenSockets() == 0 }, 5*time.Second, 10*time.Millisecond)
	}
	r := waitProcy(t, done)
	require.Equal(t, 255, r.status, r.out)
	require.Equal(t, 4, runs(dir))
	require.Contains(t, r.out, "not connecting again")
}

// scp copies again from the start after a lost connection; not from standard input or a special file.
func TestSCPCopiesAgain(t *testing.T) {
	c, dir := repeating(t, 1)
	src := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(src, []byte("x"), 0o600))
	done := goProcy("scp", src, "erp-gateway:/tmp/")
	waitRuns(t, c, dir, 1)
	c.EndAll("device_gone")
	r := waitProcy(t, done)
	require.Equal(t, 0, r.status, r.out)
	require.Equal(t, 2, runs(dir))
	require.Contains(t, r.out, "The connection was lost; copying again from the start (1 of 3).")
}

func TestSCPNotAgainFromSpecialFiles(t *testing.T) {
	c, dir := repeating(t, 1)
	done := goProcy("scp", "/dev/stdin", "erp-gateway:/tmp/x")
	waitRuns(t, c, dir, 1)
	c.EndAll("device_gone")
	r := waitProcy(t, done)
	require.Equal(t, 255, r.status, r.out)
	require.Equal(t, 1, runs(dir))
	require.Contains(t, r.out, "the copy isn't started again: /dev/stdin is a special file.")
}

// rsync syncs again after a lost connection.
func TestRsyncAgain(t *testing.T) {
	c, dir := repeating(t, 1)
	src := t.TempDir()
	done := goProcy("rsync", src+"/", "erp-gateway:/tmp/x/")
	waitRuns(t, c, dir, 1)
	c.CloseAll()
	r := waitProcy(t, done)
	require.Equal(t, 0, r.status, r.out)
	require.Equal(t, 2, runs(dir))
	require.Contains(t, r.out, "syncing again from the start (1 of 3)")
}

func TestUnrepeatable(t *testing.T) {
	require.Empty(t, unrepeatable(t.TempDir(), "/srv/x"))
	require.NotEmpty(t, unrepeatable("-", "/srv/x"))
	require.NotEmpty(t, unrepeatable("/dev/sda", "/srv/x"))
	require.NotEmpty(t, unrepeatable("here", "/proc/1/environ"))
	require.NotEmpty(t, unrepeatable("here", "/dev"))
}

// A command is never run twice: procy ssh says that the connection was lost, and that the command may or may not have
// finished, and ends with ssh's status.
func TestSSHCommandNotRunAgain(t *testing.T) {
	c, dir := repeating(t, 1)
	self, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(self, "ssh", "erp-gateway", "uptime") //nolint:gosec // this test program, as procy
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	require.NoError(t, cmd.Start())
	waitRuns(t, c, dir, 1)
	c.EndAll("device_gone")
	_ = cmd.Wait()
	require.Equal(t, 255, cmd.ProcessState.ExitCode(), out.String())
	require.Equal(t, 1, runs(dir))
	b, _ := os.ReadFile(filepath.Join(dir, "proxy.err")) //nolint:gosec // the test's
	require.Contains(t, string(b), "The connection to erp-gateway was lost: The device is gone. The command may or may not have finished; it isn't run again.")
}

// procy ssh, scp and rsync wait for a server that is away while they sign in and find the device.
func TestSSHWaitsForTheServerAtFirst(t *testing.T) {
	c, dir := repeating(t, 0)
	t.Setenv("PROCY_CURL_TRIES", "1")
	api := c.API()
	api.Change(func() { api.Down = 503 })
	time.AfterFunc(500*time.Millisecond, func() { api.Change(func() { api.Down = 0 }) })
	r := waitProcy(t, goProcy("ssh", "erp-gateway"))
	require.Equal(t, 0, r.status, r.out)
	require.Equal(t, 1, runs(dir))
	require.Equal(t, 1, strings.Count(r.out, "Trying again for up to 5 s"), r.out)

	// Not for a refusal.
	api.Change(func() { delete(api.Tokens, "session") })
	began := time.Now()
	r = waitProcy(t, goProcy("ssh", "erp-gateway"))
	require.Equal(t, 1, r.status, r.out)
	require.NotContains(t, r.out, "Trying again")
	require.Less(t, time.Since(began), 2*time.Second)
}

// resumingTarget is a device erp-gateway that resumes, whose port 22 holds its connections until release is closed;
// then it says bye and ends.
func resumingTarget(t *testing.T) (*fakeserver.Connect, string, chan struct{}) {
	c, dir := repeating(t, 0)
	release := make(chan struct{})
	port := fakeserver.TargetServer(t, func(tc *net.TCPConn) {
		select {
		case <-release:
		case <-time.After(20 * time.Second):
		}
		_, _ = tc.Write([]byte("bye\n"))
		_ = tc.CloseWrite()
		_, _ = io.Copy(io.Discard, tc)
	})
	c.Change(func() {
		c.Port22 = port
		c.Resume = true
		c.Devices["p1"].Resume = true
	})
	return c, dir, release
}

// A shell whose path breaks goes on (resuming): it isn't opened again, nothing is said for a short pause, and the
// session ends as it ends.
func TestSSHResumesInsteadOfNewShell(t *testing.T) {
	c, dir, release := resumingTarget(t)
	done := goProcy("ssh", "erp-gateway")
	waitRuns(t, c, dir, 1)
	require.Eventually(t, func() bool { return c.Resumable() == 1 }, 5*time.Second, 10*time.Millisecond)
	c.CutAll()
	require.Eventually(t, func() bool { return c.ResumeCount() > 0 && c.Resumable() == 1 }, 10*time.Second, 10*time.Millisecond)
	c.PauseAll("server_stopping")
	require.Eventually(t, func() bool { return c.ResumeCount() > 1 && c.Resumable() == 1 }, 10*time.Second, 10*time.Millisecond)
	close(release)
	r := waitProcy(t, done)
	require.Equal(t, 0, r.status, r.out)
	require.Equal(t, 1, runs(dir), "not opened again")
	require.NotContains(t, r.out, "again")
	b, _ := os.ReadFile(filepath.Join(dir, "out.1")) //nolint:gosec // the test's
	require.Equal(t, "bye\n", string(b))
	e, _ := os.ReadFile(filepath.Join(dir, "proxy.err")) //nolint:gosec // the test's
	require.NotContains(t, string(e), "paused", "a short pause says nothing")
}

// When the stream can't go on (the device's client restarted), it is a lost connection: a new shell, as before.
func TestSSHNewShellWhenResumingFails(t *testing.T) {
	c, dir, release := resumingTarget(t)
	defer close(release)
	done := goProcy("ssh", "erp-gateway")
	waitRuns(t, c, dir, 1)
	require.Eventually(t, func() bool { return c.Resumable() == 1 }, 5*time.Second, 10*time.Millisecond)
	c.RestartDevice("p1")
	waitRuns(t, c, dir, 2)
	require.GreaterOrEqual(t, c.ResumeCount(), 1)
	c.Change(func() { c.Resume = false }) // the next one ends at once
	c.EndAll("signed_out")
	r := waitProcy(t, done)
	require.Contains(t, r.out, "Connecting to erp-gateway again (1 of 3). This is a new shell, not the one before.")
}

// A command whose stream goes on isn't reported lost.
func TestSSHCommandResumes(t *testing.T) {
	c, dir, release := resumingTarget(t)
	self, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(self, "ssh", "erp-gateway", "uptime") //nolint:gosec // this test program, as procy
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	require.NoError(t, cmd.Start())
	waitRuns(t, c, dir, 1)
	require.Eventually(t, func() bool { return c.Resumable() == 1 }, 5*time.Second, 10*time.Millisecond)
	c.CutAll()
	require.Eventually(t, func() bool { return c.ResumeCount() > 0 && c.Resumable() == 1 }, 10*time.Second, 10*time.Millisecond)
	close(release)
	_ = cmd.Wait()
	require.Equal(t, 0, cmd.ProcessState.ExitCode(), out.String())
	b, _ := os.ReadFile(filepath.Join(dir, "proxy.err")) //nolint:gosec // the test's
	require.NotContains(t, string(b), "lost")
}
