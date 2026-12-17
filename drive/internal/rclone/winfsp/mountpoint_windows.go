package winfsp

import (
	"errors"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"unsafe"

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

// Version returns the version of WinFsp, or zeros if it isn't there.
func Version() (major, minor int) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\WinFsp`, registry.QUERY_VALUE|registry.WOW64_32KEY)
	if err != nil {
		return 0, 0
	}
	defer func() { _ = k.Close() }()
	dir, _, err := k.GetStringValue("InstallDir")
	if err != nil {
		return 0, 0
	}
	arch := map[string]string{"amd64": "x64", "arm64": "a64"}[runtime.GOARCH]
	path := filepath.Join(dir, "bin", "winfsp-"+arch+".dll")
	size, err := windows.GetFileVersionInfoSize(path, nil)
	if err != nil || size == 0 {
		return 0, 0
	}
	b := make([]byte, size)
	var info *windows.VS_FIXEDFILEINFO
	if windows.GetFileVersionInfo(path, 0, size, unsafe.Pointer(&b[0])) != nil || //nolint:gosec // G103: the API
		windows.VerQueryValue(unsafe.Pointer(&b[0]), `\`, unsafe.Pointer(&info), &size) != nil { //nolint:gosec // G103: the API
		return 0, 0
	}
	return int(info.FileVersionMS >> 16), int(info.FileVersionMS & 0xffff)
}
