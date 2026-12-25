package cli

// Waiting for a server or a device that is away for a moment: a restart of the server or of the device, a rolling
// update, a load balancer without a server behind it. Refusals are never waited for.

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/forward"
)

// stdio runs connect --stdio in the background, and returns its outputs and status when it ends.
type stdioRun struct {
	out, errs string
	status    int
}

func goStdio(in io.Reader, args ...string) chan stdioRun {
	done := make(chan stdioRun, 1)
	go func() {
		out, errs, status := procyIn(in, append([]string{"connect", "--stdio"}, args...)...)
		done <- stdioRun{out, errs, status}
	}()
	return done
}

func waitRun(t *testing.T, done chan stdioRun) stdioRun {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("connect --stdio still runs")
		return stdioRun{}
	}
}

// The server restarts behind a load balancer (502, 503, 504 without Procy-Connect), or answers 5xx itself without a
// code: connect waits, says so once, and connects when it is back.
func TestWaitServerAway(t *testing.T) {
	for _, away := range []string{"503", "502", "504", "500 of the server", "503 of the server"} {
		t.Run(away, func(t *testing.T) {
			_, c, port := connectServer(t)
			useSession(t)
			t.Setenv("PROCY_CONNECT_WAIT", "5")
			status, _ := strconv.Atoi(away[:3])
			c.Change(func() {
				if strings.Contains(away, "server") {
					c.RefuseSocket, c.RefuseBefore, c.HTTPStatus = "", true, status
				} else {
					c.Foreign = status
				}
			})
			done := goStdio(strings.NewReader("hello"), "erp-gateway", strconv.Itoa(port))
			time.Sleep(300 * time.Millisecond)
			c.Change(func() { c.Foreign, c.RefuseBefore = 0, false })
			r := waitRun(t, done)
			require.Equal(t, 0, r.status, r.errs)
			require.Equal(t, "hello", r.out)
			require.Equal(t, 1, strings.Count(r.errs, "Trying again for up to 5 s"), r.errs)
		})
	}
}

// Without a wait, or with --wait 0, nothing is waited for.
func TestWaitOff(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.Change(func() { c.Foreign = 503 })
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	began := time.Now()
	_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "--wait", "0", "erp-gateway", strconv.Itoa(port))
	require.Equal(t, 1, status, errs)
	require.NotContains(t, errs, "Trying again")
	require.Less(t, time.Since(began), time.Second)

	// connect --check answers at once, unless a wait is asked for.
	t.Setenv("PROCY_CONNECT_WAIT", "")
	began = time.Now()
	_, errs, status = procyIn(nil, "connect", "--check", "erp-gateway", "22")
	require.Equal(t, 1, status, errs)
	require.Less(t, time.Since(began), time.Second)
	_, _, status = procyIn(nil, "connect", "--check", "--wait", "x", "erp-gateway", "22")
	require.Equal(t, 1, status)
}

