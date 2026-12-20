package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
	"github.com/pohcee/procy-cli/drive/internal/fakedevice"
)

// answering makes the person answer the question at the terminal.
func answering(t *testing.T, answer string, args ...string) (string, int) {
	t.Helper()
	isTerminal = func() bool { return true }
	out := &syncBuffer{}
	a := &app{name: "procy", out: out, err: out, terminal: func() (*os.File, func(), error) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		_, _ = io.WriteString(w, answer+"\n")
		_ = w.Close()
		return r, func() { _ = r.Close() }, nil
	}}
	code := a.exitCode(context.Background(), a.service(context.Background(), &params{args: args}))
	return out.String(), code
}

// The old client ends only after the service manager gave up on the restart.
func TestRestartStartsWhateverTheManagerSays(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "init.d", "0.30.3")
	d.Answer("/etc/init.d/rport restart", fakedevice.Answer{Code: 1, Out: "Unable to stop, will not attempt to start", Do: func(devicesvc.Cmd) error {
		time.AfterFunc(10*time.Millisecond, func() { d.Stop("init.d") })
		return nil
	}})
	d.Answer("/etc/init.d/rport start", fakedevice.Answer{Do: func(devicesvc.Cmd) error {
		d.Answer("pidof rport", fakedevice.Answer{})
		return nil
	}})
	out, code := service("restart")
	require.Equal(t, 1, code, out)
	require.Contains(t, out, "but it runs now")
	require.Contains(t, d.Calls(), "/etc/init.d/rport start")
}

// What says running has looked.
func TestStartSeesThatTheClientRuns(t *testing.T) {
	for _, action := range []string{"start", "restart"} {
		d := onDevice(t, "linux")
		d.Admin = true
		d.Install(t, "systemd", "0.30.3")
		d.Stop("systemd") // it ends at once
		out, code := service(action)
		require.Equal(t, 1, code, out)
		require.Contains(t, out, "isn't running")
		require.NotContains(t, out, "The Procy client is running.")
	}
}

func TestStopOverTheClientNeedsAYes(t *testing.T) {
	for _, from := range []devicesvc.Origin{devicesvc.ClientCommand, devicesvc.ClientConnection, devicesvc.MaybeClient} {
		d := onDevice(t, "linux")
		d.Admin = true
		d.Install(t, "systemd", "0.30.3")
		srv, _ := updateServer(t)
		d.Write(t, "/etc/rport/procy.json", procyJSON(srv.URL+"/pairing"), 0o644)
		deviceSystem.Origin = func() devicesvc.Origin { return from }
		for _, sub := range []string{"stop", "uninstall"} {
			d.Reset()
			out, code := service(sub)
			require.Equal(t, 1, code, out)
			require.Contains(t, out, "takes this device offline")
			require.Contains(t, out, "--yes")
			_, code = answering(t, "n", sub)
			require.Equal(t, 1, code)
			require.Empty(t, filter(d.Calls(), "stop", "sh "), sub)
			isTerminal = func() bool { return false }
			serviceOK(t, sub, "--yes")
			require.Len(t, filter(d.Calls(), "stop", "sh "), 1, sub)
			d.Reset()
			_, code = answering(t, "y", sub)
			require.Equal(t, 0, code)
			require.Len(t, filter(d.Calls(), "stop", "sh "), 1, sub)
			isTerminal = func() bool { return false }
		}
		serviceOK(t, "restart") // comes back by itself
	}
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	deviceSystem.Origin = func() devicesvc.Origin { return devicesvc.Elsewhere }
	serviceOK(t, "stop")
}

// The worker does nothing for a folder that isn't root's alone, nor twice.
func TestWorkerChecksItsFolder(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	d.Reset()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o777)) //nolint:gosec // what is refused
	out, code := service("--worker", dir, "stop")
	require.Equal(t, 1, code, out)
	require.NoError(t, os.Chmod(dir, 0o700)) //nolint:gosec // a folder
	require.NoError(t, os.WriteFile(filepath.Join(dir, "started"), nil, 0o600))
	_, code = service("--worker", dir, "stop")
	require.Equal(t, 1, code)
	d.Admin = false
	_, code = service("--worker", dir, "stop")
	require.Equal(t, 2, code)
	require.Empty(t, filter(d.Calls(), "stop"))
}

