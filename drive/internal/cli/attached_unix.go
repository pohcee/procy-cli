//go:build !windows

package cli

import (
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"golang.org/x/term"

	"github.com/pohcee/procy-cli/drive/internal/people"
)

// runAttached runs a program as a child of this one, with this one's terminal, and returns its exit status: for
// procy ssh, scp and rsync that may run it again (repeat.go), or that offer stored keys (sshkeys_unix.go). Ctrl+C and
// Ctrl+\ are for the program: the terminal sends them to both, and this one only notes Ctrl+C (its ctx ends, so
// nothing is run again). A signal that ends programs, sent to this one only, is passed on; one that is ignored stays
// so, for the program too. The terminal's settings are put back after the program, as a program that was killed may
// leave them raw. A variable for the tests.
var runAttached = func(args, env []string) (int, error) {
	path, err := exec.LookPath(args[0])
	if err != nil {
		return 127, people.FailWith(127, "%s is not installed on this computer.", args[0])
	}
	finishUpgradeCheck()
	cmd := exec.Command(path, args[1:]...) //nolint:gosec // G204: no shell
	cmd.Args[0] = args[0]
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	fd := int(os.Stdin.Fd()) //nolint:gosec // G115: a descriptor
	if state, err := term.GetState(fd); err == nil {
		defer func() { _ = term.Restore(fd, state) }()
	}
	var caught []os.Signal
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(s) {
			caught = append(caught, s)
		}
	}
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, caught...)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		return 126, people.FailWith(126, "%s can't be run: %v.", path, err)
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case s := <-signals:
				if s == syscall.SIGTERM || s == syscall.SIGHUP {
					_ = cmd.Process.Signal(s)
				}
			case <-done:
				return
			}
		}
	}()
	err = cmd.Wait()
	return exitOf(err), nil
}

// runChild runs a program once as runAttached does, and ends with its exit status.
func runChild(args, env []string) error {
	status, err := runAttached(args, env)
	if err != nil {
		return err
	}
	return exitWith(status)
}
