package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/address"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/drive"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// TestMain makes this binary the program that the mount command starts.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && (os.Args[1] == drive.Command || os.Args[1] == "__start") {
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

// The commands that the web UI shows, as a shell splits them.
func TestCommandsOfTheWebsite(t *testing.T) {
	type m = mountOptions
	for _, c := range []struct {
		args []string
		want m
		src  address.Source
	}{
		{[]string{"web-01:/var/www", "~/www"}, m{}, address.Source{Device: "web-01", Kind: "sftp", Path: "/var/www"}},
		{[]string{"web-01:/var/www", "P:"}, m{}, address.Source{Device: "web-01", Kind: "sftp", Path: "/var/www"}},
		{[]string{"web-01://nas/projects", "~/projects"}, m{}, address.Source{Device: "web-01", Kind: "smb", Host: "nas", Share: "projects"}},
		{[]string{`win-dc1:C:\Data`, "P:"}, m{}, address.Source{Device: "win-dc1", Kind: "smb", Share: "C$", Path: "Data"}},
		{[]string{"web-01://localhost/data", "~/data"}, m{}, address.Source{Device: "web-01", Kind: "smb", Share: "data"}},
		{[]string{"web-01://[fe80::1]:1445/projects", "~/projects"}, m{}, address.Source{Device: "web-01", Kind: "smb", Host: "fe80::1", Port: 1445, Share: "projects"}},
		{[]string{"web-01:/var/www", "~/www", "--read-only"}, m{readOnly: true}, address.Source{Device: "web-01", Kind: "sftp", Path: "/var/www"}},
		{[]string{"web-01://nas/projects", "~/projects", "--as", `CORP\svc`}, m{as: `CORP\svc`}, address.Source{Device: "web-01", Kind: "smb", Host: "nas", Share: "projects"}},
		{[]string{"web-01://nas/projects", "~/projects", "--as=-x", "--read-only"}, m{as: "-x", readOnly: true}, address.Source{Device: "web-01", Kind: "smb", Host: "nas", Share: "projects"}},
		{[]string{"my pc:/srv/it's $5 & 10%", "~/it-s-5-10"}, m{}, address.Source{Device: "my pc", Kind: "sftp", Path: "/srv/it's $5 & 10%"}},
		{[]string{`my pc:C:\Program Files (x86)\A & B`, "P:"}, m{}, address.Source{Device: "my pc", Kind: "smb", Share: "C$", Path: "Program Files (x86)/A & B"}},
		{[]string{"my pc:C:/", "P:"}, m{}, address.Source{Device: "my pc", Kind: "smb", Share: "C$"}},
		{[]string{`my pc:/odd name\/`, "P:"}, m{}, address.Source{Device: "my pc", Kind: "sftp", Path: `/odd name\`}},
		{[]string{"web-01://nas/100% C$", "P:"}, m{}, address.Source{Device: "web-01", Kind: "smb", Host: "nas", Share: "100% C$"}},
		{[]string{"--read-only", "--", "-rf:/var/www", "~/www"}, m{readOnly: true}, address.Source{Device: "-rf", Kind: "sftp", Path: "/var/www"}},
		{[]string{"--", "-rf:/var/www", "P:"}, m{}, address.Source{Device: "-rf", Kind: "sftp", Path: "/var/www"}},
		{[]string{"c1:/var/www", "~/www"}, m{}, address.Source{Device: "c1", Kind: "sftp", Path: "/var/www"}},
	} {
		a := &app{out: io.Discard, err: io.Discard}
		o, err := a.parseMount(&params{args: c.args})
		if err != nil {
			t.Errorf("%q: %v", c.args, err)
			continue
		}
		src, err := address.Parse(o.source)
		if err != nil || *src != c.src || o.as != c.want.as || o.readOnly != c.want.readOnly || o.where == "" || strings.HasPrefix(o.where, "-") {
			t.Errorf("%q: %+v %+v %v", c.args, o, src, err)
		}
	}
}

func TestParse(t *testing.T) {
	setup(t)
	for _, c := range []struct {
		why  string
		args []string
	}{
		{"unknown option --x", []string{"mount", "--x", "a:", "b"}},
		{"unknown option -rf:/x", []string{"mount", "-rf:/x", "b"}},
		{"--as needs a value", []string{"mount", "a:", "b", "--as"}},
		{"--as needs a value", []string{"mount", "a:", "b", "--as="}},
		{"--read-only has no value", []string{"mount", "a:", "b", "--read-only=yes"}},
		{"unknown command nope", []string{"nope"}},
		{"Usage", []string{"mount"}},
		{"Usage", []string{"mount", "a", "b", "c"}},
		{"Usage", []string{"unmount"}},
		{"Usage", []string{"unmount", "--all", "x"}},
		{"Usage", []string{"mounts", "x"}},
		{"nothing is mapped", []string{"unmount", "x"}},
		{"DEVICE:", []string{"mount", "nofolder", "x"}},
	} {
		fails(t, c.why, c.args...)
	}
	require.Contains(t, ok(t, "mount", "--help"), "--at-login")
	require.Contains(t, ok(t, "help", "unmount"), "--forget")
	require.Contains(t, ok(t, "--help"), "whoami")
	require.Equal(t, "dev\n", ok(t, "--version"))
	require.Equal(t, "No drives are mapped.\n", ok(t, "mounts"))
	require.Equal(t, "[]\n", ok(t, "mounts", "--json"))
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
	fails(t, "refused in the browser", "login") // the same server again
	require.Contains(t, ok(t, "logout"), "Signed out")
	require.Equal(t, "Not signed in.\n", ok(t, "logout"))
	api.Change(func() { require.Contains(t, api.Revoked, "signed-in") })
}

func TestGoodPage(t *testing.T) {
	for page, want := range map[string]bool{
		"https://procy.example.com/cli?code=A": true, "http://127.0.0.1:99/x": true, "http://procy.example.com/": false,
		"https://procy.example.com.evil.example/": false, "https://u@procy.example.com/": false, "file:///x": false, "https://procy.example.com/a b": false,
	} {
		if goodPage(page, "procy.example.com") != want {
			t.Error(page)
		}
	}
}

func TestWhatIsMounted(t *testing.T) {
	s, api := setup(t)
	signIn(t, s)
	spec := func(source, as string) (*drive.Spec, error) {
		a := &app{out: io.Discard, err: io.Discard}
		src, err := address.Parse(source)
		require.NoError(t, err)
		return a.spec(t.Context(), &mountOptions{source: source, as: as}, src)
	}
	must := func(source, as string) *drive.Spec {
		t.Helper()
		x, err := spec(source, as)
		require.NoError(t, err)
		return x
	}
	require.Equal(t, "c1", must("nas:/x", "").DeviceID)
	require.Equal(t, "c1", must("c1:/x", "").DeviceID)
	require.Equal(t, "c2", must("-rf:/x", "").DeviceID)
	require.Equal(t, "user", must("nas:/x", "").User)
	_, err := spec("twin:/x", "")
	require.ErrorContains(t, err, "t1, t2")
	_, err = spec("nope:/x", "")
	require.ErrorContains(t, err, `no device "nope"`)
	_, err = spec("office-pc:/x", "")
	require.ErrorContains(t, err, `--org "Second"`)

	var list []map[string]any
	require.NoError(t, json.Unmarshal([]byte(`[
		{"id":1,"type":"ssh","username":"user"},
		{"id":2,"type":"rdp","username":"user","domain":"CORP"},
		{"id":3,"type":"smb","username":"user","domain":"CORP","secret_kind":"none","settings":{"host":"nas","share":"a"}},
		{"id":4,"type":"smb","username":"user","domain":"CORP","settings":{"host":"nas","share":"b"}},
		{"id":5,"type":"smb","username":"user","settings":{"host":"nas","port":1445,"share":"b"}},
		{"id":6,"type":"smb","username":"local","settings":{"host":"localhost","share":"b"}}
	]`), &list))
	api.Change(func() { api.Credentials = list })
	for _, c := range []struct {
		source, as string
		id         int64
	}{
		{"nas:/x", "user", 1}, {"nas:/x", `CORP\user`, 0}, {`nas:C:\x`, `corp\USER`, 2}, {"nas://nas/a", `CORP\user`, 3}, {"nas://nas/b", "user", 4},
		{"nas://NAS/c", `CORP\user`, 3}, {"nas://nas:1445/b", "user", 5}, {"nas://nas:1445/b", `CORP\user`, 0}, {"nas://localhost/q", "local", 6},
		{"nas://other/b", "user", 0},
	} {
		x := must(c.source, c.as).Target
		if x.CredentialID != c.id || (c.id == 0) != (x.Username == c.as) {
			t.Errorf("%+v: %+v", c, x)
		}
	}
	api.Change(func() { api.NoDrives = true })
	_, err = spec("nas:/x", "")
	require.ErrorContains(t, err, "has to be updated")
	api.Change(func() { api.Tokens = nil })
	_, err = spec("nas:/x", "")
	require.ErrorContains(t, err, "procy login")
}

func TestLicenses(t *testing.T) {
	out := ok(t, "licenses")
	for _, part := range []string{"WinFsp - Windows File System Proxy, Copyright (C) Bill Zissimopoulos", "https://github.com/winfsp/winfsp", "cgofuse", "rclone", "gorilla/websocket"} {
		require.Contains(t, out, part)
	}
}

// Anybody can give a file a name that does something to a terminal.
func TestNamesArePlain(t *testing.T) {
	text := waitingFor(&drive.Status{State: remote.Connected, UnsavedFiles: 1, Pending: []cache.Pending{{Path: "a\x1b[2J", Err: "no\x1b]0;x\x07"}}})
	require.Contains(t, text, "a[2J: no")
	require.NotContains(t, text, "\x1b")
}

// After the end of a drive, and at the sign-out for those that crashed, only what isn't saved stays.
func TestLogoutDeletesWhatWasRead(t *testing.T) {
	s, _ := setup(t)
	signIn(t, s)
	spec := &drive.Spec{Auth: auth.Auth{Host: s.URL}, DeviceID: "c1", Source: source, Mount: "here"}
	require.NoError(t, spec.Save())
	dir, err := drive.Dir(spec.Key())
	require.NoError(t, err)
	dir = filepath.Join(dir, "cache-1", "files")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for name, notes := range map[string]string{"read": `{"name":"read"}`, "mine": `{"name":"mine","dirty":true}`} {
		for suffix, data := range map[string]string{".data": "contents", ".json": notes, ".clean": ""} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name+suffix), []byte(data), 0o600))
		}
	}
	ok(t, "logout")
	require.NoFileExists(t, filepath.Join(dir, "read.data"))
	require.FileExists(t, filepath.Join(dir, "mine.data"))
	require.Contains(t, ok(t, "mounts"), "1 file")
}

func TestOtherAccountsAreShown(t *testing.T) {
	var out bytes.Buffer
	a := &app{out: &out}
	a.others([]drive.AccountLeft{{Account: `CORP\bob`, Files: 2}}, &drive.Spec{Source: "nas:/data", Mount: "/mnt/a b"})
	require.Contains(t, out.String(), `Changed as CORP\bob, and not saved yet: 2 files.`)
	require.Contains(t, out.String(), "procy mount --as "+quote(`CORP\bob`)+" nas:/data "+quote("/mnt/a b"))
}
