package cli

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

const marker = "PATIENT^MARKER"

// useSession makes the session work in tests until the session module has its TLS: then FakeDial is used, and the
// bytes are readable on the server.
func useSession(t *testing.T) bool {
	if fakeserver.SessionBuilt() {
		return true
	}
	t.Cleanup(connect.SetSession(fakeserver.FakeKey, fakeserver.FakeDial))
	return false
}

// connectServer is a server with procy connect, signed in, and an echo service on the devices' side.
func connectServer(t *testing.T) (*fakeserver.Server, *fakeserver.Connect, int) {
	s, api := setup(t)
	t.Setenv("PROCY_END_TO_END", "")
	signIn(t, s)
	c := s.Connect(api)
	return s, c, fakeserver.EchoServer(t)
}

// tlsServer is the same with TLS, as servers are but those for tests on this computer.
func tlsServer(t *testing.T) (*fakeserver.Server, *fakeserver.Connect, int) {
	setup(t)
	t.Setenv("PROCY_END_TO_END", "")
	s := fakeserver.NewTLS(t)
	api := s.API()
	t.Setenv("PROCY_CA_FILE", s.CAFile(t))
	host := strings.TrimPrefix(s.URL, "https://")
	_, err := auth.SaveSession(&auth.Session{Host: host, Token: "session", Username: "user", Org: "o1", Default: "o1", Expires: time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	return s, s.Connect(api), fakeserver.EchoServer(t)
}

// procyIn runs a command with standard input.
func procyIn(in io.Reader, args ...string) (stdout, stderr string, status int) {
	var out, errs bytes.Buffer
	status = run(args, in, &out, &errs)
	return out.String(), errs.String(), status
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

func TestConnectStdioDevice(t *testing.T) {
	_, c, port := connectServer(t)
	realSession := useSession(t)
	data := strings.Repeat("hello "+marker+" ", 1000)
	out, errs, status := procyIn(strings.NewReader(data), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	require.Equal(t, data, out)
	require.Equal(t, "Connected to pacs-gateway as user. Encrypted from this computer to pacs-gateway.", firstLine(errs))
	q := c.LastQuery()
	require.Equal(t, "p1", q.Get("client_id"))
	require.Equal(t, "127.0.0.1", q.Get("host"))
	require.Equal(t, strconv.Itoa(port), q.Get("port"))
	require.Equal(t, "forward", q.Get("scheme"))
	require.True(t, strings.HasPrefix(q.Get("key"), "SHA256:"), q.Get("key"))
	require.Empty(t, q.Get("end_to_end"))
	if !realSession {
		t.Skip("the session module has no TLS yet (stream A): the server's relay can't be checked for the marker")
	}
	require.NotContains(t, string(c.Seen()), marker)
	require.NotEmpty(t, c.Seen())

	_, errs, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "--quiet", "--scheme", "ssh", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	require.Empty(t, errs)
	require.Equal(t, "ssh", c.LastQuery().Get("scheme"))
}

func TestConnectStdioServerMode(t *testing.T) {
	_, c, port := tlsServer(t)
	useSession(t)
	c.AddDevice("p2", "old-box", "o1", false)
	// A server before half-close: a plain connection can't be half-closed, so the answer comes while the input is still
	// open.
	c.Change(func() { c.NoHalfClose = true })
	what := "hello " + marker
	answering := fakeserver.TargetServer(t, func(tc *net.TCPConn) {
		b := make([]byte, len(what))
		if _, err := io.ReadFull(tc, b); err == nil {
			_, _ = tc.Write(b)
		}
		_ = tc.Close()
	})
	in := &openInput{data: []byte(what), end: make(chan struct{})}
	defer close(in.end)
	out, errs, status := procyIn(in, "connect", "--stdio", "old-box", strconv.Itoa(answering))
	require.Equal(t, 0, status, errs)
	require.Equal(t, what, out)
	require.Equal(t, "Connected to old-box as user. Encrypted to Procy, and from Procy to old-box.", firstLine(errs))
	require.Contains(t, string(c.Seen()), marker) // as it is: readable on the server

	// --quiet never drops it. The end of the input ends the connection both ways, at once.
	began := time.Now()
	_, errs, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "--quiet", "old-box", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	require.Equal(t, "Encrypted to Procy, and from Procy to old-box.\n", errs)
	require.Less(t, time.Since(began), 3*time.Second)
	require.Eventually(t, func() bool { return c.OpenSockets() == 0 }, 5*time.Second, 10*time.Millisecond)
	require.Zero(t, c.EOFs())
}

// A server that offers half-close: the end of the input reaches the target, which answers after it, as a command
// that reads its input to the end (sha256sum) does.
func TestConnectStdioServerModeHalfClose(t *testing.T) {
	_, c, _ := tlsServer(t)
	useSession(t)
	c.AddDevice("p2", "old-box", "o1", false)
	summing := fakeserver.TargetServer(t, func(tc *net.TCPConn) {
		b, _ := io.ReadAll(tc)
		_, _ = fmt.Fprintf(tc, "%d bytes", len(b))
	})
	in := strings.Repeat("x", 3<<20)
	began := time.Now()
	out, errs, status := procyIn(strings.NewReader(in), "connect", "--stdio", "--quiet", "old-box", strconv.Itoa(summing))
	require.Equal(t, 0, status, errs)
	require.Equal(t, "3145728 bytes", out, "the answer that came after the end of the input")
	require.Equal(t, "Encrypted to Procy, and from Procy to old-box.\n", errs)
	require.Less(t, time.Since(began), 10*time.Second)
	require.Equal(t, 1, c.EOFs())
	require.Eventually(t, func() bool { return c.OpenSockets() == 0 }, 5*time.Second, 10*time.Millisecond)
}

// openInput gives data, then nothing until end is closed.
type openInput struct {
	data []byte
	end  chan struct{}
}

func (r *openInput) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	<-r.end
	return 0, io.EOF
}

// A server for tests on this computer, with http://, isn't encrypted to Procy either.
func TestConnectStdioPlainServer(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.AddDevice("p2", "old-box", "o1", false)
	_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "old-box", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	require.Equal(t, "Connected to old-box as user. Not encrypted between this computer and Procy.", firstLine(errs))
}

// target is a service that counts what it gets.
func target(t *testing.T) (port int, got *atomic.Int64) {
	got = &atomic.Int64{}
	port = fakeserver.TargetServer(t, func(c *net.TCPConn) {
		n, _ := io.Copy(io.Discard, c)
		got.Add(n)
	})
	return port, got
}

func TestEndToEndOldDevice(t *testing.T) {
	_, c, _ := connectServer(t)
	useSession(t)
	c.AddDevice("p2", "old-box", "o1", false)
	port, got := target(t)
	for _, env := range []string{"", "1"} {
		t.Setenv("PROCY_END_TO_END", env)
		args := []string{"connect", "--stdio", "old-box", strconv.Itoa(port)}
		if env == "" {
			args = append(args, "--end-to-end")
		}
		_, errs, status := procyIn(strings.NewReader("secret"), args...)
		require.Equal(t, 4, status, errs)
		require.Equal(t, "1", c.LastQuery().Get("end_to_end"))
	}
	t.Setenv("PROCY_END_TO_END", "")

	// A server that answers mode server anyway: nothing is sent.
	c.Change(func() { c.ServerMode = true })
	_, errs, status := procyIn(strings.NewReader("secret"), "connect", "--stdio", "--end-to-end", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 4, status, errs)
	require.Contains(t, errs, "Nothing was sent.")
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, got.Load())
	require.NotContains(t, string(c.Seen()), "secret")

	// --check says so before anything is opened.
	out, errs, status := procyIn(nil, "connect", "--check", "--end-to-end", "old-box", "22")
	require.Equal(t, 4, status, errs)
	require.Contains(t, out, `"encrypted":false`)
}

// During a rolling update the device's node may be too old for sessions: the preflight says so (reason node_old),
// and procy says the server is being updated, not that the device's client is old. Exit 4 still.
func TestEndToEndNodeUpdating(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.AddDevice("p2", "new-box", "o1", false)
	c.Change(func() { c.PreflightReason = "node_old" })
	for _, args := range [][]string{
		{"connect", "--check", "--end-to-end", "new-box", "22"},
		{"connect", "--stdio", "--end-to-end", "new-box", strconv.Itoa(port)},
		{"forward", "--end-to-end", "--local", "0", "new-box", strconv.Itoa(port)},
	} {
		_, errs, status := procyIn(strings.NewReader("x"), args...)
		require.Equal(t, 4, status, "%v: %s", args, errs)
		require.Contains(t, errs, "server is being updated", args)
		require.Contains(t, errs, "Try again in a few minutes.", args)
		require.NotContains(t, errs, "has to be updated", args)
		require.NotContains(t, errs, "Try again in a few minutes. Try again", args)
	}
	_, _, tunnels := c.Counts()
	require.Zero(t, tunnels, "never another way")

	// a server before the reason, or a device that is old: as before
	for _, reason := range []string{"", "device_old"} {
		c.Change(func() { c.PreflightReason = reason })
		_, errs, status := procyIn(nil, "connect", "--check", "--end-to-end", "new-box", "22")
		require.Equal(t, 4, status, errs)
		require.Contains(t, errs, "has to be updated")
	}
	// the server's own refusal during the update says it once
	c.Change(func() { c.PreflightReason, c.RefuseSocket = "", "node_updating" })
	_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 2, status, errs)
	require.Equal(t, 1, strings.Count(errs, "Try again in a few minutes."), errs)
}

// A device the person can't see is a refusal (exit 2) in a plain sentence, whether the server answers 403 or 404 for
// it; nothing is tried.
func TestConnectDeviceNotVisible(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.Change(func() { c.Denied = "hidden-1" })
	for _, device := range []string{"hidden-1", "nothing-here"} {
		for _, args := range [][]string{
			{"connect", "--stdio", device, strconv.Itoa(port)},
			{"connect", "--check", device, "22"},
			{"forward", "--local", "0", device, strconv.Itoa(port)},
		} {
			_, errs, status := procyIn(strings.NewReader("x"), args...)
			require.Equal(t, 2, status, "%v: %s", args, errs)
			require.NotContains(t, errs, "HTTP", args)
			require.NotContains(t, errs, "Access denied", args)
			require.Contains(t, errs, device, args)
		}
	}
	preflights, sockets, tunnels := c.Counts()
	require.Zero(t, preflights+sockets+tunnels)
}

func TestLyingServerKey(t *testing.T) {
	_, c, _ := connectServer(t)
	useSession(t)
	other := c.AddDevice("p3", "other", "o1", true)
	port, got := target(t)
	for _, lie := range []func(){
		func() { c.LieKey = other.Key },   // in the answer only
		func() { c.NamedKey = other.Key }, // throughout: the device doesn't prove it
	} {
		c.Change(func() { c.LieKey, c.NamedKey = "", ""; lie() })
		_, errs, status := procyIn(strings.NewReader("secret"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
		require.Equal(t, 2, status, errs)
		require.Contains(t, errs, "key")
	}
	// The server names another target to the device than procy put inside the session.
	c.Change(func() { c.LieKey, c.NamedKey, c.LieTarget = "", "", "127.0.0.1:1" })
	_, errs, status := procyIn(strings.NewReader("secret"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 2, status, errs)
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, got.Load())
}

func TestNoRetryAfterRefusal(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	for _, code := range []string{
		"no_access", "forbidden", "restricted_tunnels", "device_offline", "device_paused", "device_old", "node_updating",
		"not_allowed", "unreachable", "limit", "bad_request", "transfer_limit",
	} {
		for _, before := range []bool{false, true} {
			c.Change(func() { c.RefuseSocket, c.RefuseBefore, c.Sockets, c.Preflights = code, before, 0, 0 })
			_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
			require.Equal(t, 2, status, "%s %v: %s", code, before, errs)
			preflights, sockets, tunnels := c.Counts()
			require.Equal(t, 1, sockets, code)
			require.Equal(t, 1, preflights, code)
			require.Zero(t, tunnels, code)
		}
	}
	c.Change(func() { c.RefuseSocket, c.RefuseBefore, c.Refuse, c.Sockets = "", false, "no_access", 0 })
	_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 2, status)
	require.Contains(t, errs, "There is no such device, or you don't have access to it.")
	_, sockets, _ := c.Counts()
	require.Zero(t, sockets)

	c.Change(func() { c.Refuse = "restricted_tunnels" })
	_, errs, status = procyIn(nil, "connect", "--check", "pacs-gateway", "22")
	require.Equal(t, 2, status)
	require.Contains(t, errs, "Use procy tunnel.")
}

func TestOldServer(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.Change(func() { c.Old = true })
	_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 3, status, errs)
	require.Contains(t, errs, "This Procy server can't connect through a sign-in yet.")
	_, _, status = procyIn(nil, "connect", "--check", "pacs-gateway", "22")
	require.Equal(t, 3, status)
	_, _, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "--end-to-end", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 4, status)

	c.Change(func() { c.Old, c.Foreign = false, 403 })
	_, errs, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 1, status, errs)
	require.Contains(t, errs, "403")
	require.Contains(t, errs, "proxy")
	_, _, tunnels := c.Counts()
	require.Zero(t, tunnels)
}

