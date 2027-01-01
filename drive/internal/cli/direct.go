package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/pohcee/procy-server/share/session"

	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/people"
)

// procy direct: direct connections, for administrators. The organization's part: the public keys that its web applications
// sign with, the pages that may ask, and how connections of procy go. The devices' part is in direct_devices.go.

const usageDirect = `Usage: NAME direct [show] [--json]
       NAME direct path relay|direct-first|direct
       NAME direct key add ID KEY | key remove ID
       NAME direct page add ADDRESS | page remove ADDRESS
       NAME direct devices | device DEVICE | check DEVICE [--json]
       NAME direct tunnel DEVICE ADDRESS [--path PATH] [--name NAME] [--group GROUP]
       NAME direct tunnel DEVICE on|off|remove
       NAME direct port DEVICE PORT[:OUTSIDE_PORT] [SITE_ADDRESS...] | port DEVICE remove

Direct connections go straight between two ends; Procy introduces them, and doesn't see or carry the bytes. Where the
networks don't allow one, the data can go through Procy instead, encrypted between the two ends as well. People's
connections with procy (ssh, rdp, forward...) and tunnels between devices can be direct, and pages of your organization's
own web application can exchange data with a program on a device. All settings are kept in Procy: nothing has to be
written on a device. Changes are for administrators.

For your organization:
  show                   How connections of procy go, the keys and pages, and where pages send their offers.
  path PATH              How connections of procy go when a command doesn't say it (--path): relay (through the Procy
                         server), direct-first (directly when the networks allow it) or direct (only directly).
  key add ID KEY         Accept what an application signs with this key. ID is the "kid" in its tokens. KEY is its
                         public Ed25519 key: 32 bytes in base64url, or a PEM file.
  key remove ID          Accept it no longer. Connections that are open stay open.
  page add ADDRESS       Let the pages of this address ask, such as https://app.example.com.
  page remove ADDRESS    Let them ask no longer.

For a device:
  devices                The devices with a tunnel for web pages.
  device DEVICE          What is set of a device, and the last check.
  tunnel DEVICE ADDRESS  Let web pages reach this one port of the device, such as 127.0.0.1:8090 or just 8090. They
                         reach whatever program listens there: make sure that it is the right port.
  tunnel DEVICE on|off   Let them in, or not. remove: delete the tunnel.
  port DEVICE PORT       Use a UDP port that the site's router forwards to the device, where the networks allow no
                         direct connection without one. SITE_ADDRESS: the site's public addresses, when Procy can't
                         tell them.
  check DEVICE           Check now if browsers can get through to the device. Exit status 1: they can't, or it isn't
                         known.

Options:
  --path PATH            How the data of a tunnel for web pages goes: direct-first (directly when the networks allow it,
                         else through Procy; what new tunnels do), direct (only directly) or relay (through Procy).
  --name NAME            The tunnel's name in Procy.
  --group GROUP          The group on the device that may read the secret of the program behind the tunnel.
  --json                 Print what the server answered, as JSON.

See https://procy.sh/docs/devices/direct-connections/
`

const directEndpoint = "/organization/direct"

type directKey struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

// directSetting is replaced as a whole.
type directSetting struct {
	Keys    []directKey `json:"keys"`
	Origins []string    `json:"origins"`
	// ProcyPath is a session.Path constant; "" leaves it as it is.
	ProcyPath string `json:"procy_path,omitempty"`
}

// directOptions are the options of procy direct.
type directOptions struct {
	json, groupGiven  bool
	name, group, path string
}

