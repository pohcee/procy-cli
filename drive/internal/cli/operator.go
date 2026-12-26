package cli

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/people"
)

// procy operator: what Procy's operators (administrators of the organization _system) do with the features that they
// turn on per organization, such as Procy storage, which cost them per organization.

const usageOperator = `Usage: NAME operator <command> [--json]

For Procy's operators (administrators of the organization _system): the features that operators turn on for each
organization, and the organizations' requests for them.

Commands:
  org show ORG                              The features of an organization, and its open requests.
  org set ORG procy-storage on|off [--limit SIZE]
                                            Procy storage (shared storage in the operator's bucket), with the
                                            organization's size limit, such as 50GB (default: the server's).
  org set ORG desktop-recordings on|off     Desktop recordings (stored in the operator's bucket).
  requests                                  The open requests of all organizations.
  requests --decline ID --answer TEXT       Decline a request; the organization's administrators get the answer.

ORG is an organization's id or name. Turning a feature on also closes its open request. Turning Procy storage off
stops its access at once, and its files are deleted after 30 days unless it is turned on again before then.

Options:
  --json                 Print what the server answered, as JSON.
`

// featureNames are the features as people type them, and their keys in the API.
var featureNames = map[string]string{"procy-storage": "procy_storage", "desktop-recordings": "desktop_recordings"}

func featureName(key string) string {
	for name, k := range featureNames {
		if k == key {
			return name
		}
	}
	return key
}

var errNotOperator = people.Failf("Only Procy's operators (administrators of the organization _system) may do this.")

func (a *app) operator(ctx context.Context, p *params) error {
	var asJSON bool
	var limit, decline, answer string
	var limitSet, answerSet bool
	err := p.parse(false, func(name string) (bool, error) {
		var err error
		switch name {
		case "-h", "--help":
			return true, errHelp
		case "--json":
			asJSON = true
		case "--limit":
			limit, err = p.value(name)
			limitSet = true
		case "--decline":
			decline, err = p.value(name)
		case "--answer":
			answer, err = p.value(name)
			answerSet = true
		default:
			return a.global(p, name)
		}
		return true, err
	})
	if err != nil {
		return err
	}
	w := p.words
	switch {
	case len(w) == 0 || w[0] == "help":
		return errHelp
	case w[0] == "requests" && len(w) == 1:
		if limitSet {
			return people.Failf("--limit is for procy operator org set ORG procy-storage on.")
		}
		if decline == "" && answerSet {
			return people.Failf("--answer goes with --decline ID.")
		}
		return a.operatorRequests(ctx, decline, answer, asJSON)
	case w[0] == "org" && len(w) == 3 && w[1] == "show":
		return a.operatorShow(ctx, w[2], asJSON)
	case w[0] == "org" && len(w) == 5 && w[1] == "set":
		key, ok := featureNames[strings.ToLower(w[3])]
		if !ok {
			return people.Failf("Unknown feature %s: procy-storage or desktop-recordings.", people.Printable(w[3]))
		}
		on := strings.ToLower(w[4])
		if on != "on" && on != "off" {
			return people.Failf("procy operator org set ORG %s on|off", w[3])
		}
		body := map[string]any{"enabled": on == "on"}
		if limitSet {
			if key != "procy_storage" || on != "on" {
				return people.Failf("--limit is for procy operator org set ORG procy-storage on.")
			}
			n, err := parseSize(limit)
			if err != nil || n <= 0 {
				return people.Failf("--limit %s isn't a size, such as 50GB.", people.Printable(limit))
			}
			body["limit_bytes"] = n
		}
		return a.operatorSet(ctx, w[2], key, body, asJSON)
	case w[0] == "org" || w[0] == "requests":
		return errHelp
	}
	return people.Failf("Unknown command: procy operator %s (see procy help operator)", people.Printable(w[0]))
}

