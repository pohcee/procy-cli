package netcfg

import (
	"io"
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// socksProxy is a SOCKS5 proxy that sends every connection to one address.
type socksProxy struct {
	net.Listener
	mu           sync.Mutex
	names, auths []string
	reply        byte
	user         string // "user:password" that it wants
}

func newSocks(t *testing.T, to string) *socksProxy {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &socksProxy{Listener: l}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go p.serve(c, to)
		}
	}()
	return p
}

func (p *socksProxy) serve(c net.Conn, to string) {
	defer func() { _ = c.Close() }()
	read := func(n int) []byte {
		b := make([]byte, n)
		_, _ = io.ReadFull(c, b)
		return b
	}
	methods := read(int(read(2)[1]))
	p.mu.Lock()
	reply, want := p.reply, p.user
	p.mu.Unlock()
	if want != "" {
		if len(methods) < 2 {
			_, _ = c.Write([]byte{5, 0xff})
			return
		}
		_, _ = c.Write([]byte{5, 2})
		user := string(read(int(read(2)[1])))
		got := user + ":" + string(read(int(read(1)[0])))
		p.mu.Lock()
		p.auths = append(p.auths, got)
		p.mu.Unlock()
		if got != want {
			_, _ = c.Write([]byte{1, 1})
			return
		}
		_, _ = c.Write([]byte{1, 0})
	} else {
		_, _ = c.Write([]byte{5, 0})
	}
	name := ""
	switch read(4)[3] {
	case 1:
		name = net.IP(read(4)).String()
	case 4:
		name = net.IP(read(16)).String()
	case 3:
		name = string(read(int(read(1)[0])))
	}
	_ = read(2)
	p.mu.Lock()
	p.names = append(p.names, name)
	p.mu.Unlock()
	// its own address as a name, the longest form
	_, _ = c.Write(append(append([]byte{5, reply, 0, 3, 5}, "proxy"...), 1, 2))
	if reply != 0 {
		return
	}
	up, err := net.Dial("tcp", to)
	if err != nil {
		return
	}
	go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
	_, _ = io.Copy(c, up)
}

func (p *socksProxy) set(reply byte, user string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reply, p.user, p.names = reply, user, nil
}

func (p *socksProxy) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.names...)
}

func TestThroughSocks(t *testing.T) {
	clean(t)
	s, host := server(t)
	p := newSocks(t, s.Listener.Addr().String())
	at := p.Addr().String()
	t.Setenv("PROCY_CA_FILE", caFile(t, s.Certificate()))

	t.Setenv("ALL_PROXY", "socks5h://"+at)
	got, err := get(t, host)
	require.NoError(t, err)
	require.Equal(t, "pong", got)
	require.NoError(t, echo(t, host))
	require.Equal(t, []string{"example.com", "example.com"}, p.seen(), "the proxy resolves the name")

	t.Setenv("NO_PROXY", "other.example")
	p.set(0, "jo:s3cret")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("all_proxy", "socks5h://jo:s3cret@"+at)
	require.NoError(t, echo(t, host))
	require.Equal(t, []string{"example.com"}, p.seen())

	var setting *SettingError
	for _, login := range []string{"", "jo:wrong@"} {
		t.Setenv("all_proxy", "socks5h://"+login+at)
		err = echo(t, host)
		require.ErrorAs(t, err, &setting, login)
		require.NotContains(t, err.Error(), "wrong")
	}

	p.set(2, "")
	t.Setenv("all_proxy", "socks5h://"+at)
	var refused *SocksError
	require.ErrorAs(t, echo(t, host), &refused)
	require.Equal(t, "The proxy at "+at+" couldn't connect: not allowed (2).", refused.Error())

	// the proxy of the scheme comes first
	h := newProxy(t, s.Listener.Addr().String())
	p.set(0, "")
	t.Setenv("HTTPS_PROXY", h.Listener.Addr().String())
	require.NoError(t, echo(t, host))
	require.Empty(t, p.seen())
}

// As with curl, this computer resolves the name with socks5.
func TestSocksResolvesHere(t *testing.T) {
	clean(t)
	s, _ := server(t)
	p := newSocks(t, s.Listener.Addr().String())
	for target, want := range map[string]string{"192.0.2.7:443": "192.0.2.7", "[2001:db8::7]:443": "2001:db8::7", "localhost:443": "127.0.0.1"} {
		p.set(0, "")
		c, err := net.Dial("tcp", p.Addr().String())
		require.NoError(t, err)
		u, err := parseProxy("ALL_PROXY", "socks5://"+p.Addr().String())
		require.NoError(t, err)
		require.NoError(t, socks(t.Context(), c, u, target))
		require.Equal(t, []string{want}, p.seen())
		_ = c.Close()
	}
}

func TestCurlCABundle(t *testing.T) {
	clean(t)
	s, host := server(t)
	p := newProxy(t, s.Listener.Addr().String())
	t.Setenv("HTTPS_PROXY", p.Listener.Addr().String())
	t.Setenv("CURL_CA_BUNDLE", caFile(t, s.Certificate()))
	require.NoError(t, echo(t, host))
	t.Setenv("CURL_CA_BUNDLE", "/none.pem") // curl's setting, so it doesn't stop procy
	_, err := TLS()
	require.NoError(t, err)
	t.Setenv("PROCY_CA_FILE", "/none.pem")
	_, err = TLS()
	var setting *SettingError
	require.ErrorAs(t, err, &setting)
}
