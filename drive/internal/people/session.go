package people

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/auth"
)

const (
	minToken = 5 * time.Minute     // a token with less left is made anew
	maxToken = 90 * 24 * time.Hour // the server's longest
)

// SessionFile is the file of the session.
func SessionFile() string { return configFile("session.json") }

// HasSession tells whether there is one, also if it is over.
func HasSession() bool {
	st, err := os.Stat(SessionFile())
	return err == nil && st.Mode().IsRegular()
}

// LoadSession returns the stored session, also if it is over.
func LoadSession() (*auth.Session, error) {
	s, err := auth.Load()
	if err != nil {
		return nil, sessionError(err)
	}
	return s, nil
}

// CheckExpiry fails if the session is over.
func CheckExpiry(s *auth.Session) error {
	if s.Expires <= Now().Unix()+60 {
		return expired(s)
	}
	return nil
}

func expired(s *auth.Session) error {
	return Failf("Your session for %s has expired: run 'procy login'.", s.Host)
}

func revoked(s *auth.Session) error {
	return Failf("Your session for %s has expired or was revoked: run 'procy login'.", s.Host)
}

// DefaultOrg is the organization of commands without --org.
func DefaultOrg(s *auth.Session) string { return cmp.Or(s.Default, s.Org) }

// useSession takes the stored session, for an organization (an id or name), else the default one.
func (l *Login) useSession(ctx context.Context, hostArg, org string) error {
	s, err := LoadSession()
	if err != nil {
		return err
	}
	if hostArg != "" && hostArg != s.Host {
		return Failf("Signed in to %s, not %s: run 'procy login --host %s'.", s.Host, hostArg, hostArg)
	}
	l.Host, l.From, l.Kind = s.Host, auth.FromSession, Bearer
	if err := CheckExpiry(s); err != nil {
		return err
	}
	id := DefaultOrg(s)
	if org != "" {
		if id, err = l.ResolveOrg(ctx, s, org); err != nil {
			return err
		}
		l.OrgAsked = true
	}
	return l.selectOrg(ctx, s, id)
}

// selectOrg switches to an organization: the session's own token, or one made for it.
func (l *Login) selectOrg(ctx context.Context, s *auth.Session, org string) error {
	if org == "" || org == s.Org {
		l.Secret, l.Org = s.Token, s.Org
		return nil
	}
	if token := CachedToken(s, org); token != "" {
		l.Secret, l.Org = token, org
		return nil
	}
	now := Now()
	lifetime := min(s.Expires-now.Unix(), int64(maxToken/time.Second))
	if lifetime < 60 {
		return expired(s)
	}
	token, why, err := l.Mint(ctx, s, org, lifetime)
	if err != nil {
		return err
	}
	if why != "" {
		if rest, ok := strings.CutPrefix(why, "no answer, "); ok {
			f := Failf("Cannot reach %s (%s).", s.Host, rest).(*Fail)
			f.Passing = true
			return f
		}
		return Failf("Cannot use organization %s: %s", org, why)
	}
	if err := CacheToken(org, token, now.Unix()+lifetime); err != nil {
		return err
	}
	l.Secret, l.Org = token, org
	return nil
}

// CachedToken is a stored token for an organization that lasts long enough, or "".
func CachedToken(s *auth.Session, org string) string {
	if t := s.Tokens[org]; t.Expires > Now().Add(minToken).Unix() {
		return t.Token
	}
	return ""
}

// ChangeSession changes the stored session.
func ChangeSession(do func(*auth.Session)) error {
	if err := auth.Change(do); err != nil {
		return sessionError(err)
	}
	return nil
}

// CacheToken stores a token for an organization.
func CacheToken(org, token string, expires int64) error {
	return ChangeSession(func(s *auth.Session) {
		if s.Tokens == nil {
			s.Tokens = map[string]auth.Token{}
		}
		s.Tokens[org] = auth.Token{Token: token, Expires: expires}
	})
}

