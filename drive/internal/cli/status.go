package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
	"github.com/pohcee/procy-server/share/switches"
)

const usageStatus = `Usage: NAME status [--server]
       NAME status --switches [--json] [--config FILE]

Without options, or with --server: the status of the Procy server, as JSON.

--switches shows the three switches of this computer:
  Connect out          you are signed in to Procy here (procy login, or an API token)
  Accept connections   this computer is a device: it was paired, and its client runs
  Be managed           the device takes commands, scripts or files from the server

Installing procy and signing in never make a computer a device; pairing does. As a user who can't read the
client's config, the device's details need sudo.
`

// hostname is the name of this computer, for tests.
var hostname = os.Hostname

// status is procy status: the server's status as today, or the switches of this computer.
func (a *app) status(ctx context.Context, p *params) error {
	var server, sw, asJSON bool
	var config string
	err := p.parse(false, func(name string) (ok bool, err error) {
		switch name {
		case "-h", "--help":
			return true, errHelp
		case "--server":
			server = true
		case "--switches":
			sw = true
		case "--json":
			asJSON = true
		case "--config":
			config, err = p.value(name)
		default:
			return a.global(p, name)
		}
		return true, err
	})
	if errors.Is(err, errHelp) {
		_, err = io.WriteString(a.out, strings.ReplaceAll(usageStatus, "NAME", a.name))
		return err
	}
	if err != nil {
		return err
	}
	if len(p.words) > 0 || server && sw || !sw && (asJSON || config != "") {
		_, _ = io.WriteString(a.err, strings.ReplaceAll(usageStatus, "NAME", a.name))
		return errUsage
	}
	if !sw {
		return a.serverStatus(ctx)
	}
	s := deviceSystem
	r := a.switchReport(ctx, s, s.Paths().WithConfig(config))
	if asJSON {
		return a.printJSON(r.json())
	}
	r.print(a)
	return nil
}

// serverStatus prints .data of GET /status, as procy-status.sh does with jq.
func (a *app) serverStatus(ctx context.Context) error {
	au, err := auth.Resolve(ctx, a.choice)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	for {
		s, err := au.Server(ctx)
		if err != nil {
			return err
		}
		err = s.Get(ctx, "/status", &raw)
		if api.Status(err) != 401 {
			if err != nil {
				return err
			}
			break
		}
		if !au.Refused() {
			return au.Why()
		}
	}
	out, err := likeJQ(raw)
	if err != nil {
		return err
	}
	a.say("%s", out)
	return nil
}

var jsonString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// likeJQ writes JSON as jq does, which procy-status.sh uses: indented, and with the letters themselves where the
// server wrote \u0026.
func likeJQ(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 {
		return []byte("null"), nil
	}
	var out bytes.Buffer
	if err := json.Indent(&out, raw, "", "  "); err != nil {
		return nil, err
	}
	return jsonString.ReplaceAllFunc(out.Bytes(), func(lit []byte) []byte {
		var text string
		if json.Unmarshal(lit, &text) != nil {
			return lit
		}
		b := []byte{'"'}
		for _, r := range text {
			switch {
			case r == '"' || r == '\\':
				b = append(b, '\\', byte(r))
			case r == '\b':
				b = append(b, `\b`...)
			case r == '\f':
				b = append(b, `\f`...)
			case r == '\n':
				b = append(b, `\n`...)
			case r == '\r':
				b = append(b, `\r`...)
			case r == '\t':
				b = append(b, `\t`...)
			case r < 0x20 || r == 0x7f:
				b = fmt.Appendf(b, `\u%04x`, r)
			default:
				b = utf8.AppendRune(b, r)
			}
		}
		return append(b, '"')
	}), nil
}

// connectOut is the sign-in of this user, read without asking the server.
type connectOut struct {
	On    bool   `json:"on"`
	Host  string `json:"host"`
	User  string `json:"user"`
	Org   string `json:"org"`
	Until string `json:"until"`
	From  string `json:"from"`
	Doors int    `json:"doors"`
}

func (a *app) connectOut() connectOut {
	host := cmp.Or(a.choice.Host, auth.Env("HOST"))
	switch {
	case auth.Env("CREDENTIALS") != "":
		return connectOut{On: true, Host: host, From: "PROCY_CREDENTIALS"}
	case os.Getenv("PROCY_TOKEN") != "":
		return connectOut{On: true, Host: host, From: "PROCY_TOKEN"}
	case a.choice.Profile != "" || os.Getenv("PROCY_PROFILE") != "":
		return connectOut{On: true, Host: host, From: "profile " + cmp.Or(a.choice.Profile, os.Getenv("PROCY_PROFILE"))}
	}
	s, err := auth.ReadSession()
	if err != nil {
		return connectOut{}
	}
	org := cmp.Or(s.Default, s.Org)
	orgName := s.OrgName(org)
	for _, o := range s.Orgs {
		if o.ID == org && o.Name != "" {
			orgName = o.Name
		}
	}
	return connectOut{On: true, Host: s.Host, User: s.Username, Org: orgName, From: "session",
		Until: time.Unix(s.Expires, 0).UTC().Format("2006-01-02")}
}

// report is what procy status --switches shows.
type report struct {
	computer string
	out      connectOut
	info     *deviceInfo
}

func (a *app) switchReport(ctx context.Context, s devicesvc.System, paths devicesvc.Paths) *report {
	name, _ := hostname()
	return &report{computer: name, out: a.connectOut(), info: readDevice(ctx, s, paths)}
}

