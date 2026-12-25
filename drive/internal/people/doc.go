// Package people is what the commands for people share: one request to the server, its errors, and the sign-in. It
// keeps to what the Bash commands (test/bash/procy-utils.sh) did, word for word, as scripts read the output of these
// commands: the same settings, messages, exit statuses, retries and session file. test/run.sh runs the same checks against both
// (PROCY_TEST_PROGRAM), with the build tag procytest, which sends the requests through the curl of the tests.
package people

import "fmt"

// Fail ends a command with a message, "❌ Error: ..." on stderr, and an exit status.
type Fail struct {
	Status  int
	Message string
	// Passing: the server didn't answer, or failed for a moment (HTTP 408, 5xx), after the tries of the request.
	// The commands that connect wait for it (cli/wait.go).
	Passing bool
}

func (e *Fail) Error() string { return e.Message }

// Failf is a Fail with status 1.
func Failf(format string, args ...any) error { return FailWith(1, format, args...) }

// FailWith is a Fail with the status of procy connect: 2 refused, 4 not encrypted to the device.
func FailWith(status int, format string, args ...any) error {
	return &Fail{Status: status, Message: fmt.Sprintf(format, args...)}
}