// afterAnswer makes change a moment after the server gave the next answer that count counts, however long procy takes
// to get there: a change at a fixed time may come before procy's first try on a slow computer.
func afterAnswer(t *testing.T, c *fakeserver.Connect, count func() int, change func()) {
	t.Helper()
	now := func() (n int) {
		c.Change(func() { n = count() })
		return n
	}
	before, done := now(), t.Context().Done()
	go func() {
		for now() == before {
			select {
			case <-done:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
		time.Sleep(100 * time.Millisecond)
		c.Change(change)
	}()
}

// connect --check waits when PROCY_CONNECT_WAIT is set, as procy ssh, scp, rsync and sshfs set it.
func TestWaitCheck(t *testing.T) {
	_, c, _ := connectServer(t)
	useSession(t)
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	c.Change(func() { c.Foreign = 503 })
	afterAnswer(t, c, func() int { return c.ForeignAnswers }, func() { c.Foreign = 0 })
	out, errs, status := procyIn(nil, "connect", "--check", "erp-gateway", "22")
	require.Equal(t, 0, status, errs)
	require.Contains(t, out, `"client_id":"p1"`)
	require.Contains(t, errs, "Trying again")
}

// Refusals are final: nothing is waited for, even with a wait.
func TestWaitNotForRefusals(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	for _, code := range []string{
		"no_access", "forbidden", "restricted_tunnels", "device_paused", "device_old", "not_allowed", "unreachable",
		"limit", "bad_request", "transfer_limit", "device_refuses",
	} {
		c.Change(func() { c.RefuseSocket, c.Sockets = code, 0 })
		began := time.Now()
		_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "erp-gateway", strconv.Itoa(port))
		require.Equal(t, 2, status, "%s: %s", code, errs)
		require.NotContains(t, errs, "Trying again", code)
		require.Less(t, time.Since(began), time.Second, code)
		_, sockets, _ := c.Counts()
		require.Equal(t, 1, sockets, code)
	}
	// A sign-in that the server doesn't take, after a new token: final too.
	c.Change(func() { c.RefuseSocket, c.RefuseBefore, c.HTTPStatus = "unauthorized", true, 401 })
	_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "erp-gateway", strconv.Itoa(port))
	require.Equal(t, 2, status, errs)
	require.NotContains(t, errs, "Trying again")
}

// The server stops, or the node with the device is being updated, while connecting: waited for.
func TestWaitPassingCodes(t *testing.T) {
	for _, code := range []string{"server_stopping", "node_updating", "device_gone"} {
		t.Run(code, func(t *testing.T) {
			_, c, port := connectServer(t)
			useSession(t)
			t.Setenv("PROCY_CONNECT_WAIT", "5")
			c.Change(func() { c.RefuseSocket = code })
			afterAnswer(t, c, func() int { return c.Sockets }, func() { c.RefuseSocket = "" })
			out, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "erp-gateway", strconv.Itoa(port))
			require.Equal(t, 0, status, errs)
			require.Equal(t, "x", out)
			require.Contains(t, errs, "Trying again")
		})
	}
}

// With end to end, a rolling update (the node with the device can't open sessions yet) is waited for, and nothing is
// opened that isn't encrypted to the device.
func TestWaitEndToEndRollingUpdate(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	d := c.Devices["p1"]
	c.Change(func() { d.Encrypted, c.PreflightReason = false, "node_old" })
	afterAnswer(t, c, func() int { return c.Preflights }, func() { d.Encrypted, c.PreflightReason = true, "" })
	out, errs, status := procyIn(nil, "connect", "--check", "--end-to-end", "erp-gateway", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	require.Contains(t, out, `"encrypted":true`)
	require.Contains(t, errs, "Trying again")

	// A device that is too old is final.
	c.Change(func() { d.Encrypted, c.PreflightReason = false, "device_old" })
	began := time.Now()
	_, errs, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "--end-to-end", "erp-gateway", strconv.Itoa(port))
	require.Equal(t, 4, status, errs)
	require.Less(t, time.Since(began), time.Second)
	require.NotContains(t, string(c.Seen()), "x")
}

// A network failure while the token of another organization is made isn't a sign-out: it is waited for.
func TestWaitOrgTokenNetwork(t *testing.T) {
	s, api := setup(t)
	signIn(t, s)
	c := s.Connect(api)
	port := fakeserver.EchoServer(t)
	useSession(t)
	c.AddDevice("p9", "lab", "o2", true)
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	api.Change(func() { api.MintFails = 503 })
	time.AfterFunc(300*time.Millisecond, func() { api.Change(func() { api.MintFails = 0 }) })
	out, errs, status := procyIn(strings.NewReader("x"), "--org", "second", "connect", "--stdio", "lab", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	require.Equal(t, "x", out)
	require.NotContains(t, errs, "procy login")
}

// An offline device: waited for when it was connected until a moment ago (its daily reconnect, a restart), not when
// it has been offline for longer.
func TestWaitOfflineDevice(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	d := c.Devices["p1"]
	long := time.Now().Add(-time.Hour)
	c.Change(func() { d.Online, d.DisconnectedAt = false, &long })
	began := time.Now()
	_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "erp-gateway", strconv.Itoa(port))
	require.Equal(t, 2, status, errs)
	require.Contains(t, errs, "offline")
	require.NotContains(t, errs, "Trying again")
	require.Less(t, time.Since(began), time.Second)

	recent := time.Now().Add(-10 * time.Second)
	c.Change(func() { d.DisconnectedAt = &recent })
	afterAnswer(t, c, func() int { return c.Preflights }, func() { d.Online, d.DisconnectedAt = true, nil })
	out, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "erp-gateway", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	require.Equal(t, "x", out)
	require.Contains(t, errs, "Trying again for up to 5 s")

	// The server doesn't say since when: a short wait.
	c.Change(func() { d.Online, d.DisconnectedAt = false, nil })
	t.Setenv("PROCY_CONNECT_WAIT", "60")
	began = time.Now()
	_, errs, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "erp-gateway", strconv.Itoa(port))
	require.Equal(t, 2, status, errs)
	require.Contains(t, errs, "Trying again for up to 10 s")
	require.Less(t, time.Since(began), 12*time.Second)
}

