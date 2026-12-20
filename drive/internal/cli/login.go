package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/people"
)

// FILE is the session's.
const usageLogin = `Usage: procy login [--host HOST] [--lifetime 30d] [--no-browser]
  Sign the Procy CLI in: open the printed page in a browser on any device, check the code and approve.
  The session is stored in FILE (only you can read it).
  --host HOST      The Procy server (default: procy --host, PROCY_HOST, else the current session's).
  --lifetime TIME  How long the session lasts, e.g. 30d, 12h (default 30d; the server may cap it).
  --no-browser     Don't try to open a browser (also: PROCY_NO_BROWSER=1).
`

var lifetimeText = regexp.MustCompile(`^([0-9]+)([smhd]?)$`)

// parseLifetime reads "30d", "12h", "90m", "3600s" or seconds.
func parseLifetime(s string) (int64, error) {
	m := lifetimeText.FindStringSubmatch(s)
	if m == nil {
		return 0, people.Failf("Invalid --lifetime '%s': use e.g. 30d, 12h, 90m or seconds.", s)
	}
	if len(m[1]) > 9 {
		return 0, people.Failf("Invalid --lifetime '%s': too long.", s)
	}
	n, _ := strconv.ParseInt(m[1], 10, 64)
	if n == 0 {
		return 0, people.Failf("Invalid --lifetime '%s': must be more than 0.", s)
	}
	return n * map[string]int64{"": 1, "s": 1, "m": 60, "h": 3600, "d": 86400}[m[2]], nil
}

var localPage = regexp.MustCompile(`^http://(127\.0\.0\.1|localhost)(:[0-9]+)?/`)

// goodPage tells whether a sign-in page that the server sent may be shown and opened: it is one of the server, or of a
// server for tests on this computer.
func goodPage(page, host string) bool {
	if strings.ContainsFunc(page, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return false
	}
	return strings.HasPrefix(page, "https://"+host+"/") || localPage.MatchString(page)
}

type loginOptions struct {
	host, lifetime string
	noBrowser      bool
}

// loginArgs reads the arguments of procy login.
func (a *app) loginArgs(args []string) (*loginOptions, error) {
	o := &loginOptions{lifetime: "30d", noBrowser: os.Getenv("PROCY_NO_BROWSER") != ""}
	p := &params{args: args}
	for len(p.args) > 0 {
		arg := p.args[0]
		p.args = p.args[1:]
		name, value, stuck := strings.Cut(arg, "=")
		switch {
		case arg == "-h" || arg == "--help":
			return nil, errHelp
		case arg == "--no-browser":
			o.noBrowser = true
			continue
		case name == "--org" || name == "--profile": // for the note at the end
			p.stuck, p.hasStuck = value, stuck
			if _, err := a.global(p, name); err != nil {
				return nil, people.Failf("%s needs a value.", name)
			}
			continue
		case name != "--host" && name != "--lifetime":
			return nil, people.Failf("Unknown option for procy login: %s", arg)
		case !stuck && len(p.args) > 0:
			value = p.args[0]
			p.args = p.args[1:]
		case !stuck && name == "--lifetime":
			return nil, exitWith(1) // as the Bash command ended, without a message
		}
		if name == "--lifetime" {
			o.lifetime = value
			continue
		}
		if value == "" && !stuck {
			return nil, people.Failf("--host needs a value.")
		}
		o.host = value
	}
	return o, nil
}

// signInPage is the server's answer to a sign-in that begins.
type signInPage struct {
	device, code, page string
	expires, interval  int64 // seconds
}

