package cli

import (
	"context"
	"net/http"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/people"
)

const usageCredentials = `Usage: $0 <client_name> [--json]
  List the credentials saved for a Procy client: type, username, kind of secret, default and label.
  It never shows a password or key.
  --json      Print the list as JSON.
  -h, --help  Show this help message.
`

func (a *app) credentials(ctx context.Context, args []string) error {
	name, asJSON := "", false
	for _, arg := range args {
		switch {
		case arg == "-h" || arg == "--help":
			return a.peopleUsage(a.out, "credentials", usageCredentials, true)
		case arg == "--json":
			asJSON = true
		case strings.HasPrefix(arg, "-"):
			return people.Failf("Unknown option: %s", arg)
		case name != "":
			return a.peopleUsage(a.err, "credentials", usageCredentials, false)
		default:
			name = arg
		}
	}
	if name == "" {
		return a.peopleUsage(a.err, "credentials", usageCredentials, false)
	}
	l, err := a.signIn(ctx)
	if err != nil {
		return err
	}
	id, err := l.ResolveClient(ctx, name)
	if err != nil {
		return err
	}
	endpoint := "/clients/" + people.URI(id) + "/credentials"
	answer, err := l.Raw(ctx, http.MethodGet, endpoint)
	if err != nil {
		return err
	}
	if answer.RouteMissing() {
		return people.Failf("%s does not support 'procy credentials' (it needs a newer Procy server).", l.Host)
	}
	if err := l.Check(endpoint, answer); err != nil {
		return err
	}
	o, err := answer.Object()
	if err != nil {
		return l.Unexpected(endpoint)
	}
	list, ok := o.Get("data").([]any)
	if !ok {
		if people.Truthy(o.Get("data")) {
			return l.Unexpected(endpoint)
		}
		list = []any{}
	}
	if asJSON {
		a.say("%s", people.JSON(list))
		return nil
	}
	if len(list) == 0 {
		a.note("No credentials are saved for client %s.", name)
		return nil
	}
	rows := [][]string{{"TYPE", "USERNAME", "SECRET", "DEFAULT", "LABEL"}}
	for _, c := range list {
		get := func(field string) string { return people.Str(people.Field(c, field)) }
		user, kind, isDefault := get("username"), get("secret_kind"), "no"
		if domain := get("domain"); domain != "" {
			user = domain + `\` + user
		}
		if people.Field(c, "secret_kind") == nil {
			kind = "none"
		}
		if people.Field(c, "default") != nil {
			isDefault = "yes"
		}
		row := []string{get("type"), user, strings.ReplaceAll(kind, "_", " "), isDefault, get("label")}
		for i := range row {
			row[i] = people.Printable(row[i])
		}
		rows = append(rows, row)
	}
	for _, line := range table(rows) {
		a.say("%s", strings.TrimRight(line, " "))
	}
	return nil
}
