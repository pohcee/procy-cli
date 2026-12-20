//go:build !procytest

package people

import (
	"context"
	"time"
)

func (r Request) once(ctx context.Context, body []byte, left time.Duration) (*Answer, error) {
	return r.send(ctx, body, left)
}

// Pause waits.
func Pause(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Now is the time.
func Now() time.Time { return time.Now() }
