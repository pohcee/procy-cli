package devicesvc

import (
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

func transient(err error) bool {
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
	dir, err := s.tempDir()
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
		err = f.once(ctx, url, file, min(max(left, 5*time.Second), 30*time.Second))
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

func (f *Fetcher) once(ctx context.Context, url, file string, timeout time.Duration) error {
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
	out, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(resp.Body, 16<<20))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && resp.ContentLength > 0 && n != resp.ContentLength {
		err = fmt.Errorf("the connection broke off after %d of %d bytes", n, resp.ContentLength)
	}
	return err
}

// tempDir is a new folder that only root (or the administrators) can read.
func (s System) tempDir() (string, error) {
	parent := ""
	if s.GOOS == "windows" && s.Root == "" {
		parent = filepath.Join(os.Getenv("SystemRoot"), "Temp")
	}
	return os.MkdirTemp(parent, "procy-service-")
}

// ScriptCmd runs a script of the server: sh on Linux, Windows PowerShell on Windows.
func (s System) ScriptCmd(file string, args ...string) Cmd {
	if s.GOOS == "windows" {
		return Cmd{Name: "powershell", Args: append([]string{"-ExecutionPolicy", "Bypass", "-File", file}, args...)}
	}
	return Cmd{Name: "sh", Args: append([]string{file}, args...)}
}

// HasInstaller tells whether the server has an installer and a supervised update for this system.
func (s System) HasInstaller() bool { return s.GOOS == "linux" || s.GOOS == "windows" }