// line writes one switch: its name, on/off, and what it means, aligned as in the spec.
func line(a *app, name, value, text string) {
	if len(value) < 6 {
		value += strings.Repeat(" ", 6-len(value))
	} else {
		value += " "
	}
	a.say("  %-21s%s%s", name, value, text)
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// serverHost is the host of a client's server setting, such as connect.procy.sh.
func serverHost(server string) string {
	if u, err := url.Parse(server); err == nil && u.Host != "" {
		return u.Hostname()
	}
	if h, _, err := net.SplitHostPort(server); err == nil {
		return h
	}
	return server
}

func serviceText(state string) string {
	switch state {
	case devicesvc.Running:
		return "The client is running."
	case devicesvc.Stopped:
		return "The client is stopped."
	case devicesvc.Missing:
		return "The client isn't installed as a service."
	}
	return ""
}

func (r *report) print(a *app) {
	a.say("This computer: %s", r.computer)
	switch {
	case !r.out.On:
		line(a, "Connect out", "off", "Nobody is signed in to Procy here.")
	case r.out.From == "session":
		line(a, "Connect out", "on", fmt.Sprintf("Signed in to %s as %s (%s) until %s.", r.out.Host, r.out.User, r.out.Org, r.out.Until))
	default:
		line(a, "Connect out", "on", fmt.Sprintf("Signed in to %s with %s.", cmp.Or(r.out.Host, "the server of "+r.out.From), r.out.From))
	}
	r.info.printSwitches(a, r.computer)
	info := r.info
	if !info.Installed {
		return
	}
	version := cmp.Or(info.Version, "(version unknown)")
	text := fmt.Sprintf("Client: rport %s (%s, %s).", version, info.Paths.Client, info.Manager)
	switch {
	case info.Update != nil:
		text += fmt.Sprintf(" Last update: %s.", info.Update)
	case info.Paths.Stage != "":
		text += " Last update: none recorded."
	}
	a.say("%s", text)
}

// printSwitches writes the two switches that the device's config decides.
func (info *deviceInfo) printSwitches(a *app, computer string) {
	switch {
	case !info.Installed:
		line(a, "Accept connections", "off", "This computer isn't a device. Pairing makes it one.")
		line(a, "Be managed", "off", "This computer isn't a device.")
	case info.Partial:
		line(a, "Accept connections", "on", strings.TrimSpace(serviceText(info.Service)+" Run with sudo for details."))
		line(a, "Be managed", "unknown", "Run with sudo for details.")
	case info.Device == nil:
		line(a, "Accept connections", "?", "The client's config can't be read: "+info.ConfigError)
		line(a, "Be managed", "?", "The client's config can't be read.")
	default:
		d := *info.Device
		if !switches.Accepts(d) {
			line(a, "Accept connections", "off", strings.TrimSpace("The client isn't paired. "+serviceText(info.Service)))
		} else {
			line(a, "Accept connections", "on", strings.TrimSpace(fmt.Sprintf("Device %s on %s. %s", cmp.Or(cmp.Or(d.Name, d.ID), computer),
				serverHost(d.Server), serviceText(info.Service))))
			if d.TunnelAllowed != nil {
				a.say("%s%s", strings.Repeat(" ", 29), "Only these services: "+strings.Join(d.TunnelAllowed, ", "))
			}
		}
		line(a, "Be managed", onOff(switches.Managed(d)), fmt.Sprintf("Commands %s, scripts %s, file reception %s.",
			onOff(d.Commands), onOff(d.Scripts), onOff(d.FileReception)))
	}
}

// switchesJSON is the device part of I-5's JSON.
func (info *deviceInfo) switchesJSON(computer string) (accept, managed map[string]any) {
	accept = map[string]any{"on": false, "device": nil, "service": info.Service, "tunnel_allowed": nil,
		"accept_from_server": nil, "accept_people": nil}
	managed = map[string]any{"on": false, "commands": nil, "scripts": nil, "file_reception": nil}
	switch {
	case !info.Installed:
	case info.Device == nil:
		accept["on"], managed["on"] = info.Partial, nil
		if info.ConfigError != "" {
			accept["error"] = info.ConfigError
		}
	default:
		d := *info.Device
		accept["on"] = switches.Accepts(d)
		accept["device"] = map[string]string{"id": d.ID, "name": cmp.Or(d.Name, computer), "server": d.Server}
		accept["tunnel_allowed"] = d.TunnelAllowed
		accept["accept_from_server"], accept["accept_people"] = d.AcceptFromServer, d.AcceptPeople
		managed = map[string]any{"on": switches.Managed(d), "commands": d.Commands, "scripts": d.Scripts, "file_reception": d.FileReception}
	}
	return accept, managed
}

func (r *report) json() map[string]any {
	accept, managed := r.info.switchesJSON(r.computer)
	j := map[string]any{
		"computer":           r.computer,
		"connect_out":        r.out,
		"accept_connections": accept,
		"be_managed":         managed,
		"client":             nil,
		"last_update":        nil,
		"details":            "full",
	}
	if r.info.Partial {
		j["details"] = "partial"
	}
	if r.info.Installed {
		j["client"] = map[string]string{"version": r.info.Version, "path": r.info.Paths.Client, "manager": r.info.Manager}
	}
	if r.info.UpdateRaw != nil {
		j["last_update"] = r.info.UpdateRaw
	}
	return j
}
