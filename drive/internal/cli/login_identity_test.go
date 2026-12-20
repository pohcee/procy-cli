package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/fakedevice"
)

func runningAs(t *testing.T, name string, system bool) {
	old := currentAccount
	currentAccount = func() (string, bool, error) { return name, system, nil }
	t.Cleanup(func() { currentAccount = old })
}

// filesUnder lists the files of a folder with their contents.
func filesUnder(dir string) map[string]string {
	files := map[string]string{}
	_ = filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			b, _ := os.ReadFile(path) //nolint:gosec // G122: a test folder
			files[path] = string(b)
		}
		return nil
	})
	return files
}

func TestLoginRefusesTheDeviceAccount(t *testing.T) {
	d := onDevice(t, "linux")
	d.Install(t, "systemd", "0.30.3")
	s, _ := setup(t)
	deviceSystem = d.System
	dir, err := auth.ConfigDir()
	require.NoError(t, err)

	runningAs(t, "rport", false)
	out, code := procy("login", "--host", s.URL)
	require.Equal(t, 1, code)
	require.Contains(t, out, "procy login doesn't run as the device client's account (rport). Sign in as yourself")
	require.Empty(t, filesUnder(dir), "no file written")

	// The account of the client's service, as the installer's -a sets it
	d.Write(t, "/etc/systemd/system/rport.service", "[Service]\nUser=svc-procy\nExecStart=/usr/local/bin/rport -c /etc/rport/rport.conf\n", 0o644)
	runningAs(t, "svc-procy", false)
	_, code = procy("login", "--host", s.URL)
	require.Equal(t, 1, code)

	// Windows: Local System
	runningAs(t, `NT AUTHORITY\SYSTEM`, true)
	out, code = procy("login", "--host", s.URL)
	require.Equal(t, 1, code)
	require.Contains(t, out, "procy login doesn't run as the device client's account (Local System). Sign in as yourself")
	require.Empty(t, filesUnder(dir))
}

func TestLoginAsRootStaysRoots(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	s, _ := setup(t)
	deviceSystem = d.System
	before := filesUnder(d.Root)
	runningAs(t, "root", false)
	out, code := procy("login", "--host", s.URL)
	require.Equal(t, 0, code, out)
	dir, err := auth.ConfigDir()
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(dir, "session.json"), "root's own config folder")
	require.Equal(t, before, filesUnder(d.Root), "/etc/rport and the service are unchanged")
	for _, c := range d.Calls() {
		require.NotContains(t, c, "systemctl start")
		require.NotContains(t, c, "systemctl restart")
	}
	require.NotContains(t, fakedevice.PairedConf, "session")
}
