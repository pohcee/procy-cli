package cli

import (
	"os"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

func openTerminal() (*os.File, func(), error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		return os.Stdin, func() {}, nil
	}
	f, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	return f, func() { _ = f.Close() }, nil
}

// prepareTerminal has old consoles show all letters.
func prepareTerminal() {
	_ = windows.SetConsoleOutputCP(65001)
}

func openBrowser(page string) {
	verb, _ := windows.UTF16PtrFromString("open")
	file, err := windows.UTF16PtrFromString(page)
	if err == nil {
		_ = windows.ShellExecute(0, verb, file, nil, nil, windows.SW_SHOWNORMAL)
	}
}
