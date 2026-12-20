package devicesvc_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
	"github.com/pohcee/procy-cli/drive/internal/fakedevice"
)

func TestClientPathOrder(t *testing.T) {
	d := fakedevice.New(t, "linux")
	require.Equal(t, "/usr/local/bin/rport", d.System.Paths().Client)
	d.Write(t, "/usr/local/bin/rport", "", 0o755)
	require.Equal(t, "/usr/local/bin/rport", d.System.Paths().Client)
	d.Write(t, "/usr/bin/rport", "", 0o755) // a package install
	require.Equal(t, "/usr/bin/rport", d.System.Paths().Client)

	w := fakedevice.New(t, "windows").System.Paths()
	require.Equal(t, devicesvc.Paths{Client: `C:\Program Files\rport\rport.exe`, Config: `C:\Program Files\rport\rport.conf`,
		Stage: `C:\Program Files\rport\update`, ProcyJSON: `C:\Program Files\rport\procy.json`}, stripGOOS(w))
	for _, goos := range []string{"darwin", "freebsd"} {
		p := fakedevice.New(t, goos).System.Paths()
		require.Equal(t, "/usr/local/bin/rport", p.Client)
		require.Equal(t, "/etc/rport/rport.conf", p.Config)
		require.Empty(t, p.Stage, "no supervised updater on %s", goos)
	}
}

func stripGOOS(p devicesvc.Paths) devicesvc.Paths {
	return devicesvc.Paths{Client: p.Client, Config: p.Config, Stage: p.Stage, ProcyJSON: p.ProcyJSON}
}

func TestWithConfig(t *testing.T) {
	p := fakedevice.New(t, "linux").System.Paths().WithConfig("/opt/rport/rport.conf")
	require.Equal(t, "/opt/rport/rport.conf", p.Config)
	require.Equal(t, "/opt/rport/procy.json", p.ProcyJSON)
	require.Equal(t, "/usr/local/bin/rport", p.Client)
	w := fakedevice.New(t, "windows").System.Paths().WithConfig(`D:\rport\rport.conf`)
	require.Equal(t, `D:\rport\rport.exe`, w.Client)
	require.Equal(t, `D:\rport\update`, w.Stage)
	require.Equal(t, `D:\rport\procy.json`, w.ProcyJSON)
}

func TestDetectManager(t *testing.T) {
	for _, c := range []struct{ goos, manager, want string }{
		{"linux", "systemd", "systemd"},
		{"linux", "init.d", "init.d"},
		{"linux", "service", "service"},
		{"darwin", "launchd", "launchd"},
		{"freebsd", "rc.d", "rc.d"},
		{"windows", "scm", "Windows services"},
	} {
		d := fakedevice.New(t, c.goos)
		p := d.Install(t, c.manager, "0.30.3")
		require.Equal(t, c.want, d.System.Detect(p).Name(), c.manager)
	}
	// systemctl without a running systemd (a container) isn't systemd
	d := fakedevice.New(t, "linux")
	p := d.Install(t, "init.d", "0.30.3")
	d.Programs["systemctl"] = true
	require.Equal(t, "init.d", d.System.Detect(p).Name())
}

// The commands are those of svc() in update_supervisor.sh (and of kardianos/service on macOS and FreeBSD).
func TestManagerCommands(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		goos, manager string
		want          []string // start, stop, restart, status
	}{
		{"linux", "systemd", []string{"systemctl start rport", "systemctl stop rport", "systemctl restart rport", "systemctl is-active --quiet rport"}},
		{"linux", "init.d", []string{"/etc/init.d/rport start", "/etc/init.d/rport stop", "/etc/init.d/rport restart", "pidof rport"}},
		{"linux", "service", []string{"service rport start", "service rport stop", "service rport restart", "pidof rport"}},
		{"freebsd", "rc.d", []string{"service rport start", "service rport stop", "service rport restart", "service rport status"}},
		{"windows", "scm", []string{"scm start", "scm stop", "scm restart", "scm status"}},
	} {
		d := fakedevice.New(t, c.goos)
		m := d.System.Detect(d.Install(t, c.manager, "0.30.3"))
		require.NoError(t, m.Start(ctx))
		require.NoError(t, m.Stop(ctx))
		require.NoError(t, m.Restart(ctx))
		st, err := m.Status(ctx)
		require.NoError(t, err)
		require.Equal(t, devicesvc.Running, st, c.manager)
		require.Equal(t, c.want, d.Calls(), c.manager)

		d.Stop(c.manager)
		st, err = m.Status(ctx)
		require.NoError(t, err)
		require.Equal(t, devicesvc.Stopped, st, c.manager)
	}
	d := fakedevice.New(t, "darwin")
	m := d.System.Detect(d.Install(t, "launchd", "0.30.3"))
	require.NoError(t, m.Start(ctx))
	require.NoError(t, m.Stop(ctx))
	require.Equal(t, []string{"launchctl load /Library/LaunchDaemons/rport.plist", "launchctl unload /Library/LaunchDaemons/rport.plist"}, d.Calls())
}

