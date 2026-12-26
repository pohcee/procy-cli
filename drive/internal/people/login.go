package people

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/plain"
)

// Login is the sign-in of a command, resolved once, first match wins:
//  1. PROCY_CREDENTIALS (legacy RPORT_CREDENTIALS): an API user and token or password, HTTP basic, with PROCY_HOST.
//  2. PROCY_TOKEN: a bearer token, with PROCY_HOST.
//  3. PROCY_PROFILE (--profile): a section of the credentials file (host=, credentials=).
//  4. The session of procy login, in the organization PROCY_ORG (--org), else the default one.
//
// PROCY_HOST_ARG (--host) wins over PROCY_HOST and a profile's host.
type Login struct {
	Host     string
	From     string // auth.FromCredentials, ...
	Kind     string // Basic or Bearer
	Secret   string
	Profile  string
	Org      string // session: the id of the organization the secret is for
	OrgAsked bool   // session: the organization came from --org or PROCY_ORG
	Notice   io.Writer
}

// APIToken tells whether Resolve signs in with an API token (PROCY_CREDENTIALS, PROCY_TOKEN or a profile), which is
// bound to one organization, rather than with the session of procy login.
func APIToken(c auth.Choice) bool {
	token, _ := auth.EnvToken()
	return auth.Credentials() != "" || token != "" || cmp.Or(c.Profile, os.Getenv("PROCY_PROFILE")) != ""
}

// Resolve finds the sign-in. stderr gets warnings, and what is said while requests are tried again.
func Resolve(ctx context.Context, c auth.Choice, stderr io.Writer) (*Login, error) {
	hostArg := cmp.Or(c.Host, os.Getenv("PROCY_HOST_ARG"))
	org := cmp.Or(c.Org, os.Getenv("PROCY_ORG"))
	profile := cmp.Or(c.Profile, os.Getenv("PROCY_PROFILE"))
	host := auth.Env("HOST")
	l := &Login{Notice: stderr}
	creds := auth.Credentials()
	token, err := auth.EnvToken()
	if err != nil {
		return nil, Failf("%v.", err)
	}
	if creds != "" || token != "" {
		name := "PROCY_CREDENTIALS"
		l.From, l.Kind, l.Secret = auth.FromCredentials, Basic, creds
		if creds == "" {
			name = "PROCY_TOKEN"
			l.From, l.Kind, l.Secret = auth.FromToken, Bearer, token
		}
		// An API token is bound to one organization: another one asked for could pick a different device of the same name.
		if org != "" {
			return nil, Failf("--org / PROCY_ORG needs a session (procy login): %s is an API token bound to one organization. Unset %s to use the session.", name, name)
		}
		if profile != "" {
			Notice(stderr, "%s is set, so it is used instead of profile '%s'.", name, profile)
		}
		if l.Host = cmp.Or(hostArg, host); l.Host == "" {
			return nil, Failf("PROCY_HOST environment variable not set (legacy name: RPORT_HOST).")
		}
		return l, nil
	}
	if profile != "" {
		if org != "" {
			return nil, Failf("--org / PROCY_ORG needs a session (procy login): profile '%s' is an API token bound to one organization.", profile)
		}
		h, secret, err := readProfile(profile, stderr)
		if err != nil {
			return nil, err
		}
		l.From, l.Kind, l.Secret, l.Profile = auth.FromProfile, Basic, secret, profile
		if l.Host = cmp.Or(hostArg, h, host); l.Host == "" {
			return nil, Failf("Profile '%s' has no host= and PROCY_HOST is not set.", profile)
		}
		return l, nil
	}
	if HasSession() {
		return l, l.useSession(ctx, hostArg, org)
	}
	if cmp.Or(hostArg, host) == "" {
		return nil, Failf("PROCY_HOST environment variable not set (legacy name: RPORT_HOST). Sign in with 'procy login --host HOST', or set PROCY_HOST and PROCY_CREDENTIALS.")
	}
	return nil, Failf("PROCY_CREDENTIALS environment variable not set (legacy name: RPORT_CREDENTIALS). Sign in with 'procy login', or set PROCY_CREDENTIALS, PROCY_TOKEN or PROCY_PROFILE.")
}

func configFile(name string) string {
	dir, _ := auth.ConfigDir()
	return filepath.Join(dir, name)
}

// CredentialsFile is the file of the profiles.
func CredentialsFile() string { return configFile("credentials") }

