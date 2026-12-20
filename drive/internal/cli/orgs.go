package cli

import (
	"context"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/people"
)

const usageOrgs = `Usage: procy orgs [--json]
  List your organizations; * marks the default (procy org use ORG).
`

const usageOrg = `Usage: procy org [show] | procy org use ORG
  Show or set the default organization (id or name) for later commands.
`

// liveSession is the stored session if it isn't over; missing is the message if there is none.
func liveSession(missing string) (*auth.Session, error) {
	if !people.HasSession() {
		return nil, people.Failf("%s", missing)
	}
	s, err := people.LoadSession()
	if err != nil {
		return nil, err
	}
	return s, people.CheckExpiry(s)
}

func (a *app) orgs(ctx context.Context, args []string) error {
	if asked, err := a.helpAsked(args, "orgs", usageOrgs); asked {
		return err
	}
	asJSON := len(args) > 0 && args[0] == "--json"
	if len(args) > 0 && args[0] != "" && !asJSON {
		return people.Failf("Unknown option for procy orgs: %s", args[0])
	}
	s, err := liveSession("procy orgs needs a session: run 'procy login'.")
	if err != nil {
		return err
	}
	orgs, err := people.FetchOrgs(ctx, s, people.Request{Notice: a.err})
	if err != nil {
		return err
	}
	own := people.DefaultOrg(s)
	orNull := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	if asJSON {
		list := []any{}
		for _, o := range orgs {
			x := &people.Object{}
			x.Set("id", orNull(o.ID))
			x.Set("name", orNull(o.Name))
			x.Set("default", o.ID == own)
			list = append(list, x)
		}
		a.say("%s", people.JSON(list))
		return nil
	}
	rows := [][]string{{" ", "ID", "NAME"}}
	for _, o := range orgs {
		mark := " "
		if o.ID == own {
			mark = "*"
		}
		rows = append(rows, []string{mark, cell(o.ID), cell(o.Name)})
	}
	for i, line := range table(rows) {
		// One space after the mark, two between the others
		a.say("%s", rows[i][0]+line[2:])
	}
	return nil
}

func (a *app) org(ctx context.Context, args []string) error {
	sub := "show"
	if len(args) > 0 && args[0] != "" {
		sub = args[0]
	}
	switch sub {
	case "-h", "--help", "help":
		return a.peopleUsage(a.out, "org", usageOrg, true)
	case "show":
		if !people.HasSession() {
			return people.Failf("Not signed in: run 'procy login'.")
		}
		s, err := people.LoadSession()
		if err != nil {
			return err
		}
		a.say("%s", people.Printable(s.OrgName(people.DefaultOrg(s))))
		return nil
	case "use":
	default:
		return people.Failf("Unknown procy org command '%s': use 'procy org use ORG' or 'procy org'.", sub)
	}
	if len(args) != 2 {
		return people.Failf("Usage: procy org use ORG")
	}
	s, err := liveSession("procy org use needs a session: run 'procy login'.")
	if err != nil {
		return err
	}
	id, err := (&people.Login{Notice: a.err}).ResolveOrg(ctx, s, args[1])
	if err != nil {
		return err
	}
	if err := people.ChangeSession(func(s *auth.Session) { s.Default = id }); err != nil {
		return err
	}
	a.note("Default organization: %s", people.Printable(s.OrgName(id)))
	return nil
}
