package drive

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/rclone/fuse"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

const foldLookup = false

func dataDir() (string, error) {
	if dir := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "procy", "drives"), nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "procy", "drives"), err
}

func socketPath(dir string) string {
	path := filepath.Join(dir, "sock")
	if len(path) < 100 {
		return path
	}
	// The name of a socket must be short, so it is told through the open folder.
	f, err := os.Open(dir) //nolint:gosec // G304: our own folder
	if err != nil {
		return path
	}
	time.AfterFunc(time.Minute, func() { _ = f.Close() })
	return fmt.Sprintf("/proc/self/fd/%d/sock", f.Fd())
}

func listen(dir string) (net.Listener, error) {
	_ = os.Remove(filepath.Join(dir, "sock"))
	old := syscall.Umask(0o177)
	defer syscall.Umask(old)
	return net.Listen("unix", socketPath(dir))
}

// Prepare checks where a drive is to be mounted, and returns the path in full. made tells that the folder is new.
func Prepare(to string) (path string, made bool, _ error) { return prepare(to, 0o700) }

// prepare is Prepare, with the mode of the folders that it makes.
func prepare(to string, perm os.FileMode) (path string, made bool, _ error) {
	if to == "" {
		return "", false, errors.New("where to? Add a folder, as in: procy mount web-01:/var/www ~/www")
	}
	path, err := filepath.Abs(to)
	if err != nil {
		return "", false, err
	}
	if _, err := os.Stat(path); errors.Is(err, syscall.ENOTCONN) {
		forceUnmount(path) // of a program that crashed
	}
	entries, err := os.ReadDir(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return path, true, os.MkdirAll(path, perm)
	case err != nil:
		return "", false, err
	case isMount(path):
		return "", false, fmt.Errorf("something is mounted at %s already", path)
	case len(entries) > 0:
		return "", false, fmt.Errorf("%s isn't empty; choose a folder that is new or empty", path)
	}
	return path, false, nil
}

func isMount(path string) bool {
	a, err1 := os.Stat(path)
	b, err2 := os.Stat(filepath.Dir(path))
	if err1 != nil || err2 != nil {
		return false
	}
	x, ok1 := a.Sys().(*syscall.Stat_t)
	y, ok2 := b.Sys().(*syscall.Stat_t)
	return ok1 && ok2 && x.Dev != y.Dev
}

// CheckSystem tells what is missing to mount drives.
func CheckSystem() error {
	if _, err := exec.LookPath("fusermount3"); err != nil {
		return fuse.ErrNoFuse
	}
	if f, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0); err == nil {
		_ = f.Close()
	} else if errors.Is(err, os.ErrNotExist) {
		return errors.New("this system has no FUSE (/dev/fuse), as in many containers, so nothing can be mounted here")
	}
	return nil
}

func mount(v *vfs.VFS, s *Spec, readOnly bool) (gone <-chan error, unmount func() error, _ error) {
	if _, err := os.Stat(s.Mount); err != nil {
		if _, _, err := Prepare(s.Mount); err != nil {
			return nil, nil, err
		}
	}
	gone, unmount, err := fuse.Mount(v, s.Mount, fuse.Options{Name: "procy:" + s.Source, ReadOnly: readOnly})
	if err != nil {
		return nil, nil, fmt.Errorf("can't mount at %s: %w", s.Mount, err)
	}
	return gone, unmount, nil
}

// Elevated is for Windows.
func Elevated() bool { return false }

// Dead tells whether the drive is still mounted although its program ended, so that nothing in it can be used.
func Dead(s *Spec) bool {
	_, err := statMount(s.Mount)
	return errors.Is(err, syscall.ENOTCONN)
}

var statMount = os.Stat

// CleanUp unmounts a dead drive, and returns false if it isn't one.
func CleanUp(s *Spec) bool {
	if !Dead(s) {
		return false
	}
	forceUnmount(s.Mount)
	if s.Made {
		_ = os.Remove(s.Mount)
	}
	return true
}

func forceUnmount(path string) {
	_ = exec.Command("fusermount3", "-u", "-z", "--", path).Run() //nolint:gosec // G204: no shell
}

// startBackground starts a command that outlives this one.
func startBackground(command func() *exec.Cmd) error {
	return startFirst(func() *exec.Cmd {
		cmd := command()
		cmd.Dir = "/"
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		return cmd
	})
}

func notify(text string) {
	if os.Getenv("DISPLAY")+os.Getenv("WAYLAND_DISPLAY")+os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		return
	}
	path, err := exec.LookPath("notify-send")
	if err != nil {
		return
	}
	notifying.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, path, "--app-name=Procy", "--", "Procy", strings.ReplaceAll(text, "<", "‹")).Run() //nolint:gosec // G204: no shell
	})
}

// SamePlace tells whether two places to mount at are one.
func SamePlace(a, b string) bool { return a == b }

// Place returns what a person typed as a place to mount at, as Spec has it.
func Place(typed string) string {
	path, err := filepath.Abs(typed)
	if err != nil {
		return typed
	}
	return path
}

// MountAt mounts a vfs at a folder, which is made if it isn't there, and else has to be empty. made tells that it was
// made, so that it can go when the drive does.
func MountAt(v *vfs.VFS, where string, o MountOptions) (gone <-chan error, unmount func() error, made bool, _ error) {
	perm := os.FileMode(0o700)
	if o.AllUsers {
		perm = 0o755 // the folders on the way have to be open to all
	}
	path, made, err := prepare(where, perm)
	if err != nil {
		return nil, nil, false, err
	}
	gone, unmount, err = fuse.Mount(v, path, fuse.Options{Name: o.Name, ReadOnly: o.ReadOnly, AllowOther: o.AllUsers})
	if err != nil {
		if made {
			_ = os.Remove(path)
		}
		return nil, nil, false, fmt.Errorf("can't mount at %s: %w", path, err)
	}
	return gone, unmount, made, nil
}

// MayAllowOther tells whether FUSE lets this program mount a drive for all accounts of the computer.
func MayAllowOther() bool {
	if os.Geteuid() == 0 {
		return true
	}
	b, err := os.ReadFile(fuseConf)
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(b)) {
		if strings.TrimSpace(line) == "user_allow_other" {
			return true
		}
	}
	return false
}

var fuseConf = "/etc/fuse.conf"

// MayBePrivate: FUSE drives are for the account that mounts them, unless allow_other.
func MayBePrivate() bool { return true }
