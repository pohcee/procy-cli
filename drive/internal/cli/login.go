package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

const usageLogin = `Usage: NAME login [--host HOST] [--lifetime 30d] [--no-browser]

Signs this computer in: open the page that is shown in a browser, on any device, and check the code.

Options:
  --host HOST        The Procy server; else PROCY_HOST, or that of the last session.
  --lifetime TIME    How long the session lasts, such as 30d or 12h. The server may allow less.
  --no-browser       Only show the page, don't open it.
`

func parseLifetime(s string) (int64, error) {
	unit := int64(1)
	digits := s
	if s != "" {
		if u, ok := map[byte]int64{'s': 1, 'm': 60, 'h': 3600, 'd': 86400}[s[len(s)-1]]; ok {
			unit, digits = u, s[:len(s)-1]
		}
	}
	n, err := strconv.ParseUint(digits, 10, 30)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("--lifetime %s isn't a time such as 30d, 12h or 90m", s)
	}
	return int64(n) * unit, nil //nolint:gosec // G115: 30 bits
}

// goodPage tells whether a sign-in page is one of the server, or of a server for tests on this computer.
func goodPage(page, host string) bool {
	u, err := url.Parse(page)
	if err != nil || strings.ContainsFunc(page, func(r rune) bool { return r <= ' ' || r == 0x7f }) || u.User != nil {
		return false
	}
	if u.Scheme == "https" && u.Host == host {
		return true
	}
	return u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost")
}

func (a *app) login(ctx context.Context, p *params) error {
	if err := notDeviceAccount(); err != nil {
		return err
	}
	lifetime, noBrowser := "30d", os.Getenv("PROCY_NO_BROWSER") != ""
	err := p.parse(false, func(name string) (ok bool, err error) {
		switch name {
		case "-h", "--help":
			return true, errHelp
		case "--lifetime":
			lifetime, err = p.value(name)
			return true, err
		case "--no-browser":
			noBrowser = true
			return true, nil
		}
		return a.global(p, name)
	})
	if err != nil {
		return err
	}
	if len(p.words) > 0 {
		_ = a.help("login")
		return errUsage
	}
	seconds, err := parseLifetime(lifetime)
	if err != nil {
		return err
	}
	host := cmp.Or(a.choice.Host, os.Getenv("PROCY_HOST_ARG"), auth.Env("HOST"), auth.LastHost())
	if host == "" {
		return errors.New("which server? Run: procy login --host procy.example.com")
	}
	if err := api.CheckHost(host); err != nil {
		return err
	}
	s := &api.Server{Host: host}
	computer, _ := os.Hostname()
	name := []rune("procy-cli on " + computer)
	var code struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
		Page       string `json:"verification_uri"`
		FullPage   string `json:"verification_uri_complete"`
		ExpiresIn  int64  `json:"expires_in"`
		Interval   int64  `json:"interval"`
	}
	err = s.Do(ctx, http.MethodPost, "/cli-login", map[string]string{"client_name": string(name[:min(len(name), 64)])}, &code)
	if st := api.Status(err); st == 404 || st == 405 {
		return fmt.Errorf("%s has no procy login; it has to be updated", host)
	}
	if err != nil {
		return err
	}
	page := code.FullPage
	if !goodPage(page, host) {
		page = code.Page
	}
	if code.DeviceCode == "" || code.UserCode == "" || !goodPage(page, host) {
		return fmt.Errorf("%s answered something that isn't a sign-in", host)
	}
	expires := time.Duration(min(max(code.ExpiresIn, 60), 1800)) * time.Second
	a.note("To sign in, open this page in a browser (on this or any other device):\n\n    %s\n\nand check that it shows the code: %s\n\nWaiting… (the code is valid for %d minutes; Ctrl-C to cancel)",
		page, remote.Plain(code.UserCode), int(expires.Minutes()))
	if !noBrowser {
		openBrowser(page)
	}
	session, err := a.waitForApproval(ctx, s, code.DeviceCode, seconds, min(max(code.Interval, 1), 60), time.Now().Add(expires))
	if err != nil {
		return err
	}
	old, err := auth.SaveSession(session)
	if err != nil {
		return err
	}
	if old != nil && old.Token != session.Token {
		old.Revoke(ctx)
	}
	_, _ = session.FetchOrgs(ctx)
	a.say("Signed in to %s as %s in organization %s.", host, remote.Plain(session.Username), remote.Plain(session.OrgName(session.Org)))
	for _, name := range []string{"PROCY_CREDENTIALS", "PROCY_TOKEN", "PROCY_PROFILE"} {
		if os.Getenv(name) != "" {
			a.note("%s is set, and is used instead of this session. Unset it to use the session.", name)
		}
	}
	return nil
}

