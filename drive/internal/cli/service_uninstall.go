package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
)

// serviceUninstall removes the device client the way it was installed: the update script's -u (Linux), the
// uninstall.bat the installer wrote (Windows), rport --service uninstall (a client set up by hand). A person's
// session stays. It asks here, where the person is, and removes in a procy of its own (uninstallNow).
func (a *app) serviceUninstall(ctx context.Context, s devicesvc.System, paths devicesvc.Paths, o *serviceArgs) error {
	if o.pass != nil && s.GOOS != "linux" {
		return a.usageError("Only the Linux uninstall takes options after --.")
	}
	if o.server != "" {
		if _, err := serverURL(o.server); err != nil {
			return a.usageError("%s", err)
		}
	}
	m := s.Detect(paths)
	if m.Name() == "none" {
		return devicesvc.ErrNotInstalled
	}
	if s.GOOS == "windows" && !s.Exists(uninstaller(paths)) {
		a.note("The Procy client was installed with its MSI: uninstall it in Settings → Apps (Procy client, or RPort client).")
		return exitWith(devicesvc.ExitError)
	}
	if a.mayAct(s, o) {
		if err := a.askOffline(s, o, "Uninstalling the Procy client takes this device offline, and nobody can install it again through Procy."); err != nil {
			return err
		}
	}
	if a.mayAct(s, o) && !o.yes {
		if !a.interactive() || !a.confirm("Remove the Procy client from this computer? It is then no longer a device. [y/N] ") {
			a.note("Nothing removed. To remove the Procy client without a question: %s service uninstall --yes", a.name)
			return exitWith(devicesvc.ExitError)
		}
		o.sayYes()
	}
	if !isAdmin(s) {
		return a.elevate(ctx, s, o)
	}
	if s.GOOS == "linux" { // before the client is touched
		if _, err := a.pairingURL(s, paths, o.server); err != nil {
			return err
		}
	}
	return a.detached(ctx, s, o)
}

func uninstaller(paths devicesvc.Paths) string { return installFolder(paths) + `\uninstall.bat` }

// installFolder is the client's folder on Windows.
func installFolder(paths devicesvc.Paths) string {
	return paths.Client[:strings.LastIndex(paths.Client, `\`)]
}

func (a *app) uninstallNow(ctx context.Context, s devicesvc.System, paths devicesvc.Paths, o *serviceArgs) error {
	m := s.Detect(paths)
	switch {
	case s.GOOS == "windows":
		c := devicesvc.Cmd{Name: "cmd", Args: []string{"/c", uninstaller(paths)}, Stdout: a.out, Stderr: a.err}
		if s.Root == "" {
			c.Name = devicesvc.SystemProgram("cmd")
		}
		err := s.Run(ctx, c)
		// The file deletes itself, and cmd may then end with an error: what counts is what is left.
		if st, serr := m.Status(ctx); serr == nil && st == devicesvc.Missing && !s.Exists(paths.Client) {
			return nil
		}
		return errors.Join(errors.New("the Procy client wasn't removed completely"), err)
	case s.HasInstaller():
		url, err := a.pairingURL(s, paths, o.server)
		if err != nil {
			return err
		}
		file, cleanup, err := a.fetch(ctx, s, url+"/update", "rport-update")
		if err != nil {
			return err
		}
		defer cleanup()
		return a.runScript(ctx, s, file, append([]string{"-u"}, o.pass...))
	}
	if st, _ := m.Status(ctx); st == devicesvc.Running {
		if err := m.Stop(ctx); err != nil {
			return err
		}
	}
	c := devicesvc.Cmd{Name: paths.Client, Args: []string{"--service", "uninstall", "--config", paths.Config}, Stdout: a.out, Stderr: a.err}
	if err := s.Run(ctx, c); err != nil {
		return fmt.Errorf("%s: %w", c, err)
	}
	a.say("The service of the Procy client is removed. %s and %s stay; delete them if you no longer need them.",
		paths.Client, paths.Config[:strings.LastIndex(paths.Config, "/")])
	return nil
}

// confirm asks a question at the terminal.
func (a *app) confirm(question string) bool {
	in, done, err := a.terminal()
	if err != nil {
		return false
	}
	defer done()
	_, _ = fmt.Fprint(a.err, question)
	line, _ := bufio.NewReader(in).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}
