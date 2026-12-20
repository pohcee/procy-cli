package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// peopleNames are the commands that also have a name of their own: procy-ssh is procy ssh. Those in legacyNames have
// the older rport- name too.
var (
	peopleNames = []string{"clients", "ssh", "rdp", "scp", "rsync", "sshfs", "tunnel", "mount", "unmount", "mounts", "status",
		"metadata", "credentials"}
	legacyNames = []string{"clients", "ssh", "scp", "rsync", "sshfs", "tunnel", "status", "metadata"}
)

// byName finds the command in the name that the program was called by. legacy is for an rport- name.
func byName(argv0 string) (command string, legacy bool) {
	name := filepath.Base(argv0)
	for _, end := range []string{".exe", ".sh"} {
		name = strings.TrimSuffix(name, end)
	}
	if c, ok := strings.CutPrefix(name, "procy-"); ok && slices.Contains(peopleNames, c) {
		return c, false
	}
	if c, ok := strings.CutPrefix(name, "rport-"); ok && slices.Contains(legacyNames, c) {
		return c, true
	}
	return "", false
}

// stderrIsTerminal is a variable for the tests.
var stderrIsTerminal = func() bool {
	st, err := os.Stderr.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// Program is Main for a whole command line: the program may have been called by the name of a command.
func Program(argv []string) int {
	if len(argv) == 0 {
		return Main(nil, os.Stdout, os.Stderr)
	}
	command, legacy := byName(argv[0])
	if command == "" {
		return Main(argv[1:], os.Stdout, os.Stderr)
	}
	a := newApp(os.Stdin, os.Stdout, os.Stderr)
	a.called = argv[0]
	if legacy && stderrIsTerminal() {
		a.note("rport-%s is deprecated; use procy-%s (same arguments and output).", command, command)
	}
	return runApp(a, append([]string{command}, argv[1:]...))
}

// usageName is what the usage of a command calls it: the name it was called by, else "procy COMMAND".
func (a *app) usageName(command string) string {
	if a.called != "" {
		return a.called
	}
	return a.name + " " + command
}
