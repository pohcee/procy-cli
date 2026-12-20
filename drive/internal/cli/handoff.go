package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
)

// bashCommands are the commands for people that are still in the Bash procy (until phase 5b moves them here).
var bashCommands = []string{"tunnel", "rsync", "sshfs", "mount", "unmount", "mounts"}

// bashProcy is the Bash procy of the people's installer: ${XDG_DATA_HOME:-~/.local/share}/procy/cli/procy.sh.
func bashProcy() string {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "procy", "cli", "procy.sh")
}

// runsAsRoot tells whether this process is root's.
var runsAsRoot = func() bool { return os.Geteuid() == 0 }

// handoff runs a command this program doesn't have with the Bash procy, if it is installed (not on Windows). It
// returns false when there is nothing to hand off to.
func (a *app) handoff(ctx context.Context, args []string) (bool, error) {
	if runtime.GOOS == "windows" || os.Getenv("PROCY_HANDOFF") == "1" {
		return false, nil
	}
	script := bashProcy()
	if st, err := os.Stat(script); err != nil || !st.Mode().IsRegular() {
		if slices.Contains(bashCommands, args[0]) {
			a.note("procy %s is in the procy commands for people. Install them: curl -fsSL https://procy.sh/install-cli | bash", args[0])
			return true, exitWith(1)
		}
		return false, nil
	}
	if runsAsRoot() {
		// sudo may keep the HOME of a person, whose files root doesn't run
		target, err := filepath.EvalSymlinks(script)
		if err == nil {
			err = deviceSystem.RootOwned(target)
		}
		if err != nil {
			a.note("procy %s is in the procy commands for people, and these aren't root's: %s. Run it without sudo.", args[0], err)
			return true, exitWith(1)
		}
		script = target
	}
	self, _ := executable()
	cmd := exec.CommandContext(ctx, "bash", append([]string{script}, args...)...) //nolint:gosec // G204: the person's own procy
	cmd.Env = append(os.Environ(), "PROCY_GO_PROGRAM="+self, "PROCY_HANDOFF=1")
	for name, value := range map[string]string{"PROCY_ORG": a.choice.Org, "PROCY_PROFILE": a.choice.Profile, "PROCY_HOST_ARG": a.choice.Host} {
		if value != "" {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.in, a.out, a.err
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return true, exitWith(ee.ExitCode())
	}
	return true, err
}
