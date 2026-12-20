package netcfg

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// clean empties the proxy settings of the environment.
func clean(t *testing.T) {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "PROCY_CA_FILE",
		"ALL_PROXY", "all_proxy", "CURL_CA_BUNDLE"} {
		t.Setenv(name, "")
	}
	old := system
	system = func() systemProxy { return systemProxy{} }
	t.Cleanup(func() { system = old })
}

// server is a Procy server over TLS with a websocket echo at /ws and "pong" at /ping. Its certificate is for
// example.com, which only the test proxy and netDial know where to find.
func server(t *testing.T) (*httptest.Server, string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "pong") })
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		for {
			kind, b, err := c.ReadMessage()
			if err != nil {
				return
			}
			_ = c.WriteMessage(kind, b)
		}
	})
	s := httptest.NewTLSServer(mux)
	t.Cleanup(s.Close)
	_, port, _ := net.SplitHostPort(s.Listener.Addr().String())
	return s, "example.com:" + port
}

// caFile writes certificates as PEM and returns the file.
func caFile(t *testing.T, certs ...*x509.Certificate) string {
	var b strings.Builder
	for _, c := range certs {
		_ = pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o600))
	return path
}

// proxy is a CONNECT proxy for tests. It sends every connection to the address of the server, whatever the name.
type proxy struct {
	*httptest.Server
	mu      sync.Mutex
	asked   []string // CONNECT targets
	auth    []string // Proxy-Authorization
	refuse  int      // answer this status to CONNECT
	inspect *tls.Config
}

func newProxy(t *testing.T, to string) *proxy {
	p := &proxy{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.asked = append(p.asked, r.Host)
		p.auth = append(p.auth, r.Header.Get("Proxy-Authorization"))
		refuse, inspect := p.refuse, p.inspect
		p.mu.Unlock()
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		if refuse != 0 {
			http.Error(w, "no", refuse)
			return
		}
		up, err := net.Dial("tcp", to)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		c, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		var down net.Conn = &buffered{Conn: c, r: buf.Reader}
		if inspect != nil { // as a TLS-inspecting proxy does: its own certificate to the client, the server's to it
			in := tls.Server(down, inspect)
			if in.Handshake() != nil {
				_ = c.Close()
				_ = up.Close()
				return
			}
			down = in
			up = tls.Client(up, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // G402: the proxy of a test
		}
		go func() { _, _ = io.Copy(up, down); _ = up.Close() }()
		_, _ = io.Copy(down, up)
		_ = down.Close()
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *proxy) seen() (asked, auth []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.asked...), append([]string(nil), p.auth...)
}

// inspecting makes a CA and a certificate of it for example.com, as a proxy that inspects TLS has them.
func inspecting(t *testing.T) (*tls.Config, *x509.Certificate) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Inspecting proxy CA"}, IsCA: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), DNSNames: []string{"example.com"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	require.NoError(t, err)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}, ca
}

func get(t *testing.T, host string) (string, error) {
	c, err := Client()
	if err != nil {
		return "", err
	}
	res, err := c.Get("https://" + host + "/ping")
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return string(b), nil
}

func echo(t *testing.T, host string) error {
	d, err := Dialer()
	if err != nil {
		return err
	}
	c, _, err := d.DialContext(t.Context(), "wss://"+host+"/ws", nil)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	require.NoError(t, c.WriteMessage(websocket.BinaryMessage, []byte("hello")))
	_, b, err := c.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "hello", string(b))
	return nil
}

func TestThroughProxy(t *testing.T) {
	clean(t)
	s, host := server(t)
	p := newProxy(t, s.Listener.Addr().String())
	t.Setenv("PROCY_CA_FILE", caFile(t, s.Certificate()))
	t.Setenv("HTTPS_PROXY", "http://user:s3cret@"+p.Listener.Addr().String())
	got, err := get(t, host)
	require.NoError(t, err)
	require.Equal(t, "pong", got)
	require.NoError(t, echo(t, host))
	asked, auth := p.seen()
	require.Equal(t, []string{host, host}, asked)
	require.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte("user:s3cret")), auth[0])

	// lower case, and without a scheme
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", p.Listener.Addr().String())
	require.NoError(t, echo(t, host))
	asked, _ = p.seen()
	require.Len(t, asked, 3)
}