// operatorLogin signs in to the organization of the operators.
func (a *app) operatorLogin(ctx context.Context) (*people.Login, error) {
	choice := a.choice
	// The operator API is only in _system: a session switches there (--org names the organization in the command
	// instead). An API token is bound to its organization, so it is sent as it is: the server refuses one that isn't an
	// operator's (errNotOperator), as it refuses a session of a member of _system who isn't an administrator.
	choice.Org = "_system"
	if people.APIToken(choice) {
		choice.Org = ""
	}
	l, err := people.Resolve(ctx, choice, a.err)
	var f *people.Fail
	if errors.As(err, &f) && strings.Contains(f.Message, "not a member of an organization") {
		return nil, errNotOperator
	}
	return l, err
}

// operatorCall asks the operator API; body may be nil.
func (a *app) operatorCall(ctx context.Context, l *people.Login, method, endpoint string, body any) (*people.Answer, error) {
	r := l.Request(method, endpoint)
	r.Body = body
	answer, err := r.Do(ctx)
	if err != nil {
		return nil, people.CantReach(l.Host, err)
	}
	if err := l.Fatal(answer.Status); err != nil {
		return nil, err
	}
	switch {
	case answer.Status == http.StatusForbidden:
		return nil, errNotOperator
	case answer.Status == http.StatusNotFound && strings.HasPrefix(endpoint, "/operator/") && answer.ErrorText() == "not found":
		return nil, errNotOperator // outside _system the operator API isn't there (an API token of another organization)
	case answer.RouteMissing():
		return nil, people.Failf("%s has no features that operators turn on (it needs a newer Procy server).", l.Host)
	}
	return answer, l.Check(endpoint, answer)
}

// operatorOrg finds an organization by id or name.
func (a *app) operatorOrg(ctx context.Context, l *people.Login, typed string) (id, name string, _ error) {
	answer, err := a.operatorCall(ctx, l, http.MethodGet, "/operator/organizations", nil)
	if err != nil {
		return "", "", err
	}
	var orgs []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := answer.Data(&orgs); err != nil {
		return "", "", l.Unexpected("/operator/organizations")
	}
	for _, same := range []func(id, name string) bool{
		func(id, _ string) bool { return id == typed },
		func(_, name string) bool { return name == typed },
		func(_, name string) bool { return strings.EqualFold(name, typed) },
	} {
		found := 0
		for _, o := range orgs {
			if same(o.ID, o.Name) {
				id, name = o.ID, o.Name
				found++
			}
		}
		if found == 1 {
			return id, name, nil
		}
		if found > 1 {
			return "", "", people.Failf("Several organizations are called %s: use the id.", people.Printable(typed))
		}
	}
	return "", "", people.Failf("There is no organization %s.", people.Printable(typed))
}

