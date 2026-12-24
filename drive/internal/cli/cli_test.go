package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

// TestMain makes this binary the program that the mount command starts.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && hiddenCommand(os.Args[1]) {
		os.Exit(Main(os.Args[1:], os.Stdout, os.Stderr))
	}
	if root := os.Getenv("PROCY_TEST_DEVICE_ROOT"); root != "" { // service_detached_unix_test.go
		onDeviceRoot(root)
		os.Exit(Main(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

func setup(t *testing.T) (*fakeserver.Server, *fakeserver.API) {
	for _, name := range []string{
		"PROCY_CREDENTIALS", "RPORT_CREDENTIALS", "PROCY_TOKEN", "PROCY_PROFILE", "PROCY_ORG", "PROCY_HOST", "RPORT_HOST", "PROCY_HOST_ARG",
		"DISPLAY", "WAYLAND_DISPLAY",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PROCY_DRIVES_DIR", t.TempDir())
	t.Setenv("PROCY_NO_BROWSER", "1")
	t.Setenv("PROCY_TEST_QUICK", "1")
	// No waiting for a server or device that is away for a moment, but in the tests of it (again_test.go).
	t.Setenv("PROCY_CONNECT_WAIT", "0")
	t.Setenv("RPORT_CONNECT_WAIT", "")
	s := fakeserver.New(t)
	return s, s.API()
}

func signIn(t *testing.T, s *fakeserver.Server) {
	_, err := auth.SaveSession(&auth.Session{Host: s.URL, Token: "session", Username: "user", Org: "o1", Default: "o1", Expires: time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
}

// procy runs a command, and returns all it printed.
func procy(args ...string) (string, int) {
	var out bytes.Buffer
	status := Main(args, &out, &out)
	return out.String(), status
}

func ok(t *testing.T, args ...string) string {
	t.Helper()
	out, status := procy(args...)
	if status != 0 {
		t.Fatalf("%q: %d\n%s", args, status, out)
	}
	return out
}

func fails(t *testing.T, why string, args ...string) {
	t.Helper()
	out, status := procy(args...)
	if status == 0 || !strings.Contains(out, why) {
		t.Fatalf("%q: %d\n%s", args, status, out)
	}
}

func TestLogin(t *testing.T) {
	s, api := setup(t)
	fails(t, "--host", "login")
	fails(t, "isn't the name of a server", "login", "--host", "a b")
	fails(t, "30d", "login", "--host", s.URL, "--lifetime", "soon")
	fails(t, "procy login", "whoami")
	api.Login = []string{"authorization_pending"}
	out := ok(t, "login", "--host", s.URL)
	require.Contains(t, out, "ABCD-EFGH")
	require.Contains(t, out, "Signed in to "+s.URL+" as user in organization First (o1).")
	out = ok(t, "whoami")
	require.Contains(t, out, "user:         user\norganization: First (o1)\ncredentials:  session")
	require.Contains(t, ok(t, "--org", "second", "whoami"), "Second (o2)")
	api.Change(func() { api.Login = []string{"access_denied"} })
	fails(t, "The sign-in was denied in the browser.", "login") // the same server again
	require.Contains(t, ok(t, "logout"), "Signed out")
	require.Equal(t, "Not signed in.\n", ok(t, "logout"))
	api.Change(func() { require.Contains(t, api.Revoked, "signed-in") })
}

// A logout ends the session and the tokens of all organizations, on the server too.
func TestLogoutRevokesAll(t *testing.T) {
	s, api := setup(t)
	signIn(t, s)
	ok(t, "--org", "Second", "whoami")
	require.Equal(t, "Signed out of "+s.URL+".\n", ok(t, "logout"))
	api.Change(func() { require.Equal(t, []string{"session", "minted-1"}, api.Revoked) })
}

func TestLifetime(t *testing.T) {
	for in, want := range map[string]int64{"30d": 30 * 86400, "12h": 12 * 3600, "90m": 5400, "15s": 15, "3600": 3600, "010": 10} {
		got, err := parseLifetime(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "d", "0", "00h", "-1", "1.5h", "1w", "1 d", "1D", "1234567890", "5\n"} {
		_, err := parseLifetime(in)
		require.Error(t, err, in)
	}
}

func TestGoodPage(t *testing.T) {
	for page, want := range map[string]bool{
		"https://procy.example.com/cli?code=A": true, "http://127.0.0.1:99/x": true, "http://procy.example.com/": false,
		"https://procy.example.com.evil.example/": false, "https://u@procy.example.com/": false, "file:///x": false, "https://procy.example.com/a b": false,
		"https://procy.example.com": false, "http://localhost/x": true, "http://localhost.evil.example/": false, "http://127.0.0.1:99": false,
		"http://localhost:1@evil.example/": false, "https://procy.example.com/a\u009bb": false, "https://procy.example.com/a\u2003b": false, "": false,
	} {
		if goodPage(page, "procy.example.com") != want {
			t.Error(page)
		}
	}
}

func TestLicenses(t *testing.T) {
	out := ok(t, "licenses")
	for _, part := range []string{"WinFsp - Windows File System Proxy, Copyright (C) Bill Zissimopoulos", "https://github.com/winfsp/winfsp", "cgofuse", "rclone", "gorilla/websocket"} {
		require.Contains(t, out, part)
	}
}
