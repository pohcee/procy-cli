//go:build procytest

package people

// For test/run.sh only, never in a release: requests go through the curl on the PATH, pauses through sleep and the
// time comes from date, so that the stubs of test/stubs serve this program as they serve the Bash commands.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func (r Request) once(ctx context.Context, body []byte, _ time.Duration) (*Answer, error) {
	quote := func(s string) string {
		return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
	}
	config := "user-agent = \"procy-cli\"\n"
	if r.IPv4 {
		config += "ipv4\n"
	}
	switch r.Kind {
	case Basic:
		config += "user = " + quote(r.Secret) + "\n"
	case Bearer:
		config += "header = " + quote("Authorization: Bearer "+r.Secret) + "\n"
	}
	in, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer func() { _ = in.Close() }()
	go func() { _, _ = w.WriteString(config); _ = w.Close() }()
	args := []string{"-s", "-X", r.Method, "-w", "\n%{http_code}", "-K", "/dev/fd/3"}
	if body != nil {
		args = append(args, "-H", "Content-Type: application/json", "--data-binary", "@-")
	}
	cmd := exec.CommandContext(ctx, "curl", append(args, "https://"+r.Host+"/api/v1"+r.Path)...)
	cmd.ExtraFiles = []*os.File{in}
	cmd.Stdin = bytes.NewReader(append(bytes.Clone(body), '\n'))
	out, err := cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return nil, &NetError{Code: ee.ExitCode(), Err: err}
	}
	if err != nil {
		return nil, err
	}
	i := bytes.LastIndexByte(out, '\n')
	status, err := strconv.Atoi(string(out[i+1:]))
	if err != nil {
		return nil, err
	}
	return &Answer{Status: status, Body: bytes.TrimRight(out[:max(i, 0)], "\n")}, nil
}

// Pause runs sleep.
func Pause(ctx context.Context, d time.Duration) error {
	s := strconv.Itoa(int(d / time.Second))
	if ms := d % time.Second / time.Millisecond; ms != 0 {
		s += fmt.Sprintf(".%03d", ms)
	}
	return exec.CommandContext(ctx, "sleep", s).Run()
}

// Now asks date.
func Now() time.Time {
	out, err := exec.Command("date", "+%s").Output()
	n, err2 := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || err2 != nil {
		return time.Now()
	}
	return time.Unix(n, 0)
}
