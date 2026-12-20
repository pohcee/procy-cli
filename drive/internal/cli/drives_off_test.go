//go:build !(linux && (amd64 || arm64)) && !windows

package cli

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Builds for macOS and 32-bit Linux have no drives, and say what to use instead.
func TestNoDrivesHere(t *testing.T) {
	setup(t)
	for _, args := range [][]string{{"mount", "nas:/data", "x"}, {"unmount", "x"}, {"mounts"}} {
		out, status := procy(args...)
		require.Equal(t, 1, status, args)
		require.Contains(t, out, "Drives work on Linux (64-bit) and Windows. Use procy sshfs instead.", args)
	}
	require.Equal(t, "[]\n", ok(t, "mounts", "--json"))
	help := ok(t, "help")
	for _, word := range []string{"mount", "Drives"} {
		require.NotContains(t, help, word)
	}
}
