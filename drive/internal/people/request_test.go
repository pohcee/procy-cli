//go:build !procytest

package people

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The real network: test/run.sh uses a stub in its place.

func clean(t *testing.T) {
	for _, name := range []string{"PROCY_CA_FILE", "HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy", "ALL_PROXY", "all_proxy",
		"NO_PROXY", "no_proxy", "CURL_CA_BUNDLE", "PROCY_CURL_TRIES"} {
		t.Setenv(name, "")
	}
}

func hang(w http.ResponseWriter) net.Conn {
	c, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		panic(err)
	}
	return c
}

func TestRequestTriesAgain(t *testing.T) {
	clean(t)
	n := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		switch n {
		case 1:
			_ = hang(w).Close()
		case 2:
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte(`{"data":[`))
		case 3:
			w.WriteHeader(503)
		default:
			require.Equal(t, "Basic dTpw", r.Header.Get("Authorization"))
			require.Equal(t, "procy-cli", r.Header.Get("User-Agent"))
			_, _ = w.Write([]byte("{\"data\":[]}\n\n"))
		}
	}))
	defer s.Close()
	var said bytes.Buffer
	a, err := Request{Method: "GET", Host: s.URL, Path: "/clients", Kind: Basic, Secret: "u:p", Notice: &said}.Do(context.Background())
	require.NoError(t, err)
	require.Equal(t, `{"data":[]}`, string(a.Body))
	require.Equal(t, "procy: no answer from "+s.URL+" (curl error 52); trying again (2 of 4)...\n"+
		"procy: no answer from "+s.URL+" (curl error 18); trying again (3 of 4)...\n"+
		"procy: "+s.URL+" answered HTTP 503; trying again (4 of 4)...\n", said.String())
}

func TestRequestOnce(t *testing.T) {
	clean(t)
	for _, c := range []struct {
		method string
		status int
	}{{"PUT", 503}, {"POST", 502}, {"GET", 401}, {"GET", 403}, {"GET", 423}, {"GET", 429}} {
		n := 0
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { n++; w.WriteHeader(c.status) }))
		a, err := Request{Method: c.method, Host: s.URL, Path: "/x"}.Do(context.Background())
		s.Close()
		require.NoError(t, err)
		require.Equal(t, c.status, a.Status)
		require.Equal(t, 1, n, "%s %d", c.method, c.status)
	}
}

func TestRequestFollowsNoRedirect(t *testing.T) {
	clean(t)
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the secret went elsewhere") }))
	defer other.Close()
	s := httptest.NewServer(http.RedirectHandler(other.URL, 302))
	defer s.Close()
	a, err := Request{Method: "GET", Host: s.URL, Path: "/x", Kind: Bearer, Secret: "t"}.Do(context.Background())
	require.NoError(t, err)
	require.Equal(t, 302, a.Status)
}

func code(t *testing.T, r Request) int {
	t.Helper()
	r.Method, r.Path, r.Tries = "GET", "/x", 1
	_, err := r.Do(context.Background())
	var ne *NetError
	require.ErrorAs(t, err, &ne)
	return ne.Code
}

func TestCurlCodes(t *testing.T) {
	clean(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closed := "http://" + l.Addr().String()
	require.NoError(t, l.Close())
	require.Equal(t, 7, code(t, Request{Host: closed}))

	secure := httptest.NewTLSServer(http.NotFoundHandler())
	defer secure.Close()
	host := secure.Listener.Addr().String()
	require.Equal(t, 60, code(t, Request{Host: host}))
	_, err = Request{Method: "GET", Host: host, Path: "/x"}.Do(context.Background())
	require.Contains(t, CantReach(host, err).Error(), "PROCY_CA_FILE", "what to do about it is said")

	ca := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: secure.Certificate().Raw}), 0o600))
	t.Setenv("PROCY_CA_FILE", ca)
	a, err := Request{Method: "GET", Host: host, Path: "/x"}.Do(context.Background())
	require.NoError(t, err)
	require.Equal(t, 404, a.Status)
	t.Setenv("PROCY_CA_FILE", ca+".none")
	require.Equal(t, 77, code(t, Request{Host: host}))
}

