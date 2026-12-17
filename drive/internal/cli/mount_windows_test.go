package cli

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func freePlace(t *testing.T) string {
	used, err := windows.GetLogicalDrives()
	require.NoError(t, err)
	for i := 'Z' - 'A'; i > 'D'-'A'; i-- {
		if used&(1<<i) == 0 {
			return string('A'+i) + ":"
		}
	}
	t.Fatal("no letter is free")
	return ""
}

var replaceFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReplaceFileW")

func addSaves(c *computer, ways map[string]func(name, data string) error) {
	for _, backup := range []string{"", "old.bak"} {
		ways["ReplaceFile "+backup] = func(name, data string) error { // Office, and what is written in .NET
			if err := os.WriteFile(c.path("new.tmp"), []byte(data), 0o600); err != nil {
				return err
			}
			to, _ := windows.UTF16PtrFromString(c.path(name))
			from, _ := windows.UTF16PtrFromString(c.path("new.tmp"))
			var old *uint16
			if backup != "" {
				old, _ = windows.UTF16PtrFromString(c.path(backup))
			}
			r, _, err := replaceFile.Call(uintptr(unsafe.Pointer(to)), uintptr(unsafe.Pointer(from)), uintptr(unsafe.Pointer(old)), 0, 0, 0) //nolint:gosec // G103: a test
			if r == 0 {
				return err
			}
			if backup != "" {
				return os.Remove(c.path(backup))
			}
			return nil
		}
	}
}

func loginCommand(t *testing.T) []string {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Run`, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	defer k.Close() //nolint:errcheck // a test
	names, err := k.ReadValueNames(0)
	require.NoError(t, err)
	for _, name := range names {
		if strings.HasPrefix(name, "Procy drive ") {
			v, _, err := k.GetStringValue(name)
			require.NoError(t, err)
			return strings.Fields(strings.ReplaceAll(v, `"`, ""))
		}
	}
	return nil
}

func startLogin(t *testing.T, command []string) {
	require.NoError(t, exec.Command(command[0], command[1:]...).Run()) //nolint:gosec // G204: a test
}

// The drive has to be there for all programs of the person, also for those started with less or more rights.
func TestRealInCmd(t *testing.T) {
	c := withDrives(t)
	c.s.Storage.Write("a.txt", "one")
	ok(t, "mount", source, c.at)
	out, err := exec.Command("cmd", "/c", "dir", c.dir).CombinedOutput() //nolint:gosec // G204: a test
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "a.txt")
	out, err = exec.Command("cmd", "/c", "copy", c.path("a.txt"), c.path("b.txt")).CombinedOutput() //nolint:gosec // G204: a test
	require.NoError(t, err, string(out))
	c.has("b.txt", "one")
	time.Sleep(10 * time.Millisecond)
	out, err = exec.Command("powershell", "-NoProfile", "-Command", "Get-ChildItem "+c.dir+" | Select-Object -ExpandProperty Name").CombinedOutput() //nolint:gosec // G204: a test
	require.NoError(t, err, string(out))
	require.Equal(t, "a.txt\r\nb.txt\r\n", string(out))
}
