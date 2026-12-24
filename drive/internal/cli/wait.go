package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/again"
	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/people"
	plaintext "github.com/pohcee/procy-cli/drive/internal/plain"
)

// passing tells whether an error of the steps before a connection (the sign-in, finding the device, its SSH username)
// is the server away for a moment: no answer, or HTTP 408 or 5xx, after the tries of the request.
func passing(err error) bool {
	var f *people.Fail
	if errors.As(err, &f) {
		return f.Passing
	}
	var e *connect.Error
	if errors.As(err, &e) {
		return connect.Classify(e) == connect.Passing
	}
	if status := api.Status(err); status != 0 {
		return status == http.StatusRequestTimeout || status >= 500 && status != http.StatusNotImplemented
	}
	return err != nil && strings.HasPrefix(err.Error(), "can't reach")
}

// muted passes writes on until it is muted: the requests' own lines about trying again are said once, not at every
// round of the waiting.
type muted struct {
	w   io.Writer
	off atomic.Bool
}

func (m *muted) Write(b []byte) (int, error) {
	if m.off.Load() {
		return len(b), nil
	}
	return m.w.Write(b)
}

// waitSaid is waitForServer for a step that writes to to: the requests' lines about trying again are muted once the
// waiting has begun.
func waitSaid(ctx context.Context, to said, do func(context.Context, said) error) error {
	m := &muted{w: to.notice}
	quiet := said{errs: to.errs, notice: m}
	return waitForServer(ctx, to.notice, func() { m.off.Store(true) }, func(ctx context.Context) error { return do(ctx, quiet) })
}

// waitForServer runs do, again while the server is away for a moment, for as long as PROCY_CONNECT_WAIT says (60 s),
// and says so once on notice. It is for the steps before a connection of ssh, scp, rsync, sshfs and rdp; the
// connection itself waits in connect (connect.Patience).
func waitForServer(ctx context.Context, notice io.Writer, began func(), do func(context.Context) error) error {
	limit, _, err := again.Wait()
	if err != nil {
		return err
	}
	return again.Policy{
		Limit:   limit,
		Passing: func(err error, _ bool) (bool, time.Duration) { return passing(err), 0 },
		Waiting: func(err error, limit time.Duration) {
			if began != nil {
				began()
			}
			m := err.Error()
			var f *people.Fail
			if errors.As(err, &f) {
				m = f.Message
			}
			m = strings.TrimSpace(plaintext.Text(m))
			if m != "" {
				m = strings.ToUpper(m[:1]) + m[1:]
			}
			if !strings.HasSuffix(m, ".") {
				m += "."
			}
			_, _ = fmt.Fprintf(notice, "%s Trying again for up to %s (Ctrl+C to stop).\n", m, again.Seconds(limit))
		},
	}.Do(ctx, do)
}
