// Package again waits and tries again, for a while, when the Procy server or a device is away for a moment: the
// server restarts, a rolling update, a device that reconnects. It is the one place that waits; what may be tried
// again is for the caller to say (connect.Classify).
//
// The tries are spread out (backoff with jitter), so that the clients of a restarted server don't come back all at
// once.
package again

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultWait is how long a connection waits, unless PROCY_CONNECT_WAIT says another time.
const DefaultWait = 60 * time.Second

// Env is the name of the setting.
const Env = "PROCY_CONNECT_WAIT"

// unit is the first pause; tests make it short (PROCY_TEST_QUICK).
var unit = func() time.Duration {
	if os.Getenv("PROCY_TEST_QUICK") != "" {
		return 20 * time.Millisecond
	}
	return time.Second
}

// Wait returns the time that PROCY_CONNECT_WAIT (legacy name: RPORT_CONNECT_WAIT) gives, in seconds, and whether it is
// set. 0, "off" and "no" turn the waiting off.
func Wait() (time.Duration, bool, error) {
	v := strings.TrimSpace(os.Getenv(Env))
	if v == "" {
		v = strings.TrimSpace(os.Getenv("RPORT_CONNECT_WAIT"))
	}
	if v == "" {
		return DefaultWait, false, nil
	}
	d, err := Parse(v)
	if err != nil {
		return DefaultWait, false, fmt.Errorf("%s: %w", Env, err)
	}
	return d, true, nil
}

// Parse reads seconds ("60", "2.5"), or off.
func Parse(v string) (time.Duration, error) {
	switch strings.ToLower(v) {
	case "off", "no", "false":
		return 0, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 || f > 24*3600 {
		return 0, fmt.Errorf("%q isn't a number of seconds (0 turns waiting off)", v)
	}
	return time.Duration(f * float64(time.Second)), nil
}

// Policy is how one thing is tried again.
type Policy struct {
	// Limit is the longest wait, from the first failure; 0 tries once.
	Limit time.Duration
	// Passing tells whether an error may pass, and the longest wait for it when it is the first one (0: Limit;
	// less than 0: none).
	// A device that has been offline for long, for example, gets no wait.
	Passing func(err error, first bool) (ok bool, limit time.Duration)
	// Waiting is called once, when the waiting begins, with the error and the limit: to say one line.
	Waiting func(err error, limit time.Duration)
}

// Do runs try until it succeeds, fails for good, the limit has passed, or ctx ends. It returns the last error.
func (p Policy) Do(ctx context.Context, try func(context.Context) error) error {
	var began time.Time
	limit := p.Limit
	for n := 0; ; n++ {
		err := try(ctx)
		if err == nil || ctx.Err() != nil || limit <= 0 || p.Passing == nil {
			return err
		}
		ok, first := p.Passing(err, n == 0)
		if !ok {
			return err
		}
		if n == 0 {
			began = time.Now()
			if first != 0 && first < limit {
				limit = first
			}
			if limit <= 0 {
				return err
			}
			if p.Waiting != nil {
				p.Waiting(err, limit)
			}
		}
		pause := Pause(n)
		left := time.Until(began.Add(limit))
		if left <= 0 {
			return err
		}
		if pause > left {
			pause = left
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return err
		}
	}
}

// Pause is the pause after the nth failure: 1, 2, 4, then 8 seconds, each between half and all of it again
// (jitter), so that the clients of a restarted server spread out.
func Pause(n int) time.Duration {
	u := unit()
	base := u << min(n, 3)
	return base/2 + time.Duration(rand.Int64N(int64(base))) //nolint:gosec // jitter, not a secret
}

// Seconds says a duration as people read it: "60 s".
func Seconds(d time.Duration) string {
	s := d.Seconds()
	if s == float64(int64(s)) {
		return strconv.FormatInt(int64(s), 10) + " s"
	}
	return strconv.FormatFloat(s, 'f', 1, 64) + " s"
}
