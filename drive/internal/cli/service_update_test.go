package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
	"github.com/pohcee/procy-cli/drive/internal/fakedevice"
)

// updateServer serves /pairing/update and records the paths asked for.
func updateServer(t *testing.T) (*httptest.Server, *[]string) {
	var asked []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/pairing/update") {
			_, _ = w.Write([]byte("#!/bin/sh\necho updating\n"))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(s.Close)
	return s, &asked
}

func procyJSON(url string) string {
	return `{"v":1,"pairing_url":"` + url + `","procy_bin":"/usr/local/bin/procy","procy_sha256":"","written_by":"install"}`
}

func TestUpdateSourceOrder(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	srv, asked := updateServer(t)
	other, otherAsked := updateServer(t)
	// What a person has: a session, settings, a CA, a proxy. None of it is root's.
	_, err := auth.SaveSession(&auth.Session{Host: strings.TrimPrefix(other.URL, "http://"), Token: "t", Username: "u", Org: "o",
		Expires: time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	t.Setenv("PROCY_HOST", other.URL)
	t.Setenv("PROCY_CA_FILE", "/nonexistent/ca.pem")

	out, code := service("update", "--no-wait")
	require.Equal(t, 1, code)
	require.Contains(t, out, "--server")
	require.Empty(t, *asked)
	require.Empty(t, *otherAsked)

	d.Write(t, "/etc/rport/procy.json", procyJSON(srv.URL+"/pairing"), 0o644)
	serviceOK(t, "update", "--no-wait")
	require.Equal(t, []string{"/pairing/update"}, *asked)

	*asked = nil
	serviceOK(t, "update", "--no-wait", "--server", other.URL)
	require.Empty(t, *asked)
	require.Equal(t, []string{"/pairing/update"}, *otherAsked)

	// A procy.json that someone else could have written isn't used
	*otherAsked = nil
	d.Owners["/etc/rport/procy.json"] = 1000
	out, code = service("update", "--no-wait")
	require.Equal(t, 1, code)
	require.Contains(t, out, "/etc/rport/procy.json isn't owned by root")
	require.Empty(t, *asked)
	require.Empty(t, *otherAsked)
}

func TestUpdateRunsTheScriptAsTheLibraryEntry(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	srv, _ := updateServer(t)
	d.Write(t, "/etc/rport/procy.json", procyJSON(srv.URL+"/pairing"), 0o644)
	d.Answer("sh ", scriptAnswer(t, "#!/bin/sh\necho updating\n", "updating\n", 0))
	d.Reset()
	require.Contains(t, serviceOK(t, "update", "--no-wait"), "updating")
	serviceOK(t, "update", "--no-wait", "--unstable")
	serviceOK(t, "update", "--no-wait", "--", "-z", "https://example.com/rport.tar.gz")
	calls := filter(d.Calls(), "sh ")
	require.Len(t, calls, 3)
	require.Regexp(t, `^sh \S+/rport-update\.sh -n -m$`, calls[0])
	require.Regexp(t, `^sh \S+ -n -m -t$`, calls[1])
	require.Regexp(t, `^sh \S+ -n -m -z https://example.com/rport.tar.gz$`, calls[2])

	d.Answer("sh ", fakedevice.Answer{Out: "Another update is running.\n", Code: 1})
	out, code := service("update", "--no-wait")
	require.Equal(t, 1, code)
	require.Contains(t, out, "Another update is running.")

	w := onDevice(t, "windows")
	w.Admin = true
	w.Install(t, "scm", "0.30.3")
	w.Write(t, `C:\Program Files\rport\procy.json`, procyJSON(srv.URL+"/pairing"), 0o644)
	w.Reset()
	serviceOK(t, "update", "--no-wait")
	serviceOK(t, "update", "--no-wait", "--unstable")
	calls = filter(w.Calls(), "powershell")
	require.Regexp(t, `^powershell -NoProfile -ExecutionPolicy Bypass -File \S+\.ps1 -m$`, calls[0])
	require.Regexp(t, `^powershell -NoProfile -ExecutionPolicy Bypass -File \S+\.ps1 -m -t$`, calls[1])
}

func TestUpdateNeedsRoot(t *testing.T) {
	d := onDevice(t, "linux")
	d.Install(t, "systemd", "0.30.3")
	out, code := service("update", "--server", "https://procy.example.com")
	require.Equal(t, 1, code)
	require.Contains(t, out, "Run this as root: sudo /opt/procy/procy service update --server https://procy.example.com")
}

func TestUpdateNoInstallerHere(t *testing.T) {
	for _, goos := range []string{"darwin", "freebsd"} {
		d := onDevice(t, goos)
		d.Admin = true
		d.Install(t, map[string]string{"darwin": "launchd", "freebsd": "rc.d"}[goos], "0.30.3")
		out, code := service("update", "--server", "https://procy.example.com")
		require.Equal(t, 1, code)
		require.Contains(t, out, "There is no installer for this system yet; see "+devicesvc.DocsInstall)
	}
}

// supervised is what the update scripts do once the supervisor runs: they write its script, it writes "running" and
// then its result; on a terminal the script waits for that, and ends with 1 if it isn't a success.
func supervised(t *testing.T, d *fakedevice.Device, status string, scriptWaits bool) fakedevice.Answer {
	code := 0
	if scriptWaits && status != "success" {
		code = 1
	}
	return fakedevice.Answer{Code: code, Do: func(devicesvc.Cmd) error {
		started := time.Now().UTC().Format(time.RFC3339)
		d.Write(t, "/var/lib/rport-update/supervise.sh", "#!/bin/sh\n", 0o700)
		d.Write(t, "/var/lib/rport-update/status.json", `{"status": "running", "from": "0.30.3", "to": "0.31.0", "started": "`+started+`", "finished": "", "message": "updating 0.30.3 to 0.31.0"}`, 0o644)
		result := func() {
			d.Write(t, "/var/lib/rport-update/status.json", `{"status": "`+status+`", "from": "0.30.3", "to": "0.31.0", "started": "`+started+`", "finished": "`+started+`", "message": "the new client did not connect"}`, 0o644)
		}
		if scriptWaits {
			result()
		} else {
			go func() { time.Sleep(20 * time.Millisecond); result() }()
		}
		return nil
	}}
}

const oldResult = `{"status": "rolled_back", "from": "0.29.0", "to": "0.30.0", "started": "2026-01-01T00:00:00Z", "finished": "2026-01-01T00:05:00Z", "message": "old"}`

// updating is a device that knows its server, with an old result.
func updating(t *testing.T) *fakedevice.Device {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	srv, _ := updateServer(t)
	d.Write(t, "/etc/rport/procy.json", procyJSON(srv.URL+"/pairing"), 0o644)
	d.Write(t, "/var/lib/rport-update/status.json", oldResult, 0o644)
	old := waitEvery
	waitEvery = time.Millisecond
	t.Cleanup(func() { waitEvery = old })
	return d
}

func TestUpdateWait(t *testing.T) {
	for status, want := range map[string]int{"success": 0, "rolled_back": 11, "rollback_failed": 12} {
		for _, scriptWaits := range []bool{true, false} { // the second as a command of the client
			d := updating(t)
			d.Answer("sh ", supervised(t, d, status, scriptWaits))
			out, code := service("update", "--wait")
			require.Equal(t, want, code, "%s %v: %s", status, scriptWaits, out)
			require.Contains(t, out, status+", 0.30.3 to 0.31.0")
			require.NotContains(t, out, "old")
			if scriptWaits { // the exit status doesn't depend on who waits
				d.Answer("sh ", supervised(t, d, status, true))
				_, code = service("update")
				require.Equal(t, want, code)
			}
		}
	}
	// Another error of the script stays its own, also beside an old result
	d := updating(t)
	d.Answer("sh ", fakedevice.Answer{Out: "Another update is running.\n", Code: 1})
	out, code := service("update", "--wait")
	require.Equal(t, 1, code)
	require.NotContains(t, out, "Last update")
}

// Nothing to do: the script starts no supervisor, and nobody waits for one.
func TestUpdateNothingToDo(t *testing.T) {
	d := updating(t)
	d.Answer("sh ", fakedevice.Answer{Out: "Nothing to do.\n"})
	begin := time.Now()
	out, code := service("update", "--wait")
	require.Equal(t, 0, code, out)
	require.NotContains(t, out, "rolled_back")
	require.Less(t, time.Since(begin), waitAppear/2)
}

// --no-wait ends when the supervisor runs, though the script goes on waiting for its result.
func TestUpdateNoWait(t *testing.T) {
	d := updating(t)
	run := d.System.Run
	ended := false
	deviceSystem.Run = func(ctx context.Context, c devicesvc.Cmd) error {
		if c.Name != "sh" {
			return run(ctx, c)
		}
		started := time.Now().UTC().Format(time.RFC3339)
		d.Write(t, "/var/lib/rport-update/status.json", `{"status": "running", "started": "`+started+`"}`, 0o644)
		select {
		case <-ctx.Done():
			ended = true
			return ctx.Err()
		case <-time.After(20 * time.Second):
			return nil
		}
	}
	out, code := service("update", "--no-wait")
	require.Equal(t, 0, code, out)
	require.True(t, ended, "the script's waiting is ended")
	require.Contains(t, out, "goes on in the background")
}

func TestUpdateStatus(t *testing.T) {
	d := onDevice(t, "linux")
	d.Install(t, "systemd", "0.30.3")
	out, code := service("update", "--status")
	require.Equal(t, 13, code)
	require.Contains(t, out, "No update recorded")

	for status, want := range map[string]int{"success": 0, "rolled_back": 11, "rollback_failed": 12, "running": 10} {
		file := strings.Replace(lastUpdate, `"success"`, `"`+status+`"`, 1) + "\n"
		d.Write(t, "/var/lib/rport-update/status.json", file, 0o644)
		out, code := service("update", "--status")
		require.Equal(t, want, code, status)
		require.Contains(t, out, "Last update: "+status+", 0.30.2 to 0.30.3", status)
		out, code = service("update", "--status", "--json")
		require.Equal(t, want, code)
		require.Equal(t, file, out, "the file as it is")
	}
	d.Calls()
}

func TestUpdateStatusWindowsPath(t *testing.T) {
	d := onDevice(t, "windows")
	d.Install(t, "scm", "0.30.3")
	d.Write(t, `C:\Program Files\rport\update\status.json`, "\xef\xbb\xbf"+lastUpdate, 0o644)
	out := serviceOK(t, "update", "--status")
	require.Contains(t, out, "Last update: success, 0.30.2 to 0.30.3, 2026-12-20 10:04 UTC")
}