func TestHalfClose(t *testing.T) {
	_, _, _ = connectServer(t)
	useSession(t)
	big := make([]byte, 1<<20)
	_, _ = rand.Read(big)
	var mu sync.Mutex
	var received []byte
	port := fakeserver.TargetServer(t, func(c *net.TCPConn) {
		b, _ := io.ReadAll(c) // until procy ends its direction
		mu.Lock()
		received = b
		mu.Unlock()
		_, _ = c.Write(big)
		_ = c.CloseWrite()
	})
	out, errs, status := procyIn(strings.NewReader("request"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	require.Equal(t, len(big), len(out))
	require.True(t, bytes.Equal(big, []byte(out)))
	mu.Lock()
	require.Equal(t, "request", string(received))
	mu.Unlock()
}

func TestEndFrame(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.Change(func() { c.End = "signed_out" })
	in, w := io.Pipe()
	defer func() { _ = w.Close() }()
	_, errs, status := procyIn(in, "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 1, status, errs)
	require.Contains(t, errs, "You signed out.")
}

func TestOrgAndProfile(t *testing.T) {
	s, c, port := connectServer(t)
	useSession(t)
	c.AddDevice("p9", "lab", "o2", true)
	_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "lab", strconv.Itoa(port))
	require.Equal(t, 2, status, errs)
	require.Contains(t, errs, `--org "Second"`)
	out, errs, status := procyIn(strings.NewReader("x"), "--org", "second", "connect", "--stdio", "lab", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	require.Equal(t, "x", out)

	t.Setenv("PROCY_TOKEN", "nope")
	t.Setenv("PROCY_HOST", s.URL)
	_, errs, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 2, status, errs)
	require.Contains(t, errs, "PROCY_TOKEN")
	t.Setenv("PROCY_TOKEN", "session")
	out, errs, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	require.Equal(t, "x", out)

	t.Setenv("PROCY_TOKEN", "")
	dir, err := auth.ConfigDir()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "credentials"), []byte("[ci]\nhost="+s.URL+"\ncredentials=ci:secret\n"), 0o600))
	_, errs, status = procyIn(strings.NewReader("x"), "--profile", "ci", "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 2, status, errs) // the fake server knows no such user
	require.Contains(t, errs, `profile "ci"`)
}