func (a *app) operatorShow(ctx context.Context, typed string, asJSON bool) error {
	l, err := a.operatorLogin(ctx)
	if err != nil {
		return err
	}
	id, name, err := a.operatorOrg(ctx, l, typed)
	if err != nil {
		return err
	}
	endpoint := "/operator/organizations/" + people.URI(id) + "/features"
	answer, err := a.operatorCall(ctx, l, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	o, err := answer.Object()
	if err != nil {
		return l.Unexpected(endpoint)
	}
	list, _ := o.Get("data").([]any)
	if asJSON {
		a.say("%s", people.JSON(orEmpty(list)))
		return nil
	}
	a.say("%s (%s)", people.Printable(name), people.Printable(id))
	rows := [][]string{{"FEATURE", "STATE", "LIMIT", "REQUEST"}}
	for _, x := range list {
		state := "off"
		if people.Truthy(people.Field(x, "enabled")) {
			state = "on"
		}
		if !people.Truthy(people.Field(x, "operator_controlled")) {
			state += " (always on here)"
		}
		lim := "-"
		if n := field(people.Field(x, "settings"), "limit_bytes"); n != "" {
			if b, err := parseSize(n); err == nil {
				lim = formatSize(b)
			}
		}
		rows = append(rows, printable(featureName(field(x, "key")), state, lim, requestText(people.Field(x, "request"))))
	}
	a.printTable(rows)
	return nil
}

// requestText is an organization's request for a feature, in a few words.
func requestText(r any) string {
	if r == nil {
		return "-"
	}
	text := field(r, "status")
	if by := field(r, "created_by"); by != "" {
		text += " by " + by
	}
	if at := field(r, "created_at"); len(at) >= 10 {
		text += " on " + at[:10]
	}
	if msg := field(r, "message"); msg != "" {
		text += ": " + msg
	}
	if ans := field(r, "answer"); ans != "" {
		text += " (answer: " + ans + ")"
	}
	return text
}

func (a *app) operatorSet(ctx context.Context, typed, key string, body map[string]any, asJSON bool) error {
	l, err := a.operatorLogin(ctx)
	if err != nil {
		return err
	}
	id, name, err := a.operatorOrg(ctx, l, typed)
	if err != nil {
		return err
	}
	endpoint := "/operator/organizations/" + people.URI(id) + "/features/" + people.URI(key)
	answer, err := a.operatorCall(ctx, l, http.MethodPut, endpoint, body)
	if err != nil {
		return err
	}
	if asJSON {
		a.printAnswer(answer)
		return nil
	}
	state := "off"
	if body["enabled"] == true {
		state = "on"
	}
	text := featureName(key) + " is " + state + " for " + people.Printable(name)
	if n, ok := body["limit_bytes"].(int64); ok {
		text += ", with a limit of " + formatSize(n)
	}
	a.say("%s.", text)
	if key == "procy_storage" && state == "off" {
		a.say("Its Procy storage files are deleted in 30 days, unless it is turned on again before then.")
	}
	return nil
}

func (a *app) operatorRequests(ctx context.Context, decline, answerText string, asJSON bool) error {
	l, err := a.operatorLogin(ctx)
	if err != nil {
		return err
	}
	if decline != "" {
		endpoint := "/operator/feature-requests/" + people.URI(decline) + "/decline"
		answer, err := a.operatorCall(ctx, l, http.MethodPost, endpoint, map[string]any{"answer": answerText})
		if err != nil {
			return err
		}
		if asJSON {
			a.printAnswer(answer)
			return nil
		}
		a.say("Request %s is declined; the organization's administrators are told.", people.Printable(decline))
		return nil
	}
	endpoint := "/operator/feature-requests?status=open"
	answer, err := a.operatorCall(ctx, l, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	o, err := answer.Object()
	if err != nil {
		return l.Unexpected(endpoint)
	}
	list, _ := o.Get("data").([]any)
	if asJSON {
		a.say("%s", people.JSON(orEmpty(list)))
		return nil
	}
	if len(list) == 0 {
		a.note("No open requests.")
		return nil
	}
	rows := [][]string{{"ID", "ORGANIZATION", "FEATURE", "ASKED", "BY", "MESSAGE"}}
	for _, x := range list {
		org := field(x, "organization_name")
		if org == "" {
			org = field(x, "organization_id", "tenant_id")
		}
		at := field(x, "created_at")
		if len(at) > 10 {
			at = at[:10]
		}
		rows = append(rows, printable(field(x, "id"), org, featureName(field(x, "feature", "key")), at, field(x, "created_by"), field(x, "message")))
	}
	a.printTable(rows)
	a.note("To turn one on: procy operator org set ORG FEATURE on. To decline: procy operator requests --decline ID --answer TEXT")
	return nil
}

// printAnswer prints an answer's data as JSON, or {} if it has none.
func (a *app) printAnswer(answer *people.Answer) {
	o, err := answer.Object()
	var data any = &people.Object{}
	if err == nil && o.Get("data") != nil {
		data = o.Get("data")
	}
	a.say("%s", people.JSON(data))
}