func (a *app) waitForApproval(ctx context.Context, s *api.Server, device string, lifetime, interval int64, until time.Time) (*auth.Session, error) {
	extra := int64(0)
	var last error
	for {
		select {
		case <-time.After(time.Duration(interval+extra) * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if time.Now().After(until) {
			if last != nil {
				return nil, fmt.Errorf("the code is no longer valid, and the last answer didn't come: %w", last)
			}
			return nil, errors.New("the code is no longer valid. Run procy login again")
		}
		var out struct {
			Token     string `json:"token"`
			Username  string `json:"username"`
			Org       string `json:"organization"`
			ExpiresAt string `json:"expires_at"`
		}
		err := s.Do(ctx, http.MethodPost, "/cli-login/token", map[string]any{"device_code": device, "token_lifetime": lifetime}, &out)
		var answered *api.Error
		switch {
		case err == nil && out.Token != "":
			expires := time.Now().Unix() + lifetime
			if t, err := time.Parse(time.RFC3339, out.ExpiresAt); err == nil {
				expires = t.Unix()
			}
			return &auth.Session{
				Version: 1, Host: s.Host, Username: out.Username, Token: out.Token, Org: out.Org, Default: out.Org,
				Expires: expires, ExpiresAt: out.ExpiresAt,
			}, nil
		case err == nil:
			return nil, fmt.Errorf("%s sent no session", s.Host)
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case !errors.As(err, &answered), answered.Status >= 500, answered.Status == 408:
			if last == nil {
				a.note("%s; still waiting…", err)
			}
			last, extra = err, min(extra+3, 15)
			continue
		}
		lost := last
		last, extra = nil, 0
		switch answered.Code {
		case "authorization_pending":
		case "slow_down":
			interval = min(interval+5, 60)
		case "access_denied":
			return nil, errors.New("the sign-in was refused in the browser")
		case "expired_token":
			if lost != nil {
				return nil, fmt.Errorf("the connection broke during the sign-in (%w). Run procy login again", lost)
			}
			return nil, errors.New("the code is no longer valid. Run procy login again")
		default:
			return nil, err
		}
	}
}

func (a *app) none(p *params, command string) error {
	if err := a.options(p, nil); err != nil {
		return err
	}
	if len(p.words) > 0 {
		_ = a.help(command)
		return errUsage
	}
	return nil
}

func (a *app) logout(ctx context.Context, p *params) error {
	if err := a.none(p, "logout"); err != nil {
		return err
	}
	old, err := auth.DropSession()
	if err != nil {
		return err
	}
	if old == nil {
		a.say("Not signed in.")
		return nil
	}
	deleteDriveReads()
	if done, all := old.Revoke(ctx); done < all {
		a.say("Signed out of %s here. The server confirmed %d of %d tokens; the others are over or it can't be reached.", old.Host, done, all)
		return nil
	}
	a.say("Signed out of %s.", old.Host)
	return nil
}

func (a *app) whoami(ctx context.Context, p *params) error {
	if err := a.none(p, "whoami"); err != nil {
		return err
	}
	au, err := auth.Resolve(ctx, a.choice)
	if err != nil {
		return err
	}
	s, me, err := a.signedIn(ctx, au)
	if err != nil {
		return err
	}
	a.say("host:         %s\nuser:         %s", au.Host, remote.Plain(me))
	if au.From == auth.FromSession {
		session, err := auth.ReadSession()
		if err != nil {
			return err
		}
		a.say("organization: %s\ncredentials:  session (procy login), expires %s", remote.Plain(session.OrgName(au.Org)),
			time.Unix(session.Expires, 0).UTC().Format(time.RFC3339))
		return nil
	}
	var org auth.Org
	if s.Get(ctx, "/me/organization", &org) == nil && org.ID != "" {
		text := org.ID
		if org.Name != "" && org.Name != org.ID {
			text = fmt.Sprintf("%s (%s)", org.Name, org.ID)
		}
		a.say("organization: %s", remote.Plain(text))
	}
	a.say("credentials:  %s", map[string]string{
		auth.FromCredentials: "PROCY_CREDENTIALS (API token)", auth.FromToken: "PROCY_TOKEN", auth.FromProfile: "profile " + au.Profile,
	}[au.From])
	return nil
}

// signedIn asks who we are, with a new token for the organization if the old one was revoked.
func (a *app) signedIn(ctx context.Context, au *auth.Auth) (s *api.Server, user string, err error) {
	var me struct {
		Username string `json:"username"`
	}
	for {
		if s, err = au.Server(ctx); err != nil {
			return nil, "", err
		}
		err = s.Get(ctx, "/me", &me)
		if api.Status(err) != 401 {
			return s, me.Username, err
		}
		if !au.Refused() {
			return nil, "", au.Why()
		}
	}
}
