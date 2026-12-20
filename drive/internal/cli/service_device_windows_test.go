package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
)

// These tests make the computer a device: only where it is there for tests (PROCY_TEST_DEVICE), and no device yet.
func testComputer(t *testing.T) (folder, exe string) {
	t.Helper()
	if os.Getenv("PROCY_TEST_DEVICE") != "1" {
		t.Skip("changes this computer: PROCY_TEST_DEVICE=1")
	}
	folder = `C:\Program Files\rport`
	require.NoDirExists(t, folder)
	exe = filepath.Join(t.TempDir(), "procy.exe")
	build(t, exe, "../../cmd/procy-drive")
	return folder, exe
}

func build(t *testing.T, exe, dir string) {
	out, err := exec.Command("go", "build", "-o", exe, dir).CombinedOutput() //nolint:gosec // go
	require.NoError(t, err, string(out))
}

// procy service runs through ShellExecute's runas, as for a person: its output comes back, with the exit status, the
// options after -- arrive at the script alone, and nothing of the person's PowerShell is loaded.
func TestElevatedForReal(t *testing.T) {
	_, exe := testComputer(t)
	out := &syncBuffer{}
	code, err := elevateWindows(context.Background(), exe, []string{"service", "status"}, out)
	require.NoError(t, err)
	require.Equal(t, 0, code)
	require.Contains(t, out.String(), "This computer isn't a device.")

	script := `Write-Output "args: $args"
Write-Output "modules: $env:PSModulePath"
Write-Output "more"
exit 7
`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, script) }))
	defer srv.Close()
	documents, err := windows.KnownFolderPath(windows.FOLDERID_Documents, 0)
	require.NoError(t, err)
	profile := filepath.Join(documents, "WindowsPowerShell", "profile.ps1")
	require.NoError(t, os.MkdirAll(filepath.Dir(profile), 0o700))
	before, readErr := os.ReadFile(profile) //nolint:gosec // the profile
	require.NoError(t, os.WriteFile(profile, []byte("Write-Output 'the profile ran'\n"), 0o600))
	defer func() {
		_ = os.Remove(profile)
		if readErr == nil {
			_ = os.WriteFile(profile, before, 0o600) //nolint:gosec // G703: the profile
		}
	}()
	out = &syncBuffer{}
	code, err = elevateWindows(context.Background(), exe,
		[]string{"service", "install", "--pairing-code", "ABC", "--server", srv.URL, "--", "-x", "a b"}, out)
	require.NoError(t, err)
	require.Equal(t, 7, code, out.String())
	require.Contains(t, out.String(), "args: -x a b")
	require.NotContains(t, out.String(), "--output")
	require.NotContains(t, out.String(), "the profile ran")
	require.NotContains(t, strings.ToLower(out.String()), strings.ToLower(documents), "no modules of the person")

	_, err = openElevatedOutput(`..\x:S-1-5-32-545`)
	require.Error(t, err)
}

// A real service: restart, also when the procy that asked is killed, stop, and an uninstall that leaves nothing.
func TestServiceForReal(t *testing.T) {
	folder, exe := testComputer(t)
	require.NoError(t, os.MkdirAll(folder, 0o755)) //nolint:gosec // a folder
	defer func() { _ = os.RemoveAll(folder) }()
	build(t, filepath.Join(folder, "rport.exe"), "./testdata/fakeclient")
	installed := filepath.Join(folder, "procy.exe")
	b, err := os.ReadFile(exe) //nolint:gosec // a test file
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(installed, b, 0o700)) //nolint:gosec // a program
	require.NoError(t, os.WriteFile(filepath.Join(folder, "rport.conf"), []byte("[client]\n"), 0o600))
	// The end of the installer's uninstall.bat
	require.NoError(t, os.WriteFile(filepath.Join(folder, "uninstall.bat"), []byte("ECHO off\r\nsc stop rport\r\nping -n 6 127.0.0.1 > NUL\r\n"+
		"sc delete rport\r\ncd C:\\\r\nrmdir /S /Q \"%PROGRAMFILES%\"\\rport\\\r\necho RPort removed\r\n"), 0o600))

	m, err := mgr.Connect()
	require.NoError(t, err)
	defer func() { _ = m.Disconnect() }()
	service, err := m.CreateService("rport", filepath.Join(folder, "rport.exe"), mgr.Config{StartType: mgr.StartManual})
	require.NoError(t, err)
	opened := true
	done := func() {
		if opened {
			opened = false
			_ = service.Delete()
			_ = service.Close()
		}
	}
	defer done()
	pid := func() uint32 {
		st, err := service.Query()
		require.NoError(t, err)
		if st.State != svc.Running {
			return 0
		}
		return st.ProcessId
	}
	run := func(args ...string) (string, int) {
		cmd := exec.Command(installed, append([]string{"service"}, args...)...) //nolint:gosec // procy
		out, err := cmd.CombinedOutput()
		return string(out), devicesvc.ExitCode(err)
	}

	out, code := run("start")
	require.Equal(t, 0, code, out)
	first := pid()
	require.NotZero(t, first)
	out, code = run("restart")
	require.Equal(t, 0, code, out)
	require.Contains(t, out, "The Procy client is running.")
	second := pid()
	require.NotZero(t, second)
	require.NotEqual(t, first, second)

	// The procy that asked is gone while the client stops
	var said bytes.Buffer
	cmd := exec.Command(installed, "service", "restart")
	cmd.Stdout, cmd.Stderr = &said, &said
	require.NoError(t, cmd.Start())
	require.Eventually(t, func() bool { st, err := service.Query(); return err == nil && st.State == svc.StopPending }, 30*time.Second, 20*time.Millisecond)
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	require.Eventually(t, func() bool { p := pid(); return p != 0 && p != second }, 30*time.Second, 100*time.Millisecond, "the client runs again")

	out, code = run("stop", "--yes")
	require.Equal(t, 0, code, out)
	require.Zero(t, pid())
	out, code = run("start")
	require.Equal(t, 0, code, out)

	// Windows forgets the service when nobody has it open any more
	opened = false
	require.NoError(t, service.Close())
	out, code = run("uninstall", "--yes")
	require.Equal(t, 0, code, out)
	left, _ := exec.Command("cmd", "/c", "dir", folder).CombinedOutput()
	t.Logf("%s\nright after it: %s", out, left)
	for end := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if _, err := os.Stat(folder); os.IsNotExist(err) {
			break
		}
		if time.Now().After(end) {
			left, _ = exec.Command("cmd", "/c", "dir", "/s", folder).CombinedOutput()
			running, _ := exec.Command(devicesvc.SystemProgram("powershell"), "-NoProfile", "-Command", //nolint:gosec // G204: a fixed command
				"Get-CimInstance Win32_Process | Where-Object Name -match 'procy|rport|cmd' | Format-List ProcessId,CommandLine").CombinedOutput()
			require.Fail(t, "the folder of the client is still there", "%s\n%s\n%s", out, left, running)
		}
	}
	out, code = run2(exe, "status")
	require.Equal(t, 0, code, out)
	require.Contains(t, out, "This computer isn't a device.")
}

func run2(exe, sub string) (string, int) {
	out, err := exec.Command(exe, "service", sub).CombinedOutput() //nolint:gosec // procy
	return string(out), devicesvc.ExitCode(err)
}