func (a *app) login(ctx context.Context, args []string) error {
	o, err := a.loginArgs(args)
	if errors.Is(err, errHelp) {
		return a.peopleUsage(a.out, "login", strings.Replace(usageLogin, "FILE", people.SessionFile(), 1), true)
	}
	if err != nil {
		return err
	}
	if err := notDeviceAccount(); err != nil {
		return err
	}
	host := cmp.Or(o.host, a.choice.Host, os.Getenv("PROCY_HOST_ARG"), auth.Env("HOST"), auth.LastHost())
	if host == "" {
		return people.Failf("Which server? Run: procy login --host procy.example.com")
	}
	lifetime, err := parseLifetime(o.lifetime)
	if err != nil {
		return err
	}
	if err := api.CheckHost(host); err != nil {
		return people.Failf("Cannot reach %s (curl error 3).\n%s.", host, err)
	}
	in, err := startSignIn(ctx, host)
	if err != nil {
		return err
	}
	a.note("To sign in, open this page in a browser (on this or any other device):\n\n    %s\n\nand check that it shows the code: %s\n\n"+
		"Waiting for approval (the code expires in %d minutes; Ctrl-C to cancel)...", in.page, in.code, in.expires/60)
	if !o.noBrowser && (runtime.GOOS != "darwin" || os.Getenv("SSH_CONNECTION") == "") {
		openBrowser(in.page)
	}
	s, err := a.waitForApproval(ctx, host, in, lifetime)
	if err != nil {
		return err
	}
	old, err := auth.SaveSession(s)
	if err != nil {
		return people.Failf("Cannot write %s.", people.SessionFile())
	}
	if old != nil { // the session that this one replaces, as far as it can be reached
		for _, token := range old.AllTokens() {
			if token != s.Token {
				people.Revoke(ctx, old.Host, token)
			}
		}
	}
	// The names of the organizations for the messages and completion. Older servers have none.
	_, _ = people.FetchOrgs(ctx, s, people.Request{Tries: 2})
	a.note("Signed in to %s as %s in organization %s.", host, people.Printable(cmp.Or(s.Username, "?")), people.Printable(s.OrgName(s.Org)))
	for _, v := range []struct{ name, value string }{
		{"PROCY_CREDENTIALS", auth.Env("CREDENTIALS")}, {"PROCY_TOKEN", os.Getenv("PROCY_TOKEN")},
		{"PROCY_PROFILE", cmp.Or(a.choice.Profile, os.Getenv("PROCY_PROFILE"))},
	} {
		if v.value != "" {
			a.note("Note: %s is set and takes precedence over this session; unset it to use the session.", v.name)
			break
		}
	}
	return nil
}

// clientName is what the sign-in page calls this computer.
func clientName() string {
	computer := os.Getenv("HOSTNAME")
	if computer == "" {
		computer, _ = os.Hostname()
	}
	name := []rune("procy-cli on " + computer)
	return string(name[:min(len(name), 64)])
}

// answerData is the "data" of an answer, or the answer itself, as older servers sent it. It is nil if that is no object.
func answerData(answer *people.Answer) *people.Object {
	o, err := answer.Object()
	if err != nil {
		return nil
	}
	if data := o.Get("data"); people.Truthy(data) {
		o, _ = data.(*people.Object)
	}
	return o
}

func startSignIn(ctx context.Context, host string) (*signInPage, error) {
	answer, err := people.Request{Method: http.MethodPost, Host: host, Path: "/cli-login",
		Body: map[string]string{"client_name": clientName()}}.Do(ctx)
	switch {
	case err != nil:
		return nil, people.CantReach(host, err)
	case answer.Status == 404 || answer.Status == 405:
		return nil, people.Failf("%s does not support 'procy login' (it needs a newer Procy server). Use an API token: PROCY_CREDENTIALS or a profile.", host)
	case answer.Status == 423 || answer.Status == 429:
		return nil, people.Banned(answer.Status)
	case !answer.OK():
		return nil, people.Failf("Cannot start the sign-in: HTTP %d - %s", answer.Status, answer.ErrorText())
	}
	unexpected := people.Failf("Unexpected answer from %s/api/v1/cli-login.", host)
	data := answerData(answer)
	if data == nil {
		return nil, unexpected
	}
	get := func(name string) string { return people.Str(data.Get(name)) }
	in := &signInPage{
		device: get("device_code"), code: people.Printable(get("user_code")),
		expires: people.Uint(get("expires_in"), 600, 60, 1800), interval: people.Uint(get("interval"), 5, 1, 60),
	}
	page, complete := get("verification_uri"), get("verification_uri_complete")
	if in.device == "" || in.code == "" || page == "" {
		return nil, unexpected
	}
	switch {
	case goodPage(complete, host):
		in.page = people.Printable(complete)
	case goodPage(page, host):
		in.page = people.Printable(page)
	default:
		return nil, people.Failf("%s sent a sign-in page that is not on https://%s/ ('%s'); not opening it.", host, host, people.Printable(cmp.Or(complete, page)))
	}
	return in, nil
}

