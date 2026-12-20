// Package winssh finds the OpenSSH client programs (ssh, scp) for procy ssh and procy scp. On Windows that is the
// OpenSSH client of Windows, an optional feature: nothing else in Procy needs it, so its absence is explained, not
// installed.
package winssh

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// ErrMissingWindows says how to add the OpenSSH client to Windows.
var ErrMissingWindows = errors.New("procy ssh needs the OpenSSH client of Windows: Settings → System → Optional features → OpenSSH Client. procy rdp and procy forward don't")

// Find returns the path of ssh or scp.
func Find(name string) (string, error) {
	return find(name, runtime.GOOS, os.Getenv("SystemRoot"), exists, exec.LookPath)
}

func exists(path string) bool {
	st, err := os.Stat(path) //nolint:gosec // a path of Windows itself
	return err == nil && !st.IsDir()
}

func find(name, goos, systemRoot string, exists func(string) bool, lookPath func(string) (string, error)) (string, error) {
	if goos != "windows" {
		if path, err := lookPath(name); err == nil {
			return path, nil
		}
		return "", errors.New(name + " isn't installed on this computer: procy " + name + " needs the OpenSSH client")
	}
	if systemRoot != "" {
		// Windows' own first: another ssh.exe on PATH (Git's, for example) may not run a ProxyCommand the same way.
		path := filepath.Join(systemRoot, "System32", "OpenSSH", name+".exe")
		if exists(path) {
			return path, nil
		}
	}
	if path, err := lookPath(name + ".exe"); err == nil {
		return path, nil
	}
	return "", ErrMissingWindows
}
