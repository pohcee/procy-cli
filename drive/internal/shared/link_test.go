package shared

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// No network when the sign-in is renewed passes: the drive waits, it isn't stopped as if signed out.
func TestServerErrorPasses(t *testing.T) {
	l := New(Options{Server: func(context.Context) (*api.Server, error) { return nil, errors.New("can't reach the server") }})
	_, err := l.refresh(t.Context())
	require.Error(t, err)
	s, _ := l.State()
	require.Equal(t, remote.Waiting, s.Phase)

	signedOut := &remote.ConnectError{Code: remote.CodeUnauthorized, Message: "Your session is over. Run: procy login", Stop: true}
	l = New(Options{Server: func(context.Context) (*api.Server, error) { return nil, signedOut }})
	_, err = l.refresh(t.Context())
	require.ErrorIs(t, err, signedOut)
	s, _ = l.State()
	require.Equal(t, remote.Stopped, s.Phase)
}
