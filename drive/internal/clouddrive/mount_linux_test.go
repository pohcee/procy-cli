//go:build linux && (amd64 || arm64)

package clouddrive

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ownFile opens a file of the mount that this process serves, outside Go's netpoller. os.Open puts each file in the
// runtime's epoll set, and epoll_ctl asks a FUSE file whether it is ready (a POLL request) while the goroutine still
// holds its P: when the runtime then stops the world (the GC), nothing runs any more, not even the goroutines that
// would answer, and the process is stuck for good. The helper says ENOSYS to the first POLL, after which the kernel
// doesn't ask again, but that first one is enough. A blocking descriptor given to os.NewFile isn't polled.
func ownFile(name string, flag int) (*os.File, error) {
	fd, err := syscall.Open(name, flag|syscall.O_CLOEXEC, 0o644)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

func readOwn(name string) ([]byte, error) {
	f, err := ownFile(name, syscall.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read only
	return io.ReadAll(f)
}

func writeOwn(name, data string) error {
	f, err := ownFile(name, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_TRUNC)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// cutLater starts a process that cuts the FUSE connection of the mount at where after a while, unless it is stopped
// first: it does so even if this process can't run any more.
func cutLater(t *testing.T, where string, after time.Duration) (stop func()) {
	const script = `sleep "$1"
dev=$(awk -v w="$2" '$5 == w {d = $3} END {print d}' /proc/self/mountinfo)
[ -n "$dev" ] || exit 0
echo 1 >"/sys/fs/fuse/connections/${dev#*:}/abort"
fusermount3 -u -z -- "$2"`
	// Its output isn't this test's: a sleep that outlived the test would keep go test waiting for it. It is a group of
	// its own, so that the sleep ends with it.
	cmd := exec.Command("sh", "-c", script, "cutter", strconv.Itoa(int(after.Seconds())), filepath.Clean(where)) //nolint:gosec // G204: a test
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Logf("no cutter: %v", err)
		return func() {}
	}
	return func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	}
}

// mountInfo returns the device ("0:123") of the mount at where, from /proc/self/mountinfo: nothing of the mount is
// asked, as it may not answer.
func mountInfo(where string) (dev string, ok bool) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return "", false
	}
	defer f.Close() //nolint:errcheck // read only
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// 36 35 0:123 / /tmp/x/cloud rw,... - fuse.procy name rw,...
		fields := strings.Fields(sc.Text())
		if len(fields) > 4 && unescape(fields[4]) == filepath.Clean(where) {
			dev, ok = fields[2], true // the last one counts, if there are more
		}
	}
	return dev, ok
}

// unescape undoes the octal escapes of mountinfo (\040 for a space).
func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, ok := octal(s[i+1 : i+4]); ok {
				b.WriteByte(n)
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func octal(s string) (byte, bool) {
	if len(s) != 3 {
		return 0, false
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '7' {
			return 0, false
		}
		n = n*8 + int(c-'0')
	}
	return byte(n), n < 256
}

func isMounted(where string) bool {
	_, ok := mountInfo(where)
	return ok
}

// cutOff aborts the FUSE connection of the mount at where, so that every request that waits for an answer gets an
// error, and unmounts it lazily. The connection's folder in /sys/fs/fuse/connections belongs to the account that
// mounted.
func cutOff(t *testing.T, where string) {
	dev, ok := mountInfo(where)
	if !ok {
		return
	}
	if _, minor, found := strings.Cut(dev, ":"); found {
		abort := filepath.Join("/sys/fs/fuse/connections", minor, "abort")
		if err := os.WriteFile(abort, []byte("1"), 0); err != nil {
			t.Logf("the FUSE connection isn't aborted: %v", err)
		}
	}
	if out, err := exec.Command("fusermount3", "-u", "-z", "--", where).CombinedOutput(); err != nil {
		t.Logf("fusermount3 -u -z %s: %v %s", where, err, out)
	}
}

func TestMountInfo(t *testing.T) {
	if !isMounted("/proc") {
		t.Error("/proc isn't found in mountinfo")
	}
	if isMounted(t.TempDir()) {
		t.Error("a new folder is a mount")
	}
	if got := unescape(`/a\040b\134c\12`); got != `/a b\c\12` {
		t.Errorf("unescape: %q", got)
	}
}

func TestOwnFilesAndCutter(t *testing.T) {
	name := filepath.Join(t.TempDir(), "f")
	if err := writeOwn(name, "x"); err != nil {
		t.Fatal(err)
	}
	if b, err := readOwn(name); err != nil || string(b) != "x" {
		t.Fatalf("%q %v", b, err)
	}
	cutLater(t, filepath.Dir(name), time.Second)() // stopped at once
	stop := cutLater(t, filepath.Dir(name), 0)     // nothing mounted there: it ends by itself
	time.Sleep(200 * time.Millisecond)
	stop()
}
