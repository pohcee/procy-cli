package devicesvc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Cmd is a program to run, without a shell.
type Cmd struct {
	Name   string
	Args   []string
	Env    []string // added to the environment of this process
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// String is the command as a person would type it, for messages and tests.
func (c Cmd) String() string { return strings.Join(append([]string{c.Name}, c.Args...), " ") }

// ExitCoder is an error of a program that ended with a status.
type ExitCoder interface{ ExitCode() int }

// ExitCode returns the status of a program's error: 0 for nil, -1 if it didn't run.
func ExitCode(err error) int {
	var e ExitCoder
	if err == nil {
		return 0
	}
	if errors.As(err, &e) {
		return e.ExitCode()
	}
	return -1
}

// System is the computer as devicesvc sees it. Host is the real one; tests use fakedevice.
type System struct {
	GOOS string
	// Root is put before every path that is read, for tests. "" on a real computer.
	Root string
	// Run runs a program and waits for it.
	Run func(ctx context.Context, c Cmd) error
	// Has tells whether a program is on the PATH.
	Has func(name string) bool
	// SCM is the Windows service control manager.
	SCM func() Manager
	// Owner returns the owner (uid) of a file, for tests; nil reads it from the file.
	Owner func(path string) int
	// IsAdmin tells whether this process runs as root, or elevated on Windows.
	IsAdmin func() bool
	// Origin tells how the person (or script) reached this computer; nil: not over the client.
	Origin func() Origin
	// Detachers are the ways to start a program that goes on without this one, its terminal and its connection, in
	// the order to try them.
	Detachers []func(ctx context.Context, exe string, args ...string) error
}

// Host is this computer.
var Host = System{
	GOOS: runtime.GOOS,
	Run: func(ctx context.Context, c Cmd) error {
		cmd := exec.CommandContext(ctx, c.Name, c.Args...) //nolint:gosec // G204: no shell, the names are ours
		cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
		if len(c.Env) > 0 {
			cmd.Env = append(os.Environ(), c.Env...)
		}
		return cmd.Run()
	},
	Has: func(name string) bool {
		_, err := exec.LookPath(name)
		return err == nil
	},
	SCM:       hostSCM,
	IsAdmin:   isAdmin,
	Origin:    hostOrigin,
	Detachers: hostDetachers,
}

// Path is where a path of the computer is in this System.
func (s System) Path(p string) string {
	if s.Root == "" {
		return p
	}
	p = strings.ReplaceAll(p, `\`, "/")
	if len(p) > 1 && p[1] == ':' {
		p = p[:1] + p[2:]
	}
	return filepath.Join(s.Root, filepath.FromSlash(p))
}

// Output runs a program and returns what it printed, both streams.
func (s System) Output(ctx context.Context, name string, args ...string) (string, error) {
	var out bytes.Buffer
	err := s.Run(ctx, Cmd{Name: name, Args: args, Stdout: &out, Stderr: &out})
	return strings.TrimSpace(out.String()), err
}

// Exists tells whether a file is there.
func (s System) Exists(p string) bool {
	_, err := os.Lstat(s.Path(p))
	return err == nil
}

func (s System) isDir(p string) bool {
	st, err := os.Stat(s.Path(p))
	return err == nil && st.IsDir()
}

func (s System) isExec(p string) bool {
	st, err := os.Stat(s.Path(p))
	return err == nil && st.Mode().IsRegular() && (s.GOOS == "windows" || st.Mode()&0o111 != 0)
}

// ReadFile reads a file of the computer.
func (s System) ReadFile(p string) ([]byte, error) { return os.ReadFile(s.Path(p)) }

// Stat returns the file's information.
func (s System) Stat(p string) (fs.FileInfo, error) { return os.Stat(s.Path(p)) }