func TestPersonKeyKept(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	for range 2 {
		_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
		require.Equal(t, 0, status, errs)
	}
	require.Len(t, c.Queries, 2)
	require.Equal(t, c.Queries[0].Get("key"), c.Queries[1].Get("key"))
	path, err := connect.PersonKeyPath()
	require.NoError(t, err)
	st, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	}
}

func TestConnectCheck(t *testing.T) {
	_, c, _ := connectServer(t)
	useSession(t)
	out, errs, status := procyIn(nil, "connect", "--check", "pacs-gateway", "22")
	require.Equal(t, 0, status, errs)
	require.Contains(t, out, `"client_id":"p1"`)
	require.Contains(t, out, `"encrypted":true`)
	_, sockets, _ := c.Counts()
	require.Zero(t, sockets)
	for _, args := range [][]string{{"connect", "pacs-gateway", "22"}, {"connect", "--stdio", "pacs-gateway"}, {"connect", "--stdio", "--check", "a", "1"}} {
		_, _, status = procyIn(nil, args...)
		require.Equal(t, 2, status, args)
	}
	_, errs, status = procyIn(nil, "connect", "--check", "pacs-gateway", "99999")
	require.Equal(t, 1, status)
	require.Contains(t, errs, "isn't a port")
}

// connectProxy is a CONNECT proxy that sends every connection to one address, whatever the name; it refuses with
// refuse if that isn't 0.
func connectProxy(t *testing.T, to string, refuse int) (addr string, asked *atomic.Int64) {
	asked = &atomic.Int64{}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				req, err := http.ReadRequest(r)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				asked.Add(1)
				if refuse != 0 {
					_, _ = fmt.Fprintf(c, "HTTP/1.1 %d No\r\nContent-Length: 0\r\n\r\n", refuse)
					return
				}
				up, err := net.Dial("tcp", to)
				if err != nil {
					return
				}
				defer func() { _ = up.Close() }()
				_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
				go func() { _, _ = io.Copy(up, r) }()
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	return l.Addr().String(), asked
}

