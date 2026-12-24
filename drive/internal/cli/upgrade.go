package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/people"
)

const usageUpgrade = `Usage: procy upgrade [--check]
  Install the newest release of procy for the person who runs it, as the installer does:
    curl -fsSL https://procy.sh/install-cli | bash
    irm https://procy.sh/install-cli.ps1 | iex      (Windows, in PowerShell)

  --check   Only tell whether there is a newer release.

Once a day procy asks which release is the newest, and tells on a terminal when there is a newer one.
PROCY_NO_UPDATE_CHECK=1 turns that off. A procy that came with the Procy client of a device is updated with the
client (procy service update), and that of a clone of procy-cli with the clone.
`

const (
	// checkEvery is how often procy asks for the newest release, and how often it tells about it.
	checkEvery = 24 * time.Hour
	// checkAgain is how soon it asks again when it couldn't.
	checkAgain = 4 * time.Hour
)

var (
	// checkTimeout is how long the daily check may take.
	checkTimeout = 5 * time.Second
	// checkWait is how long a command that is done waits for the daily check.
	checkWait = time.Second
	// ownProgram is the program that runs; a variable for the tests.
	ownProgram = os.Executable
)

// releasesURL is where the releases are. PROCY_RELEASES names another place, as for the commands of a clone.
func releasesURL() string {
	if u := os.Getenv("PROCY_RELEASES"); u != "" {
		return strings.TrimRight(u, "/")
	}
	return "https://github.com/pohcee/procy-cli/releases"
}

func releaseClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// latestRelease is the version of the newest release: GitHub sends releases/latest on to its tag, without the
// rate limit of its API.
func latestRelease(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, releasesURL()+"/latest", nil)
	if err != nil {
		return "", err
	}
	resp, err := releaseClient().Do(req)
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode < 300 || resp.StatusCode > 399 || !strings.Contains(loc, "/tag/") {
		return "", fmt.Errorf("can't tell which release is the newest (%s: %s)", releasesURL(), resp.Status)
	}
	v := path.Base(loc)
	if _, ok := versionParts(v); !ok {
		return "", fmt.Errorf("the newest release has a version that procy doesn't know: %q", v)
	}
	return v, nil
}

// versionParts are the numbers of a version such as 1.10.0, without what follows - or +.
func versionParts(v string) ([]int, bool) {
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	var parts []int
	for p := range strings.SplitSeq(v, ".") {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil, false
		}
		parts = append(parts, n)
	}
	return parts, len(parts) > 0
}

// newer tells whether version a is newer than b. A version that isn't one isn't newer, nor older.
func newer(a, b string) bool {
	pa, okA := versionParts(a)
	pb, okB := versionParts(b)
	return okA && okB && slices.Compare(pa, pb) > 0
}

// installedPath is the place of the procy of the installer.
func installedPath() string {
	if runtime.GOOS == "windows" {
		if d := os.Getenv("LOCALAPPDATA"); d != "" {
			return filepath.Join(d, "Programs", "Procy", "procy.exe")
		}
		return ""
	}
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "procy", "bin", "procy")
}

// installed tells whether this program is the one of the installer, which procy upgrade replaces, and gives its path.
func installed() (self string, ok bool) {
	self, err := ownProgram()
	if err != nil {
		return "", false
	}
	if p, err := filepath.EvalSymlinks(self); err == nil {
		self = p
	}
	want := installedPath()
	if want == "" {
		return self, false
	}
	a, errA := os.Stat(self)
	b, errB := os.Stat(want)
	return self, errA == nil && errB == nil && os.SameFile(a, b)
}

// upgradeState is what the daily check keeps.
type upgradeState struct {
	Checked time.Time `json:"checked"`
	Latest  string    `json:"latest,omitempty"`
	Told    time.Time `json:"told"`
}

func upgradeStatePath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "procy", "upgrade.json")
}

func readUpgradeState() upgradeState {
	var s upgradeState
	if p := upgradeStatePath(); p != "" {
		if b, err := os.ReadFile(p); err == nil { //nolint:gosec // G304: our own file
			_ = json.Unmarshal(b, &s)
		}
	}
	return s
}

func writeUpgradeState(s upgradeState) {
	p := upgradeStatePath()
	if p == "" || os.MkdirAll(filepath.Dir(p), 0o700) != nil {
		return
	}
	b, _ := json.Marshal(s)
	tmp := p + ".tmp" + strconv.Itoa(os.Getpid())
	if os.WriteFile(tmp, b, 0o600) == nil && os.Rename(tmp, p) != nil {
		_ = os.Remove(tmp)
	}
}

// noCheck are the commands without the daily check: those that only tell about procy, those of the device client and
// of drives, which run as an administrator or in the background, and completion, which nobody reads.
var noCheck = []string{"version", "upgrade", "help", "licenses", "completion", "service"}

// upgradeCheck is the daily check of a command.
type upgradeCheck struct {
	a     *app
	mu    sync.Mutex
	state upgradeState
	done  chan struct{} // closed when the check is done; nil when there is none
}

var (
	pending   *upgradeCheck // the check of this command, for replaceSelf
	pendingMu sync.Mutex
)