func (a *app) direct(ctx context.Context, p *params) error {
	var o directOptions
	err := p.parse(false, func(name string) (ok bool, err error) {
		switch name {
		case "-h", "--help":
			return true, errHelp
		case "--json":
			o.json = true
		case "--name":
			o.name, err = p.value(name)
		case "--path":
			if o.path, err = p.value(name); err == nil {
				if o.path, err = connect.ParsePath(o.path); err != nil {
					err = people.Failf("%s", err)
				}
			}
		case "--group":
			o.groupGiven = true
			o.group, err = p.value(name)
		default:
			return a.global(p, name)
		}
		return true, err
	})
	if err != nil {
		return err
	}
	asJSON := o.json
	w := p.words
	if len(w) == 0 || len(w) == 1 && w[0] == "show" {
		return a.directDo(ctx, asJSON, nil)
	}
	if w[0] == "help" {
		return errHelp
	}
	what := strings.Join(w[:min(2, len(w))], " ")
	if is, err := a.directDevices(ctx, w, o); is {
		return err
	}
	switch {
	case w[0] == "path" && len(w) == 2:
		way, err := connect.ParsePath(w[1])
		if err != nil {
			return people.Failf("%s", err)
		}
		return a.directDo(ctx, asJSON, func(s *directSetting) (string, error) {
			if s.ProcyPath == way {
				return "", nil
			}
			s.ProcyPath = way
			return "Connections of procy: " + pathText[way], nil
		})
	case what == "key add" && len(w) == 4:
		key, err := publicKey(w[3])
		if err != nil {
			return err
		}
		return a.directDo(ctx, asJSON, func(s *directSetting) (string, error) {
			for _, k := range s.Keys {
				if k.ID == w[2] && k.Key != key {
					return "", people.Failf("There is another key %s already. Give the new one an ID of its own, or remove the old one first.", people.Printable(w[2]))
				} else if k.ID == w[2] {
					return "", nil
				}
			}
			s.Keys = append(s.Keys, directKey{w[2], key})
			return "Key " + people.Printable(w[2]) + " is accepted.", nil
		})
	case what == "key remove" && len(w) == 3:
		return a.directDo(ctx, asJSON, func(s *directSetting) (string, error) {
			i := slices.IndexFunc(s.Keys, func(k directKey) bool { return k.ID == w[2] })
			if i < 0 {
				return "", people.Failf("There is no key %s.", people.Printable(w[2]))
			}
			s.Keys = slices.Delete(s.Keys, i, i+1)
			return "Key " + people.Printable(w[2]) + " is removed.", nil
		})
	case what == "page add" && len(w) == 3, what == "page remove" && len(w) == 3:
		page, err := pageOrigin(w[2])
		if err != nil {
			return err
		}
		return a.directDo(ctx, asJSON, func(s *directSetting) (string, error) {
			i := slices.Index(s.Origins, page)
			switch {
			case w[1] == "add" && i >= 0:
				return "", nil
			case w[1] == "add":
				s.Origins = append(s.Origins, page)
				return "Pages of " + people.Printable(page) + " may ask.", nil
			case i < 0:
				return "", people.Failf("Pages of %s aren't in the list.", people.Printable(page))
			}
			s.Origins = slices.Delete(s.Origins, i, i+1)
			return "Pages of " + people.Printable(page) + " may no longer ask.", nil
		})
	case w[0] == "key" || w[0] == "page" || w[0] == "show" || w[0] == "path":
		return errHelp
	}
	return people.Failf("Unknown command: procy direct %s (see procy help direct)", people.Printable(w[0]))
}

// directDo shows the setting; with change, it changes it and says what change returned ("": nothing was to be done).
func (a *app) directDo(ctx context.Context, asJSON bool, change func(*directSetting) (string, error)) error {
	l, err := a.signIn(ctx)
	if err != nil {
		return err
	}
	answer, err := a.directCall(ctx, l, http.MethodGet, nil)
	if err != nil {
		return err
	}
	done := ""
	if change != nil {
		var s directSetting
		if err := answer.Data(&s); err != nil {
			return l.Unexpected(directEndpoint)
		}
		if done, err = change(&s); err != nil {
			return err
		}
		if done == "" {
			a.note("Nothing to change: it is there already.")
		} else {
			// the server wants lists, not null
			s.Keys, s.Origins = append([]directKey{}, s.Keys...), append([]string{}, s.Origins...)
			if answer, err = a.directCall(ctx, l, http.MethodPut, s); err != nil {
				return err
			}
		}
	}
	switch {
	case asJSON:
		a.printAnswer(answer)
	case change != nil && done != "":
		a.say("%s", done)
	case change == nil:
		var s struct {
			directSetting
			Path         string              `json:"path"`
			Applications []directApplication `json:"applications"`
		}
		if err := answer.Data(&s); err != nil {
			return l.Unexpected(directEndpoint)
		}
		a.directShow(l.Host, s.Path, s.directSetting)
		a.directApplications(s.Applications)
	}
	return nil
}

func (a *app) directCall(ctx context.Context, l *people.Login, method string, body any) (*people.Answer, error) {
	return a.directAt(ctx, l, method, directEndpoint, body)
}

