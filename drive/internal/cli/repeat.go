package cli

// After a connection that was lost on its way (the server restarted, the device reconnected): procy ssh opens a new
// shell, and procy scp and rsync copy again, when that is safe. A command is never run twice. How the connection
// ended is what connect --stdio, as SSH's ProxyCommand, writes to the file of PROCY_CONNECTION_REPORT (ending.go):
// ssh's own exit status can't tell.

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/pohcee/procy-cli/drive/internal/again"
)

// Limits of the repeats.
const (
	maxNewShells = 3           // new shells in a row after connections that lasted less than shortSession
	shortSession = time.Minute // a session that lasted longer starts the count again
	maxCopies    = 3           // copies again after the first
)

// commandEnv tells connect --stdio that ssh runs a command, which is never run again: its message about a lost
// connection says that the command may or may not have finished.
const commandEnv = "PROCY_SSH_COMMAND"

// runOnce runs a program once with env, and returns its exit status (runChild of the OS).
type runOnce func(args, env []string) (int, error)

// repeater runs ssh, scp or rsync, and again after a lost connection as again says.
type repeater struct {
	ctx   context.Context
	notes io.Writer
	run   runOnce
	// again tells whether to run again after the nth run (from 0) ended so, and what to say.
	again func(e ending, n int, lasted time.Duration) (bool, string)
}

// do runs args and returns the last exit status.
func (r repeater) do(args, env []string) (int, error) {
	dir, err := os.MkdirTemp("", "procy-connection-")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "report")
	env = withEnv(env, reportEnv, path)
	for n := 0; ; n++ {
		_ = os.Remove(path)
		began := time.Now()
		status, err := r.run(args, env)
		if err != nil {
			return status, err
		}
		if status == 0 || r.ctx.Err() != nil {
			return status, nil
		}
		ok, line := r.again(readReport(path), n, time.Since(began))
		if line != "" {
			_, _ = fmt.Fprintln(r.notes, line)
		}
		if !ok {
			return status, nil
		}
		select { // spread out, as every client of a restarted server comes back
		case <-time.After(again.Pause(0)):
		case <-r.ctx.Done():
			return status, nil
		}
	}
}

// newShells is again for an interactive procy ssh: a new shell after a lost connection, a few times in a row.
func newShells(name string) func(e ending, n int, lasted time.Duration) (bool, string) {
	short := 0
	return func(e ending, _ int, lasted time.Duration) (bool, string) {
		if !e.lost() {
			return false, ""
		}
		if lasted >= shortSession {
			short = 0
		}
		short++
		if short > maxNewShells {
			return false, fmt.Sprintf("The connection to %s was lost %d times in a row; not connecting again.", name, maxNewShells+1)
		}
		return true, fmt.Sprintf("Connecting to %s again (%d of %d). This is a new shell, not the one before.", name, short, maxNewShells)
	}
}

// copies is again for scp and rsync: from the start, if the copy may be repeated.
func copies(doing, why string) func(e ending, n int, lasted time.Duration) (bool, string) {
	return func(e ending, n int, _ time.Duration) (bool, string) {
		switch {
		case !e.lost():
			return false, ""
		case why != "":
			return false, "The connection was lost, and the copy isn't started again: " + why + "."
		case n >= maxCopies:
			return false, fmt.Sprintf("The connection was lost %d times; not %s again.", n+1, doing)
		}
		return true, fmt.Sprintf("The connection was lost; %s again from the start (%d of %d).", doing, n+1, maxCopies)
	}
}

// unrepeatable says why a copy between local and the device's remote path can't be made again, or "": standard
// input or output, a pipe, a device or another special file.
func unrepeatable(local, remote string) string {
	for _, p := range []string{local, remote} {
		if p == "-" {
			return "it uses standard input or output"
		}
	}
	for _, p := range []string{local, remote} {
		clean := filepath.ToSlash(filepath.Clean(p))
		for _, special := range []string{"/dev/", "/proc/", "/sys/"} {
			if strings.HasPrefix(clean+"/", special) {
				return p + " is a special file"
			}
		}
	}
	if st, err := os.Stat(local); err == nil && !st.Mode().IsRegular() && !st.IsDir() {
		return local + " is a pipe or a special file"
	}
	return ""
}

// lostMessage is the message of connect --stdio for its connection that was lost on its way.
func lostMessage(name, why string) string {
	m := fmt.Sprintf("The connection to %s was lost: %s", name, why)
	if os.Getenv(commandEnv) != "" {
		m += " The command may or may not have finished; it isn't run again."
	}
	return m
}

// repeats tells whether anything is tried again: PROCY_CONNECT_WAIT=0 turns that off too.
func repeats() bool {
	wait, _, _ := again.Wait()
	return wait > 0
}

// interactive tells whether procy ssh opens a shell for a person at a terminal. A variable for the tests.
var interactive = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) //nolint:gosec // G115: descriptors
}

// waitEnv is env with the wait of connections (PROCY_CONNECT_WAIT) when it has none, so that the connect --check of
// procy ssh, scp, rsync and sshfs waits too.
func waitEnv(env []string) []string {
	if os.Getenv(again.Env) == "" && os.Getenv("RPORT_CONNECT_WAIT") == "" {
		env = withEnv(env, again.Env, strconv.Itoa(int(again.DefaultWait.Seconds())))
	}
	return env
}

// withEnv is env with name=value, in the place of any other value of name.
func withEnv(env []string, name, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if !strings.HasPrefix(e, name+"=") {
			out = append(out, e)
		}
	}
	return append(out, name+"="+value)
}
