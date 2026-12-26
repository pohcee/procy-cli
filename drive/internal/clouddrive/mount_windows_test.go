//go:build windows

package clouddrive

import (
	"os"
	"testing"
	"time"
)

// isMounted isn't known on Windows: WinFsp's mounts are checked by the test's other steps.
func isMounted(string) bool { return false }

// cutOff: a WinFsp mount isn't served in the kernel's wait for this process, as FUSE is; nothing is done.
func cutOff(t *testing.T, where string) { t.Logf("%s isn't cut off on Windows", where) }

func cutLater(*testing.T, string, time.Duration) (stop func()) { return func() {} }

func readOwn(name string) ([]byte, error) { return os.ReadFile(name) }

func writeOwn(name, data string) error { return os.WriteFile(name, []byte(data), 0o644) }
