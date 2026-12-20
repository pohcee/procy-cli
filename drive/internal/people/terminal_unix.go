//go:build !windows

package people

import (
	"errors"
	"os"

	"golang.org/x/term"
)

// terminal is where the person can be asked.
type terminal struct{ in, out *os.File }

func (t *terminal) close() { _ = t.in.Close() }

// openAsk opens the terminal if somebody is there: standard input is one too. Standard output and error may lead
// elsewhere.
func openAsk() (*terminal, error) {
	if !term.IsTerminal(0) {
		return nil, errors.New("standard input isn't a terminal")
	}
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	return &terminal{f, f}, err
}
