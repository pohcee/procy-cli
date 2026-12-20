package people

import (
	"errors"
	"os"

	"golang.org/x/term"
)

// terminal is where the person can be asked.
type terminal struct{ in, out *os.File }

func (t *terminal) close() {
	_ = t.in.Close()
	_ = t.out.Close()
}

// openAsk opens the console if somebody is there: standard input is one too. Standard output and error may lead
// elsewhere.
func openAsk() (*terminal, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return nil, errors.New("standard input isn't a console")
	}
	in, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	out, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		_ = in.Close()
		return nil, err
	}
	return &terminal{in, out}, nil
}
