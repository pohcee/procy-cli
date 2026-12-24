package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/again"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/plain"
)

// Recently is how long ago a device may have been reached for device_offline to be a device that reconnects (a
// restart of the server or of the device, its daily reconnect), and so to be waited for.
const Recently = 2 * time.Minute

// offlineUnknown is the wait for an offline device when the server doesn't say since when it is offline.
const offlineUnknown = 10 * time.Second

// Patience is how long opening a connection waits for a server or device that is away for a moment, and where it
// says that it waits. Nothing is waited for once a byte of the connection was sent: only its opening is tried again.
type Patience struct {
	Limit time.Duration // 0: not at all
	Out   io.Writer     // the one line about the waiting; nil says nothing
	// Began, if set, is called when the waiting begins, with the error and the limit, in the place of the line.
	Began func(err error, limit time.Duration)
}

// Line is the line about waiting for err, for up to limit.
func Line(err error, limit time.Duration) string {
	return fmt.Sprintf("%s Trying again for up to %s (Ctrl+C to stop).", sentence(plain.Text(message(err))), again.Seconds(limit))
}

// sentence ends s with a full stop.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s != "" && !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

// seen is when a device was last reached, or was online.
type seen struct {
	mu sync.Mutex
	at time.Time
}

func (s *seen) mark() {
	s.mu.Lock()
	s.at = time.Now()
	s.mu.Unlock()
}

func (s *seen) recent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.at.IsZero() && time.Since(s.at) < Recently
}

// policy is the waiting for p: passing errors are waited for, and an offline device only when it was reached
// recently. lookup tells, else, since when the device is offline.
func (p Patience) policy(ctx context.Context, a *auth.Auth, id func() string, s *seen) again.Policy {
	return again.Policy{
		Limit: p.Limit,
		Passing: func(err error, first bool) (bool, time.Duration) {
			if Classify(err) != Passing {
				return false, 0
			}
			var e *Error
			if !first || !errors.As(err, &e) || e.Code != "device_offline" || s.recent() {
				return true, 0
			}
			return true, offlineWait(ctx, a, id())
		},
		Waiting: func(err error, limit time.Duration) {
			switch {
			case p.Began != nil:
				p.Began(err, limit)
			case p.Out != nil:
				_, _ = fmt.Fprintln(p.Out, Line(err, limit))
			}
		},
	}
}

func message(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Message
	}
	return capital(err.Error())
}

// offlineWait is the wait for a device that the server says is offline at the first try: all of it if the device was
// connected until a moment ago (Recently), none if it has been offline for longer, and a short one if the server
// doesn't say.
func offlineWait(ctx context.Context, a *auth.Auth, id string) time.Duration {
	if id == "" {
		return offlineUnknown
	}
	s, err := a.Server(ctx)
	if err != nil {
		return offlineUnknown
	}
	var d struct {
		DisconnectedAt *time.Time `json:"disconnected_at"`
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := s.Do(ctx, "GET", "/clients/"+url.PathEscape(id), nil, &d); err != nil || d.DisconnectedAt == nil {
		return offlineUnknown
	}
	if time.Since(*d.DisconnectedAt) < Recently {
		return 0
	}
	return -1
}

// PrepareWaiting is Prepare, waiting as p says for a server that is away for a moment. With refuse, a device that
// can't be encrypted to is refused when end to end is asked for, as Check does: waited for only during a rolling
// update (node_updating).
func PrepareWaiting(ctx context.Context, a *auth.Auth, o Options, p Patience, refuse bool) (*Device, error) {
	var d *Device
	err := p.policy(ctx, a, func() string { return "" }, &seen{}).Do(ctx, func(ctx context.Context) error {
		var err error
		if d, err = Prepare(ctx, a, o); err != nil {
			return err
		}
		if refuse && o.endToEnd() && !d.info.Encrypted {
			return NotEncrypted(d.info)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return d, nil
}

// CheckWaiting is Check, waiting as p says for a server that is away for a moment.
func CheckWaiting(ctx context.Context, a *auth.Auth, o Options, p Patience) (Info, error) {
	var info Info
	err := p.policy(ctx, a, func() string { return "" }, &seen{}).Do(ctx, func(ctx context.Context) error {
		var err error
		info, err = Check(ctx, a, o)
		return err
	})
	return info, err
}

// OpenWaiting is Open, waiting as p says for a server or device that is away for a moment. The device's key named at
// Prepare stays the one that every try has to prove.
func (d *Device) OpenWaiting(ctx context.Context, p Patience) (*Stream, error) {
	var s *Stream
	err := p.policy(ctx, d.a, func() string { return d.id }, &d.seen).Do(ctx, func(ctx context.Context) error {
		var err error
		s, err = d.Open(ctx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Seen tells the device that it was reached a moment ago: an offline device is then waited for.
func (d *Device) Seen() { d.seen.mark() }