// What the elevated procy gets: its own option is never among those for the server's script.
func TestElevatedArgs(t *testing.T) {
	d := onDevice(t, "windows")
	srv, _ := pairingServer(t)
	args := elevatedArgs([]string{"service", "install", "--pairing-code", "ABC", "--server", srv.URL, "--", "-x"}, "SPEC")
	require.Equal(t, []string{"service", "--output", "SPEC", "install", "--pairing-code", "ABC", "--server", srv.URL, "--", "-x"}, args)
	d.Admin = true
	old := elevatedOutput
	t.Cleanup(func() { elevatedOutput = old })
	out := &syncBuffer{}
	elevatedOutput = func(spec string) (io.WriteCloser, error) {
		require.Equal(t, "SPEC", spec)
		return closer{out}, nil
	}
	d.Answer("powershell", fakedevice.Answer{Out: "installing\n", Code: 3})
	isTerminal = func() bool { return true } // a console that nobody sees
	shown, code := service(args[1:]...)
	require.Equal(t, 3, code)
	require.Empty(t, shown)
	require.Equal(t, "installing\n", out.String())
	calls := filter(d.Calls(), "powershell")
	require.Regexp(t, `^powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File \S+\.ps1 -x$`, calls[0])

	// Errors are for the person, too
	_, code = service("--output", "SPEC", "frobnicate")
	require.Equal(t, 2, code)
	require.Contains(t, out.String(), "Usage:")
	// and it is no option of other systems, or anywhere else
	_, code = service("status", "--output", "SPEC")
	require.Equal(t, 1, code)
	onDevice(t, "linux")
	_, code = service("--output", "SPEC", "status")
	require.Equal(t, 1, code)
}

type closer struct{ io.Writer }

func (closer) Close() error { return nil }

// On Windows the person is asked before the elevated procy starts, which nobody sees.
func TestUninstallWindowsAsksFirst(t *testing.T) {
	d := onDevice(t, "windows")
	d.Install(t, "scm", "0.30.3")
	d.Write(t, `C:\Program Files\rport\uninstall.bat`, "@echo off\n", 0o644)
	executable = func() (string, error) { return `C:\Program Files\rport\procy.exe`, nil }
	var asked [][]string
	old := elevateWindows
	elevateWindows = func(_ context.Context, _ string, args []string, _ io.Writer) (int, error) {
		asked = append(asked, args)
		return 0, nil
	}
	t.Cleanup(func() { elevateWindows = old })
	_, code := answering(t, "n", "uninstall")
	require.Equal(t, 1, code)
	require.Empty(t, asked)
	_, code = answering(t, "y", "uninstall")
	require.Equal(t, 0, code)
	require.Equal(t, [][]string{{"service", "--yes", "uninstall"}}, asked)
	// Nothing that waits for a key, or goes on until Ctrl+C
	asked = nil
	_, code = answering(t, "", "update", "--server", "https://h")
	require.Equal(t, 0, code)
	require.Equal(t, [][]string{{"service", "--wait", "update", "--server", "https://h"}}, asked)

	// The elevated one never asks
	d.Admin = true
	isTerminal = func() bool { return true }
	a := &app{name: "procy", out: io.Discard, err: io.Discard, unseen: true, terminal: func() (*os.File, func(), error) {
		t.Error("it asked")
		return nil, nil, io.EOF
	}}
	require.Error(t, a.service(context.Background(), &params{args: []string{"uninstall"}}))
}

func TestServerWithoutEncryption(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	plainServer, asked := updateServer(t)
	srv := httptest.NewTLSServer(http.RedirectHandler(plainServer.URL+"/pairing/update", http.StatusFound))
	defer srv.Close()
	old := httpClient
	t.Cleanup(func() { httpClient = old })
	client := *srv.Client()
	client.CheckRedirect = old.CheckRedirect
	httpClient = &client
	d.Reset()
	out, code := service("update", "--server", srv.URL)
	require.Equal(t, 1, code)
	require.Contains(t, out, "without encryption")
	require.Contains(t, out, "try 1", "not tried again")
	require.Empty(t, *asked)
	require.Empty(t, filter(d.Calls(), "sh "))

	httpClient = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
	})}
	out, _ = service("update", "--server", "http://procy.example")
	require.Contains(t, out, "no encryption")
	out, _ = service("update", "--server", "https://procy.example")
	require.NotContains(t, out, "no encryption")
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAnswerThatIsNoScript(t *testing.T) {
	for goos, bodies := range map[string][]string{
		"linux":   {"<!DOCTYPE html><html></html>", "", `{"errors":[]}`, "echo hello"},
		"windows": {"<!DOCTYPE html><html></html>", "", `{"errors":[]}`},
	} {
		for _, body := range bodies {
			d := onDevice(t, goos)
			d.Admin = true
			d.Install(t, map[string]string{"linux": "systemd", "windows": "scm"}[goos], "0.30.3")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }))
			out, code := service("update", "--server", srv.URL)
			srv.Close()
			require.Equal(t, 1, code, body)
			require.Contains(t, out, "isn't a script")
			require.Empty(t, filter(d.Calls(), "sh ", "powershell"), body)
		}
	}
}

func TestConfigOnlyWhereItApplies(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	d.Reset()
	for _, sub := range []string{"start", "stop", "restart", "update", "uninstall"} {
		out, code := service(sub, "--config", "/opt/other/rport.conf", "--yes")
		require.Equal(t, 2, code, sub)
		require.Contains(t, out, "--config is for status, logs and install")
	}
	require.Empty(t, d.Calls())
	serviceOK(t, "status", "--config", "/etc/rport/rport.conf")
}

