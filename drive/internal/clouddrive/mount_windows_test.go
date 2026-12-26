//go:build windows

package clouddrive

import "testing"

// isMounted isn't known on Windows: WinFsp's mounts are checked by the test's other steps.
func isMounted(string) bool { return false }

// cutOff: a WinFsp mount isn't served in the kernel's wait for this process, as FUSE is; nothing is done.
func cutOff(t *testing.T, where string) { t.Logf("%s isn't cut off on Windows", where) }
