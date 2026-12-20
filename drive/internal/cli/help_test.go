//go:build !windows

package cli

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A value that is missing at the end is said (the Bash commands ended without a message).
func TestMissingValue(t *testing.T) {
	setup(t)
	for _, args := range [][]string{{"login", "--lifetime"}, {"clients", "--status"}} {
		out, code := procy(args...)
		require.Equal(t, 1, code, args)
		require.Contains(t, out, args[1]+" needs a value.")
	}
}

func TestHelpListsServiceAndStatus(t *testing.T) {
	setup(t)
	out, code := procy("help")
	require.Equal(t, 0, code)
	for _, want := range []string{"service status", "status --switches", "clients", "ssh CLIENT", "forward DEVICE"} {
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
