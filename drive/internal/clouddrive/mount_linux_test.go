//go:build linux && (amd64 || arm64)

package clouddrive

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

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