func TestManagerErrorHasOutput(t *testing.T) {
	d := fakedevice.New(t, "linux")
	m := d.System.Detect(d.Install(t, "systemd", "0.30.3"))
	d.Answer("systemctl start rport", fakedevice.Answer{Out: "Job for rport.service failed.", Code: 1})
	err := m.Start(context.Background())
	require.ErrorContains(t, err, "Job for rport.service failed.")
}

func TestSystemdMissingUnit(t *testing.T) {
	d := fakedevice.New(t, "linux")
	m := d.System.Detect(d.Install(t, "systemd", "0.30.3"))
	d.Stop("systemd")
	d.Answer("systemctl show -p LoadState rport", fakedevice.Answer{Out: "LoadState=not-found\n"})
	st, err := m.Status(context.Background())
	require.NoError(t, err)
	require.Equal(t, devicesvc.Missing, st)
}

func TestNoConfig(t *testing.T) {
	for _, goos := range []string{"linux", "windows", "darwin", "freebsd"} {
		d := fakedevice.New(t, goos)
		d.Programs["systemctl"] = true
		d.Mkdir(t, "/run/systemd/system")
		m := d.System.Detect(d.System.Paths())
		st, err := m.Status(context.Background())
		require.NoError(t, err)
		require.Equal(t, devicesvc.Missing, st, goos)
		require.ErrorIs(t, m.Start(context.Background()), devicesvc.ErrNotInstalled)
		require.Empty(t, d.Calls())
	}
}

func TestProcyJSONOwnership(t *testing.T) {
	d := fakedevice.New(t, "linux")
	const path = "/etc/rport/procy.json"
	good := `{"v":1,"pairing_url":"https://procy.example/pairing","procy_bin":"/usr/local/bin/procy","procy_sha256":"ab","written_by":"install"}`
	d.Write(t, path, good, 0o644)
	pj, err := d.System.ReadProcyJSON(path, true)
	require.NoError(t, err)
	require.Equal(t, devicesvc.ProcyJSON{V: 1, PairingURL: "https://procy.example/pairing", ProcyBin: "/usr/local/bin/procy",
		ProcySHA256: "ab", WrittenBy: "install"}, pj)

	d.Owners[path] = 1000
	_, err = d.System.ReadProcyJSON(path, true)
	require.ErrorContains(t, err, path)
	require.ErrorContains(t, err, "owned")
	_, err = d.System.ReadProcyJSON(path, false) // a person's procy status reads it anyway
	require.NoError(t, err)

	d.Owners[path] = 0
	d.Write(t, path, good, 0o664)
	_, err = d.System.ReadProcyJSON(path, true)
	require.ErrorContains(t, err, path)
	d.Write(t, path, good, 0o646)
	_, err = d.System.ReadProcyJSON(path, true)
	require.ErrorContains(t, err, path)

	for _, bad := range []string{"file:///etc/passwd", "https://u:p@procy.example/pairing", "procy.example"} {
		d.Write(t, path, strings.Replace(good, "https://procy.example/pairing", bad, 1), 0o644)
		_, err = d.System.ReadProcyJSON(path, true)
		require.ErrorContains(t, err, "pairing_url", bad)
	}
}

// A client and a config without a service, as set up by hand.
func TestSysvMissing(t *testing.T) {
	d := fakedevice.New(t, "linux")
	p := d.System.Paths()
	d.Write(t, p.Client, "#!/bin/sh\n", 0o755)
	d.Write(t, p.Config, fakedevice.PairedConf, 0o640)
	d.Answer("pidof rport", fakedevice.Answer{Code: 1})
	st, err := d.System.Detect(p).Status(context.Background())
	require.NoError(t, err)
	require.Equal(t, devicesvc.Missing, st)
}
