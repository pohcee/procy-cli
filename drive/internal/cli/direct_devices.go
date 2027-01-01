package cli

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/pohcee/procy-server/share/session"

	"github.com/pohcee/procy-cli/drive/internal/people"
)

// The part of procy direct about devices: the program of a device that web pages reach, a UDP port that the site's router
// forwards, and the check. All of it is kept on the server, which sends it to the device.

type directTunnel struct {
	Name         string `json:"name"`
	Target       string `json:"target"`
	Enabled      bool   `json:"enabled"`
	ProgramGroup string `json:"program_group,omitempty"`
	Path         string `json:"path,omitempty"`        // a session.Path constant; "": an older server, only directly
	Application  string `json:"application,omitempty"` // the one that made it
}

type directForwarded struct {
	UDPPort          int      `json:"udp_port"`
	OutsidePort      int      `json:"outside_port,omitempty"`
	OutsideAddresses []string `json:"outside_addresses,omitempty"`
}

type directCheck struct {
	Result    string `json:"result"`
	Reason    string `json:"reason"`
	Detail    string `json:"detail"`
	CheckedAt string `json:"checked_at"`
}

type directDevice struct {
	ID        string           `json:"client_id"`
	Name      string           `json:"client_name"`
	Tunnel    *directTunnel    `json:"tunnel"`
	Forwarded *directForwarded `json:"forwarded"`
	Check     directCheck      `json:"check"`
	Outlook   *struct {
		State      string `json:"state"`
		Reason     string `json:"reason"`
		LastDirect string `json:"last_direct_at"`
	} `json:"outlook"`
	State *struct {
		State       string `json:"state"`
		Detail      string `json:"detail"`
		ProgramFile string `json:"program_file"`
		Browsers    int    `json:"browsers"`
	} `json:"state"`
}

// Why a device can't be reached, or it isn't sure.
var directReasons = map[string]string{
	"offline":           "The device is offline.",
	"not_set_up":        "It has no tunnel for web pages, or the tunnel is off.",
	"update_needed":     "Its Procy client needs an update (0.52.0).",
	"refused_by_device": "The device's own settings don't allow it.",
	"no_keys":           "No application has a key: procy direct key add ID KEY.",
	"program":           "Nothing takes connections at the tunnel's address on the device.",
	"device":            "The device can't.",
	"not_checked":       "It wasn't checked since the last change.",
	"no_answer":         "The device didn't answer the check.",
	"device_udp":        "No STUN server answers the device: its network probably blocks UDP to the outside.",
	"port_not_reached":  "The forwarded UDP port can't be reached from the Procy server.",
	"failed":            "The last direct connection couldn't be made.",
	"mixed":             "Some of the last connections were made directly, others weren't.",
	"network":           "The device's router uses, or may use, another port for each destination. A forwarded UDP port helps: procy direct port DEVICE PORT.",
}

// What to expect of direct connections with a device, whatever they are for.
var directStates = map[string]string{
	"works":    "Direct connections work.",
	"depends":  "Direct connections work with some networks.",
	"unlikely": "Connections go through Procy.",
	"unknown":  "Not known.",
}

var directResults = map[string]string{
	"ready":       "Ready: most browsers can connect.",
	"depends":     "It depends on the browser's network.",
	"unavailable": "No browser can connect.",
	"unknown":     "Not known.",
}

func (c directCheck) text() string {
	parts := []string{directResults[c.Result]}
	if parts[0] == "" {
		parts[0] = c.Result + "."
	}
	if c.Reason != "" {
		why := directReasons[c.Reason]
		if why == "" {
			why = c.Reason + "."
		}
		parts = append(parts, why)
	}
	if c.Detail != "" {
		parts = append(parts, "("+c.Detail+")")
	}
	return people.Printable(strings.Join(parts, " "))
}

// directDevices are the commands about devices; false: it is none of them.
func (a *app) directDevices(ctx context.Context, w []string, o directOptions) (bool, error) {
	n := len(w)
	switch {
	case w[0] == "devices" && n == 1:
		return true, a.directList(ctx, o.json)
	case w[0] == "device" && n == 2:
		return true, a.directDevice(ctx, w[1], http.MethodGet, nil, o.json, nil)
	case w[0] == "check" && n == 2:
		return true, a.directCheckNow(ctx, w[1], o.json)
	case w[0] == "tunnel" && n == 3:
		return true, a.directTunnelSet(ctx, w[1], w[2], o)
	case w[0] == "port" && n == 3 && w[2] == "remove":
		return true, a.directDevice(ctx, w[1], http.MethodPut, map[string]any{"forwarded": nil}, o.json, func(d *directDevice) {
			a.say("%s has no forwarded port any more.", people.Printable(d.Name))
		})
	case w[0] == "port" && n >= 3:
		f, err := forwardedPort(w[2], w[3:])
		if err != nil {
			return true, err
		}
		return true, a.directDevice(ctx, w[1], http.MethodPut, map[string]any{"forwarded": f}, o.json, func(d *directDevice) {
			a.say("Direct connections of %s use UDP port %d. The site's router has to forward the port to it.", people.Printable(d.Name), f.UDPPort)
			a.note("Then check it: procy direct check %s", people.Printable(w[1]))
		})
	case slices.Contains([]string{"devices", "device", "check", "tunnel", "port"}, w[0]):
		return true, errHelp
	}
	return false, nil
}