// startUpgradeCheck tells about a newer release that an earlier check found, and asks again once a day, in the
// background. Only the procy of the installer does it, and only for a person at a terminal.
func (a *app) startUpgradeCheck(command string) *upgradeCheck {
	if a.unseen || slices.Contains(noCheck, command) || hiddenCommand(command) || os.Getenv("PROCY_NO_UPDATE_CHECK") != "" ||
		!stderrIsTerminal() {
		return nil
	}
	if _, ok := versionParts(Version); !ok {
		return nil
	}
	if _, ok := installed(); !ok {
		return nil
	}
	c := &upgradeCheck{a: a, state: readUpgradeState()}
	c.tell()
	now := time.Now()
	if now.Sub(c.state.Checked) < checkEvery && !c.state.Checked.After(now) {
		return c
	}
	c.done = make(chan struct{})
	go func() {
		defer close(c.done)
		ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
		defer cancel()
		v, err := latestRelease(ctx)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.state.Checked = time.Now()
		if err != nil {
			c.state.Checked = c.state.Checked.Add(checkAgain - checkEvery)
		} else {
			c.state.Latest = v
		}
		writeUpgradeState(c.state)
	}()
	pendingMu.Lock()
	pending = c
	pendingMu.Unlock()
	return c
}

// tell says that there is a newer release, once a day.
func (c *upgradeCheck) tell() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if !newer(c.state.Latest, Version) || now.Sub(c.state.Told) < checkEvery && !c.state.Told.After(now) {
		return
	}
	c.a.note("procy %s is out (this is %s). Upgrade with: %s upgrade", c.state.Latest, Version, c.a.name)
	c.state.Told = now
	writeUpgradeState(c.state)
}

// finish waits a moment for the check, and tells what it found.
func (c *upgradeCheck) finish() {
	if c == nil || c.done == nil {
		return
	}
	select {
	case <-c.done:
		c.tell()
	case <-time.After(checkWait):
	}
}

// finishUpgradeCheck is finish for a command that runs another program in its place.
func finishUpgradeCheck() {
	pendingMu.Lock()
	c := pending
	pendingMu.Unlock()
	c.finish()
}

// upgrade is procy upgrade.
func (a *app) upgrade(ctx context.Context, p *params) error {
	check := false
	if err := a.options(p, map[string]*bool{"--check": &check}); err != nil {
		return err
	}
	if len(p.words) > 0 {
		return people.Failf("procy upgrade takes no arguments (see procy help upgrade).")
	}
	latest, err := latestRelease(ctx)
	if err != nil {
		return err
	}
	s := readUpgradeState()
	s.Checked, s.Latest = time.Now(), latest
	writeUpgradeState(s)
	if !newer(latest, Version) && (Version == latest || newer(Version, latest)) {
		a.say("procy %s is the newest release.", Version)
		return nil
	}
	if check {
		a.say("procy %s is out (this is %s). Upgrade with: %s upgrade", latest, Version, a.name)
		return nil
	}
	self, ok := installed()
	if !ok {
		return a.notInstalled(self)
	}
	a.say("Upgrading procy %s to %s...", Version, latest)
	return a.runInstaller(ctx, latest)
}

// notInstalled says how this procy is updated, as procy upgrade only replaces that of the installer.
func (a *app) notInstalled(self string) error {
	if self == "" {
		self = "this procy"
	}
	if filepath.Base(self) == "procy-drive" {
		return people.Failf("%s is that of a clone of procy-cli: it is updated with the clone (git pull).", self)
	}
	install := "curl -fsSL https://procy.sh/install-cli | bash"
	if runtime.GOOS == "windows" {
		install = "irm https://procy.sh/install-cli.ps1 | iex"
	}
	return people.Failf("procy upgrade only replaces the procy of the installer, and this is %s. If it came with the "+
		"Procy client of this device, it is updated with the client: procy service update. To install procy for "+
		"yourself: %s", self, install)
}

// runInstaller downloads the installer of a release, checks it, and runs it.
func (a *app) runInstaller(ctx context.Context, version string) error {
	name, shell := "install.sh", []string{"bash"}
	if runtime.GOOS == "windows" {
		name, shell = "install.ps1", []string{"powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File"}
	}
	url := releasesURL() + "/download/" + version + "/"
	script, err := download(ctx, url+name)
	if err != nil {
		return err
	}
	sums, err := download(ctx, url+"checksums.txt")
	if err != nil {
		return err
	}
	if want, got := checksumOf(sums, name), sha256.Sum256(script); want == "" || want != hex.EncodeToString(got[:]) {
		return people.Failf("The download of %s is damaged: its checksum isn't that of the release. Nothing was installed.", name)
	}
	dir, err := os.MkdirTemp("", "procy-upgrade-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, script, 0o600); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, shell[0], append(shell[1:], file)...) //nolint:gosec // G204: the installer of the release
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.in, a.out, a.err
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return exitWith(ee.ExitCode()) // the installer said why
		}
		return fmt.Errorf("can't run the installer: %w", err)
	}
	return nil
}

func download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("can't download %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("can't download %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16<<20))
}

// checksumOf is the SHA-256 of a file in a checksums.txt of sha256sum.
func checksumOf(sums []byte, name string) string {
	s := bufio.NewScanner(bytes.NewReader(sums))
	for s.Scan() {
		f := strings.Fields(s.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			return strings.ToLower(f[0])
		}
	}
	return ""
}