// waitForApproval asks until the person has confirmed the code. A failed request is no reason to stop, as the code
// stays valid: it asks again, a little later each time.
func (a *app) waitForApproval(ctx context.Context, host string, in *signInPage, lifetime int64) (*auth.Session, error) {
	until := people.Now().Unix() + in.expires
	ask := people.Request{Method: http.MethodPost, Host: host, Path: "/cli-login/token",
		Body: map[string]any{"device_code": in.device, "token_lifetime": lifetime}}
	interval, extra, problem := in.interval, int64(0), ""
	for {
		if err := people.Pause(ctx, time.Duration(interval+extra)*time.Second); err != nil {
			return nil, err
		}
		if people.Now().Unix() > until {
			if problem != "" {
				return nil, people.Failf("The sign-in code expired, and the last answer was missing: %s. Run 'procy login' again.", problem)
			}
			return nil, people.Failf("The sign-in code expired before it was approved. Run 'procy login' again.")
		}
		answer, err := ask.Do(ctx)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		before := problem
		problem = ""
		var ne *people.NetError
		switch {
		case errors.As(err, &ne) && ne.Passing():
			problem = fmt.Sprintf("no answer from %s (%v)", host, ne)
		case err != nil:
			return nil, people.NoAnswer(fmt.Sprintf("Lost the connection to %s (%v).", host, err), err)
		case people.PassingStatus(answer.Status):
			problem = fmt.Sprintf("%s answered HTTP %d", host, answer.Status)
		}
		if problem != "" {
			if before == "" {
				people.Notice(a.err, "%s; still waiting for approval...", problem)
			}
			extra = min(extra+3, 15)
			continue
		}
		extra = 0
		switch {
		case answer.OK():
			return newSession(host, answer, lifetime)
		case answer.Status == 423 || answer.Status == 429:
			return nil, people.Banned(answer.Status)
		}
		switch answer.ErrorCode() {
		case "authorization_pending":
		case "slow_down":
			interval = min(interval+5, 60)
		case "expired_token":
			// The server forgets the code when it hands out the session, also if that answer got lost
			if before != "" {
				return nil, people.Failf("The connection to %s failed during the sign-in, and the code is no longer valid. Run 'procy login' again.", host)
			}
			return nil, people.Failf("The sign-in code expired before it was approved. Run 'procy login' again.")
		case "access_denied":
			return nil, people.Failf("The sign-in was denied in the browser.")
		default:
			return nil, people.Failf("Sign-in failed: HTTP %d - %s", answer.Status, answer.ErrorText())
		}
	}
}

// newSession is the session that the server sent.
func newSession(host string, answer *people.Answer, lifetime int64) (*auth.Session, error) {
	get := func(string) string { return "" }
	if data := answerData(answer); data != nil {
		get = func(name string) string { return people.Str(data.Get(name)) }
	}
	s := &auth.Session{
		Version: 1, Host: host, Username: get("username"), Token: get("token"), Org: get("organization"), Default: get("organization"),
		Expires: people.Now().Unix() + lifetime, ExpiresAt: get("expires_at"),
	}
	if s.Token == "" {
		return nil, people.Failf("Unexpected answer from %s/api/v1/cli-login/token.", host)
	}
	if t, err := time.Parse(time.RFC3339, s.ExpiresAt); err == nil && t.Unix() >= 0 {
		s.Expires = t.Unix()
	}
	return s, nil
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
