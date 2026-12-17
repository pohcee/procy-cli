// Package autostart mounts drives when the user signs in to this computer.
package autostart

import (
	"errors"
	"os"

	"golang.org/x/sys/windows/registry"
)

const run = `Software\Microsoft\Windows\CurrentVersion\Run`

// Enable mounts a drive at each sign-in from now on.
func Enable(key, _ string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, run, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer func() { _ = k.Close() }()
	return k.SetStringValue("Procy drive "+key, `"`+exe+`" __start `+key)
}

// Disable ends that.
func Disable(key string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, run, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer func() { _ = k.Close() }()
	if err := k.DeleteValue("Procy drive " + key); !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}
