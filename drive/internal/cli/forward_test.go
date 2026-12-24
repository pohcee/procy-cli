package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

// syncBuffer is written by a running command and read by the test.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// running is a command that runs until the test stops it.
type running struct {
	out, err *syncBuffer
	stop     context.CancelFunc
	status   chan int
}

func start(t *testing.T, args ...string) *running {
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{out: &syncBuffer{}, err: &syncBuffer{}, stop: cancel, status: make(chan int, 1)}
	go func() { r.status <- runContext(ctx, args, strings.NewReader(""), r.out, r.err) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.status:
		case <-time.After(5 * time.Second):
			t.Error("the command didn't end")
		}
	})
	return r
}

// wait waits until stdout has n lines.
func (r *running) lines(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		lines := strings.Split(strings.TrimRight(r.out.String(), "\n"), "\n")
		if r.out.String() != "" && len(lines) >= n {
			return lines
		}
		select {
		case s := <-r.status:
			t.Fatalf("ended with %d: %s%s", s, r.out, r.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %d lines: %q %q", n, r.out, r.err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *running) wait(t *testing.T) int {
	t.Helper()
	select {
	case s := <-r.status:
		r.status <- s
		return s
	case <-time.After(5 * time.Second):
		t.Fatalf("still running: %s%s", r.out, r.err)
		return 0
	}
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return port
}

// talk sends a line through a local port and reads it back.
func talk(t *testing.T, addr, what string) {
	t.Helper()
	talkHalf(t, addr, what, true)
}

// talkPlain does so without ending its writing first, as a plain connection (mode server) can't be half-closed.
func talkPlain(t *testing.T, addr, what string) {
	t.Helper()
	talkHalf(t, addr, what, false)
}

func talkHalf(t *testing.T, addr, what string, half bool) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	_, err = c.Write([]byte(what))
	require.NoError(t, err)
	if !half {
		b := make([]byte, len(what))
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err = io.ReadFull(c, b)
		require.NoError(t, err)
		require.Equal(t, what, string(b))
		return
	}
	require.NoError(t, c.(*net.TCPConn).CloseWrite())
	b, err := io.ReadAll(c)
	require.NoError(t, err)
	require.Equal(t, what, string(b))
}

func TestForwardPrints(t *testing.T) {
	_, _, port := connectServer(t)
	useSession(t)
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	lines := r.lines(t, 2)
	require.Equal(t, []string{
		"Connected to erp-gateway as user. Encrypted from this computer to erp-gateway.",
		"localhost:" + strconv.Itoa(local) + " → erp-gateway 127.0.0.1:" + strconv.Itoa(port) + "        Ctrl+C to stop",
	}, lines)
	talk(t, "127.0.0.1:"+strconv.Itoa(local), "hello")
}

func TestForwardLoopbackOnly(t *testing.T) {
	_, _, port := connectServer(t)
	useSession(t)
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	r.lines(t, 2)
	talk(t, "127.0.0.1:"+strconv.Itoa(local), "v4")
	if c, err := net.Dial("tcp6", "[::1]:"+strconv.Itoa(local)); err == nil {
		_ = c.Close()
		talk(t, "[::1]:"+strconv.Itoa(local), "v6")
	} else {
		t.Log("no IPv6 here:", err)
	}
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	tried := 0
	for _, a := range addrs {
		ip, _, _ := net.ParseCIDR(a.String())
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}
		tried++
		c, err := net.DialTimeout("tcp", net.JoinHostPort(ip.String(), strconv.Itoa(local)), time.Second)
		if err == nil {
			_ = c.Close()
			t.Fatalf("reachable at %s", ip)
		}
	}
	if tried == 0 {
		t.Log("this computer has no other address")
	}
}

func TestForwardPortTaken(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	taken := l.Addr().(*net.TCPAddr).Port
	out, errs, status := procyIn(nil, "forward", "--local", strconv.Itoa(taken), "erp-gateway", strconv.Itoa(port))
	require.Equal(t, 1, status, out)
	require.Contains(t, errs, "Port "+strconv.Itoa(taken)+" is in use on this computer. Choose another with --local.")
	_, sockets, _ := c.Counts()
	require.Zero(t, sockets)
}

