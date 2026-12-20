package cli

import (
	"bytes"
	"context"
	"io"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/people"
)

// said is where a step of a command writes: what it says (errs), and at once that it is trying something again
// (notice), as procy ssh holds back the rest until the step has ended.
type said struct{ errs, notice io.Writer }

// sayTo writes everything to one place.
func sayTo(w io.Writer) said { return said{w, w} }

// Write is for people.Resolve, which has one writer for its warnings and for trying again.
func (s said) Write(b []byte) (int, error) {
	if bytes.HasSuffix(b, []byte("...\n")) {
		return s.notice.Write(b)
	}
	return s.errs.Write(b)
}

func (s said) signIn(ctx context.Context, c auth.Choice) (*people.Login, error) {
	l, err := people.Resolve(ctx, c, s)
	if err != nil {
		return nil, err
	}
	l.Notice = s.notice
	return l, nil
}
