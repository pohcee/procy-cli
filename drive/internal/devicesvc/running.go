package devicesvc

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Timing is how long a start is watched; tests make it short.
var Timing = struct {
	Every       time.Duration // between two looks at the service
	Stable      time.Duration // it must run this long
	AfterError  time.Duration // the same after a restart that failed: the old client may still be ending
	Start       time.Duration // the most for a start
	Restart     time.Duration // the most for a restart
	StartsAgain time.Duration // between two starts
}{500 * time.Millisecond, 3 * time.Second, 20 * time.Second, 15 * time.Second, 90 * time.Second, 5 * time.Second}

var errNotRunning = errors.New("the Procy client isn't running. Its log may say why: procy service logs")

// StartRunning starts the service and sees that it runs, and goes on running.
func StartRunning(ctx context.Context, m Manager) error {
	if err := m.Start(ctx); err != nil {
		return err
	}
	return watch(ctx, m, nil, false)
}

// RestartRunning restarts the service. Once it was asked to stop, it is started until it runs, whatever the service
// manager said: the old client may end after the manager gave up waiting for it. A client that ran and then stopped
// was stopped by somebody else, or ends by itself: it isn't started again.
func RestartRunning(ctx context.Context, m Manager) error {
	if st, err := m.Status(ctx); err == nil && st == Missing {
		return ErrNoService
	}
	return watch(ctx, m, m.Restart(ctx), true)
}

// ErrNoService is the answer when there is a client, but no service.
var ErrNoService = errors.New("the Procy client isn't installed as a service")

func watch(ctx context.Context, m Manager, failed error, restart bool) error {
	stable, most := Timing.Stable, Timing.Start
	if restart {
		most = Timing.Restart
	}
	begin := time.Now()
	next := begin.Add(Timing.StartsAgain)
	if failed != nil {
		stable, next = Timing.AfterError, begin
	}
	var since time.Time
	ran := false
	var startErr error
	for {
		now := time.Now()
		st, err := m.Status(ctx)
		switch {
		case err == nil && st == Missing:
			return ErrNoService // uninstalled meanwhile
		case err == nil && st == Running:
			ran = failed == nil // else it may be the old one
			if since.IsZero() {
				since = now
			}
			if now.Sub(since) >= stable {
				if failed != nil {
					return fmt.Errorf("restarting the Procy client reported an error, but it runs now: %w", failed)
				}
				return nil
			}
		default:
			since = time.Time{}
			if restart && !ran && !now.Before(next) {
				startErr = m.Start(ctx)
				next = now.Add(Timing.StartsAgain)
			}
		}
		if since.IsZero() && now.Sub(begin) >= most {
			return errors.Join(errNotRunning, failed, startErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(Timing.Every):
		}
	}
}