func TestForwardEachConnection(t *testing.T) {
	_, c, _ := connectServer(t)
	useSession(t)
	// The service keeps each connection until the test ends it.
	var mu sync.Mutex
	var conns []*net.TCPConn
	port := fakeserver.TargetServer(t, func(tc *net.TCPConn) {
		mu.Lock()
		conns = append(conns, tc)
		mu.Unlock()
		_, _ = io.Copy(tc, tc)
	})
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	r.lines(t, 2)
	var locals []net.Conn
	for range 3 {
		lc, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
		require.NoError(t, err)
		locals = append(locals, lc)
		_, err = lc.Write([]byte("x"))
		require.NoError(t, err)
		b := make([]byte, 1)
		_, err = io.ReadFull(lc, b)
		require.NoError(t, err)
	}
	_, sockets, _ := c.Counts()
	require.Equal(t, 3, sockets)
	_ = locals[0].Close()
	for _, lc := range locals[1:] {
		_, err := lc.Write([]byte("y"))
		require.NoError(t, err)
		b := make([]byte, 1)
		_, err = io.ReadFull(lc, b)
		require.NoError(t, err)
		require.Equal(t, "y", string(b))
		_ = lc.Close()
	}
}

func TestForwardRefusedAtStart(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.Change(func() { c.Refuse = "no_access" })
	local := freePort(t)
	_, errs, status := procyIn(nil, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	require.Equal(t, 2, status, errs)
	_, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
	require.Error(t, err)
}

func TestForwardSignedOut(t *testing.T) {
	for _, how := range []string{"end", "refused"} {
		t.Run(how, func(t *testing.T) {
			_, c, _ := connectServer(t)
			useSession(t)
			hold := make(chan struct{})
			defer close(hold)
			port := fakeserver.TargetServer(t, func(*net.TCPConn) { <-hold })
			local := freePort(t)
			r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
			r.lines(t, 2)
			open, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
			require.NoError(t, err)
			defer func() { _ = open.Close() }()
			waitSockets(t, c, 1)
			if how == "end" {
				c.Change(func() { c.End = "signed_out" })
			} else {
				c.Change(func() { c.RefuseSocket, c.RefuseBefore, c.HTTPStatus = "unauthorized", true, 401 })
			}
			other, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
			require.NoError(t, err)
			defer func() { _ = other.Close() }()
			require.Equal(t, 1, r.wait(t), r.err.String())
			_ = open.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, err = open.Read(make([]byte, 1))
			require.Error(t, err)
			require.False(t, errors.Is(err, syscall.ETIMEDOUT))
			_, err = net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
			require.Error(t, err)
		})
	}
}

func TestForwardCtrlC(t *testing.T) {
	_, c, _ := connectServer(t)
	useSession(t)
	hold := make(chan struct{})
	defer close(hold)
	port := fakeserver.TargetServer(t, func(*net.TCPConn) { <-hold })
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	r.lines(t, 2)
	open, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
	require.NoError(t, err)
	defer func() { _ = open.Close() }()
	waitSockets(t, c, 1)
	began := time.Now()
	r.stop()
	require.Equal(t, 130, r.wait(t))
	_ = open.SetReadDeadline(time.Now().Add(time.Second))
	_, err = open.Read(make([]byte, 1))
	require.Error(t, err)
	var ne net.Error
	require.False(t, errors.As(err, &ne) && ne.Timeout(), "the connection stayed open")
	require.Less(t, time.Since(began), time.Second)
	_, err = net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
	require.Error(t, err)
}

func TestForwardPrintPort(t *testing.T) {
	_, _, port := connectServer(t)
	useSession(t)
	r := start(t, "forward", "--local", "0", "--print-port", "--scheme", "rdp", "erp-gateway", strconv.Itoa(port))
	lines := r.lines(t, 1)
	local, err := strconv.Atoi(lines[0])
	require.NoError(t, err, lines)
	require.NotZero(t, local)
	talk(t, "127.0.0.1:"+lines[0], "rdp")
	require.Contains(t, r.err.String(), "localhost:"+lines[0]+" → erp-gateway")
	require.Len(t, strings.Split(strings.TrimSpace(r.out.String()), "\n"), 1)
}

func TestForwardModeChanges(t *testing.T) {
	_, c, port := tlsServer(t)
	useSession(t)
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	r.lines(t, 2)
	talk(t, "127.0.0.1:"+strconv.Itoa(local), "a")
	c.Change(func() { c.ServerMode = true })
	talkPlain(t, "127.0.0.1:"+strconv.Itoa(local), "b")
	talkPlain(t, "127.0.0.1:"+strconv.Itoa(local), "c")
	require.Equal(t, "Encrypted to Procy, and from Procy to erp-gateway.\n", r.err.String())

	// With --end-to-end, those connections are refused, and the forward goes on.
	c.Change(func() { c.ServerMode = false })
	local2 := freePort(t)
	r2 := start(t, "forward", "--end-to-end", "--local", strconv.Itoa(local2), "erp-gateway", strconv.Itoa(port))
	r2.lines(t, 2)
	c.Change(func() { c.ServerMode = true })
	lc, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local2))
	require.NoError(t, err)
	b, _ := io.ReadAll(lc)
	_ = lc.Close()
	require.Empty(t, b)
	require.Contains(t, r2.err.String(), "isn't encrypted to erp-gateway")
	c.Change(func() { c.ServerMode = false })
	talk(t, "127.0.0.1:"+strconv.Itoa(local2), "d")

	// A device that can't be encrypted to at all: nothing listens.
	c.AddDevice("p2", "old-box", "o1", false)
	_, errs, status := procyIn(nil, "forward", "--end-to-end", "--local", "0", "old-box", strconv.Itoa(port))
	require.Equal(t, 4, status, errs)
}

