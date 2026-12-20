// Package auth finds what signs us in to the Procy server, in the same places and the same order as the procy commands:
// PROCY_CREDENTIALS, PROCY_TOKEN, a profile, and then the session of procy login.
package auth

import (
	"bufio"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/secret"
)

// Where the sign-in came from.
const (
	FromCredentials = "credentials"
	FromToken       = "token"
	FromProfile     = "profile"
	FromSession     = "session"
)

// Choice is what a person chose with options or the environment.
type Choice struct {
	Host    string `json:"host,omitempty"`
	Org     string `json:"org,omitempty"` // an id or name
	Profile string `json:"profile,omitempty"`
}

// Auth is a sign-in to a server. It can be saved, but for Secret, which is only there if it came from the environment.
type Auth struct {
	Host    string `json:"host"`
	From    string `json:"from"`
	Org     string `json:"org,omitempty"` // session: the id of the organization
	Asked   bool   `json:"asked,omitempty"`
	Profile string `json:"profile,omitempty"`
	Secret  string `json:"-"`
}

// Env returns a PROCY_ setting, or the older RPORT_ one.
func Env(name string) string { return cmp.Or(os.Getenv("PROCY_"+name), os.Getenv("RPORT_"+name)) }

// ConfigDir is where the procy commands keep their files.
func ConfigDir() (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "procy"), nil
	}
	if dir, ok := windowsDir(); ok {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".config", "procy"), err
}

// Resolve finds the sign-in.
func Resolve(ctx context.Context, c Choice) (*Auth, error) {
	org := cmp.Or(c.Org, os.Getenv("PROCY_ORG"))
	profile := cmp.Or(c.Profile, os.Getenv("PROCY_PROFILE"))
	host := cmp.Or(c.Host, os.Getenv("PROCY_HOST_ARG"))
	envHost := Env("HOST")
	var a *Auth
	switch creds, token := Env("CREDENTIALS"), os.Getenv("PROCY_TOKEN"); {
	case creds != "":
		a = &Auth{From: FromCredentials, Secret: creds, Host: cmp.Or(host, envHost)}
	case token != "":
		a = &Auth{From: FromToken, Secret: token, Host: cmp.Or(host, envHost)}
	case profile != "":
		h, _, err := readProfile(profile)
		if err != nil {
			return nil, err
		}
		a = &Auth{From: FromProfile, Profile: profile, Host: cmp.Or(host, h, envHost)}
	default:
		s, err := ReadSession()
		if err != nil {
			return nil, err
		}
		if host != "" && host != s.Host {
			return nil, fmt.Errorf("you are signed in to %s, not to %s: run procy login --host %s", s.Host, host, host)
		}
		a = &Auth{From: FromSession, Host: s.Host, Org: cmp.Or(s.Default, s.Org)}
		if org != "" {
			if a.Org, err = s.findOrg(ctx, org); err != nil {
				return nil, err
			}
			a.Asked = true
		}
		return a, api.CheckHost(a.Host)
	}
	if org != "" {
		return nil, errors.New("--org and PROCY_ORG need a session (procy login): an API token belongs to one organization")
	}
	if a.Host == "" {
		return nil, errors.New("PROCY_HOST isn't set")
	}
	return a, api.CheckHost(a.Host)
}

// Header returns what authorizes a request, with a new token if the old one is about to end.
func (a *Auth) Header(ctx context.Context) (http.Header, error) {
	basic := func(s string) http.Header {
		return http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(s))}}
	}
	bearer := func(s string) http.Header { return http.Header{"Authorization": {"Bearer " + s}} }
	switch a.From {
	case FromCredentials:
		return basic(a.Secret), nil
	case FromToken:
		return bearer(a.Secret), nil
	case FromProfile:
		_, creds, err := readProfile(a.Profile)
		return basic(creds), err
	}
	s, err := ReadSession()
	if err != nil {
		return nil, err
	}
	if s.Host != a.Host {
		return nil, fmt.Errorf("you are signed in to %s now, not to %s", s.Host, a.Host)
	}
	token, err := s.tokenFor(ctx, a.Org)
	if err != nil {
		return nil, err
	}
	return bearer(token), nil
}

// Server returns the server, ready to be asked.
func (a *Auth) Server(ctx context.Context) (*api.Server, error) {
	h, err := a.Header(ctx)
	if err != nil {
		return nil, err
	}
	return &api.Server{Host: a.Host, Header: h}, nil
}

// Refused says that the server didn't accept the sign-in. It is true if another try may help.
func (a *Auth) Refused() bool {
	if a.From != FromSession {
		return false
	}
	again := false
	_ = Change(func(s *Session) {
		if _, ok := s.Tokens[a.Org]; ok {
			delete(s.Tokens, a.Org)
			again = true
		}
	})
	return again
}