// Mint makes a token for an organization. Lifetime is in seconds; with 0 it is the server's default, a short one. If
// there is no token (no membership, a sign-in policy, no answer), why says so. err is for what no other request would
// help with.
func (l *Login) Mint(ctx context.Context, s *auth.Session, org string, lifetime int64) (token, why string, err error) {
	path := "/me/organization"
	if lifetime > 0 {
		path += fmt.Sprintf("?token-lifetime=%d", lifetime)
	}
	a, err := Request{Method: http.MethodPost, Host: s.Host, Path: path, Kind: Bearer, Secret: s.Token,
		Body: map[string]string{"organization": org}, Notice: l.Notice}.Do(ctx)
	var ne *NetError
	switch {
	case errors.As(err, &ne):
		return "", "no answer, " + ne.Error(), nil
	case err != nil:
		return "", "", err
	case a.Status == 401:
		return "", "", revoked(s)
	case a.Status == 423 || a.Status == 429:
		return "", "", Banned(a.Status)
	}
	var out, data struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(a.Body, &out)
	_ = a.Data(&data)
	if token = cmp.Or(data.Token, out.Token); !a.OK() || token == "" {
		return "", fmt.Sprintf("HTTP %d - %s", a.Status, a.ErrorText()), nil
	}
	return token, "", nil
}

// FetchOrgs asks for the organizations of the person, and keeps them in the session. A server without organizations
// (404) has just the session's own.
func FetchOrgs(ctx context.Context, s *auth.Session, r Request) ([]auth.Org, error) {
	r.Method, r.Host, r.Path, r.Kind, r.Secret = http.MethodGet, s.Host, "/me/organizations", Bearer, s.Token
	a, err := r.Do(ctx)
	if err != nil {
		return nil, CantReach(s.Host, err)
	}
	orgs := []auth.Org{}
	switch {
	case a.Status == 401:
		return nil, revoked(s)
	case a.Status == 423 || a.Status == 429:
		return nil, Banned(a.Status)
	case a.Status == 404:
		orgs = append(orgs, auth.Org{ID: s.Org, Name: s.Org})
	case !a.OK():
		return nil, Failf("Cannot list your organizations: HTTP %d - %s", a.Status, a.ErrorText())
	default:
		if a.Data(&orgs) != nil {
			return nil, Failf("Unexpected answer from %s for /me/organizations.", s.Host)
		}
		if orgs == nil { // "data": null
			orgs = []auth.Org{}
		}
	}
	s.Orgs = orgs
	return orgs, ChangeSession(func(s *auth.Session) { s.Orgs = orgs })
}

// ResolveOrg is the id of an organization by its id or name: in the stored list, then in a fresh one.
func (l *Login) ResolveOrg(ctx context.Context, s *auth.Session, value string) (string, error) {
	if s.Orgs != nil {
		if id := matchOrg(s.Orgs, value); id != "" {
			return id, nil
		}
	} else if _, err := FetchOrgs(ctx, s, Request{Notice: l.Notice}); err != nil {
		return "", err
	} else if id := matchOrg(s.Orgs, value); id != "" {
		return id, nil
	}
	orgs, err := FetchOrgs(ctx, s, Request{Notice: l.Notice})
	if err != nil {
		return "", err
	}
	if id := matchOrg(orgs, value); id != "" {
		return id, nil
	}
	return "", Failf("You are not a member of an organization '%s' ('procy orgs' lists yours).", value)
}

// lower is jq's ascii_downcase.
func lower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		return r
	}, s)
}

func matchOrg(orgs []auth.Org, value string) string {
	for _, same := range []func(auth.Org) bool{
		func(o auth.Org) bool { return o.ID == value },
		func(o auth.Org) bool { return o.Name == value },
		func(o auth.Org) bool { return lower(o.Name) == lower(value) },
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

// Revoke ends a token on its server. It is true if the server confirmed that.
func Revoke(ctx context.Context, host, token string) bool {
	a, err := Request{Method: http.MethodDelete, Host: host, Path: "/logout", Kind: Bearer, Secret: token}.Do(ctx)
	return err == nil && a.OK()
}