func TestProxyRefuses(t *testing.T) {
	clean(t)
	n := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { n++; w.WriteHeader(407) }))
	defer proxy.Close()
	t.Setenv("HTTPS_PROXY", proxy.URL)
	_, err := Request{Method: "GET", Host: "procy.example.com", Path: "/x"}.Do(context.Background())
	var ne *NetError
	require.ErrorAs(t, err, &ne)
	require.False(t, ne.Passing())
	require.Equal(t, 1, n, "a proxy that refuses isn't asked again")
	require.Contains(t, CantReach("procy.example.com", err).Error(), "refused the connection (407)")
}

// A setting of this computer that can't be used is said, and isn't tried again.
func TestUnusableSettings(t *testing.T) {
	clean(t)
	for _, name := range []string{"HTTPS_PROXY", "ALL_PROXY"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "socks4://127.0.0.1:1")
			var said strings.Builder
			_, err := Request{Method: "GET", Host: "procy.example.com", Path: "/x", Notice: &said}.Do(context.Background())
			var ne *NetError
			require.ErrorAs(t, err, &ne)
			require.False(t, ne.Passing())
			require.Empty(t, said.String())
			require.Equal(t, "Cannot reach procy.example.com ("+name+": procy can use http, https, socks5 and socks5h proxies, not socks4).",
				CantReach("procy.example.com", err).Error())
		})
	}
}

func TestRequestGivesUpOnSilence(t *testing.T) {
	clean(t)
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer s.Close()
	defer close(release)
	start := time.Now()
	_, err := Request{Method: "GET", Host: s.URL, Path: "/x"}.send(context.Background(), nil, 300*time.Millisecond)
	var ne *NetError
	require.ErrorAs(t, err, &ne)
	require.Equal(t, 28, ne.Code)
	require.Less(t, time.Since(start), 5*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err = Request{Method: "GET", Host: s.URL, Path: "/x"}.Do(ctx)
	require.True(t, errors.Is(err, context.Canceled), "Ctrl+C isn't a failure of the network")
}

func TestAnswers(t *testing.T) {
	for body, want := range map[string][2]string{
		`{"errors":[{"code":"C","title":"T","detail":"D"}]}`:  {"T", "C"},
		`{"errors":[{"code":"C","title":null,"detail":"D"}]}`: {"D", "C"},
		`{"errors":[{"code":"C"}]}`:                           {"C", "C"},
		`{"error":{"text":"old","code":"c"}}`:                 {"old", "c"},
		`{"error":"authorization_pending"}`:                   {"authorization_pending", "authorization_pending"},
		"<html>\x1b[2Kno</html>":                              {"<html>[2Kno</html>", ""},
		``:                                                    {"", ""},
	} {
		a := &Answer{Body: []byte(body)}
		require.Equal(t, want, [2]string{a.ErrorText(), a.ErrorCode()}, body)
	}
	require.True(t, (&Answer{Status: 404, Body: []byte("404 page not found")}).RouteMissing())
	require.False(t, (&Answer{Status: 404, Body: []byte(`{"errors":[{"title":"Client not found."}]}`)}).RouteMissing())
	require.True(t, (&Answer{Status: 405}).RouteMissing())
}

func TestWords(t *testing.T) {
	require.Equal(t, "a%20b%2Fc%3F%C3%BC-_.~", URI("a b/c?ü-_.~"))
	for in, want := range map[string]string{"dev1": "dev1", "": "''", "a b": `a\ b`, "it's": `it\'s`, "$(x)": `\$\(x\)`, "[fe80::1]:22": `\[fe80::1\]:22`} {
		require.Equal(t, want, Quote(in))
	}
}