// readProfile reads a profile: an INI section [name] with host=... and credentials=user:token.
func readProfile(name string, stderr io.Writer) (host, secret string, err error) {
	file := CredentialsFile()
	st, err := os.Stat(file)
	if err != nil || !st.Mode().IsRegular() {
		return "", "", Failf("Profile '%s': no credentials file %s.", name, file)
	}
	if othersRead(st) {
		Notice(stderr, "warning: %s is readable by other users; run: chmod 600 %s", file, file)
	}
	b, err := os.ReadFile(file) //nolint:gosec // G304: the person's own file
	if err != nil {
		return "", "", Failf("Profile '%s': %v.", name, err)
	}
	section, found := "", false
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			found = found || section == name
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if section != name || !ok {
			continue
		}
		switch strings.TrimRight(key, " \t") {
		case "host":
			host = strings.TrimLeft(value, " \t")
		case "credentials":
			secret = strings.TrimLeft(value, " \t")
		}
	}
	if !found {
		return "", "", Failf("Profile '%s' not found in %s.", name, file)
	}
	if secret == "" {
		return "", "", Failf("Profile '%s' in %s has no credentials=.", name, file)
	}
	return host, secret, nil
}

// Get asks the server for endpoint, and fails unless the answer is 2xx.
func (l *Login) Get(ctx context.Context, endpoint string) (*Answer, error) {
	a, err := l.Raw(ctx, http.MethodGet, endpoint)
	if err != nil {
		return nil, err
	}
	return a, l.Check(endpoint, a)
}

// Raw asks the server, and returns the answer whatever its status, but for 401, 423 and 429 (see Fatal).
func (l *Login) Raw(ctx context.Context, method, endpoint string) (*Answer, error) {
	a, err := l.Request(method, endpoint).Do(ctx)
	if err != nil {
		return nil, CantReach(l.Host, err)
	}
	return a, l.Fatal(a.Status)
}

// Request is a request with this sign-in.
func (l *Login) Request(method, endpoint string) Request {
	return Request{Method: method, Host: l.Host, Path: endpoint, Kind: l.Kind, Secret: l.Secret, Notice: l.Notice}
}

// Check is the error for an answer that isn't 2xx.
func (l *Login) Check(endpoint string, a *Answer) error {
	if a.OK() {
		return nil
	}
	f := &Fail{Status: 1, Message: fmt.Sprintf("API request failed for %s: HTTP %d - %s", endpoint, a.Status, a.ErrorText())}
	f.Passing = PassingStatus(a.Status)
	return f
}

// Unexpected is the error for an answer that can't be read.
func (l *Login) Unexpected(endpoint string) error {
	return Failf("Unexpected answer from %s for %s.", l.Host, endpoint)
}

// GetObject is Get for an answer that is a JSON object.
func (l *Login) GetObject(ctx context.Context, endpoint string) (*Object, error) {
	a, err := l.Get(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	o, err := a.Object()
	if err != nil {
		return nil, l.Unexpected(endpoint)
	}
	return o, nil
}

// Fatal is the error for a status where no other request may follow: each failed attempt counts toward the server's
// ban of this address.
func (l *Login) Fatal(status int) error {
	switch status {
	case 423, 429:
		return Banned(status)
	case 401:
	default:
		return nil
	}
	switch l.From {
	case auth.FromCredentials:
		return Failf("Authentication failed (HTTP 401). Check PROCY_CREDENTIALS.")
	case auth.FromToken:
		return Failf("Authentication failed (HTTP 401). Check PROCY_TOKEN.")
	case auth.FromProfile:
		return Failf("Authentication failed (HTTP 401). Check the credentials of profile '%s' in %s.", l.Profile, CredentialsFile())
	}
	if s, err := auth.Load(); err == nil && l.Org != "" && l.Org != s.Org {
		// a revoked organization token: forget it, the next command gets a new one
		if err := auth.Change(func(s *auth.Session) { delete(s.Tokens, l.Org) }); err != nil {
			return sessionError(err)
		}
		return Failf("Authentication failed (HTTP 401) in organization %s: its token was revoked; run the command again, or 'procy login'.", l.Org)
	}
	return Failf("Authentication failed (HTTP 401): your session expired or was revoked. Run 'procy login'.")
}

// sessionError says what is wrong with the session file.
func sessionError(err error) error {
	if errors.Is(err, os.ErrNotExist) || !HasSession() {
		return Failf("Not signed in: run 'procy login'.")
	}
	var bad *auth.UnreadableError
	if errors.As(err, &bad) {
		return Failf("The session file %s is unreadable: run 'procy login' again.", SessionFile())
	}
	return Failf("%s.", strings.TrimSuffix(plain.Text(fmt.Sprint(err)), "."))
}
