package drive

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/pohcee/procy-cli/drive/internal/rclone/winfsp"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

const foldLookup = true

func dataDir() (string, error) {
	dir := os.Getenv("LOCALAPPDATA")
	if dir == "" {
		return "", errors.New("LOCALAPPDATA isn't set")
	}
	return filepath.Join(dir, "Procy", "drives"), nil
}

func socketPath(dir string) string { return filepath.Join(dir, "sock") }

func listen(dir string) (net.Listener, error) {
	_ = os.Remove(socketPath(dir))
	return net.Listen("unix", socketPath(dir))
}

// Prepare checks where a drive is to be mounted, and returns the letter.
func Prepare(to string) (path string, made bool, _ error) {
	path, err := winfsp.Mountpoint(to)
	return path, false, err
}

// CheckSystem tells what is missing to mount drives.
func CheckSystem() error {
	const how = "Install it once, as an administrator: winget install WinFsp.WinFsp\nor from https://winfsp.dev/rel/"
	major, minor := winfsp.Version()
	switch {
	case major == 0:
		return errors.New("Windows needs WinFsp for drives. " + how) //nolint:staticcheck // ST1005: a name
	case major < 2 || major == 2 && minor < 2: // CVE-2026-7162
		return fmt.Errorf("WinFsp %d.%d has a known security hole, and 2.2 doesn't. %s", major, minor, how)
	}
	return nil
}

var notInNames = regexp.MustCompile(`[<>:"/\\|?*,;=\x00-\x1f]+`)

func mount(v *vfs.VFS, s *Spec, readOnly bool) (gone <-chan error, unmount func() error, _ error) {
	name := strings.Trim(notInNames.ReplaceAllString(s.Source, "-"), " .-")
	if r := []rune(name); len(r) > 60 {
		name = string(r[:60])
	}
	gone, unmount, err := winfsp.Mount(v, s.Mount, winfsp.Options{Name: name, ReadOnly: readOnly})
	if errors.Is(err, winfsp.ErrNoWinFsp) {
		err = CheckSystem()
	}
	return gone, unmount, err
}

func forceUnmount(string) {} // WinFsp does it when the program ends

func background(cmd *exec.Cmd) {
	cmd.Dir = os.Getenv("SystemRoot")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_BREAKAWAY_FROM_JOB,
	}
}

func startBackground(cmd *exec.Cmd) error {
	err := cmd.Start()
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) { // the job doesn't let it go
		cmd.SysProcAttr.CreationFlags &^= windows.CREATE_BREAKAWAY_FROM_JOB
		again := *cmd //nolint:govet // copylocks: it never started
		return again.Start()
	}
	return err
}

var sendMessage = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSSendMessageW")

// notify shows a small window. These messages are rare, and somebody has to see them.
func notify(text string) {
	title, err1 := windows.UTF16FromString("Procy")
	body, err2 := windows.UTF16FromString(text)
	if err1 != nil || err2 != nil {
		return
	}
	const iconWarning, currentSession = 0x30, ^uintptr(0)
	var answer uint32
	go func() {
		_, _, _ = sendMessage.Call(0, currentSession, uintptr(unsafe.Pointer(&title[0])), uintptr(len(title)*2-2), //nolint:gosec // G103: the API
			uintptr(unsafe.Pointer(&body[0])), uintptr(len(body)*2-2), iconWarning, 0, uintptr(unsafe.Pointer(&answer)), 0) //nolint:gosec // G103: the API
	}()
}

// SamePlace tells whether two places to mount at are one.
func SamePlace(a, b string) bool { return strings.EqualFold(a, b) }

// Place returns what a person typed as a place to mount at, as Spec has it.
func Place(typed string) string {
	typed = strings.ToUpper(strings.TrimRight(typed, `\/`))
	if len(typed) == 1 {
		typed += ":"
	}
	return typed
}
