package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/people"
)

// Asked is what a person asks procy tunnel for.
type Asked struct {
	Device string
	Port   int
	Host   string // behind the device; "" for the device itself
	// Fallback: the tunnel is the way of procy ssh, rdp and the like on a server that can't connect through a sign-in.
	// Then procy forward can't help either.
	Fallback bool
}

// Ready is a tunnel with what a program needs to use it.
type Ready struct {
	Tunnel
	User string // for SSH; "" with a host, and for remote desktop
}

// Find opens or reuses a tunnel for a person. Its errors are people.Fail.
func Find(ctx context.Context, l *people.Login, q Asked) (*Ready, error) {
	id, err := l.ResolveClient(ctx, q.Device)
	if err != nil {
		return nil, err
	}
	s := &person{l: l, id: id}
	c, err := s.client(ctx)
	if err != nil {
		return nil, err
	}
	if c.ConnectionState != "connected" {
		return nil, people.Failf("Client %s is not connected.", q.Device)
	}
	r := &Ready{}
	if q.Host == "" && q.Port != 3389 { // the remote desktop of a device needs no SSH username
		if r.User, err = l.SSHUsername(ctx, id, q.Device); err != nil {
			return nil, err
		}
	}
	w := want{id: id, host: q.Host, port: q.Port, remote: strconv.Itoa(q.Port), scheme: "ssh", idle: 5}
	if q.Host != "" {
		w.remote, w.scheme, w.idle = q.Host+":"+w.remote, "other", 60
	}
	if q.Port == 3389 {
		w.scheme = "rdp" // so Procy offers to connect to it
	}
	t, a, err := get(ctx, s, c, w)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, s.refusal(a, q, w)
	}
	// On a cluster the tunnel listens on the node that has the device (its own host), not on the API host behind the load
	// balancer; a standalone server names none.
	if r.Tunnel = *t; r.Host == "" {
		r.Host = l.Host
	}
	return r, nil
}

// person asks with the sign-in of a command for people.
type person struct {
	l  *people.Login
	id string
}

func (p *person) client(ctx context.Context) (*client, error) {
	a, err := p.l.Get(ctx, "/clients/"+url.PathEscape(p.id))
	if err != nil {
		return nil, err
	}
	var c client
	_ = a.Data(&c) // something else isn't a device that is connected
	return &c, nil
}

func (p *person) address(ctx context.Context) (string, error) {
	r := p.l.Request(http.MethodGet, "/me/ip")
	r.IPv4 = true
	a, err := r.Do(ctx)
	if err != nil {
		return "", people.CantReach(p.l.Host, err)
	}
	if err := p.l.Fatal(a.Status); err != nil {
		return "", err
	}
	if err := p.l.Check("/me/ip", a); err != nil {
		return "", err
	}
	var data struct {
		IP string `json:"ip"`
	}
	_ = a.Data(&data)
	if ip := ownAddress(data.IP); ip != "" {
		return ip, nil
	}
	return "", people.Failf("Could not create a tunnel: %s did not say which address this computer has, which the tunnel is limited to.", p.l.Host)
}

func (p *person) create(ctx context.Context, path string) answer {
	a, err := p.l.Request(http.MethodPut, path).Do(ctx)
	if err != nil {
		var ne *people.NetError
		return answer{err: err, unclear: errors.As(err, &ne) && ne.Passing()}
	}
	out := answer{status: a.Status, code: a.ErrorCode(), text: a.ErrorText(), unclear: unclearStatus(a.Status)}
	if a.OK() {
		var made struct {
			Data *record `json:"data"`
		}
		if json.Unmarshal(a.Body, &made) == nil {
			out.made = made.Data
		}
	}
	return out
}

func (p *person) again(a answer) {
	why := fmt.Sprintf("HTTP %d", a.status)
	if a.err != nil {
		why = a.err.Error()
	}
	people.Notice(p.l.Notice, "no clear answer when creating the tunnel (%s); checking whether it exists...", why)
}

// refusal is the error for the answer to a request for a tunnel.
func (p *person) refusal(a *answer, q Asked, w want) error {
	if a.err != nil {
		var ne *people.NetError
		if !errors.As(a.err, &ne) {
			return a.err
		}
		return people.CantReachTo(p.l.Host, "create a tunnel", a.err)
	}
	if err := p.l.Fatal(a.status); err != nil {
		return err
	}
	switch {
	case a.status >= 200 && a.status < 300:
		return people.Failf("Unexpected answer from %s when creating a tunnel.", p.l.Host)
	case a.code == CodePortsOff && q.Fallback:
		return people.FailWith(connect.ExitRefused, "%s", MsgPortsOffFallback)
	case a.code == CodePortsOff:
		return people.FailWith(connect.ExitRefused, "%s", portsOff(q))
	case a.code == codePortsListRequired, a.code == codePortsListTooWide, a.code == codeRefusesServer:
		return people.FailWith(connect.ExitRefused, "%s", a.text)
	case a.code == codeExists && a.status == http.StatusBadRequest:
		return people.Failf("Tunnel to %s exists but could not retrieve its details.", w.remote)
	}
	return people.Failf("Failed to create tunnel for %s: HTTP %d - %s", q.Device, a.status, a.text)
}

var plainTarget = regexp.MustCompile(`^[][A-Za-z0-9.:_-]+$`)

// portsOff says what to do instead of a tunnel when the organization has public ports off.
func portsOff(q Asked) string {
	device, port := people.Quote(people.Printable(q.Device)), strconv.Itoa(q.Port)
	target, behind := port, ""
	if q.Host != "" {
		host := people.Printable(q.Host)
		target = host + ":" + port
		if strings.Contains(host, ":") {
			target = "[" + host + "]:" + port
		}
		if !plainTarget.MatchString(target) {
			target = people.Quote(target)
		}
		behind = " " + port + " " + people.Quote(host)
	}
	s := fmt.Sprintf("Public ports are off in your organization. Use procy forward %s %s instead.", device, target)
	// A terminal and a remote desktop need no port. Not SSH for another port or host: it may be Windows.
	switch {
	case q.Port == 22 && q.Host == "":
		s += fmt.Sprintf("\n(procy ssh %s connects without a port.)", device)
	case q.Port == 3389:
		s += fmt.Sprintf("\n(procy rdp %s%s connects without a port.)", device, behind)
	}
	return s
}
