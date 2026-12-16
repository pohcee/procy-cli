package winfsp

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var isDriveOrRootPathRegex = regexp.MustCompile(`^[a-zA-Z]\:\\?$`)

// Mountpoint returns the drive letter to use for what a person typed, such as "p:\". "" picks a free one.
func Mountpoint(typed string) (string, error) {
	used, err := windows.GetLogicalDrives()
	if err != nil {
		return "", err
	}
	if typed == "" {
		for letter := 'Z'; letter > 'C'; letter-- {
			if used&(1<<(letter-'A')) == 0 {
				return string(letter) + ":", nil
			}
		}
		return "", errors.New("all drive letters are in use")
	}
	if !isDriveOrRootPathRegex.MatchString(typed) {
		return "", errors.New(`on Windows a drive needs a letter, such as "P:"`)
	}
	letter := strings.ToUpper(typed[:1])
	if used&(1<<(letter[0]-'A')) != 0 {
		return "", errors.New(letter + ": is in use already, choose another letter")
	}
	return letter + ":", nil
}

// Installed tells whether WinFsp is there.
func Installed() bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\WinFsp`, registry.QUERY_VALUE|registry.WOW64_32KEY)
	if err != nil {
		return false
	}
	defer func() { _ = k.Close() }()
	dir, _, err := k.GetStringValue("InstallDir")
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, "bin"))
	return err == nil
}
