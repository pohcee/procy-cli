//go:build !windows

package cli

import (
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// A background job of a script ignores Ctrl-C, which is to stay so for procy and the program it becomes.
func TestIgnoredInterrupt(t *testing.T) {
	if os.Getenv("PROCY_TEST_SIGNALS") != "" {
		if len(stopSignals()) == 1 {
			os.Exit(0)
		}
		os.Exit(3)
	}
	require.False(t, signal.Ignored(os.Interrupt))
	require.Equal(t, []os.Signal{os.Interrupt, syscall.SIGTERM}, stopSignals())
	self, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command("sh", "-c", `trap "" INT; exec "$0" -test.run '^TestIgnoredInterrupt$'`, self) //nolint:gosec // G204: the test itself
	cmd.Env = append(os.Environ(), "PROCY_TEST_SIGNALS=1")
	require.NoError(t, cmd.Run())
}
