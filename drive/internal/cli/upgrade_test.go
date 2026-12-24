//go:build !windows

package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"1.11.0", "1.10.0", true}, {"1.10.0", "1.9.9", true}, {"2.0.0", "1.99.99", true}, {"1.10.1", "1.10.0", true},
		{"1.10.0", "1.10.0", false}, {"1.9.0", "1.10.0", false}, {"1.10.0", "dev", false}, {"dev", "1.0.0", false},
		{"", "1.0.0", false}, {"v1.2.0", "1.1.0", true}, {"1.2.0-rc1", "1.1.0", true}, {"1.10", "1.10.0", false},
	} {
		require.Equal(t, c.want, newer(c.a, c.b), "%s > %s", c.a, c.b)
	}
}

const fakeInstaller = "#!/bin/bash\necho \"installer ran\"\ntouch \"$MARKER\"\n"

// releases is a fake of the GitHub releases of procy-cli, whose newest is latest.
type releases struct {
	latest  string
	script  string
	sum     string // of install.sh in checksums.txt; that of script if ""
	asked   atomic.Int32
	install string // where the procy of the installer is
	marker  string
}

func fakeReleases(t *testing.T, latest string) *releases {
	t.Helper()
	setup(t)
	r := &releases{latest: latest, script: fakeInstaller}
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, req *http.Request) {
		r.asked.Add(1)
		http.Redirect(w, req, "/releases/tag/"+r.latest, http.StatusFound)
	})
	mux.HandleFunc("/releases/download/{v}/install.sh", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(r.script))
	})
	mux.HandleFunc("/releases/download/{v}/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		sum := r.sum
		if sum == "" {
			s := sha256.Sum256([]byte(r.script))
			sum = hex.EncodeToString(s[:])
		}
		_, _ = fmt.Fprintf(w, "%s  procy-linux-amd64\n%s  install.sh\n", sum, sum)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("PROCY_RELEASES", srv.URL+"/releases")
	t.Setenv("PROCY_NO_UPDATE_CHECK", "")
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	r.install = filepath.Join(data, "procy", "bin", "procy")
	require.NoError(t, os.MkdirAll(filepath.Dir(r.install), 0o755))
	require.NoError(t, os.WriteFile(r.install, []byte("program"), 0o755)) //nolint:gosec // a fake program
	r.marker = filepath.Join(t.TempDir(), "ran")
	t.Setenv("MARKER", r.marker)
	oldVersion, oldOwn, oldTerminal, oldWait := Version, ownProgram, stderrIsTerminal, checkWait
	t.Cleanup(func() { Version, ownProgram, stderrIsTerminal, checkWait = oldVersion, oldOwn, oldTerminal, oldWait })
	Version = "1.10.0"
	ownProgram = func() (string, error) { return r.install, nil }
	checkWait = 5 * time.Second
	return r
}

func (r *releases) ran() bool { _, err := os.Stat(r.marker); return err == nil }

func TestUpgrade(t *testing.T) {
	r := fakeReleases(t, "1.11.0")
	out := ok(t, "upgrade", "--check")
	require.Contains(t, out, "procy 1.11.0 is out (this is 1.10.0)")
	require.False(t, r.ran())

	out = ok(t, "upgrade")
	require.Contains(t, out, "Upgrading procy 1.10.0 to 1.11.0")
	require.Contains(t, out, "installer ran")
	require.True(t, r.ran())
}

func TestUpgradeNewestAlready(t *testing.T) {
	r := fakeReleases(t, "1.10.0")
	require.Contains(t, ok(t, "upgrade"), "procy 1.10.0 is the newest release.")
	Version = "1.12.0"
	require.Contains(t, ok(t, "upgrade"), "is the newest release.")
	require.False(t, r.ran())
}

func TestUpgradeDamaged(t *testing.T) {
	r := fakeReleases(t, "1.11.0")
	r.sum = "00"
	fails(t, "checksum isn't that of the release", "upgrade")
	require.False(t, r.ran())
}

