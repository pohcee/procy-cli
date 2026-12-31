package cli

import (
	"cmp"
	"context"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/people"
)

// accountCommands are those about the sign-in and what the server lists.
func (a *app) accountCommands() map[string]func(context.Context, []string) error {
	return map[string]func(context.Context, []string) error{
		"login": a.login, "logout": a.logout, "whoami": a.whoami, "orgs": a.orgs, "org": a.org, "version": a.version,
		"clients": a.clients, "metadata": a.metadata, "credentials": a.credentials, "status": a.status,
	}
}

// helpAsked tells whether the first argument asks for the usage, and prints it then.
func (a *app) helpAsked(args []string, command, usage string) (bool, error) {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		return true, a.peopleUsage(a.out, command, usage, true)
	}
	return false, nil
}

// noArguments is for a command without arguments, but for the global options, which may also come after its name.
func (a *app) noArguments(args []string, command string) error {
	if len(args) > 0 && args[0] == "" {
		return nil
	}
	p := &params{args: args}
	if err := p.parse(false, func(name string) (bool, error) { return a.global(p, name) }); err != nil || len(p.words) > 0 {
		return people.Failf("procy %s takes no arguments.", command)
	}
	return nil
}

const usageVersion = `Usage: procy version
  Show the version of this CLI.
`

func (a *app) version(_ context.Context, args []string) error {
	if asked, err := a.helpAsked(args, "version", usageVersion); asked {
		return err
	}
	if len(args) > 0 && args[0] != "" {
		return people.Failf("procy version takes no arguments.")
	}
	a.say("%s", Version)
	return nil
}

const usageLogout = `Usage: procy logout
  Revoke the stored session (and its organization tokens) and delete it.
`

func (a *app) logout(ctx context.Context, args []string) error {
	if asked, err := a.helpAsked(args, "logout", usageLogout); asked {
		return err
	}
	if err := a.noArguments(args, "logout"); err != nil {
		return err
	}
	if !people.HasSession() {
		a.note("Not signed in.")
		return nil
	}
	s, err := auth.Stored()
	if err != nil {
		s = &auth.Session{} // it is deleted all the same
	}
	total, done := 0, 0
	if s.Host != "" {
		for _, token := range s.AllTokens() {
			total++
			if people.Revoke(ctx, s.Host, token) {
				done++
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if _, err := auth.DropSession(); err != nil {
		return people.Failf("Cannot delete %s.", people.SessionFile())
	}
	deleteDriveReads()
	if done < total {
		a.note("Signed out: removed the stored session; the server confirmed %d of %d token revocations (the others had expired or could not be reached).", done, total)
		return nil
	}
	a.note("Signed out of %s.", cmp.Or(people.Printable(s.Host), "the server"))
	return nil
}

const usageWhoami = `Usage: procy whoami
  Show the server, user, organization and credentials in use.
`

func (a *app) whoami(ctx context.Context, args []string) error {
	if asked, err := a.helpAsked(args, "whoami", usageWhoami); asked {
		return err
	}
	if err := a.noArguments(args, "whoami"); err != nil {
		return err
	}
	l, err := a.signIn(ctx)
	if err != nil {
		return err
	}
	me, err := l.GetObject(ctx, "/me")
	if err != nil {
		return err
	}
	a.say("host:         %s", people.Printable(l.Host))
	a.say("user:         %s", people.Printable(people.Str(people.Field(me.Get("data"), "username"))))
	if l.From == auth.FromSession {
		s, err := people.LoadSession()
		if err != nil {
			return err
		}
		a.say("organization: %s", people.Printable(s.OrgName(l.Org)))
		a.say("credentials:  session (procy login), expires %s", time.Unix(s.Expires, 0).UTC().Format(time.RFC3339))
		return nil
	}
	answer, err := l.Raw(ctx, http.MethodGet, "/me/organization")
	if err != nil {
		return err
	}
	if answer.OK() {
		o, err := answer.Object()
		if err != nil {
			return l.Unexpected("/me/organization")
		}
		var id any
		if org, ok := o.Get("data").(*people.Object); ok {
			id = org.Get("id")
		}
		text := people.Raw(id)
		if name := people.Str(people.Field(o.Get("data"), "name")); name != "" && name != text {
			text = name + " (" + text + ")"
		}
		a.say("organization: %s", people.Printable(text))
	}
	a.say("credentials:  %s", map[string]string{
		auth.FromCredentials: "PROCY_CREDENTIALS (API token)", auth.FromToken: "PROCY_TOKEN",
		auth.FromProfile: "profile " + l.Profile + " (" + people.CredentialsFile() + ")",
	}[l.From])
	return nil
}

// globalOptions reads the options before the command. done is true if one of them was all there is to do.
func (a *app) globalOptions(args []string) (rest []string, done bool, err error) {
	for len(args) > 0 {
		name, value, stuck := strings.Cut(args[0], "=")
		if name == "--path" {
			if args, err = takePath(args); err != nil {
				return nil, true, err
			}
			continue
		}
		var to *string
		env := ""
		switch name {
		case "--org":
			to, env = &a.choice.Org, "PROCY_ORG"
		case "--profile":
			to, env = &a.choice.Profile, "PROCY_PROFILE"
		case "--host":
			to, env = &a.choice.Host, "PROCY_HOST_ARG"
		}
		switch {
		case to != nil:
			if !stuck {
				if len(args) < 2 || args[1] == "" {
					return nil, true, people.Failf("%s needs a value.", name)
				}
				value = args[1]
				args = args[1:]
			}
			if *to = value; value == "" { // --org= is no organization, also if PROCY_ORG is set
				_ = os.Unsetenv(env)
			}
		case args[0] == "-h" || args[0] == "--help":
			return nil, true, a.help("")
		case args[0] == "--version":
			return nil, true, a.version(context.Background(), nil)
		case args[0] == "--":
			return args[1:], false, nil
		case strings.HasPrefix(args[0], "-"):
			return nil, true, people.Failf("Unknown option: %s (see procy help)", args[0])
		default:
			return args, false, nil
		}
		args = args[1:]
	}
	return nil, false, nil
}

// takePath takes --path PATH from the beginning of args, if it is there: it is for the connections of this program and of
// those that it starts.
func takePath(args []string) ([]string, error) {
	for len(args) > 0 {
		name, value, stuck := strings.Cut(args[0], "=")
		if name != "--path" {
			break
		}
		if !stuck {
			if len(args) < 2 {
				return nil, people.Failf("--path needs a value.")
			}
			value, args = args[1], args[1:]
		}
		if err := connect.SetPath(value); err != nil {
			return nil, people.Failf("%s", err)
		}
		args = args[1:]
	}
	return args, nil
}