func TestNoProxy(t *testing.T) {
	clean(t)
	s, host := server(t)
	p := newProxy(t, s.Listener.Addr().String())
	t.Setenv("PROCY_CA_FILE", caFile(t, s.Certificate()))
	t.Setenv("HTTPS_PROXY", p.Listener.Addr().String())
	direct := 0
	old := netDial
	netDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasPrefix(addr, "example.com:") {
			direct++
			addr = s.Listener.Addr().String()
		}
		return old(ctx, network, addr)
	}
	t.Cleanup(func() { netDial = old })
	for _, no := range []string{"example.com", ".com", "*", "other.org, EXAMPLE.com"} {
		t.Setenv("NO_PROXY", no)
		require.NoError(t, echo(t, host), no)
	}
	require.Equal(t, 4, direct)
	asked, _ := p.seen()
	require.Empty(t, asked)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "sub.example.com,.example.com")
	require.NoError(t, echo(t, host))
	asked, _ = p.seen()
	require.Len(t, asked, 1)
}

func TestProxyChoice(t *testing.T) {
	clean(t)
	t.Setenv("HTTPS_PROXY", "http://secure:3128")
	t.Setenv("HTTP_PROXY", "http://plain:3128")
	t.Setenv("NO_PROXY", "10.0.0.0/8,skip.example:8443,.inner")
	for target, want := range map[string]string{
		"https://procy.example": "secure:3128", "wss://procy.example": "secure:3128", "http://procy.example": "plain:3128",
		"ws://procy.example": "plain:3128", "https://localhost:443": "", "https://127.0.0.1": "", "https://[::1]:8443": "",
		"https://10.1.2.3": "", "https://11.1.2.3": "secure:3128", "https://skip.example:8443": "", "https://skip.example": "secure:3128",
		"https://a.inner": "", "https://inner": "secure:3128",
	} {
		u, err := url.Parse(target)
		require.NoError(t, err)
		p, err := ProxyFor(u)
		require.NoError(t, err)
		got := ""
		if p != nil {
			got = p.Host
		}
		require.Equal(t, want, got, target)
	}
	t.Setenv("HTTPS_PROXY", "socks4://x:1080")
	_, err := ProxyFor(&url.URL{Scheme: "https", Host: "procy.example"})
	require.ErrorContains(t, err, "HTTPS_PROXY: procy can use http, https, socks5 and socks5h proxies, not socks4")
	var setting *SettingError
	require.ErrorAs(t, err, &setting)
	req := httptest.NewRequest(http.MethodGet, "http://procy.example/", nil)
	got, err := Proxy()(req)
	require.NoError(t, err)
	require.Equal(t, "plain:3128", got.Host)
}

func TestInspectingProxy(t *testing.T) {
	clean(t)
	s, host := server(t)
	p := newProxy(t, s.Listener.Addr().String())
	cfg, ca := inspecting(t)
	p.inspect = cfg
	t.Setenv("HTTPS_PROXY", p.Listener.Addr().String())
	_, err := get(t, host)
	require.ErrorContains(t, err, "PROCY_CA_FILE")
	err = echo(t, host)
	require.ErrorContains(t, err, "PROCY_CA_FILE")
	require.ErrorContains(t, err, "example.com")

	t.Setenv("PROCY_CA_FILE", caFile(t, ca))
	got, err := get(t, host)
	require.NoError(t, err)
	require.Equal(t, "pong", got)
	require.NoError(t, echo(t, host))
}

func TestProxyRefuses(t *testing.T) {
	clean(t)
	s, host := server(t)
	p := newProxy(t, s.Listener.Addr().String())
	p.refuse = http.StatusForbidden
	t.Setenv("PROCY_CA_FILE", caFile(t, s.Certificate()))
	t.Setenv("HTTPS_PROXY", "http://user:s3cret@"+p.Listener.Addr().String())
	for _, err := range []error{echo(t, host), func() error { _, err := get(t, host); return err }()} {
		require.ErrorContains(t, err, "The proxy at "+p.Listener.Addr().String()+" refused the connection (403).")
		require.NotContains(t, err.Error(), "s3cret")
		var pe *ProxyError
		require.ErrorAs(t, err, &pe)
	}
}