func (a *app) directTunnelSet(ctx context.Context, device, what string, o directOptions) error {
	switch what {
	case "remove":
		return a.directDevice(ctx, device, http.MethodPut, map[string]any{"tunnel": nil}, o.json, func(d *directDevice) {
			a.say("%s has no tunnel for web pages any more. Connections that were open have ended.", people.Printable(d.Name))
		})
	case "on", "off":
		l, d, _, err := a.directOf(ctx, device)
		if err != nil {
			return err
		}
		if d.Tunnel == nil {
			return people.Failf("%s has no tunnel for web pages. Add one: procy direct tunnel DEVICE ADDRESS", people.Printable(d.Name))
		}
		d.Tunnel.Enabled = what == "on"
		return a.directSend(ctx, l, d.ID, http.MethodPut, map[string]any{"tunnel": d.Tunnel}, o.json, func(d *directDevice) {
			a.say("The tunnel for web pages of %s is %s.", people.Printable(d.Name), what)
		})
	}
	target, err := directTarget(what)
	if err != nil {
		return err
	}
	l, d, _, err := a.directOf(ctx, device)
	if err != nil {
		return err
	}
	t := directTunnel{Name: "Web pages", Path: session.PathDirectFirst}
	if d.Tunnel != nil {
		t = *d.Tunnel
	}
	t.Target, t.Enabled = target, true
	if o.name != "" {
		t.Name = o.name
	}
	if o.path != "" {
		t.Path = o.path
	}
	if o.groupGiven {
		t.ProgramGroup = o.group
	}
	return a.directSend(ctx, l, d.ID, http.MethodPut, map[string]any{"tunnel": t}, o.json, func(d *directDevice) {
		a.say("Web pages of your organization's applications reach %s on %s.", people.Printable(target), people.Printable(d.Name))
		a.note("They reach whatever program listens there, so make sure that it is the right port. Then: procy direct check %s", people.Printable(device))
	})
}

// directTarget is PORT or HOST:PORT on the device itself. The server and the device check it too.
func directTarget(typed string) (string, error) {
	if n, err := strconv.Atoi(typed); err == nil && n > 0 && n < 65536 {
		return "127.0.0.1:" + strconv.Itoa(n), nil
	}
	if !strings.Contains(typed, ":") {
		return "", people.Failf("%s isn't a port or an address of the device itself, such as 127.0.0.1:8090", people.Printable(typed))
	}
	return typed, nil
}

// forwardedPort reads PORT[:OUTSIDE] and the site's addresses.
func forwardedPort(typed string, addresses []string) (*directForwarded, error) {
	in, out, both := strings.Cut(typed, ":")
	f := &directForwarded{OutsideAddresses: addresses}
	var err error
	if f.UDPPort, err = strconv.Atoi(in); err == nil && both {
		f.OutsidePort, err = strconv.Atoi(out)
	}
	if err != nil || f.UDPPort < 1 || f.UDPPort > 65535 || both && (f.OutsidePort < 1 || f.OutsidePort > 65535) {
		return nil, people.Failf("%s isn't a UDP port, or PORT:OUTSIDE_PORT.", people.Printable(typed))
	}
	return f, nil
}

