package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
	"github.com/pohcee/procy-cli/drive/internal/fakedevice"
)

// pairingServer serves /pairing/ABC and records the User-Agent of each request.
func pairingServer(t *testing.T) (*httptest.Server, *[]string) {
	var agents []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents = append(agents, r.URL.Path+" "+r.UserAgent())
		switch r.URL.Path {
		case "/pairing/ABC":
			_, _ = w.Write([]byte("#!/bin/sh\necho installing\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s, &agents
}

// scriptAnswer checks the script that is run: saved where only root can read it, with what the server sent.
func scriptAnswer(t *testing.T, want string, out string, code int) fakedevice.Answer {
	return fakedevice.Answer{Out: out, Code: code, Do: func(c devicesvc.Cmd) error {
		file := c.Args[0]
		if c.Name == "powershell" {
			file = c.Args[slices.Index(c.Args, "-File")+1]
		}
		b, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, want, string(b))
		st, err := os.Stat(file)
		require.NoError(t, err)
		require.Zero(t, st.Mode().Perm()&0o077, "the script is root's alone")
		dir, err := os.Stat(file[:strings.LastIndexAny(file, `/\`)])
		require.NoError(t, err)
		require.Zero(t, dir.Mode().Perm()&0o077, "in a folder that is root's alone")
		return nil
	}}
}

func TestInstallPairingCode(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	srv, agents := pairingServer(t)
	d.Answer("sh ", scriptAnswer(t, "#!/bin/sh\necho installing\n", "installing\n", 0))
	out := serviceOK(t, "install", "--pairing-code", "ABC", "--server", srv.URL, "--", "-x", "-s")
	require.Contains(t, out, "installing")
	calls := d.Calls()
	require.Len(t, calls, 1)
	require.Regexp(t, `^sh \S+ -x -s$`, calls[0])
	require.Equal(t, []string{"/pairing/ABC procy/dev"}, *agents)

	// The script's exit status passes through, and the script is deleted
	d.Reset()
	d.Answer("sh ", scriptAnswer(t, "#!/bin/sh\necho installing\n", "failed\n", 3))
	out, code := service("install", "--pairing-code", "ABC", "--server", srv.URL)
	require.Equal(t, 3, code, out)
	_, err := os.Stat(strings.Fields(d.Calls()[0])[1])
	require.True(t, os.IsNotExist(err), "the script is deleted")

	// An unknown code
	_, code = service("install", "--pairing-code", "XYZ", "--server", srv.URL)
	require.Equal(t, 1, code)

	// Windows: PowerShell, and a User-Agent that gets the PowerShell installer
	w := onDevice(t, "windows")
	w.Admin = true
	w.Answer("powershell ", scriptAnswer(t, "#!/bin/sh\necho installing\n", "", 0))
	*agents = nil
	serviceOK(t, "install", "--pairing-code", "ABC", "--server", srv.URL, "--", "-x")
	require.Regexp(t, `^powershell -NoProfile -ExecutionPolicy Bypass -File \S+ -x$`, w.Calls()[0])
	require.Contains(t, (*agents)[0], "PowerShell")
}

func TestInstallPairingCodeNeedsServer(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	srv, agents := pairingServer(t)
	// A person's session and settings with a server: not used by root
	_, err := auth.SaveSession(&auth.Session{Host: strings.TrimPrefix(srv.URL, "http://"), Token: "t", Username: "u", Org: "o",
		Expires: time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	t.Setenv("PROCY_HOST", srv.URL)
	t.Setenv("HOME", t.TempDir())
	out, code := service("install", "--pairing-code", "ABC")
	require.Equal(t, 2, code)
	require.Contains(t, out, "Which server? Add --server https://procy.example.com")
	require.Empty(t, *agents)
	require.Empty(t, d.Calls())

	_, code = service("install", "--pairing-code", "../../etc", "--server", srv.URL)
	require.Equal(t, 2, code, "a code is letters and digits")
	_, code = service("install", "--server", srv.URL)
	require.Equal(t, 2, code, "a code or a config")
	_, code = service("install", "--pairing-code", "ABC", "--config", "/etc/rport/rport.conf", "--server", srv.URL)
	require.Equal(t, 2, code, "not both")
}

func TestInstallConfig(t *testing.T) {
	for _, c := range []struct{ goos, manager, start string }{
		{"linux", "systemd", "systemctl start rport"},
		{"darwin", "launchd", "launchctl load /Library/LaunchDaemons/rport.plist"},
		{"freebsd", "rc.d", "service rport start"},
		{"linux", "init.d", "/etc/init.d/rport start"},
		{"linux", "service", "service rport start"},
	} {
		d := onDevice(t, c.goos)
		d.Admin = true
		d.Write(t, "/usr/local/bin/rport", "#!/bin/sh\n", 0o755)
		d.Write(t, "/etc/rport/rport.conf", fakedevice.PairedConf, 0o640)
		if c.manager == "systemd" {
			d.Programs["systemctl"] = true
			d.Mkdir(t, "/run/systemd/system")
			d.Answer("systemctl is-active --quiet rport", fakedevice.Answer{Code: 3})
			d.Answer("systemctl show -p LoadState rport", fakedevice.Answer{Out: "LoadState=not-found"})
		}
		d.Answer("pidof rport", fakedevice.Answer{Code: 1})
		d.Answer("/usr/local/bin/rport --service install", fakedevice.Answer{Do: func(devicesvc.Cmd) error {
			d.Install(t, c.manager, "0.30.3")
			return nil
		}})
		out := serviceOK(t, "install", "--config", "/etc/rport/rport.conf")
		require.Contains(t, out, "The Procy client is running.")
		require.Equal(t, []string{"/usr/local/bin/rport --service install --service-user rport --config /etc/rport/rport.conf", c.start},
			filter(d.Calls(), "--service install", "start", "load"), c.goos)
	}

	d := onDevice(t, "darwin")
	d.Admin = true
	d.Write(t, "/usr/local/bin/rport", "#!/bin/sh\n", 0o755)
	d.Write(t, "/etc/rport/rport.conf", "[client]\n  server = \"https://h\"\n", 0o640)
	out, code := service("install", "--config", "/etc/rport/rport.conf")
	require.Equal(t, 1, code)
	require.Contains(t, out, "/etc/rport/rport.conf has no server or credentials. Pair the device: Devices → Add device.")
	require.Empty(t, d.Calls())
}

func filter(calls []string, words ...string) []string {
	var out []string
	for _, c := range calls {
		for _, w := range words {
			if strings.Contains(c, w) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func TestInstallAlreadyInstalled(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	srv, agents := pairingServer(t)
	d.Reset()
	for _, args := range [][]string{
		{"install", "--pairing-code", "ABC", "--server", srv.URL},
		{"install", "--config", "/etc/rport/rport.conf"},
	} {
		out, code := service(args...)
		require.Equal(t, 1, code)
		require.Contains(t, out, "The Procy client is already installed. To update it: procy service update.")
	}
	require.Empty(t, *agents)
	require.Equal(t, []string{"systemctl is-active --quiet rport", "systemctl is-active --quiet rport"}, d.Calls())
}

func TestInstallNoInstallerHere(t *testing.T) {
	for _, goos := range []string{"darwin", "freebsd"} {
		d := onDevice(t, goos)
		d.Admin = true
		srv, agents := pairingServer(t)
		out, code := service("install", "--pairing-code", "ABC", "--server", srv.URL)
		require.Equal(t, 1, code)
		require.Contains(t, out, "There is no installer for this system yet; see "+devicesvc.DocsInstall)
		require.Empty(t, *agents)
		require.Empty(t, d.Calls())
	}
}

func TestInstallNeedsRoot(t *testing.T) {
	d := onDevice(t, "linux")
	srv, agents := pairingServer(t)
	out, code := service("install", "--pairing-code", "ABC", "--server", srv.URL)
	require.Equal(t, 1, code)
	require.Contains(t, out, "Run this as root: sudo /opt/procy/procy service install --pairing-code ABC --server "+srv.URL)
	require.Empty(t, *agents)
	require.Empty(t, d.Calls())
}
