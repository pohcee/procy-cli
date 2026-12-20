//go:build !windows

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHandoff(t *testing.T) {
	setup(t)
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("PROCY_HANDOFF", "")
	old := executable
	executable = func() (string, error) { return "/opt/procy/procy", nil }
	t.Cleanup(func() { executable = old })

	out, code := procy("metadata", "-l")
	require.Equal(t, 1, code)
	require.Contains(t, out, "procy metadata is in the procy commands for people. Install them: curl -fsSL https://procy.sh/install-cli | bash")
	out, code = procy("frobnicate")
	require.Equal(t, 1, code)
	require.Contains(t, out, "unknown command frobnicate")

	script := filepath.Join(data, "procy", "cli", "procy.sh")
	require.NoError(t, os.MkdirAll(filepath.Dir(script), 0o755))
	require.NoError(t, os.WriteFile(script, []byte(`echo "args:$*" "go:$PROCY_GO_PROGRAM" "handoff:$PROCY_HANDOFF"; exit 7`+"\n"), 0o600))
	out, code = procy("metadata", "-l", "a b")
	require.Equal(t, 7, code, out)
	require.Equal(t, "args:metadata -l a b go:/opt/procy/procy handoff:1\n", out)

	t.Setenv("PROCY_HANDOFF", "1") // never again from the Bash procy
	out, code = procy("metadata")
	require.Equal(t, 1, code)
	require.False(t, strings.Contains(out, "args:"), out)
}

func TestHelpListsServiceAndStatus(t *testing.T) {
	setup(t)
	out, code := procy("help")
	require.Equal(t, 0, code)
	for _, want := range []string{"service status", "status --switches", "clients", "ssh DEVICE", "forward DEVICE"} {
		require.Contains(t, out, want)
	}
	require.Contains(t, mustOK(t, "help", "service"), "service update --status")
	require.Contains(t, mustOK(t, "service", "--help"), "service update --status")
	require.Contains(t, mustOK(t, "help", "status"), "--switches")
}

func mustOK(t *testing.T, args ...string) string {
	t.Helper()
	out, code := procy(args...)
	require.Equal(t, 0, code, out)
	return out
}

// Main gives the exit status of procy service (10 to 13), and its messages without "Error:".
func TestMainExitStatus(t *testing.T) {
	d := onDevice(t, "linux")
	d.Install(t, "systemd", "0.30.3")
	d.Write(t, "/var/lib/rport-update/status.json", strings.Replace(lastUpdate, `"success"`, `"rolled_back"`, 1), 0o644)
	out, code := procy("service", "update", "--status")
	require.Equal(t, 11, code, out)
	out, code = procy("service", "restart")
	require.Equal(t, 1, code)
	require.NotContains(t, out, "Error: exit status")
	require.Contains(t, out, "Run this as root")
}
