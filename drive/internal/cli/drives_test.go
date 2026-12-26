//go:build (linux && (amd64 || arm64)) || windows

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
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
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/drive"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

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
		{"Unknown command: nope", []string{"nope"}},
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
	require.Equal(t, "No drives are mapped.\n", ok(t, "mount"), "without arguments: the list")
	require.Equal(t, "[]\n", ok(t, "mounts", "--json"))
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

// A device that refuses connections made by the server ([connections] accept_from_server = false) can't have a drive:
// the server's message, exit 2, and sshfs where there is one, never on Windows.
func TestDriveDeviceRefuses(t *testing.T) {
	const why = "nas doesn't accept connections made by the Procy server (its [connections] accept_from_server setting)."
	for _, code := range []string{"device_refuses", "ERR_CODE_DEVICE_REFUSES_SERVER"} {
		err := driveRefusal(&remote.ConnectError{Code: code, Message: why}, "nas", "linux")
		var e *connect.Error
		require.ErrorAs(t, err, &e)
		require.Equal(t, 2, e.Exit)
		require.Equal(t, why+" Use procy sshfs nas instead.", e.Message)

		err = driveRefusal(&remote.ConnectError{Code: code, Message: why}, "nas", "windows")
		require.ErrorAs(t, err, &e)
		require.Equal(t, 2, e.Exit)
		require.Equal(t, why, e.Message, "nothing about SSH on Windows")
	}
	other := errors.New("there is no folder /data")
	require.Equal(t, other, driveRefusal(other, "nas", "linux"))
}

// A drive of shared storage that ended (an administrator ended it, or moved shared storage) says why in procy mounts,
// for a day, also when nothing of it is left.
func TestMountsTellWhySharedEnded(t *testing.T) {
	s, _ := setup(t)
	signIn(t, s)
	spec := &drive.Spec{Auth: auth.Auth{Host: s.URL}, Mount: "here"}
	spec.SetShared()
	require.NoError(t, spec.Save())
	dir, err := drive.Dir(spec.Key())
	require.NoError(t, err)
	why := "The drive here was unmapped. An administrator moved shared storage to another place. Mount it again: procy mount shared"
	write := func(at time.Time) {
		b, err := json.Marshal([]cache.Notice{{Kind: "ended", Path: "here",
			Err: "An administrator moved shared storage to another place. Mount it again: procy mount shared", At: at}})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "notices.json"), b, 0o600))
	}
	write(time.Now().Add(-time.Hour))
	out := ok(t, "mounts")
	require.Contains(t, out, "not mapped")
	require.Contains(t, out, why)
	write(time.Now().Add(-48 * time.Hour))
	require.Equal(t, "No drives are mapped.\n", ok(t, "mounts"))
}

// procy mounts says that shared storage is full while it is.
func TestMountsTellFull(t *testing.T) {
	var out bytes.Buffer
	a := &app{out: &out}
	spec := &drive.Spec{Mount: "/home/me/shared"}
	spec.SetShared()
	a.mountDetails(&drive.Known{Spec: spec, Running: true, Status: &drive.Status{State: remote.Connected,
		Note: "Shared storage is full: it is over its size limit."}})
	require.Contains(t, out.String(), "/home/me/shared: Shared storage is full: it is over its size limit.")
}
