package cli

import (
	"bufio"
	"context"
	"fmt"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
)

// serviceUninstall removes the device client the way it was installed: the update script's -u (Linux), the
// uninstall.bat the installer wrote (Windows), rport --service uninstall (a client set up by hand). A person's
// session and procy itself stay.
func (a *app) serviceUninstall(ctx context.Context, s devicesvc.System, paths devicesvc.Paths, o *serviceArgs) error {
	if o.pass != nil && s.GOOS != "linux" {
		return a.usageError("Only the Linux uninstall takes options after --.")
	}
	if o.server != "" {
		if _, err := serverURL(o.server); err != nil {
			return a.usageError("%s", err)
		}
	}
	if s.IsAdmin == nil || !s.IsAdmin() {
		return a.elevate(ctx, s, o)
	}
	m := s.Detect(paths)
	if m.Name() == "none" {
		return devicesvc.ErrNotInstalled
	}
	if !o.yes {
		if !isTerminal() || !a.confirm("Remove the Procy client from this computer? It is then no longer a device. [y/N] ") {
			a.note("Nothing removed. To remove the Procy client without a question: %s service uninstall --yes", a.name)
			return exitWith(devicesvc.ExitError)
		}
	}
	switch {
	case s.GOOS == "windows":
		bat := paths.Client[:strings.LastIndex(paths.Client, `\`)] + `\uninstall.bat`
		if !s.Exists(bat) {
			a.note("The Procy client was installed with its MSI: uninstall it in Settings → Apps (Procy client, or RPort client).")
			return exitWith(devicesvc.ExitError)
		}
		err := s.Run(ctx, devicesvc.Cmd{Name: "cmd", Args: []string{"/c", bat}, Stdout: a.out, Stderr: a.err})
		if code := devicesvc.ExitCode(err); code > 0 {
			return exitWith(code)
		}
		return err
	case s.HasInstaller():
		url, err := a.pairingURL(s, paths, o.server)
		if err != nil {
			return err
		}
		file, cleanup, err := a.fetcher(s).Fetch(ctx, s, url+"/update", "rport-update"+scriptExt(s))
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
