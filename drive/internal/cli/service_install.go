package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
	"github.com/pohcee/procy-server/share/switches"
)

// httpClient fetches the server's scripts, for tests.
var httpClient = &http.Client{Timeout: 2 * time.Minute, CheckRedirect: devicesvc.SafeRedirect}

var pairingCode = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// serverURL takes the address of a server as a person writes it: procy.example.com or https://procy.example.com.
func serverURL(s string) (string, error) {
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	s = strings.TrimRight(s, "/")
	if err := devicesvc.CheckURL(s); err != nil {
		return "", fmt.Errorf("--server %s %w", s, err)
	}
	return s, nil
}

// fetch gets a script of the server, which is then run as root.
func (a *app) fetch(ctx context.Context, s devicesvc.System, address, name string) (string, func(), error) {
	if u, err := url.Parse(address); err == nil && u.Scheme == "http" && !isLoopback(u.Hostname()) {
		a.note("⚠️ %s has no encryption: anybody on the way can change what runs here as administrator. Use https.", u.Host)
	}
	return a.fetcher(s).Fetch(ctx, s, address, name+scriptExt(s))
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func (a *app) fetcher(s devicesvc.System) *devicesvc.Fetcher {
	ua := "procy/" + Version
	if s.GOOS == "windows" {
		ua += " WindowsPowerShell" // the server sends the PowerShell scripts to PowerShell
	}
	return &devicesvc.Fetcher{Client: httpClient, UserAgent: ua, Out: a.err}
}

func (a *app) usageError(format string, args ...any) error {
	a.note(format, args...)
	return errUsage
}

// runScript runs a script of the server, its output and exit status passing through.
func (a *app) runScript(ctx context.Context, s devicesvc.System, file string, args []string) error {
	c := s.ScriptCmd(a.unseen, file, args...)
	if !a.unseen {
		c.Stdin = os.Stdin
	}
	c.Stdout, c.Stderr = a.out, a.err
	err := s.Run(ctx, c)
	if code := devicesvc.ExitCode(err); code > 0 {
		return exitWith(code)
	}
	return err
}

// installed refuses a second installation.
func (a *app) installed(ctx context.Context, s devicesvc.System, paths devicesvc.Paths) error {
	if st, err := s.Detect(paths).Status(ctx); err == nil && st == devicesvc.Missing {
		return nil
	}
	a.note("The Procy client is already installed. To update it: %s service update.", a.name)
	return exitWith(devicesvc.ExitError)
}

// serviceInstall pairs this computer with the server's installer, or installs the service of a client set up by
// hand. Neither creates a user, sudo rules or a config.
func (a *app) serviceInstall(ctx context.Context, s devicesvc.System, paths devicesvc.Paths, o *serviceArgs) error {
	switch {
	case o.pairingCode != "" && o.config != "":
		return a.usageError("Either --pairing-code or --config, not both.")
	case o.pairingCode == "" && o.config == "":
		return a.usageError("Add --pairing-code CODE --server URL (Devices → Add device shows them), or --config FILE.")
	case o.pairingCode != "" && !pairingCode.MatchString(o.pairingCode):
		return a.usageError("%s isn't a pairing code.", o.pairingCode)
	case o.pairingCode != "" && o.server == "":
		return a.usageError("Which server? Add --server https://procy.example.com")
	case o.config != "" && o.pass != nil:
		return a.usageError("--config takes no installer options.")
	}
	if o.pairingCode != "" && !s.HasInstaller() {
		a.note("There is no installer for this system yet; see %s", devicesvc.DocsInstall)
		return exitWith(devicesvc.ExitError)
	}
	var server string
	if o.pairingCode != "" {
		var err error
		if server, err = serverURL(o.server); err != nil {
			return a.usageError("%s", err)
		}
	}
	if !isAdmin(s) {
		return a.elevate(ctx, s, o)
	}
	if err := a.installed(ctx, s, paths); err != nil {
		return err
	}
	if o.config != "" {
		return a.installConfig(ctx, s, paths)
	}
	file, cleanup, err := a.fetch(ctx, s, server+"/pairing/"+o.pairingCode, "rport-installer")
	if err != nil {
		return err
	}
	defer cleanup()
	return a.runScript(ctx, s, file, o.pass)
}

func scriptExt(s devicesvc.System) string {
	if s.GOOS == "windows" {
		return ".ps1"
	}
	return ".sh"
}

// installConfig installs the service as the installer does: rport --service install, then start.
func (a *app) installConfig(ctx context.Context, s devicesvc.System, paths devicesvc.Paths) error {
	d, err := switches.Read(s.Path(paths.Config))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s doesn't exist", paths.Config)
		}
		return errors.New(strings.ReplaceAll(err.Error(), s.Path(paths.Config), paths.Config))
	}
	if !d.Paired {
		a.note("%s has no server or credentials. Pair the device: Devices → Add device.", paths.Config)
		return exitWith(devicesvc.ExitError)
	}
	if !s.Exists(paths.Client) {
		return fmt.Errorf("there is no client at %s: unpack the client archive there first", paths.Client)
	}
	if err := s.CheckProgram(paths.Client); err != nil {
		if s.GOOS == "windows" {
			return fmt.Errorf("%w. Put the client and its config into %s", err, devicesvc.Default().Client)
		}
		return fmt.Errorf("%w. It becomes the program of a service: sudo chown root %s && sudo chmod 755 %s", err, paths.Client, paths.Client)
	}
	args := []string{"--service", "install", "--service-user", "rport", "--config", paths.Config}
	if s.GOOS == "windows" {
		args = []string{"--service", "install", "--config", paths.Config}
	}
	c := devicesvc.Cmd{Name: paths.Client, Args: args, Stdout: a.out, Stderr: a.err}
	if err := s.Run(ctx, c); err != nil {
		return fmt.Errorf("%s: %w", c, err)
	}
	if err := devicesvc.StartRunning(ctx, s.Detect(paths)); err != nil {
		return fmt.Errorf("the service is installed, but: %w", err)
	}
	a.say("The Procy client is running.")
	return nil
}