// A program that a person can change doesn't become a service.
func TestInstallConfigChecksTheClient(t *testing.T) {
	for _, change := range []func(d *fakedevice.Device){
		func(d *fakedevice.Device) { d.Owners["/usr/local/bin/rport"] = 1000 },
		func(d *fakedevice.Device) { d.Write(t, "/usr/local/bin/rport", "#!/bin/sh\n", 0o777) },
	} {
		d := onDevice(t, "darwin")
		d.Admin = true
		d.Write(t, "/usr/local/bin/rport", "#!/bin/sh\n", 0o755)
		d.Write(t, "/etc/rport/rport.conf", fakedevice.PairedConf, 0o640)
		change(d)
		out, code := service("install", "--config", "/etc/rport/rport.conf")
		require.Equal(t, 1, code)
		require.Contains(t, out, "sudo chown root /usr/local/bin/rport")
		require.Empty(t, filter(d.Calls(), "--service"))
	}
}

func TestRunAsRootIsQuoted(t *testing.T) {
	d := onDevice(t, "linux")
	d.Install(t, "systemd", "0.30.3")
	executable = func() (string, error) { return "/opt/my procy/procy", nil }
	out, _ := service("update", "--server", "https://h", "--", "-z", "a'b; reboot")
	_, command, ok := strings.Cut(out, "Run this as root: sudo ")
	require.True(t, ok, out)
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	words, err := exec.Command("sh", "-c", `printf '%s\n' `+command).Output() //nolint:gosec // what is tested
	require.NoError(t, err)
	require.Equal(t, "/opt/my procy/procy\nservice\nupdate\n--server\nhttps://h\n--\n-z\na'b; reboot\n", string(words))
}

func TestNoSudoHere(t *testing.T) {
	d := onDevice(t, "linux")
	d.Install(t, "systemd", "0.30.3")
	isTerminal = func() bool { return true }
	deviceSystem.Run = func(context.Context, devicesvc.Cmd) error { return &exec.Error{Name: "sudo", Err: exec.ErrNotFound} }
	out, code := service("restart")
	require.Equal(t, 1, code)
	require.Contains(t, out, "There is no sudo here. Run this as root: /opt/procy/procy service restart")
}

// As root, procy runs nothing of a person, whose HOME sudo may have kept.
func TestHandoffAsRoot(t *testing.T) {
	onDevice(t, "linux")
	deviceSystem = devicesvc.Host
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("PROCY_HANDOFF", "")
	script := filepath.Join(data, "procy", "cli", "procy.sh")
	require.NoError(t, os.MkdirAll(filepath.Dir(script), 0o755)) //nolint:gosec // a folder
	require.NoError(t, os.WriteFile(script, []byte("echo ran\n"), 0o600))
	runsAsRoot = func() bool { return true }
	out, code := procy("servic", "restart")
	require.Equal(t, 1, code)
	require.NotContains(t, out, "ran\n")
	if devicesvc.Host.GOOS == "windows" {
		return // there is no Bash procy
	}
	require.Contains(t, out, "Run it without sudo.")
	runsAsRoot = func() bool { return false }
	out, code = procy("servic", "restart")
	require.Equal(t, 0, code, out)
	require.Equal(t, "ran\n", out)
}

func TestStatusLikeJQ(t *testing.T) {
	raw := `{"a":"R\u0026D \u003cb\u003e \u2028 é \ud83d\ude00","esc":"\u0001\u007f\"\\\/\b\f\n\r\t","\u0026k":[],"o":{},"n":[1,2.5,null,true],"deep":{"x":[{"y":"a: b, c"}]}}`
	got, err := likeJQ([]byte(raw))
	require.NoError(t, err)
	require.Contains(t, string(got), `"a": "R&D <b>`)
	require.Contains(t, string(got), `"&k": []`)
	require.Contains(t, string(got), `\u0001\u007f\"\\/\b\f\n\r\t`)
	if jq, err := exec.LookPath("jq"); err == nil {
		cmd := exec.Command(jq, ".") //nolint:gosec // jq
		cmd.Stdin = strings.NewReader(raw)
		want, err := cmd.Output()
		require.NoError(t, err)
		require.Equal(t, strings.TrimRight(strings.ReplaceAll(string(want), "\r\n", "\n"), "\n"), string(got))
	}
	got, err = likeJQ(nil)
	require.NoError(t, err)
	require.Equal(t, "null", string(got))
}

// A client that runs without a service can't be started or stopped: procy must not say that it was.
func TestNoServiceToControl(t *testing.T) {
	for _, action := range []string{"start", "stop", "restart"} {
		d := onDevice(t, "linux")
		d.Admin = true
		d.Install(t, "", "0.30.3")
		d.Answer("pidof rport", fakedevice.Answer{Code: 1})
		out, code := service(action, "--yes")
		require.Equal(t, 1, code, out)
		require.Contains(t, out, "isn't installed as a service", action)
	}
}