func TestUpgradeOnlyThatOfTheInstaller(t *testing.T) {
	r := fakeReleases(t, "1.11.0")
	other := filepath.Join(t.TempDir(), "procy")
	require.NoError(t, os.WriteFile(other, []byte("client's"), 0o755)) //nolint:gosec // a fake program
	ownProgram = func() (string, error) { return other, nil }
	fails(t, "procy service update", "upgrade")
	clone := filepath.Join(t.TempDir(), "procy-drive")
	require.NoError(t, os.WriteFile(clone, []byte("clone's"), 0o755)) //nolint:gosec // a fake program
	ownProgram = func() (string, error) { return clone, nil }
	fails(t, "git pull", "upgrade")
	require.False(t, r.ran())

	// Its own link procy-drive is the program of the installer.
	link := filepath.Join(filepath.Dir(r.install), "procy-drive")
	require.NoError(t, os.Link(r.install, link))
	ownProgram = func() (string, error) { return link, nil }
	ok(t, "upgrade")
	require.True(t, r.ran())
}

func TestUpgradeNotice(t *testing.T) {
	r := fakeReleases(t, "1.11.0")
	stderrIsTerminal = func() bool { return true }

	// The first command asks, and tells; the next ones neither, for a day.
	out, _ := procy("whoami")
	require.Contains(t, out, "procy 1.11.0 is out (this is 1.10.0). Upgrade with: procy upgrade")
	require.EqualValues(t, 1, r.asked.Load())
	out, _ = procy("whoami")
	require.NotContains(t, out, "is out")
	require.EqualValues(t, 1, r.asked.Load())

	// A day later it tells again, from what it knows, and asks again.
	s := readUpgradeState()
	s.Checked, s.Told = s.Checked.Add(-checkEvery), s.Told.Add(-checkEvery)
	writeUpgradeState(s)
	out, _ = procy("whoami")
	require.Contains(t, out, "procy 1.11.0 is out")
	require.EqualValues(t, 2, r.asked.Load())

	// Not for the commands about procy itself.
	writeUpgradeState(upgradeState{})
	for _, args := range [][]string{{"version"}, {"help"}, {"--version"}} {
		out, _ = procy(args...)
		require.NotContains(t, out, "is out", args)
	}
	require.EqualValues(t, 2, r.asked.Load())
}

func TestUpgradeNoticeOff(t *testing.T) {
	r := fakeReleases(t, "1.11.0")
	stderrIsTerminal = func() bool { return true }
	t.Setenv("PROCY_NO_UPDATE_CHECK", "1")
	out, _ := procy("whoami")
	require.NotContains(t, out, "is out")

	// Nor where nobody reads it, nor for another procy, nor for one that is up to date.
	t.Setenv("PROCY_NO_UPDATE_CHECK", "")
	stderrIsTerminal = func() bool { return false }
	out, _ = procy("whoami")
	require.NotContains(t, out, "is out")
	stderrIsTerminal = func() bool { return true }
	ownProgram = func() (string, error) { return "/usr/bin/procy", nil }
	out, _ = procy("whoami")
	require.NotContains(t, out, "is out")
	require.EqualValues(t, 0, r.asked.Load())
	ownProgram = func() (string, error) { return r.install, nil }
	r.latest = "1.10.0"
	out, _ = procy("whoami")
	require.NotContains(t, out, "is out")
	require.EqualValues(t, 1, r.asked.Load())
}

// The program that ssh runs in its place doesn't stop the check.
func TestUpgradeNoticeBeforeReplace(t *testing.T) {
	fakeReleases(t, "1.11.0")
	stderrIsTerminal = func() bool { return true }
	c := newApp(nil, os.Stdout, os.Stdout).startUpgradeCheck("ssh")
	require.NotNil(t, c)
	finishUpgradeCheck()
	require.Equal(t, "1.11.0", readUpgradeState().Latest)
}