// directOf reads what is set of a device.
func (a *app) directOf(ctx context.Context, device string) (*people.Login, *directDevice, *people.Answer, error) {
	l, err := a.signIn(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	id, err := l.ResolveClient(ctx, device)
	if err != nil {
		return nil, nil, nil, err
	}
	answer, err := a.directAt(ctx, l, http.MethodGet, directDeviceRoute(id), nil)
	if err != nil {
		return nil, nil, nil, err
	}
	var d directDevice
	if answer.Data(&d) != nil || d.ID == "" {
		return nil, nil, nil, l.Unexpected("/clients/{id}/direct")
	}
	return l, &d, answer, nil
}

func directDeviceRoute(id string) string { return "/clients/" + url.PathEscape(id) + "/direct" }

func (a *app) directDevice(ctx context.Context, device, method string, body any, asJSON bool, done func(*directDevice)) error {
	if method == http.MethodGet {
		_, d, answer, err := a.directOf(ctx, device)
		if err != nil {
			return err
		}
		if asJSON {
			a.printAnswer(answer)
			return nil
		}
		a.directDeviceShow(d)
		return nil
	}
	l, err := a.signIn(ctx)
	if err != nil {
		return err
	}
	id, err := l.ResolveClient(ctx, device)
	if err != nil {
		return err
	}
	return a.directSend(ctx, l, id, method, body, asJSON, done)
}

func (a *app) directSend(ctx context.Context, l *people.Login, id, method string, body any, asJSON bool, done func(*directDevice)) error {
	answer, err := a.directAt(ctx, l, method, directDeviceRoute(id), body)
	if err != nil {
		return err
	}
	if asJSON {
		a.printAnswer(answer)
		return nil
	}
	var d directDevice
	if answer.Data(&d) != nil {
		return l.Unexpected("/clients/{id}/direct")
	}
	done(&d)
	return nil
}

func (a *app) directDeviceShow(d *directDevice) {
	rows := [][]string{{"DEVICE", d.Name}}
	if t := d.Tunnel; t == nil {
		rows = append(rows, []string{"WEB PAGES", "no tunnel"})
	} else {
		state := "on"
		if !t.Enabled {
			state = "off"
		}
		rows = append(rows, []string{"WEB PAGES", t.Name + ": " + t.Target + " (" + state + ")"})
		if way := pathText[t.Path]; way != "" {
			rows = append(rows, []string{"PATH", strings.TrimSuffix(way, ", unless a command says otherwise.")})
		}
		if t.Application != "" {
			rows = append(rows, []string{"SET UP BY", "the application " + t.Application})
		}
		if t.ProgramGroup != "" {
			rows = append(rows, []string{"PROGRAM'S GROUP", t.ProgramGroup})
		}
		if d.State != nil && d.State.ProgramFile != "" {
			rows = append(rows, []string{"PROGRAM'S FILE", d.State.ProgramFile})
		}
		if d.State != nil {
			rows = append(rows, []string{"BROWSERS NOW", strconv.Itoa(d.State.Browsers)})
		}
	}
	if f := d.Forwarded; f != nil {
		s := "UDP " + strconv.Itoa(f.UDPPort)
		if f.OutsidePort != 0 {
			s += ", outside " + strconv.Itoa(f.OutsidePort)
		}
		if len(f.OutsideAddresses) > 0 {
			s += " of " + strings.Join(f.OutsideAddresses, ", ")
		}
		rows = append(rows, []string{"FORWARDED PORT", s})
	}
	if d.Tunnel != nil {
		check := d.Check.text()
		if d.Check.CheckedAt != "" {
			check += " Checked " + d.Check.CheckedAt
		}
		rows = append(rows, []string{"CHECK", check})
	}
	if o := d.Outlook; o != nil {
		s := directStates[o.State]
		if s == "" {
			s = o.State + "."
		}
		if why := directReasons[o.Reason]; why != "" {
			s += " " + why
		}
		if o.LastDirect != "" {
			s += " Last made directly " + o.LastDirect
		}
		rows = append(rows, []string{"DIRECT CONNECTIONS", s})
	}
	for i := range rows {
		rows[i] = printable(rows[i]...)
	}
	a.printTable(rows)
}

func (a *app) directList(ctx context.Context, asJSON bool) error {
	l, err := a.signIn(ctx)
	if err != nil {
		return err
	}
	answer, err := a.directAt(ctx, l, http.MethodGet, "/direct-tunnels", nil)
	if err != nil {
		return err
	}
	if asJSON {
		a.printAnswer(answer)
		return nil
	}
	var all []directDevice
	if answer.Data(&all) != nil {
		return l.Unexpected("/direct-tunnels")
	}
	if len(all) == 0 {
		a.note("No device has a tunnel for web pages. Add one: procy direct tunnel DEVICE ADDRESS")
		return nil
	}
	rows := [][]string{{"DEVICE", "TUNNEL", "ADDRESS", "STATE", "CHECK", "BROWSERS"}}
	for _, d := range all {
		t, state, browsers := directTunnel{Name: "-", Target: "-"}, "-", "-"
		if d.Tunnel != nil {
			t, state = *d.Tunnel, "off"
			if t.Enabled {
				state = "on"
			}
		}
		if d.State != nil {
			browsers = strconv.Itoa(d.State.Browsers)
		}
		check := d.Check.Result
		if d.Check.Reason != "" {
			check += " (" + d.Check.Reason + ")"
		}
		rows = append(rows, printable(d.Name, t.Name, t.Target, state, check, browsers))
	}
	a.printTable(rows)
	return nil
}

// directCheckNow checks a device. The exit status says whether a browser may get through.
func (a *app) directCheckNow(ctx context.Context, device string, asJSON bool) error {
	l, err := a.signIn(ctx)
	if err != nil {
		return err
	}
	id, err := l.ResolveClient(ctx, device)
	if err != nil {
		return err
	}
	answer, err := a.directAt(ctx, l, http.MethodPost, directDeviceRoute(id)+"/check", nil)
	if err != nil {
		return err
	}
	var c directCheck
	if answer.Data(&c) != nil || c.Result == "" {
		return l.Unexpected("/clients/{id}/direct/check")
	}
	if asJSON {
		a.printAnswer(answer)
	} else {
		a.say("%s", c.text())
	}
	if c.Result != "ready" && c.Result != "depends" {
		return exitWith(1)
	}
	return nil
}