func waitSockets(t *testing.T, c interface{ Counts() (int, int, int) }, n int) {
	t.Helper()
	for range 500 {
		if _, s, _ := c.Counts(); s >= n {
			time.Sleep(50 * time.Millisecond) // until it is answered
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no websocket")
}

// On a server too old to connect through a sign-in, forward uses a port tunnel open to this computer only.
func TestForwardOldServer(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.Change(func() { c.Old = true })
	t.Cleanup(c.CloseAll)
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	lines := r.lines(t, 2)
	require.Regexp(t, `^This Procy server can't connect through a sign-in yet\. Using a tunnel on 127\.0\.0\.1:\d+, open to 127\.0\.0\.1 only\.$`, lines[0])
	require.Equal(t, "localhost:"+strconv.Itoa(local)+" → erp-gateway 127.0.0.1:"+strconv.Itoa(port)+"        Ctrl+C to stop", lines[1])
	talk(t, "127.0.0.1:"+strconv.Itoa(local), "through a tunnel")
	d := c.Devices["p1"]
	c.Change(func() { require.Len(t, d.TunnelQ, 1) })
	require.Equal(t, "127.0.0.1", d.TunnelQ[0].Get("acl"))
	r.stop()
	r.wait(t)

	// The same tunnel again.
	r = start(t, "forward", "--local", "0", "erp-gateway", strconv.Itoa(port))
	r.lines(t, 2)
	c.Change(func() { require.Len(t, d.TunnelQ, 1) })

	// Never with --end-to-end.
	_, errs, status := procyIn(nil, "forward", "--end-to-end", "--local", "0", "erp-gateway", strconv.Itoa(port))
	require.Equal(t, 4, status, errs)
	c.Change(func() { require.Len(t, d.TunnelQ, 1) })

	// A refused tunnel request is shown.
	c.Change(func() { c.RefuseTunnel = "Tunnels are off in this organization." })
	_, errs, status = procyIn(nil, "forward", "--local", "0", "erp-gateway", "8080")
	require.Equal(t, 2, status, errs)
	require.Contains(t, errs, "Tunnels are off in this organization.")
}

// On such a server, public ports that are off leave no way: forward says so, and names no other command.
func TestForwardOldServerPortsOff(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.Change(func() { c.Old, c.PublicPorts = true, "off" })
	t.Cleanup(c.CloseAll)
	for _, target := range []string{strconv.Itoa(port), "3389", "22"} {
		_, errs, status := procyIn(nil, "forward", "--local", "0", "erp-gateway", target)
		require.Equal(t, 2, status, errs)
		require.Equal(t, "Error: This Procy server can't connect through a sign-in, and public ports are off in your organization. Ask an administrator.\n", errs)
		require.NotContains(t, strings.ToLower(errs), "ssh", "nothing about SSH: the device may be Windows")
	}
	_, _, tunnels := c.Counts()
	require.Equal(t, 3, tunnels, "one request each, never again")

	c.Change(func() { c.PublicPorts, c.RefusesServer = "", true })
	_, errs, status := procyIn(nil, "forward", "--local", "0", "erp-gateway", "8080")
	require.Equal(t, 2, status, errs)
	require.Equal(t, "Error: erp-gateway doesn't accept connections made by the Procy server (its [connections] accept_from_server setting).\n", errs)
}

// On a server before half-close, a plain connection (an old device) can't be half-closed: the server ignores procy's
// eof. When the local side ends its writing, the connection is ended both ways, as a port tunnel does, and nothing
// stays open after the local connection has closed.
func TestForwardPlainHalfCloseOldServer(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.AddDevice("p2", "old-box", "o1", false)
	c.Change(func() { c.NoHalfClose = true })
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "old-box", strconv.Itoa(port))
	r.lines(t, 2)
	before := goroutines()

	lc, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
	require.NoError(t, err)
	_, err = lc.Write([]byte("hi"))
	require.NoError(t, err)
	got := make([]byte, 2)
	_ = lc.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = io.ReadFull(lc, got)
	require.NoError(t, err)
	require.Equal(t, "hi", string(got))
	require.Equal(t, 1, c.OpenSockets())

	require.NoError(t, lc.(*net.TCPConn).CloseWrite())
	_, err = io.ReadAll(lc)
	require.NoError(t, err, "the local connection was ended")
	require.Eventually(t, func() bool { return c.OpenSockets() == 0 }, 5*time.Second, 10*time.Millisecond,
		"the websocket was closed")
	require.NoError(t, lc.Close())
	settled(t, before)

	// A local connection that closes at once without a byte ends it as well.
	lc, err = net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
	require.NoError(t, err)
	waitSockets(t, c, 2)
	require.NoError(t, lc.Close())
	require.Eventually(t, func() bool { return c.OpenSockets() == 0 }, 5*time.Second, 10*time.Millisecond)
	settled(t, before)
}

// A server that offers half-close: the local side's end reaches the target, and its answer comes back in full.
func TestForwardPlainHalfClose(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.AddDevice("p2", "old-box", "o1", false)
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "old-box", strconv.Itoa(port))
	r.lines(t, 2)
	before := goroutines()
	for _, size := range []int{64 << 10, 1 << 20} {
		talk(t, "127.0.0.1:"+strconv.Itoa(local), strings.Repeat("e", size))
	}
	require.Equal(t, 2, c.EOFs())
	require.Eventually(t, func() bool { return c.OpenSockets() == 0 }, 5*time.Second, 10*time.Millisecond)
	settled(t, before)
}

