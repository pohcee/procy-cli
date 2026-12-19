package forward

import (
	"errors"
	"net"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/connect"
)

// Without ::1, a forward listens on 127.0.0.1 only and says nothing about it.
func TestForwardNoIPv6(t *testing.T) {
	old := listen
	t.Cleanup(func() { listen = old })
	listen = func(network, addr string) (net.Listener, error) {
		if network == "tcp6" {
			return nil, &net.OpError{Op: "listen", Net: network, Err: syscall.EADDRNOTAVAIL}
		}
		return old(network, addr)
	}
	f := &Forward{}
	require.NoError(t, f.listen(0))
	require.Len(t, f.listeners, 1)
	require.Equal(t, "127.0.0.1", f.listeners[0].Addr().(*net.TCPAddr).IP.String())
	_ = f.listeners[0].Close()
}

// A port that is taken only on ::1 is taken; a free one is looked for on both when any will do.
func TestForwardV6Taken(t *testing.T) {
	l6, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 here:", err)
	}
	defer func() { _ = l6.Close() }()
	port := l6.Addr().(*net.TCPAddr).Port
	f := &Forward{}
	err = f.listen(port)
	var e *connect.Error
	require.True(t, errors.As(err, &e), "%v", err)
	require.Equal(t, "Port "+strconv.Itoa(port)+" is in use on this computer. Choose another with --local.", e.Message)
	require.Empty(t, f.listeners)
}