func (a *app) directAt(ctx context.Context, l *people.Login, method, endpoint string, body any) (*people.Answer, error) {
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
	case answer.RouteMissing():
		return nil, people.Failf("%s has no direct connections (they need Procy server 0.52.0).", l.Host)
	case answer.Status == http.StatusForbidden:
		return nil, people.Failf("Only administrators of the organization may do this.")
	case answer.Status == http.StatusBadRequest, answer.Status == http.StatusTooManyRequests:
		return nil, people.Failf("The server refused it: %s", people.Printable(answer.ErrorText()))
	}
	return answer, l.Check(endpoint, answer)
}

// pathText says what each path means.
var pathText = map[string]string{
	session.PathRelay:       "through the Procy server, unless a command says otherwise.",
	session.PathDirectFirst: "directly when the networks allow it, else through the Procy server.",
	session.PathDirect:      "only directly, unless a command says otherwise.",
}

// directApplication is one that an administrator approved on the website; it sets up its tunnels itself.
type directApplication struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Targets []string `json:"targets"`
	Enabled bool     `json:"enabled"`
}

func (a *app) directApplications(apps []directApplication) {
	if len(apps) == 0 {
		return
	}
	rows := [][]string{{"APPLICATION", "NAME", "PORTS ON DEVICES", "STATE"}}
	for _, p := range apps {
		state := "on"
		if !p.Enabled {
			state = "off"
		}
		rows = append(rows, printable(p.ID, p.Name, strings.Join(p.Targets, ", "), state))
	}
	a.say("")
	a.printTable(rows)
}

func (a *app) directShow(host, path string, s directSetting) {
	if text := pathText[s.ProcyPath]; text != "" {
		a.say("Connections of procy: %s", text)
		a.say("")
	}
	if len(s.Keys) == 0 && len(s.Origins) == 0 {
		a.note("No web application is set up. See procy help direct.")
		return
	}
	if path != "" {
		if !strings.Contains(host, "://") {
			host = "https://" + host
		}
		a.say("Pages send their offers to %s", people.Printable(strings.TrimSuffix(host, "/")+path))
		a.say("")
	}
	rows := [][]string{{"KEY ID", "PUBLIC KEY"}}
	for _, k := range s.Keys {
		rows = append(rows, printable(k.ID, k.Key))
	}
	a.printTable(rows)
	a.say("")
	rows = [][]string{{"PAGES"}}
	for _, o := range s.Origins {
		rows = append(rows, printable(o))
	}
	a.printTable(rows)
	if len(s.Keys) == 0 {
		a.note("Without a key nobody can connect: procy direct key add ID KEY")
	}
	if len(s.Origins) == 0 {
		a.note("Without a page no browser can connect: procy direct page add ADDRESS")
	}
}

// publicKey reads an Ed25519 public key: 32 bytes in base64 or base64url, or the name of a PEM file.
func publicKey(typed string) (string, error) {
	typed = strings.TrimSpace(typed)
	raw := strings.TrimRight(strings.NewReplacer("+", "-", "/", "_").Replace(typed), "=")
	if b, err := base64.RawURLEncoding.DecodeString(raw); err == nil && len(b) == ed25519.PublicKeySize {
		return raw, nil
	}
	b, err := os.ReadFile(typed) //nolint:gosec // G304: the file that the person named
	if err != nil {
		return "", people.Failf("%s is neither an Ed25519 public key (32 bytes in base64url) nor a file that can be read.", people.Printable(typed))
	}
	block, _ := pem.Decode(b)
	if block != nil && strings.Contains(block.Type, "PRIVATE KEY") {
		return "", people.Failf("%s is a private key: keep it with the application. Its public key: openssl pkey -in FILE -pubout", people.Printable(typed))
	}
	if block != nil {
		if k, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
			if pub, is := k.(ed25519.PublicKey); is {
				return base64.RawURLEncoding.EncodeToString(pub), nil
			}
		}
	}
	return "", people.Failf("%s isn't an Ed25519 public key in PEM form.", people.Printable(typed))
}

// pageOrigin is the part of a page's address that the browser tells: https://app.example.com:8443.
func pageOrigin(typed string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(typed))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.Contains(u.Host, "*") {
		return "", people.Failf("%s isn't the address of a page, such as https://app.example.com", people.Printable(typed))
	}
	host := strings.ToLower(u.Host)
	if p := u.Port(); (u.Scheme == "https" && p == "443") || (u.Scheme == "http" && p == "80") {
		host = strings.TrimSuffix(host, ":"+p)
	}
	return u.Scheme + "://" + host, nil
}