// A sign-in that can't open connections (a read-only token) is refused by the preflight: forward says nothing about
// being connected or encrypted, listens on nothing, and exits 2.
func TestForwardRefusedByPreflight(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.Change(func() { c.Refuse = "forbidden" })
	local := freePort(t)
	out, errs, status := procyIn(nil, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	require.Equal(t, 2, status, errs)
	require.Empty(t, out)
	require.NotContains(t, errs, "Connected")
	require.NotContains(t, errs, "Encrypted")
	require.NotContains(t, errs, "localhost:")
	_, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(local), time.Second)
	require.Error(t, err, "nothing listens")
	_, sockets, tunnels := c.Counts()
	require.Zero(t, sockets+tunnels)
}

// goroutines counts the goroutines that run, without those of an idle keep-alive connection of an HTTP client (its
// read and write loops): one stays in the pool until it times out, and a slow runner may open one at any time.
func goroutines() int {
	buf := make([]byte, 1<<20)
	n := 0
	for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if !strings.Contains(g, "net/http.(*persistConn)") {
			n++
		}
	}
	return n
}

// settled waits until no more goroutines run than before.
func settled(t *testing.T, before int) {
	t.Helper()
	for range 500 {
		if goroutines() <= before {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	buf := make([]byte, 1<<20)
	t.Fatalf("goroutines were left: %d, before %d\n%s", goroutines(), before, buf[:runtime.Stack(buf, true)])
}

// The open connections of a forward go on after the server stopped (resuming); nothing is said for a short pause.
func TestForwardResumes(t *testing.T) {
	_, c, _ := connectServer(t)
	useSession(t)
	c.Change(func() {
		c.Resume = true
		c.Devices["p1"].Resume = true
	})
	port := fakeserver.EchoServer(t)
	local := freePort(t)
	r := start(t, "forward", "--local", strconv.Itoa(local), "erp-gateway", strconv.Itoa(port))
	r.lines(t, 2)
	var locals []net.Conn
	for range 3 {
		lc, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lc.Close() })
		locals = append(locals, lc)
		_, err = lc.Write([]byte("x"))
		require.NoError(t, err)
		_, err = io.ReadFull(lc, make([]byte, 1))
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return c.Resumable() == 3 }, 5*time.Second, 10*time.Millisecond)
	c.PauseAll("server_stopping")
	for _, lc := range locals {
		_, err := lc.Write([]byte("after"))
		require.NoError(t, err)
		b := make([]byte, 5)
		_ = lc.SetReadDeadline(time.Now().Add(10 * time.Second))
		_, err = io.ReadFull(lc, b)
		require.NoError(t, err)
		require.Equal(t, "after", string(b))
	}
	require.Equal(t, 3, c.ResumeCount())
	require.NotContains(t, r.err.String(), "lost")
	require.NotContains(t, r.err.String(), "paused")
}
