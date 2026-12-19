package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
)

var (
	// waitEvery is how often update --wait reads the result.
	waitEvery = time.Second
	// waitAppear is how long update --wait waits for the supervisor to start; the script may have had nothing
	// to do.
	waitAppear = 20 * time.Second
	// waitMost is how long the supervisor may take: its health check, the rollback and a margin.
	waitMost = 10 * time.Minute
)

// pairingURL is where the update script is: --server, else procy.json. Never a person's session or settings: this
// runs as root.
func (a *app) pairingURL(s devicesvc.System, paths devicesvc.Paths, server string) (string, error) {
	if server != "" {
		u, err := serverURL(server)
		if err != nil {
			return "", a.usageError("%s", err)
		}
		return u + "/pairing", nil
	}
	pj, err := s.ReadProcyJSON(paths.ProcyJSON, true)
	if errors.Is(err, fs.ErrNotExist) || err == nil && pj.PairingURL == "" {
		return "", fmt.Errorf("which server? This device doesn't know it yet (%s comes with its next update). Add --server https://procy.example.com", paths.ProcyJSON)
	}
	if err != nil {
		return "", err
	}
	return strings.TrimRight(pj.PairingURL, "/"), nil
}

// serviceUpdate runs the server's update script as the Client update library entry does. The script stages the
// new client and starts the supervisor, which swaps, checks the connection and rolls back; procy only waits for
// its result.
func (a *app) serviceUpdate(ctx context.Context, s devicesvc.System, paths devicesvc.Paths, o *serviceArgs) error {
	if o.status {
		if o.pass != nil || o.server != "" || o.unstable {
			return a.usageError("update --status takes only --json.")
		}
		return a.updateStatus(s, paths, o.json)
	}
	if o.wait && o.noWait {
		return a.usageError("Either --wait or --no-wait.")
	}
	if !s.HasInstaller() {
		a.note("There is no installer for this system yet; see %s", devicesvc.DocsInstall)
		return exitWith(devicesvc.ExitError)
	}
	if o.server != "" {
		if _, err := serverURL(o.server); err != nil {
			return a.usageError("%s", err)
		}
	}
	if s.IsAdmin == nil || !s.IsAdmin() {
		return a.elevate(ctx, s, o)
	}
	url, err := a.pairingURL(s, paths, o.server)
	if err != nil {
		return err
	}
	file, cleanup, err := a.fetcher(s).Fetch(ctx, s, url+"/update", "rport-update"+scriptExt(s))
	if err != nil {
		return err
	}
	defer cleanup()
	args := []string{"-n", "-m"}
	if s.GOOS == "windows" {
		args = []string{"-m"}
	}
	if o.unstable {
		args = append(args, "-t")
	}
	began := time.Now().Add(-5 * time.Second)
	if err := a.runScript(ctx, s, file, append(args, o.pass...)); err != nil {
		return err
	}
	if o.noWait || !o.wait && !isTerminal() {
		return nil
	}
	return a.waitForUpdate(ctx, s, paths, began)
}

// waitForUpdate shows the supervisor's result of the update that began after began.
func (a *app) waitForUpdate(ctx context.Context, s devicesvc.System, paths devicesvc.Paths, began time.Time) error {
	appear, most := time.Now().Add(waitAppear), time.Now().Add(waitMost)
	said := false
	for {
		u, _, err := s.ReadUpdateStatus(paths)
		started, perr := time.Parse(time.RFC3339, u.Started)
		ours := err == nil && perr == nil && !started.Before(began.Truncate(time.Second))
		switch {
		case ours && u.Status != "running":
			a.say("Last update: %s", u)
			return exitWith(u.Code())
		case !ours && time.Now().After(appear):
			return nil // nothing was started: the script said why
		case time.Now().After(most):
			return fmt.Errorf("the update is still running after %s; see %s service update --status", waitMost, a.name)
		case ours && !said:
			a.note("Waiting for the client to connect after the update… (Ctrl-C stops waiting, not the update)")
			said = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(waitEvery):
		}
	}
}

// updateStatus shows status.json of the supervisor.
func (a *app) updateStatus(s devicesvc.System, paths devicesvc.Paths, asJSON bool) error {
	u, raw, err := s.ReadUpdateStatus(paths)
	if errors.Is(err, fs.ErrNotExist) {
		if !asJSON {
			a.say("No update recorded.")
		}
		return exitWith(devicesvc.ExitNoUpdate)
	}
	if err != nil {
		return err
	}
	if asJSON {
		_, err := a.out.Write(raw)
		if err != nil {
			return err
		}
		return exitWith(u.Code())
	}
	a.say("Last update: %s", u)
	if u.Status == "success" && u.Message != "" {
		a.say("%s", u.Message)
	}
	return exitWith(u.Code())
}