// Why returns what to do about a sign-in that the server refused.
func (a *Auth) Why() error {
	switch a.From {
	case FromCredentials:
		return errors.New("the server doesn't accept PROCY_CREDENTIALS")
	case FromToken:
		return errors.New("the server doesn't accept PROCY_TOKEN")
	case FromProfile:
		return fmt.Errorf("the server doesn't accept the credentials of profile %q", a.Profile)
	}
	return ErrSignedOut
}

// ErrSignedOut: there is no session, or it is over.
var ErrSignedOut = errors.New("your session is over: run procy login")

// readProfile reads a section of the credentials file: [name], host=, credentials=.
func readProfile(name string) (host, creds string, err error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, "credentials")
	b, err := secret.Read(path)
	if err != nil {
		return "", "", fmt.Errorf("profile %q: %w", name, err)
	}
	found, here := false, false
	lines := bufio.NewScanner(strings.NewReader(string(b)))
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			here = strings.TrimSpace(line[1:len(line)-1]) == name
			found = found || here
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !here || !ok || line[0] == '#' || line[0] == ';' {
			continue
		}
		switch strings.TrimSpace(key) {
		case "host":
			host = strings.TrimSpace(value)
		case "credentials":
			creds = strings.TrimSpace(value)
		}
	}
	if !found || creds == "" {
		return "", "", fmt.Errorf("profile %q isn't in %s, or has no credentials=", name, path)
	}
	return host, creds, nil
}

// Session is what procy login stored. The Bash commands use the same file.
type Session struct {
	Version   int              `json:"version"`
	Host      string           `json:"host"`
	Username  string           `json:"username"`
	Token     string           `json:"token"`
	Org       string           `json:"organization"`
	Expires   int64            `json:"expires"`
	ExpiresAt string           `json:"expires_at,omitempty"`
	Default   string           `json:"default_organization"`
	Orgs      []Org            `json:"organizations,omitempty"`
	Tokens    map[string]Token `json:"org_tokens"`

	rest map[string]json.RawMessage
}

// Org is an organization of the user.
type Org struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Token is one for an organization.
type Token struct {
	Token   string `json:"token"`
	Expires int64  `json:"expires"`
}

func sessionFile() (string, error) {
	dir, err := ConfigDir()
	return filepath.Join(dir, "session.json"), err
}

// SessionTime returns when the session was last changed, to notice a new sign-in.
func SessionTime() time.Time {
	path, _ := sessionFile()
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// UnreadableError is for a session file that isn't one.
type UnreadableError struct{ Path string }

func (e *UnreadableError) Error() string {
	return e.Path + " can't be read: run procy login again"
}

// Load returns the stored session, also if it is over.
func Load() (*Session, error) {
	path, err := sessionFile()
	if err != nil {
		return nil, err
	}
	b, err := secret.Read(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("you aren't signed in: run procy login")
	}
	if err != nil {
		return nil, err
	}
	s := &Session{}
	if json.Unmarshal(b, s) != nil || s.Token == "" || s.Host == "" {
		return nil, &UnreadableError{Path: path}
	}
	_ = json.Unmarshal(b, &s.rest)
	return s, nil
}

// LastHost returns the server of the stored session, also if it is over.
func LastHost() string {
	s, err := Load()
	if err != nil {
		return ""
	}
	return s.Host
}

// ReadSession returns the stored session if it isn't over.
func ReadSession() (*Session, error) {
	s, err := Load()
	if err == nil && s.Expires <= time.Now().Unix()+60 {
		return nil, ErrSignedOut
	}
	return s, err
}

func locked(do func() error) error {
	dir, err := ConfigDir()
	if err != nil {
		return err
	}
	unlock, err := secret.Lock(filepath.Join(dir, ".session.lock"), true)
	if err != nil {
		return err
	}
	defer unlock()
	return do()
}

func (s *Session) write() error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// What a newer version may have written stays.
	all := map[string]json.RawMessage{}
	for k, v := range s.rest {
		all[k] = v
	}
	if err := json.Unmarshal(b, &all); err != nil {
		return err
	}
	if b, err = json.Marshal(all); err != nil {
		return err
	}
	path, err := sessionFile()
	if err != nil {
		return err
	}
	return secret.Write(path, append(b, '\n'))
}

// Change reads the session, changes and writes it, while no other command can.
func Change(do func(*Session)) error {
	return locked(func() error {
		s, err := Load()
		if err != nil {
			return err
		}
		do(s)
		return s.write()
	})
}

// SaveSession replaces the session, and returns the one that was there.
func SaveSession(s *Session) (old *Session, _ error) {
	return old, locked(func() error {
		old, _ = Load()
		return s.write()
	})
}

