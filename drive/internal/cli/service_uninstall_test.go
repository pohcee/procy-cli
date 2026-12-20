package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
	"github.com/pohcee/procy-cli/drive/internal/fakedevice"
)

func TestUninstall(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	srv, asked := updateServer(t)
	d.Write(t, "/etc/rport/procy.json", procyJSON(srv.URL+"/pairing"), 0o644)
	// root's own sign-in to Procy
	_, err := auth.SaveSession(&auth.Session{Host: "procy.example.com", Token: "t", Username: "u", Org: "o", Expires: time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	dir, err := auth.ConfigDir()
	require.NoError(t, err)

	d.Reset()
	out, code := service("uninstall")
	require.Equal(t, 1, code, "not without --yes when nobody can be asked")
	require.Contains(t, out, "--yes")
	require.Empty(t, d.Calls())

	d.Answer("sh ", fakedevice.Answer{Out: "RPort client successfully uninstalled.\n"})
	require.Contains(t, serviceOK(t, "uninstall", "--yes"), "successfully uninstalled")
	calls := d.Calls()
	require.Len(t, calls, 1)
	require.Regexp(t, `^sh \S+/rport-update\.sh -u$`, calls[0], "the update script's existing uninstall")
	require.Equal(t, []string{"/pairing/update"}, *asked)
	for _, c := range calls {
		require.NotContains(t, c, dir)
	}
	_, err = os.Stat(filepath.Join(dir, "session.json"))
	require.NoError(t, err, "the person's session stays")
}

func TestUninstallNeedsRoot(t *testing.T) {
	d := onDevice(t, "linux")
	d.Install(t, "systemd", "0.30.3")
	d.Reset()
	out, code := service("uninstall", "--yes")
	require.Equal(t, 1, code)
	require.Contains(t, out, "Run this as root: sudo /opt/procy/procy service uninstall --yes")
	require.Empty(t, d.Calls())
}

func TestUninstallByHand(t *testing.T) {
	d := onDevice(t, "darwin")
	d.Admin = true
	d.Install(t, "launchd", "0.30.3")
	d.Reset()
	out := serviceOK(t, "uninstall", "--yes")
	require.Equal(t, []string{"launchctl print system/rport", "launchctl unload /Library/LaunchDaemons/rport.plist",
		"/usr/local/bin/rport --service uninstall --config /etc/rport/rport.conf"}, d.Calls())
	require.Contains(t, out, "/etc/rport")
}

func TestUninstallWindows(t *testing.T) {
	d := onDevice(t, "windows")
	d.Admin = true
	d.Install(t, "scm", "0.30.3")
	d.Reset()
	out, code := service("uninstall", "--yes")
	require.Equal(t, 1, code, "an MSI install")
	require.Contains(t, out, "Settings")
	require.Empty(t, d.Calls())

	// uninstall.bat deletes the folder it is in, but not the program that runs; cmd then ends with an error.
	self := filepath.Join(t.TempDir(), "procy.exe")
	require.NoError(t, os.WriteFile(self, []byte("procy"), 0o700)) //nolint:gosec // G306: a program
	executable = func() (string, error) { return self, nil }
	d.Write(t, `C:\Program Files\rport\uninstall.bat`, "@echo off\n", 0o644)
	d.Write(t, `C:\Program Files\rport\procy.exe`, "procy", 0o755)
	d.Answer("cmd /c", fakedevice.Answer{Code: 1, Do: func(devicesvc.Cmd) error {
		for _, f := range []string{"rport.exe", "rport.conf", "uninstall.bat"} {
			_ = os.Remove(d.System.Path(`C:\Program Files\rport\` + f))
		}
		d.Answer("scm status", fakedevice.Answer{})
		return nil
	}})
	serviceOK(t, "uninstall", "--yes")
	require.Eventually(t, func() bool { return !d.System.Exists(`C:\Program Files\rport`) }, 5*time.Second, time.Millisecond,
		"nothing is left")
	calls := filter(d.Calls(), "cmd")
	require.Len(t, calls, 1)
	require.True(t, strings.HasPrefix(calls[0], `cmd /c C:\Program Files\rport\uninstall.bat`), calls[0])
	for _, c := range calls {
		require.NotContains(t, strings.ToLower(c), "ssh")
	}
}

func TestUninstallNotADevice(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	out, code := service("uninstall", "--yes")
	require.Equal(t, 1, code)
	require.Contains(t, out, "isn't installed")
	require.Empty(t, d.Calls())
}