func TestCAFile(t *testing.T) {
	clean(t)
	t.Setenv("PROCY_CA_FILE", filepath.Join(t.TempDir(), "none.pem"))
	_, err := TLS()
	require.ErrorContains(t, err, "PROCY_CA_FILE")
	empty := filepath.Join(t.TempDir(), "empty.pem")
	require.NoError(t, os.WriteFile(empty, []byte("nothing"), 0o600))
	t.Setenv("PROCY_CA_FILE", empty)
	_, err = TLS()
	require.ErrorContains(t, err, "no certificate")
	_, ca := inspecting(t)
	_, other := inspecting(t)
	t.Setenv("PROCY_CA_FILE", caFile(t, ca, other))
	c, err := TLS()
	require.NoError(t, err)
	require.Equal(t, uint16(tls.VersionTLS12), c.MinVersion)
}

// Internet Options of Windows, as the registry has them.
func TestWindowsProxySettings(t *testing.T) {
	for _, c := range []struct {
		server, override, target, want string
	}{
		{"proxy:8080", "", "https://procy.example", "proxy:8080"},
		{"proxy:8080", "", "http://procy.example", "proxy:8080"},
		{"http=a:1;https=b:2", "", "https://procy.example", "b:2"},
		{"http=a:1;https=b:2", "", "ws://procy.example", "a:1"},
		{"http=a:1", "", "https://procy.example", ""},
		{"https=http://b:2", "", "wss://procy.example", "b:2"},
		{"proxy:8080", "*.example;<local>", "https://procy.example", ""},
		{"proxy:8080", "*.example;<local>", "https://procy.other", "proxy:8080"},
		{"proxy:8080", "<local>", "https://intranet", ""},
		{"proxy:8080", "10.*", "https://10.0.0.5", ""},
		{"socks=s:1080", "", "https://procy.example", ""},
	} {
		sp := parseSystem(true, c.server, c.override, "")
		u, _ := url.Parse(c.target)
		got := ""
		if p := sp.proxyFor(u); p != nil {
			got = p.Host
		}
		require.Equal(t, c.want, got, "%+v", c)
	}
	require.Nil(t, parseSystem(false, "proxy:8080", "", "").proxyFor(&url.URL{Scheme: "https", Host: "a"}))

	clean(t)
	system = func() systemProxy { return parseSystem(true, "https=b:2", "", "") }
	p, err := ProxyFor(&url.URL{Scheme: "wss", Host: "procy.example"})
	require.NoError(t, err)
	require.Equal(t, "b:2", p.Host)
	t.Setenv("HTTPS_PROXY", "env:1")
	p, err = ProxyFor(&url.URL{Scheme: "wss", Host: "procy.example"})
	require.NoError(t, err)
	require.Equal(t, "env:1", p.Host)
}

// A PAC script isn't read; a failing connection says so.
func TestPACIsNamed(t *testing.T) {
	clean(t)
	system = func() systemProxy { return parseSystem(false, "", "", "http://wpad/proxy.pac") }
	old := netDial
	netDial = func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}
	}
	t.Cleanup(func() { netDial = old })
	err := echo(t, "procy.example:443")
	require.ErrorContains(t, err, "PAC")
	require.ErrorContains(t, err, "HTTPS_PROXY")
}

func TestIPv4(t *testing.T) {
	clean(t)
	var got []string
	old := netDial
	netDial = func(_ context.Context, network, _ string) (net.Conn, error) {
		got = append(got, network)
		return nil, errors.New("no")
	}
	t.Cleanup(func() { netDial = old })
	_, _ = dial(t.Context(), "http", "procy.example:80")
	_, _ = dial(IPv4(t.Context()), "http", "procy.example:80")
	require.Equal(t, []string{"tcp", "tcp4"}, got)
}
