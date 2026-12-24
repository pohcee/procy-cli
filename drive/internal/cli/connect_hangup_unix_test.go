//go:build unix

package cli

import (
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ssh ends its ProxyCommand with SIGHUP when it is done: procy connect --stdio ends then, at once, as a clean end
// (status 0, nothing said), and a resumable connection isn't left held on the device.
func TestConnectStdioHangUp(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run("resume "+strconv.FormatBool(resume), func(t *testing.T) {
			_, c, port := connectServer(t)
			useSession(t)
			c.Change(func() {
				c.Resume = resume
				c.Devices["p1"].Resume = resume
			})
			// The test's own handler: SIGHUP never ends the test binary, also before procy has its handler.
			hup := make(chan os.Signal, 1)
			signal.Notify(hup, syscall.SIGHUP)
			defer signal.Stop(hup)

			in, feed := io.Pipe() // standard input stays open, as ssh's end of a ProxyCommand
			defer func() { _ = feed.Close() }()
			out := &syncBuffer{}
			errs := &syncBuffer{}
			done := make(chan int, 1)
			go func() { done <- run([]string{"connect", "--stdio", "erp-gateway", strconv.Itoa(port)}, in, out, errs) }()
			go func() { _, _ = feed.Write([]byte("ping\n")) }()
			require.Eventually(t, func() bool { return strings.Contains(out.String(), "ping") }, 10*time.Second, 10*time.Millisecond)
			if resume {
				require.Equal(t, 1, c.Resumable())
			}

			require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))
			began := time.Now()
			select {
			case status := <-done:
				require.Equal(t, 0, status, errs.String())
			case <-time.After(10 * time.Second):
				t.Fatal("procy connect --stdio didn't end on SIGHUP")
			}
			require.Less(t, time.Since(began), 4*time.Second)
			require.NotContains(t, errs.String(), "Error")
			if resume {
				require.Eventually(t, func() bool { n, _ := c.Holder("p1").Used(); return n == 0 }, 5*time.Second,
					10*time.Millisecond, "the device doesn't hold the stream (ABORT)")
			}
		})
	}
}
