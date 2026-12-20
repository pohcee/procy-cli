package cli

import (
	"context"
	"net/http"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/people"
)

const usageClients = `Usage: $0 [--json|--nostatus] [--status=online|offline] [-h|--help]
  List Procy clients.
  By default, output is a human-readable table with online/offline status.

Options:
  --json, --nostatus   Output raw JSON from /clients for scripting.
  --status=VALUE       Filter clients by status. VALUE must be online or offline.
  -o, --online         Alias for --status=online.
  -h, --help           Show this help message.
`

// tableFields is what the table needs, of up to 500 clients.
const tableFields = "/clients?sort=name&fields%5Bclients%5D=id,name,hostname,disconnected_at,tunnels&page%5Blimit%5D=500&page%5Boffset%5D=0"

// clients lists the devices. With a NAME, which the Bash command didn't have, only those of that name.
func (a *app) clients(ctx context.Context, args []string) error {
	var asJSON bool
	var filter string
	p := &params{args: args}
	help, silent := false, false
	err := p.parse(false, func(name string) (ok bool, err error) {
		switch name {
		case "-h", "--help":
			help = true
			return true, errHelp
		case "--json", "--nostatus":
			asJSON = true
		case "-o", "--online":
			filter = "online"
		case "--status":
			if p.hasStuck {
				filter, p.hasStuck = p.stuck, false
			} else if len(p.args) == 0 {
				silent = true // as the Bash command ended then
				return true, errUsage
			} else {
				filter, p.args = p.args[0], p.args[1:]
			}
		default:
			return a.global(p, name)
		}
		return true, nil
	})
	if silent {
		return exitWith(1)
	}
	if help || err != nil || len(p.words) > 1 || len(p.words) == 1 && p.words[0] == "" {
		return a.peopleUsage(a.out, "clients", usageClients, help)
	}
	if filter != "" && filter != "online" && filter != "offline" {
		return people.Failf("Invalid --status value '%s'. Expected 'online' or 'offline'.", filter)
	}
	l, err := a.signIn(ctx)
	if err != nil {
		return err
	}
	endpoint, named := "/clients", len(p.words) == 1
	if named {
		endpoint += "?filter%5Bname%5D=" + people.URI(p.words[0])
	}
	if asJSON && filter == "" {
		answer, err := l.Get(ctx, endpoint)
		if err != nil {
			return err
		}
		a.say("%s", answer.Body)
		return nil
	}
	var answer *people.Answer
	if named {
		answer, err = l.Get(ctx, endpoint)
	} else {
		answer, err = clientsForTable(ctx, l)
	}
	if err != nil {
		return err
	}
	all, err := answer.Object()
	if err != nil {
		return l.Unexpected("/clients")
	}
	list, err := addDetails(ctx, l, all)
	if err != nil {
		return err
	}
	if filter != "" {
		if list == nil {
			return l.Unexpected("/clients")
		}
		kept := []any{}
		for _, c := range list {
			if status(c) == filter {
				kept = append(kept, c)
			}
		}
		list = kept
	}
	if asJSON {
		meta, ok := all.Get("meta").(*people.Object)
		if !ok {
			meta = &people.Object{}
		}
		meta.Set("count", len(list))
		all.Set("data", list)
		all.Set("meta", meta)
		a.say("%s", people.JSON(all))
		return nil
	}
	rows := [][]string{{"CLIENT_NAME", "CLIENT_ID", "STATUS", "HOSTNAME", "TUNNELS"}}
	for _, c := range list {
		var name, id any
		if o, ok := c.(*people.Object); ok {
			name, id = o.Get("name"), o.Get("id")
		}
		tunnels, _ := people.Field(c, "tunnels").([]any)
		rows = append(rows, []string{cell(name), cell(id), status(c), cell(people.Field(c, "hostname")), people.JSON(len(tunnels))})
	}
	for _, line := range table(rows) {
		a.say("%s", line)
	}
	return nil
}

// clientsForTable asks for the fields of the table, and an older server that refuses them for the plain list.
func clientsForTable(ctx context.Context, l *people.Login) (*people.Answer, error) {
	answer, err := l.Raw(ctx, http.MethodGet, tableFields)
	if err != nil || answer.OK() {
		return answer, err
	}
	if answer.Status == http.StatusForbidden {
		return nil, l.Check("/clients", answer)
	}
	r := l.Request(http.MethodGet, "/clients")
	if people.PassingStatus(answer.Status) {
		r.Tries = 1 // it was tried several times already
	}
	if answer, err = r.Do(ctx); err != nil {
		return nil, people.CantReach(l.Host, err)
	}
	if err := l.Fatal(answer.Status); err != nil {
		return nil, err
	}
	return answer, l.Check("/clients", answer)
}

// addDetails asks for each client if the list of an older server has no status or tunnels. It returns the clients.
func addDetails(ctx context.Context, l *people.Login, all *people.Object) ([]any, error) {
	list, ok := all.Get("data").([]any)
	if !ok && all.Get("data") != nil {
		return nil, l.Unexpected("/clients")
	}
	complete := true
	for _, c := range list {
		o, ok := c.(*people.Object)
		if !ok {
			return nil, l.Unexpected("/clients")
		}
		has := false
		for _, name := range []string{"disconnected_at", "connection_state", "state", "status", "connected", "online"} {
			has = has || o.Has(name)
		}
		complete = complete && has && o.Has("tunnels")
	}
	if complete {
		return list, nil
	}
	for _, c := range list {
		o := c.(*people.Object) //nolint:errcheck // checked above
		endpoint := "/clients/" + people.URI(people.Raw(o.Get("id")))
		answer, err := l.GetObject(ctx, endpoint)
		if err != nil {
			return nil, err
		}
		if detail, ok := answer.Get("data").(*people.Object); ok {
			o.Add(detail)
		}
	}
	// The answer has only these two then
	meta := all.Get("meta")
	*all = people.Object{}
	all.Set("data", list)
	all.Set("meta", meta)
	return list, nil
}

// status is "online" or "offline", by the first field there is.
func status(c any) string {
	state := people.Field(c, "connection_state", "state", "status")
	if o, ok := c.(*people.Object); ok && state == nil {
		on := true
		switch {
		case o.Has("connected"):
			on = people.Truthy(o.Get("connected"))
		case o.Has("online"):
			on = people.Truthy(o.Get("online"))
		case o.Has("disconnected_at"):
			on = o.Get("disconnected_at") == nil
		}
		if on {
			return "online"
		}
		return "offline"
	}
	switch strings.ToLower(people.Raw(state)) {
	case "connected", "online", "up", "active":
		return "online"
	}
	return "offline"
}
