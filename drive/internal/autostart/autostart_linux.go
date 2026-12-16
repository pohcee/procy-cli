// Package autostart mounts drives when the user signs in to this computer.
package autostart

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The unit is for one drive, named by its key.
const unit = `[Unit]
Description=Procy drive %i
StartLimitIntervalSec=0

[Service]
ExecStart=EXE __drive %i
Restart=on-failure
RestartSec=30
TimeoutStopSec=20

[Install]
WantedBy=default.target
`

const desktop = `[Desktop Entry]
Type=Application
Name=Procy drive NAME
Exec=EXE __start KEY
NoDisplay=true
X-GNOME-Autostart-enabled=true
`

func configHome() (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".config"), err
}

func files(key string) (unitFile, desktopFile string, err error) {
	dir, err := configHome()
	return filepath.Join(dir, "systemd", "user", "procy-drive@.service"), filepath.Join(dir, "autostart", "procy-drive-"+key+".desktop"), err
}

func systemctl(args ...string) error {
	return exec.Command("systemctl", append([]string{"--user", "--quiet"}, args...)...).Run() //nolint:gosec // G204: no shell
}

func write(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(text), 0o600)
}

// Enable mounts a drive at each sign-in from now on.
func Enable(key, name string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.ContainsAny(exe, "\n\"\\%$`") {
		return fmt.Errorf("the program can't be started from %s; move it", exe)
	}
	unitFile, desktopFile, err := files(key)
	if err != nil {
		return err
	}
	if systemctl("show-environment") == nil {
		if err := write(unitFile, strings.ReplaceAll(unit, "EXE", `"`+exe+`"`)); err != nil {
			return err
		}
		_ = systemctl("daemon-reload")
		if systemctl("enable", "procy-drive@"+key) == nil {
			return nil
		}
	}
	name = strings.Map(func(r rune) rune {
		if r < ' ' || r == '\\' {
			return '-'
		}
		return r
	}, name)
	return write(desktopFile, strings.NewReplacer("NAME", name, "EXE", `"`+exe+`"`, "KEY", key).Replace(desktop))
}

// Disable ends that.
func Disable(key string) error {
	unitFile, desktopFile, err := files(key)
	if err != nil {
		return err
	}
	if _, err := os.Stat(unitFile); err == nil {
		_ = systemctl("disable", "procy-drive@"+key)
	}
	// systemctl doesn't work everywhere where the unit was enabled, for example over SSH.
	err = os.Remove(filepath.Join(filepath.Dir(unitFile), "default.target.wants", "procy-drive@"+key+".service"))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err2 := os.Remove(desktopFile); !errors.Is(err2, os.ErrNotExist) {
		err = errors.Join(err, err2)
	}
	return err
}
