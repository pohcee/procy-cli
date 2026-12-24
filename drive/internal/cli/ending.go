package cli

// How a connection of procy connect --stdio ended, for the procy ssh, scp or rsync that started the program with it
// as SSH's ProxyCommand: ssh's exit status (255) can't tell a lost connection from a refused one, so connect writes
// what it knows to the file that PROCY_CONNECTION_REPORT names. procy ssh starts a new shell after a lost connection;
// scp and rsync copy again; a command is never run twice.

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/again"
	"github.com/pohcee/procy-cli/drive/internal/connect"
)

// reportEnv names the file that connect --stdio writes how its connection ended to.
const reportEnv = "PROCY_CONNECTION_REPORT"

// waitOption reads --wait SECONDS.
func waitOption(v string) (time.Duration, error) {
	d, err := again.Parse(v)
	if err != nil {
		return 0, fmt.Errorf("--wait: %w", err)
	}
	return d, nil
}

// patience is how long a connection waits for a server or device that is away for a moment: --wait, else
// PROCY_CONNECT_WAIT, else 60 s.
func patience(asked *time.Duration) (time.Duration, error) {
	if asked != nil {
		return *asked, nil
	}
	d, _, err := again.Wait()
	return d, err
}

// reportLine writes a line to the file of PROCY_CONNECTION_REPORT, if it names one: "open" once the connection is open,
// then "end KIND CODE", or "fail KIND CODE" when it didn't open.
func reportLine(format string, args ...any) {
	path := os.Getenv(reportEnv)
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) //nolint:gosec // G304: the file of procy ssh
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(f, format+"\n", args...)
	_ = f.Close()
}

// reportEnd writes how a connection ended, or why it didn't open.
func reportEnd(opened bool, kind connect.Kind, e *connect.Error) {
	code := "-"
	if e != nil && e.Code != "" {
		code = e.Code
	}
	what := "fail"
	if opened {
		what = "end"
	}
	reportLine("%s %s %s", what, kind, code)
}

// ending is what a report says.
type ending struct {
	opened bool   // the connection was open, so bytes may have passed
	kind   string // closed, final or passing; "" when nothing was said (an older program, or it was killed)
	code   string
}

// lost tells whether an open connection was lost on its way, not closed by one of its ends.
func (e ending) lost() bool { return e.opened && e.kind == connect.Passing.String() }

// readReport reads the report of one run of ssh, scp or rsync.
func readReport(path string) ending {
	var e ending
	f, err := os.Open(path) //nolint:gosec // G304: our own file
	if err != nil {
		return e
	}
	defer func() { _ = f.Close() }()
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		w := strings.Fields(lines.Text())
		switch {
		case len(w) == 1 && w[0] == "open":
			e.opened = true
		case len(w) == 3 && (w[0] == "end" || w[0] == "fail"):
			e.kind, e.code = w[1], w[2]
		}
	}
	return e
}
