//go:build !windows

package cli

import (
	"os"
	"os/exec"
	"runtime"

	"golang.org/x/term"
)

func openTerminal() (*os.File, func(), error) {
	if term.IsTerminal(0) {
		return os.Stdin, func() {}, nil
	}
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	return f, func() { _ = f.Close() }, nil
}

// prepareTerminal is for Windows.
func prepareTerminal() {}

func openBrowser(page string) {
	var cmd *exec.Cmd
	switch {
	case runtime.GOOS == "darwin":
		cmd = exec.Command("open", page) //nolint:gosec // G204: no shell
	case os.Getenv("DISPLAY")+os.Getenv("WAYLAND_DISPLAY") != "":
		cmd = exec.Command("xdg-open", page) //nolint:gosec // G204: no shell
	default:
		return
	}
	if cmd.Start() == nil {
		go func() { _ = cmd.Wait() }()
	}
}
