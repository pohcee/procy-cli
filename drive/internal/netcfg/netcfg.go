// Package netcfg is how procy reaches the Procy server: through the proxy of HTTPS_PROXY, HTTP_PROXY, ALL_PROXY and NO_PROXY
// (or, on Windows, the static proxy of Internet Options), trusting the system's certificates and those of
// PROCY_CA_FILE, as a proxy that inspects HTTPS needs.
package netcfg

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	dialTimeout      = 30 * time.Second
	handshakeTimeout = 30 * time.Second
	keepAlive        = 30 * time.Second
)

// netDial makes a TCP connection; tests replace it.
var netDial = (&net.Dialer{Timeout: dialTimeout, KeepAlive: keepAlive}).DialContext

type ipv4Key struct{}

// IPv4 makes the connections dialled with this context use IPv4 only (when not through a proxy).
func IPv4(ctx context.Context) context.Context { return context.WithValue(ctx, ipv4Key{}, true) }

func network(ctx context.Context) string {
	if v, _ := ctx.Value(ipv4Key{}).(bool); v {
		return "tcp4"
	}
	return "tcp"
}

// SettingError is a setting of this computer that can't be used. Trying again doesn't help.
type SettingError struct{ Err error }

func (e *SettingError) Error() string { return e.Err.Error() }
func (e *SettingError) Unwrap() error { return e.Err }

func badSetting(format string, args ...any) error { return &SettingError{fmt.Errorf(format, args...)} }