// DropSession deletes the session, and returns it.
func DropSession() (old *Session, _ error) {
	return old, locked(func() error {
		path, err := sessionFile()
		if err != nil {
			return err
		}
		old, _ = Load()
		if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
}

func (s *Session) server(token string) *api.Server {
	return &api.Server{Host: s.Host, Header: http.Header{"Authorization": {"Bearer " + token}}}
}

const (
	minToken = 5 * time.Minute
	maxToken = 90 * 24 * time.Hour // the server's longest
)

// tokenFor returns a token for an organization, which is made if there is none.
func (s *Session) tokenFor(ctx context.Context, org string) (string, error) {
	if org == "" || org == s.Org {
		return s.Token, nil
	}
	now := time.Now()
	if t := s.Tokens[org]; t.Token != "" && t.Expires > now.Add(minToken).Unix() {
		return t.Token, nil
	}
	lifetime := min(s.Expires-now.Unix(), int64(maxToken/time.Second))
	t, err := s.mint(ctx, org, lifetime)
	if err != nil {
		return "", err
	}
	_ = Change(func(s *Session) {
		if s.Tokens == nil {
			s.Tokens = map[string]Token{}
		}
		s.Tokens[org] = Token{Token: t, Expires: now.Unix() + lifetime}
	})
	return t, nil
}

func (s *Session) mint(ctx context.Context, org string, lifetime int64) (string, error) {
	var out struct {
		Token string `json:"token"`
	}
	err := s.server(s.Token).Do(ctx, http.MethodPost, fmt.Sprintf("/me/organization?token-lifetime=%d", lifetime),
		map[string]string{"organization": org}, &out)
	if api.Status(err) == http.StatusUnauthorized {
		return "", ErrSignedOut
	}
	if err != nil {
		return "", fmt.Errorf("can't use organization %s: %w", org, err)
	}
	if out.Token == "" {
		return "", fmt.Errorf("can't use organization %s: the server sent no token", org)
	}
	return out.Token, nil
}

// FetchOrgs asks for the organizations of the user, and keeps them.
func (s *Session) FetchOrgs(ctx context.Context) ([]Org, error) {
	var orgs []Org
	err := s.server(s.Token).Get(ctx, "/me/organizations", &orgs)
	switch {
	case api.Status(err) == http.StatusNotFound:
		orgs = []Org{{ID: s.Org, Name: s.Org}}
	case api.Status(err) == http.StatusUnauthorized:
		return nil, ErrSignedOut
	case err != nil:
		return nil, err
	}
	s.Orgs = orgs
	return orgs, Change(func(s *Session) { s.Orgs = orgs })
}

func (s *Session) findOrg(ctx context.Context, name string) (string, error) {
	find := func(orgs []Org) string {
		for _, same := range []func(Org) bool{
			func(o Org) bool { return o.ID == name },
			func(o Org) bool { return o.Name == name },
			func(o Org) bool { return strings.EqualFold(o.Name, name) },
		} {
			id, n := "", 0
			for _, o := range orgs {
				if same(o) {
					id = o.ID
					n++
				}
			}
			if n == 1 {
				return id
			}
		}
		return ""
	}
	if id := find(s.Orgs); id != "" {
		return id, nil
	}
	orgs, err := s.FetchOrgs(ctx)
	if err != nil {
		return "", err
	}
	if id := find(orgs); id != "" {
		return id, nil
	}
	return "", fmt.Errorf("you aren't a member of an organization %q", name)
}

// OrgName returns the name of an organization as far as it is known.
func (s *Session) OrgName(id string) string {
	for _, o := range s.Orgs {
		if o.ID == id && o.Name != "" && o.Name != id {
			return fmt.Sprintf("%s (%s)", o.Name, id)
		}
	}
	return id
}

// OtherOrgs returns sign-ins for the user's other organizations, to look for a device there. It is empty if the
// organization was asked for, or the sign-in isn't a session.
func (a *Auth) OtherOrgs(ctx context.Context) (others []*Auth, names []string) {
	if a.From != FromSession || a.Asked {
		return nil, nil
	}
	s, err := ReadSession()
	if err != nil {
		return nil, nil
	}
	if len(s.Orgs) == 0 {
		_, _ = s.FetchOrgs(ctx)
	}
	for _, o := range s.Orgs {
		if o.ID != a.Org {
			others = append(others, &Auth{Host: a.Host, From: a.From, Org: o.ID})
			names = append(names, cmp.Or(o.Name, o.ID))
		}
	}
	return others, names
}

// Revoke ends the tokens of a session on its server, and returns how many of how many that worked for.
func (s *Session) Revoke(ctx context.Context) (done, all int) {
	tokens := []string{s.Token}
	for _, t := range s.Tokens {
		tokens = append(tokens, t.Token)
	}
	for _, t := range tokens {
		if s.server(t).Do(ctx, http.MethodDelete, "/logout", nil, nil) == nil {
			done++
		}
	}
	return done, len(tokens)
}