// connect --stdio tells procy ssh, scp and rsync how its connection ended, in the file of PROCY_CONNECTION_REPORT.
func TestConnectionReport(t *testing.T) {
	_, c, _ := connectServer(t)
	useSession(t)
	hold := make(chan struct{})
	defer close(hold)
	port := fakeserver.TargetServer(t, func(tc *net.TCPConn) {
		select {
		case <-hold:
		case <-time.After(5 * time.Second):
		}
	})
	echo := fakeserver.EchoServer(t)
	file := filepath.Join(t.TempDir(), "report")
	t.Setenv(reportEnv, file)
	read := func() string {
		b, _ := os.ReadFile(file) //nolint:gosec // a test's file
		_ = os.Remove(file)
		return string(b)
	}

	// The device's end: closed.
	_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "erp-gateway", strconv.Itoa(echo))
	require.Equal(t, 0, status, errs)
	require.Equal(t, "open\nend closed -\n", read())

	for code, want := range map[string]string{"device_gone": "end passing device_gone", "signed_out": "end final signed_out", "break": "end passing network"} {
		in, w := io.Pipe()
		_, before, _ := c.Counts()
		done := goStdio(in, "erp-gateway", strconv.Itoa(port))
		waitSockets(t, c, before+1)
		if code == "break" {
			c.CloseAll()
		} else {
			c.EndAll(code)
		}
		r := waitRun(t, done)
		_ = w.Close()
		require.Equal(t, 1, r.status, r.errs)
		require.Equal(t, "open\n"+want+"\n", read(), code)
	}

	// Refused: it never opened.
	c.Change(func() { c.RefuseSocket = "no_access" })
	_, _, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "erp-gateway", strconv.Itoa(echo))
	require.Equal(t, 2, status)
	require.Equal(t, "fail final no_access\n", read())
}

// A forward stays when its device's connection breaks (device_gone), the server stops, or the network breaks: the
// open connection ends, and new ones work.
func TestForwardStaysAfterPassingEnds(t *testing.T) {
	for _, how := range []string{"device_gone", "server_stopping", "break"} {
		t.Run(how, func(t *testing.T) {
			_, c, port := connectServer(t)
			useSession(t)
			t.Setenv("PROCY_CONNECT_WAIT", "5")
			local := freePort(t)
			r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
			r.lines(t, 2)
			open, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
			require.NoError(t, err)
			defer func() { _ = open.Close() }()
			waitSockets(t, c, 1)
			if how == "break" {
				c.CloseAll()
			} else {
				c.EndAll(how)
			}
			_ = open.SetReadDeadline(time.Now().Add(3 * time.Second))
			_, err = open.Read(make([]byte, 1))
			require.Error(t, err)
			var ne net.Error
			require.False(t, errors.As(err, &ne) && ne.Timeout(), "the lost connection stayed open")
			talk(t, "127.0.0.1:"+strconv.Itoa(local), "again")
			require.Eventually(t, func() bool { return strings.Contains(r.err.String(), "was lost") }, 2*time.Second, 10*time.Millisecond)
			select {
			case s := <-r.status:
				t.Fatalf("the forward ended with %d: %s", s, r.err)
			default:
			}
		})
	}
}

