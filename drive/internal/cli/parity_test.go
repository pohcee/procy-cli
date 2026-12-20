//go:build !windows

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

// The TestParity tests run the same command of Bash and of this program against the same server, and compare stdout,
// stderr, the exit status, the requests and the stored session, byte by byte.

// parityCase is one command. HOST in its texts is the server.
type parityCase struct {
	name        string
	command     string // "" for procy, else that of procy-COMMAND.sh
	args        []string
	env         map[string]string
	answers     map[string]string // "GET /path": "200 body"; also "GET /path*"
	session     string            // session.json; "-" for none. Default: paritySession
	credentials string            // the file with profiles
	goOut       *string           // what the Go program prints where the Bash one differs, for the reason in why
	goErr       *string
	goCode      int
	why         string
}

const paritySession = `{"version":1,"host":"HOST","username":"jo","token":"sess","organization":"o1","expires":4070908800,` +
	`"expires_at":"2099-01-01T00:00:00Z","default_organization":"o1","org_tokens":{"o2":{"token":"two","expires":4070908800}},` +
	`"organizations":[{"id":"o1","name":"Acme"},{"id":"o2","name":"Beta"}],"later":{"x":1}}` + "\n"

type parityResult struct {
	Out, Err string
	Code     int
	Requests string
	Session  string
}

type parity struct {
	t        *testing.T
	host     string
	mu       sync.Mutex
	answers  map[string]string
	requests []string
	home     string
}

func newParity(t *testing.T) *parity {
	for _, tool := range []string{"bash", "jq", "curl", "column", "awk", "flock"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("no " + tool)
		}
	}
	setup(t)
	runningAs(t, "jo", false)
	p := &parity{t: t, home: t.TempDir()}
	s := fakeserver.NewTLS(t)
	t.Cleanup(s.Close)
	p.host = strings.TrimPrefix(s.URL, "https://")
	s.Config.Handler = http.HandlerFunc(p.serve)
	ca := s.CAFile(t)
	require.NoError(t, os.WriteFile(filepath.Join(p.home, ".curlrc"), []byte("cacert = \""+ca+"\"\n"), 0o600))
	t.Setenv("PROCY_CA_FILE", ca)
	t.Setenv("HOME", p.home)
	t.Setenv("CURL_HOME", p.home)
	t.Setenv("PROCY_CURL_TRIES", "1")
	t.Setenv("HOSTNAME", "here")
	t.Setenv("LC_ALL", "C.UTF-8")
	return p
}

var parityHost = regexp.MustCompile(`\bHOST\b`)

func (p *parity) fill(s string) string { return parityHost.ReplaceAllLiteralString(s, p.host) }

func (p *parity) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	uri := strings.TrimPrefix(r.URL.RequestURI(), "/api/v1")
	asked := r.Method + " " + uri
	compact := &bytes.Buffer{}
	if json.Compact(compact, body) != nil {
		compact = bytes.NewBuffer(body)
	}
	p.requests = append(p.requests, strings.TrimSpace(asked+" "+r.Header.Get("Authorization")+" "+r.UserAgent()+" "+
		r.Header.Get("Content-Type")+" "+compact.String()))
	answer, ok := p.answers[asked]
	for pattern, a := range p.answers {
		if start, glob := strings.CutSuffix(pattern, "*"); !ok && glob && strings.HasPrefix(asked, start) {
			answer, ok = a, true
		}
	}
	// "A|then|B" is A the first time and B after it
	if first, rest, more := strings.Cut(answer, "|then|"); more {
		answer = first
		p.answers[asked] = rest
	}
	if !ok {
		answer = "404 404 page not found\n"
	}
	status, text, _ := strings.Cut(answer, " ")
	code := 0
	for _, d := range status {
		code = code*10 + int(d-'0')
	}
	w.WriteHeader(code)
	_, _ = io.WriteString(w, p.fill(text))
}

func (p *parity) config() string { return filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "procy") }

// prepare makes the files and the server new for a run.
func (p *parity) prepare(c *parityCase) {
	require.NoError(p.t, os.RemoveAll(p.config()))
	require.NoError(p.t, os.MkdirAll(p.config(), 0o700))
	session := c.session
	if session == "" {
		session = paritySession
	}
	if session != "-" {
		require.NoError(p.t, os.WriteFile(filepath.Join(p.config(), "session.json"), []byte(p.fill(session)), 0o600))
	}
	if c.credentials != "" {
		require.NoError(p.t, os.WriteFile(filepath.Join(p.config(), "credentials"), []byte(p.fill(c.credentials)), 0o600))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = nil
	p.answers = map[string]string{}
	for k, v := range c.answers {
		p.answers[k] = v
	}
}

var parityTimes = regexp.MustCompile(`(token-lifetime=|"expires":)[0-9]{9,10}`)

func (p *parity) result(out, errs string, code int) parityResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	session := "none"
	if b, err := os.ReadFile(filepath.Join(p.config(), "session.json")); err == nil {
		session = string(b)
		var v any
		if json.Unmarshal(b, &v) == nil { // the order of the keys is free
			b, _ = json.Marshal(v)
			session = string(b)
		}
	}
	round := func(s string) string { return parityTimes.ReplaceAllString(s, "${1}N") }
	return parityResult{Out: out, Err: errs, Code: code, Requests: round(strings.Join(p.requests, "\n")), Session: round(session)}
}

// script is the Bash file of a command.
func (p *parity) script(command string) string {
	name := "procy.sh"
	if command != "" {
		name = "procy-" + command + ".sh"
	}
	path, err := filepath.Abs(filepath.Join("..", "..", "..", "test", "bash", name))
	require.NoError(p.t, err)
	return path
}

// bash runs a command of the Bash files.
func (p *parity) bash(t *testing.T, command string, args ...string) (out, errs string, code int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(p.script(command), args...) //nolint:gosec // G204: our own commands
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = &stdout, &stderr, time.Minute
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		require.NoError(t, err)
	}
	return stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()
}

func (p *parity) check(cases []parityCase) {
	p.t.Helper()
	for i := range cases {
		c := &cases[i]
		if c.name == "" {
			c.name = strings.Join(append([]string{c.command}, c.args...), " ")
		}
		p.t.Run(c.name, func(t *testing.T) {
			for name, value := range c.env {
				t.Setenv(name, p.fill(value))
			}
			args := make([]string, len(c.args))
			for i, arg := range c.args {
				args[i] = p.fill(arg)
			}
			p.prepare(c)
			want := p.result(p.bash(t, c.command, args...))

			p.prepare(c)
			var out, errs bytes.Buffer
			a := newApp(strings.NewReader(""), &out, &errs)
			if c.command != "" {
				a.called = p.script(c.command)
				args = append([]string{c.command}, args...)
			}
			code := runApp(a, args)
			got := p.result(out.String(), errs.String(), code)

			if c.why != "" {
				require.NotEqual(t, want, got, "no difference any more: %s", c.why)
				if c.goOut != nil {
					require.Equal(t, p.fill(*c.goOut), got.Out)
				}
				if c.goErr != nil {
					require.Equal(t, strings.ReplaceAll(p.fill(*c.goErr), "CONFIG", p.config()), got.Err)
				}
				require.Equal(t, c.goCode, got.Code)
				return
			}
			require.Equal(t, want, got)
		})
	}
}
