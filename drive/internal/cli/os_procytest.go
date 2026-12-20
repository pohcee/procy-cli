//go:build procytest

package cli

import (
	"os/exec"
	"strings"
)

// For test/run.sh only, never in a release: the uname on the PATH says which system this is, as for the Bash commands.
func init() {
	system := osName
	osName = func() string {
		if out, err := exec.Command("uname", "-s").Output(); err == nil {
			return strings.ToLower(strings.TrimSpace(string(out)))
		}
		return system()
	}
}
