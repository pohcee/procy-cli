package devicesvc

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Fetcher downloads the server's installer and update scripts, with the retry rule of the Client update library
// entry: network errors and 408/500/502/503/504 again, 404, 429 and certificate errors not; at most 8 tries and
// 75 seconds, with growing random pauses.
type Fetcher struct {
	Client    *http.Client
	UserAgent string
	Out       io.Writer                                  // says why it tries again
	Sleep     func(context.Context, time.Duration) error // nil: wait
	Budget    time.Duration                              // 0: 75 seconds
	now       func() time.Time
}

// HTTPError is an answer that isn't a script.
type HTTPError struct {
	URL    string
	Status int
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s answered %d %s", e.URL, e.Status, http.StatusText(e.Status))
}

const maxScript = 16 << 20

var (
	errNoScript   = errors.New("the answer isn't a script; is this the address of a Procy server?")
	errNotWritten = errors.New("saving the script")
	errPlain      = errors.New("the server sends on to an address without encryption (http); not used")
)

// SafeRedirect is the CheckRedirect of the client that fetches scripts: what came over https never goes on over http,
// where anybody on the way could change what root runs.
func SafeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req.URL.Scheme != "https" && via[len(via)-1].URL.Scheme == "https" {
		return errPlain
	}
	return nil
}

func transient(err error) bool {
	if errors.Is(err, errNoScript) || errors.Is(err, errNotWritten) || errors.Is(err, errPlain) {
		return false
	}
	var he *HTTPError
	if errors.As(err, &he) {
		switch he.Status {
		case 408, 500, 502, 503, 504:
			return true
		}
		return false
	}
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var verify *tls.CertificateVerificationError
	if errors.As(err, &unknownAuthority) || errors.As(err, &hostname) || errors.As(err, &invalid) || errors.As(err, &verify) {
		return false
	}
	return !errors.Is(err, context.Canceled)
}

// Fetch downloads url into a new folder that only this user (root) can read, and returns the file and how to
// delete the folder.
func (f *Fetcher) Fetch(ctx context.Context, s System, url, name string) (file string, cleanup func(), err error) {
	dir, err := s.PrivateDir()
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	file = filepath.Join(dir, name)
	budget, now := f.Budget, f.now
	if budget == 0 {
		budget = 75 * time.Second
	}
	if now == nil {
		now = time.Now
	}
	start, pause := now(), 2*time.Second
	for try := 1; ; try++ {
		left := budget - now().Sub(start)
		err = f.once(ctx, s, url, file, min(max(left, 5*time.Second), 30*time.Second))
		if err == nil {
			return file, cleanup, nil
		}
		left = budget - now().Sub(start)
		if !transient(err) || try >= 8 || left-pause < 5*time.Second || ctx.Err() != nil {
			cleanup()
			return "", nil, fmt.Errorf("could not fetch %s (try %d): %w", url, try, err)
		}
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(pause/2)+1))
		wait := pause/2 + time.Duration(n.Int64())
		if f.Out != nil {
			_, _ = fmt.Fprintf(f.Out, "Fetching %s failed (%s); trying again in %.1fs.\n", url, err, wait.Seconds())
		}
		sleep := f.Sleep
		if sleep == nil {
			sleep = func(ctx context.Context, d time.Duration) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(d):
					return nil
				}
			}
		}
		if err := sleep(ctx, wait); err != nil {
			cleanup()
			return "", nil, err
		}
		pause = min(pause*2, 16*time.Second)
	}
}

func (f *Fetcher) once(ctx context.Context, s System, url, file string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", f.UserAgent)
	client := f.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return &HTTPError{URL: url, Status: resp.StatusCode}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxScript+1))
	if err != nil {
		return err
	}
	if len(b) > maxScript {
		return fmt.Errorf("%w: it is too large", errNoScript)
	}
	if err := s.checkScript(b); err != nil {
		return err
	}
	// O_EXCL: never a file that somebody else has put there
	out, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %w", errNotWritten, err)
	}
	_, err = out.Write(b)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errNotWritten, err)
	}
	return nil
}

// ScriptCmd runs a script of the server: sh on Linux, Windows PowerShell on Windows, without the profile of the
// person (it would run as administrator). hidden: nobody can answer a question.
func (s System) ScriptCmd(hidden bool, file string, args ...string) Cmd {
	if s.GOOS == "windows" {
		c := Cmd{Name: "powershell", Args: []string{"-NoProfile"}}
		if s.Root == "" {
			c.Name, c.Env = SystemProgram("powershell"), scriptEnv()
		}
		if hidden {
			c.Args = append(c.Args, "-NonInteractive")
		}
		c.Args = append(append(c.Args, "-ExecutionPolicy", "Bypass", "-File", file), args...)
		return c
	}
	return Cmd{Name: "sh", Args: append([]string{file}, args...)}
}

// checkScript refuses an answer that can't be a script, such as the page of a website or of a hotel's network.
func (s System) checkScript(b []byte) error {
	text := bytes.TrimSpace(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")))
	if len(text) == 0 || text[0] == '<' || text[0] == '{' || s.GOOS != "windows" && !bytes.HasPrefix(text, []byte("#!")) {
		return errNoScript
	}
	return nil
}

// HasInstaller tells whether the server has an installer and a supervised update for this system.
func (s System) HasInstaller() bool { return s.GOOS == "linux" || s.GOOS == "windows" }
