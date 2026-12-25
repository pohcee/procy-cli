//go:build (linux && (amd64 || arm64)) || windows

package clouddrive

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/pohcee/procy-server/share/storage"
	"github.com/pohcee/procy-server/share/storage/gcs"
)

// fedTokens are the access tokens that rport sends (locations with a key in Procy's vault): short-lived, and only for
// the drive's bucket. A request waits a little for one when there is none, or the last one ran out.
type fedTokens struct {
	wait time.Duration

	mu    sync.Mutex
	token storage.Token
	fresh chan struct{} // closed when a token comes
}

// ahead: a token that runs out sooner than this isn't used, so that a request doesn't fail half way.
const ahead = 30 * time.Second

// errNoToken is like Google's answer to a missing token, so that the client doesn't ask again at once (rport sends
// tokens on its own) and the drive takes it as offline.
var errNoToken = &gcs.Error{Op: "token", Status: http.StatusUnauthorized,
	Message: "no access token from the Procy client (it sends one when the device is connected to Procy)"}

func newFedTokens(wait time.Duration) *fedTokens {
	return &fedTokens{wait: wait, fresh: make(chan struct{})}
}

// usable tells whether the last token is good for a while yet.
func (f *fedTokens) usable() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.token.AccessToken != "" && time.Until(f.token.Expires) > ahead
}

func (f *fedTokens) set(t storage.Token) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.AccessToken == "" {
		return
	}
	f.token = t
	close(f.fresh)
	f.fresh = make(chan struct{})
}

// Token returns a token that is good for a while yet.
func (f *fedTokens) Token(ctx context.Context) (string, error) {
	limit := time.NewTimer(f.wait)
	defer limit.Stop()
	for {
		f.mu.Lock()
		t, fresh := f.token, f.fresh
		f.mu.Unlock()
		if t.AccessToken != "" && time.Until(t.Expires) > ahead {
			return t.AccessToken, nil
		}
		select {
		case <-fresh:
		case <-limit.C:
			return "", errNoToken
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}