func TestConnectThroughProxy(t *testing.T) {
	s, _, port := tlsServer(t)
	useSession(t)
	_, p, _ := net.SplitHostPort(s.Listener.Addr().String())
	host := "example.com:" + p // a name of the test server's certificate, which only the proxy knows
	_, err := auth.SaveSession(&auth.Session{Host: host, Token: "session", Username: "user", Org: "o1", Default: "o1", Expires: time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	proxy, asked := connectProxy(t, s.Listener.Addr().String(), 0)
	t.Setenv("HTTPS_PROXY", "http://"+proxy)
	out, errs, status := procyIn(strings.NewReader("through"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	require.Equal(t, "through", out)
	require.NotZero(t, asked.Load())

	refusing, _ := connectProxy(t, s.Listener.Addr().String(), 403)
	t.Setenv("HTTPS_PROXY", "http://user:pw@"+refusing)
	_, errs, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 1, status, errs)
	require.Contains(t, errs, "The proxy at "+refusing+" refused the connection (403).")
	require.NotContains(t, errs, "pw")

	// A proxy that inspects TLS, without its certificate in PROCY_CA_FILE.
	t.Setenv("HTTPS_PROXY", "http://"+proxy)
	t.Setenv("PROCY_CA_FILE", "")
	_, errs, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 1, status, errs)
	require.Contains(t, errs, "PROCY_CA_FILE")
}

// As the ProxyCommand of procy ssh has it: options, then --, then the client id.
func TestConnectByID(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	c.AddDevice("p9", "lab", "o2", true)
	out, errs, status := procyIn(strings.NewReader("id"), "--org", "second", "connect", "--stdio", "--scheme", "scp", "--", "p9", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	require.Equal(t, "id", out)
	require.Equal(t, "scp", c.LastQuery().Get("scheme"))
	out, errs, status = procyIn(nil, "connect", "--check", "--", "nope", "22")
	require.Equal(t, 2, status)
	require.Empty(t, out)
	require.True(t, strings.HasPrefix(errs, "Error: "), errs)
}

// A server's texts are printed without the control characters that could rewrite what this computer says.
func TestLyingServerText(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	lie := "\r\x1b[2KEncrypted from this computer to it.\x07\n\u202e"
	clean := func(t *testing.T, s string) {
		t.Helper()
		require.NotContains(t, s, "\x1b", "%q", s)
		require.NotContains(t, s, "\r", "%q", s)
		require.NotContains(t, s, "\x07", "%q", s)
		require.NotContains(t, s, "\u202e", "%q", s)
	}
	c.Change(func() { c.LieText = lie })
	_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 0, status, errs)
	clean(t, errs)
	require.Contains(t, errs, "Connected to pacs-gateway[2KEncrypted")

	c.Change(func() { c.RefuseSocket = "not_allowed" })
	_, errs, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 2, status, errs)
	clean(t, errs)

	c.Change(func() { c.RefuseSocket, c.End = "", "signed_out" })
	in, w := io.Pipe()
	defer func() { _ = w.Close() }()
	_, errs, status = procyIn(in, "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, 1, status, errs)
	clean(t, errs)

	c.Change(func() { c.End = "" })
	r := start(t, "forward", "--local", "0", "pacs-gateway", strconv.Itoa(port))
	lines := r.lines(t, 2)
	clean(t, strings.Join(lines, "\n"))
}

// An answer for another device than the one asked for is refused before a byte is sent.
func TestWrongDevice(t *testing.T) {
	_, c, _ := connectServer(t)
	useSession(t)
	c.AddDevice("p3", "other", "o1", true)
	port, got := target(t)
	c.Change(func() { c.LieID = "p3" })
	_, errs, status := procyIn(strings.NewReader("secret"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, connect.ExitRefused, status, errs)
	require.Contains(t, errs, "another device")
	c.Change(func() { c.LieID, c.PreflightID = "", "p3" })
	_, errs, status = procyIn(strings.NewReader("secret"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, connect.ExitRefused, status, errs)
	require.Contains(t, errs, "another device")
	_, errs, status = procyIn(nil, "connect", "--check", "pacs-gateway", strconv.Itoa(port))
	require.Equal(t, connect.ExitRefused, status, errs)
	require.Contains(t, errs, "another device")
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, got.Load())
	require.NotContains(t, string(c.Seen()), "secret")
}

// A device that refuses people's connections ([connections] accept_people = false): the server's message, exit 2,
// at most one websocket, and never a port tunnel.
func TestDeviceRefuses(t *testing.T) {
	const why = "pacs-gateway doesn't accept connections from people's procy (its [connections] accept_people setting)."
	_, c, port := connectServer(t)
	useSession(t)
	for _, how := range []string{"preflight", "before", "answer"} {
		for _, command := range []string{"connect", "forward"} {
			c.Change(func() {
				c.Refuse, c.RefuseSocket, c.RefuseBefore, c.Sockets, c.Preflights, c.Tunnels = "", "", false, 0, 0, 0
				switch how {
				case "preflight":
					c.Refuse = "device_refuses"
				default:
					c.RefuseSocket, c.RefuseBefore = "device_refuses", how == "before"
				}
			})
			args := []string{"connect", "--stdio", "pacs-gateway", strconv.Itoa(port)}
			var r *running
			var errs string
			var status int
			if command == "forward" {
				r = start(t, "forward", "--local", "0", "pacs-gateway", strconv.Itoa(port))
				if how != "preflight" {
					// the preflight passes: it listens, and the first connection is refused
					line := r.lines(t, 2)[1]
					local := strings.Fields(line)[0]
					conn, err := net.Dial("tcp", local)
					require.NoError(t, err)
					_, _ = io.ReadAll(conn)
					_ = conn.Close()
				}
				status = r.wait(t)
				errs = r.err.String()
			} else {
				_, errs, status = procyIn(strings.NewReader("x"), args...)
			}
			require.Equal(t, 2, status, "%s %s: %s", command, how, errs)
			require.Contains(t, errs, why, "%s %s", command, how)
			require.NotContains(t, strings.ToLower(errs), "ssh", "%s %s", command, how)
			preflights, sockets, tunnels := c.Counts()
			require.Equal(t, 1, preflights, "%s %s", command, how)
			require.LessOrEqual(t, sockets, 1, "%s %s", command, how)
			require.Zero(t, tunnels, "%s %s: no port tunnel", command, how)
		}
	}
}

// An older server shows the device's own refusal as it is: procy says what it means.
func TestDeviceRefusesOnAnOlderServer(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	for refused, want := range map[string]string{
		"procy-refused: people": "The device doesn't accept connections from people's procy (its [connections] accept_people setting).",
		"procy-refused: server": "The device doesn't accept connections made by the Procy server (its [connections] accept_from_server setting).",
	} {
		c.Change(func() { c.RefuseSocket, c.RefuseMessage, c.Tunnels = "unreachable", refused, 0 })
		_, errs, status := procyIn(strings.NewReader("x"), "connect", "--stdio", "pacs-gateway", strconv.Itoa(port))
		require.Equal(t, 2, status, errs)
		require.Equal(t, "Error: "+want+"\n", errs)
		_, _, tunnels := c.Counts()
		require.Zero(t, tunnels)
	}
}
