package drive

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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

func known() (specs []*Spec) {
	all, _ := All()
	for _, k := range all {
		specs = append(specs, k.Spec)
	}
	return specs
}

func mount(v *vfs.VFS, s *Spec, readOnly bool) (gone <-chan error, unmount func() error, _ error) {
	if _, err := winfsp.Mountpoint(s.Mount); err != nil { // something may have taken the letter before this sign-in
		return nil, nil, err
	}
	gone, unmount, err := winfsp.Mount(v, s.Mount, winfsp.Options{Name: shareName(s, known()), ReadOnly: readOnly})
	if errors.Is(err, winfsp.ErrNoWinFsp) {
		err = CheckSystem()
	}
	return gone, unmount, err
}

// Elevated tells whether this runs with the rights of an administrator of somebody whose other programs don't. Those don't
// see the drives that are mapped here.
func Elevated() bool {
	const elevationType, full = windows.TokenElevationType, 2
	var kind, size uint32
	err := windows.GetTokenInformation(windows.GetCurrentProcessToken(), elevationType, (*byte)(unsafe.Pointer(&kind)), uint32(unsafe.Sizeof(kind)), &size) //nolint:gosec // G103: the API
	return err == nil && kind == full
}

// Dead and CleanUp are for systems on which a drive can outlive its program.
func Dead(*Spec) bool    { return false }
func CleanUp(*Spec) bool { return false } // see Dead

func forceUnmount(string) {} // WinFsp does it when the program ends

// startBackground starts a command that outlives this one, also if this one is in a job that ends all in it, unless the
// job doesn't let it go.
func startBackground(command func() *exec.Cmd) error {
	with := func(flags uint32) func() *exec.Cmd {
		return func() *exec.Cmd {
			cmd := command()
			cmd.Dir = os.Getenv("SystemRoot")
			cmd.SysProcAttr = &syscall.SysProcAttr{
				HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP | flags,
			}
			return cmd
		}
	}
	return startFirst(with(windows.CREATE_BREAKAWAY_FROM_JOB), with(0))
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
	notifying.Go(func() {
		_, _, _ = sendMessage.Call(0, currentSession, uintptr(unsafe.Pointer(&title[0])), uintptr(len(title)*2-2), //nolint:gosec // G103: the API
			uintptr(unsafe.Pointer(&body[0])), uintptr(len(body)*2-2), iconWarning, 0, uintptr(unsafe.Pointer(&answer)), 0) //nolint:gosec // G103: the API
	})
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

// MountAt mounts a vfs as a drive letter ("Z:") or at a folder, which mustn't be there yet: WinFsp makes it. The drive
// is a network drive, so that Windows Search doesn't index it. made is false: WinFsp takes the folder away itself.
func MountAt(v *vfs.VFS, where string, o MountOptions) (gone <-chan error, unmount func() error, made bool, err error) {
	point := where
	if len(where) <= 3 {
		if point, err = winfsp.Mountpoint(where); err != nil {
			return nil, nil, false, err
		}
	} else {
		if !filepath.IsAbs(where) {
			return nil, nil, false, fmt.Errorf("%s isn't a drive letter or a full path", where)
		}
		if _, err := os.Lstat(where); err == nil {
			return nil, nil, false, fmt.Errorf("%s is there already; WinFsp needs a folder that isn't there yet", where)
		}
		if st, err := os.Stat(filepath.Dir(where)); err != nil || !st.IsDir() {
			return nil, nil, false, fmt.Errorf("the folder %s isn't there", filepath.Dir(where))
		}
	}
	gone, unmount, err = winfsp.Mount(v, point, winfsp.Options{Name: o.Name, ReadOnly: o.ReadOnly})
	if errors.Is(err, winfsp.ErrNoWinFsp) {
		err = CheckSystem()
	}
	return gone, unmount, false, err
}

// MayAllowOther: on Windows the drive letters of Local System (the Procy client's service) are for all accounts, and
// those of a person for that one.
func MayAllowOther() bool { return isLocalSystem() }

// MayBePrivate tells whether a drive can be for this account only: not for Local System, whose drives all see.
func MayBePrivate() bool { return !isLocalSystem() }

func isLocalSystem() bool {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	return err == nil && u.User.Sid.IsWellKnown(windows.WinLocalSystemSid)
}