// TLS returns the TLS settings for the Procy server: TLS 1.2 or later, the system's certificates, and those of the
// PEM file PROCY_CA_FILE, or else of CURL_CA_BUNDLE, which people set for the commands when those used curl.
func TLS() (*tls.Config, error) {
	c := &tls.Config{MinVersion: tls.VersionTLS12}
	path := os.Getenv("PROCY_CA_FILE")
	ours := path != ""
	if !ours {
		if path = os.Getenv("CURL_CA_BUNDLE"); path == "" {
			return c, nil
		}
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: the person names it
	if err != nil && ours {
		return nil, badSetting("PROCY_CA_FILE: %w", err)
	}
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if !roots.AppendCertsFromPEM(b) {
		if !ours {
			return c, nil // it is curl's setting: what it lacks is no reason to stop
		}
		return nil, badSetting("PROCY_CA_FILE: %s has no certificate (PEM)", path)
	}
	c.RootCAs = roots
	return c, nil
}

// ProxyError is a proxy's refusal of a connection.
type ProxyError struct {
	Proxy  string // host:port, never with a password
	Status int
}

func (e *ProxyError) Error() string {
	return fmt.Sprintf("The proxy at %s refused the connection (%d).", e.Proxy, e.Status)
}

// CertError is a server certificate that this computer doesn't trust.
type CertError struct {
	Host string
	Err  error
}

func (e *CertError) Error() string {
	return fmt.Sprintf("The certificate of %s isn't one this computer trusts (%v). If a proxy here inspects HTTPS, "+
		"add its certificate to the system's certificates, or put it in a PEM file and name that in PROCY_CA_FILE.", e.Host, e.Err)
}

func (e *CertError) Unwrap() error { return e.Err }

// Proxy returns the proxy of a request, as ProxyFor.
func Proxy() func(*http.Request) (*url.URL, error) {
	return func(r *http.Request) (*url.URL, error) { return ProxyFor(r.URL) }
}

// ProxyFor returns the proxy for an address (http, https, ws or wss), or nil. The environment is read each time:
// HTTPS_PROXY for https and wss, HTTP_PROXY for http and ws, else ALL_PROXY, in upper or lower case, and NO_PROXY. Without
// them, on Windows, the static proxy of Internet Options. This computer itself is never reached through a proxy.
func ProxyFor(u *url.URL) (*url.URL, error) {
	secure := u.Scheme == "https" || u.Scheme == "wss"
	if loopback(u.Hostname()) {
		return nil, nil
	}
	name := "HTTP_PROXY"
	if secure {
		name = "HTTPS_PROXY"
	}
	raw := env(name)
	if raw == "" {
		name = "ALL_PROXY"
		raw = env(name)
	}
	if raw == "" {
		if env("HTTPS_PROXY")+env("HTTP_PROXY") == "" {
			return system().proxyFor(u), nil
		}
		return nil, nil
	}
	if bypass(env("NO_PROXY"), ",", u, false) {
		return nil, nil
	}
	return parseProxy(name, raw)
}

func env(name string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return os.Getenv(strings.ToLower(name))
}

func parseProxy(name, raw string) (*url.URL, error) {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	p, err := url.Parse(raw)
	if err != nil || p.Host == "" {
		return nil, badSetting("%s isn't the address of a proxy, such as http://proxy.example:3128", name)
	}
	port := map[string]string{"http": "80", "https": "443", "socks5": "1080", "socks5h": "1080", "socks": "1080"}[p.Scheme]
	if port == "" {
		return nil, badSetting("%s: procy can use http, https, socks5 and socks5h proxies, not %s", name, p.Scheme)
	}
	if p.Port() == "" {
		p.Host = net.JoinHostPort(p.Hostname(), port)
	}
	return p, nil
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func port(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" || u.Scheme == "wss" {
		return "443"
	}
	return "80"
}

// bypass tells whether a list of NO_PROXY (sep ",") or of Internet Options (sep ";", with wildcards) names u.
func bypass(list, sep string, u *url.URL, windows bool) bool {
	host := strings.ToLower(u.Hostname())
	ip := net.ParseIP(host)
	for _, entry := range strings.Split(list, sep) {
		entry = strings.ToLower(strings.TrimSpace(entry))
		switch {
		case entry == "":
			continue
		case entry == "*":
			return true
		case windows && entry == "<local>":
			if !strings.Contains(host, ".") && ip == nil {
				return true
			}
			continue
		case windows:
			if wildcard(entry, host) || wildcard(entry, host+":"+port(u)) {
				return true
			}
			continue
		}
		if _, n, err := net.ParseCIDR(entry); err == nil {
			if ip != nil && n.Contains(ip) {
				return true
			}
			continue
		}
		name, p := entry, ""
		if h, pp, err := net.SplitHostPort(entry); err == nil {
			name, p = h, pp
		}
		if p != "" && p != port(u) {
			continue
		}
		if e := net.ParseIP(name); e != nil {
			if ip != nil && e.Equal(ip) {
				return true
			}
			continue
		}
		if strings.HasPrefix(name, "*.") {
			name = name[1:]
		}
		if strings.HasPrefix(name, ".") {
			if strings.HasSuffix(host, name) {
				return true
			}
			continue
		}
		if host == name || strings.HasSuffix(host, "."+name) {
			return true
		}
	}
	return false
}

// wildcard matches a pattern where * stands for any characters.
func wildcard(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return strings.HasSuffix(s, parts[len(parts)-1])
}

// systemProxy is the static proxy of Internet Options on Windows.
type systemProxy struct {
	enabled          bool
	http, https      string // host:port, or ""
	override, script string
}

// system reads the proxy settings of the computer; tests replace it.
var system = readSystem

// parseSystem reads the values of Internet Options: ProxyEnable, ProxyServer such as "host:port" or
// "http=a:1;https=b:2", ProxyOverride such as "*.example;<local>", and AutoConfigURL.
func parseSystem(enabled bool, server, override, script string) systemProxy {
	sp := systemProxy{enabled: enabled, override: override, script: script}
	for _, part := range strings.Split(server, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kind, addr, ok := strings.Cut(part, "=")
		if !ok {
			sp.http, sp.https = part, part
			continue
		}
		switch strings.ToLower(kind) {
		case "http":
			sp.http = addr
		case "https":
			sp.https = addr
		}
	}
	return sp
}

func (sp systemProxy) proxyFor(u *url.URL) *url.URL {
	if !sp.enabled {
		return nil
	}
	addr := sp.http
	if u.Scheme == "https" || u.Scheme == "wss" {
		addr = sp.https
	}
	if addr == "" || bypass(sp.override, ";", u, true) {
		return nil
	}
	p, err := parseProxy("The proxy of Internet Options", addr)
	if err != nil {
		return nil
	}
	return p
}

// dial connects to addr, through the proxy for scheme if there is one, and makes TLS for https and wss.
func dial(ctx context.Context, scheme, addr string) (net.Conn, error) {
	target := &url.URL{Scheme: scheme, Host: addr}
	secure := scheme == "https" || scheme == "wss"
	var cfg *tls.Config
	if secure {
		var err error
		if cfg, err = TLS(); err != nil {
			return nil, err
		}
	}
	p, err := ProxyFor(target)
	if err != nil {
		return nil, err
	}
	var c net.Conn
	if p == nil {
		c, err = netDial(ctx, network(ctx), addr)
		if err != nil {
			if s := system(); s.script != "" && !s.enabled {
				err = fmt.Errorf("%w. Internet Options use a proxy script (PAC), which procy doesn't read: "+
					"set HTTPS_PROXY to the address of the proxy", err)
			}
			return nil, err
		}
	} else if c, err = connect(ctx, p, addr); err != nil {
		return nil, err
	}
	if !secure {
		return c, nil
	}
	host, _, _ := net.SplitHostPort(addr)
	cfg.ServerName = host
	tc := tls.Client(c, cfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = c.Close()
		return nil, certError(host, err)
	}
	return tc, nil
}

func certError(host string, err error) error {
	var unknown x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var name x509.HostnameError
	var verify *tls.CertificateVerificationError
	if errors.As(err, &unknown) || errors.As(err, &invalid) || errors.As(err, &name) || errors.As(err, &verify) {
		return &CertError{Host: host, Err: err}
	}
	return err
}

// connect asks a proxy for a connection to addr.
func connect(ctx context.Context, p *url.URL, addr string) (net.Conn, error) {
	c, err := netDial(ctx, "tcp", p.Host)
	if err != nil {
		return nil, fmt.Errorf("can't reach the proxy at %s: %w", p.Host, err)
	}
	if p.Scheme == "https" {
		cfg, err := TLS()
		if err != nil {
			_ = c.Close()
			return nil, err
		}
		cfg.ServerName = p.Hostname()
		tc := tls.Client(c, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = c.Close()
			return nil, certError(p.Hostname(), err)
		}
		c = tc
	}
	if d, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(d)
	} else {
		_ = c.SetDeadline(time.Now().Add(handshakeTimeout))
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = c.SetDeadline(time.Unix(1, 0))
		case <-done:
		}
	}()
	if strings.HasPrefix(p.Scheme, "socks") {
		if err := socks(ctx, c, p, addr); err != nil {
			_ = c.Close()
			return nil, err
		}
		_ = c.SetDeadline(time.Time{})
		return c, nil
	}
	req := "CONNECT " + addr + " HTTP/1.1\r\nHost: " + addr + "\r\nUser-Agent: procy-cli\r\n"
	if p.User != nil {
		pass, _ := p.User.Password()
		req += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(p.User.Username()+":"+pass)) + "\r\n"
	}
	if _, err := c.Write([]byte(req + "\r\n")); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("the proxy at %s: %w", p.Host, err)
	}
	r := bufio.NewReader(c)
	res, err := http.ReadResponse(r, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("the proxy at %s: %w", p.Host, err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		_ = c.Close()
		return nil, &ProxyError{Proxy: p.Host, Status: res.StatusCode}
	}
	_ = c.SetDeadline(time.Time{})
	if r.Buffered() > 0 {
		return &buffered{Conn: c, r: r}, nil
	}
	return c, nil
}

