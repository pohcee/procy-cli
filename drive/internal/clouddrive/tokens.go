//go:build (linux && (amd64 || arm64)) || windows

package clouddrive

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/pohcee/procy-server/share/storage"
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

var errNoToken = errors.New("no access token from the Procy client (it sends one when the device is connected to Procy)")

func newFedTokens(wait time.Duration) *fedTokens {
	return &fedTokens{wait: wait, fresh: make(chan struct{})}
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