// A new connection waits while the server is away, with what it sent, and goes on when the server is back.
func TestForwardHoldsWhileAway(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	r.lines(t, 2)
	c.Change(func() { c.Foreign = 503 })
	afterAnswer(t, c, func() int { return c.ForeignAnswers }, func() { c.Foreign = 0 })
	conns := make(chan error, 3)
	for i := range 3 {
		go func() {
			defer func() { _ = recover() }()
			what := "held-" + strconv.Itoa(i)
			lc, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
			if err != nil {
				conns <- err
				return
			}
			defer func() { _ = lc.Close() }()
			_, _ = lc.Write([]byte(what)) // and nothing more until the answer, as a program does
			_ = lc.SetReadDeadline(time.Now().Add(5 * time.Second))
			b := make([]byte, len(what))
			_, err = io.ReadFull(lc, b)
			if err == nil && string(b) != what {
				err = io.ErrUnexpectedEOF
			}
			conns <- err
		}()
	}
	for range 3 {
		require.NoError(t, <-conns)
	}
	require.Equal(t, 1, strings.Count(r.err.String(), "Trying again"), "said once: %s", r.err)
}

// A waiting connection whose program hangs up ends at once: nothing is opened for it.
func TestForwardWaitingHangUp(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	r.lines(t, 2)
	c.Change(func() { c.Foreign = 503 })
	lc, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return strings.Contains(r.err.String(), "Trying again") }, 3*time.Second, 10*time.Millisecond)
	_ = lc.Close()
	time.Sleep(200 * time.Millisecond)
	c.Change(func() { c.Foreign, c.Sockets = 0, 0 })
	time.Sleep(time.Second)
	_, sockets, _ := c.Counts()
	require.Zero(t, sockets, "a connection was opened for a program that had hung up")
}

// A forward that starts while the server is away waits for it.
func TestForwardStartWaits(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	c.Change(func() { c.Foreign = 503 })
	afterAnswer(t, c, func() int { return c.ForeignAnswers }, func() { c.Foreign = 0 })
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	r.lines(t, 2)
	talk(t, "127.0.0.1:"+strconv.Itoa(local), "x")
	require.Contains(t, r.err.String(), "Trying again")
}

// Signing out still ends the forward while connections wait.
func TestForwardSignOutWhileWaiting(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	r.lines(t, 2)
	c.Change(func() { c.RefuseSocket = "server_stopping" })
	lc, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
	require.NoError(t, err)
	defer func() { _ = lc.Close() }()
	require.Eventually(t, func() bool { return strings.Contains(r.err.String(), "Trying again") }, 3*time.Second, 10*time.Millisecond)
	c.Change(func() { c.RefuseSocket, c.RefuseBefore, c.HTTPStatus = "unauthorized", true, 401 })
	require.Equal(t, 1, r.wait(t), r.err.String())
}

// Only so many connections wait at once; more are closed at once.
func TestForwardWaitingBounded(t *testing.T) {
	t.Cleanup(forward.SetMaxWaiting(1))
	_, c, port := connectServer(t)
	useSession(t)
	t.Setenv("PROCY_CONNECT_WAIT", "5")
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	r.lines(t, 2)
	c.Change(func() { c.Foreign = 503 })
	first, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
	require.NoError(t, err)
	defer func() { _ = first.Close() }()
	require.Eventually(t, func() bool { return strings.Contains(r.err.String(), "Trying again") }, 3*time.Second, 10*time.Millisecond)
	second, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
	require.NoError(t, err)
	defer func() { _ = second.Close() }()
	_ = second.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = second.Read(make([]byte, 1))
	require.Error(t, err)
	var ne net.Error
	require.False(t, errors.As(err, &ne) && ne.Timeout(), "the second one waits too")
	require.Contains(t, r.err.String(), "Too many connections wait")
}