type buffered struct {
	net.Conn
	r *bufio.Reader
}

func (b *buffered) Read(p []byte) (int, error) { return b.r.Read(p) }

// Transport is an HTTP transport that goes through the proxy and trusts the certificates as TLS says. It is the same
// each time, so that connections are used again; it reads the settings at each connection.
func Transport() (*http.Transport, error) {
	if _, err := TLS(); err != nil {
		return nil, err
	}
	return shared(), nil
}

var shared = sync.OnceValue(func() *http.Transport { return newTransport(false) })

func newTransport(ipv4 bool) *http.Transport {
	ctxOf := func(ctx context.Context) context.Context {
		if ipv4 {
			return IPv4(ctx)
		}
		return ctx
	}
	return &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) { return dial(ctxOf(ctx), "http", addr) },
		DialTLSContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dial(ctxOf(ctx), "https", addr)
		},
		MaxIdleConns: 10, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: time.Minute,
	}
}

// ClientIPv4 is Client with connections over IPv4 only (when not through a proxy): port tunnels listen on IPv4,
// so the address that the server sees has to be one.
func ClientIPv4() (*http.Client, error) {
	if _, err := TLS(); err != nil {
		return nil, err
	}
	return &http.Client{Transport: newTransport(true), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

// Client is an HTTP client with Transport that follows no redirect, which could lead secrets elsewhere.
func Client() (*http.Client, error) {
	t, err := Transport()
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

// Dialer is a websocket dialer that goes through the proxy and trusts the certificates as TLS says.
func Dialer() (*websocket.Dialer, error) {
	if _, err := TLS(); err != nil {
		return nil, err
	}
	return &websocket.Dialer{
		NetDialContext:    func(ctx context.Context, _, addr string) (net.Conn, error) { return dial(ctx, "ws", addr) },
		NetDialTLSContext: func(ctx context.Context, _, addr string) (net.Conn, error) { return dial(ctx, "wss", addr) },
		HandshakeTimeout:  handshakeTimeout,
		ReadBufferSize:    64 << 10, WriteBufferSize: 64 << 10,
	}, nil
}
