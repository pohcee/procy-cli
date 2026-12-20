// Package tunnel opens or reuses a port tunnel of the Procy server for this computer: for procy tunnel, and where a
// server is too old to connect through a sign-in. A new tunnel lets only this computer's address in.
package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/netcfg"
	"github.com/pohcee/procy-cli/drive/internal/people"
)

// Tunnel is a port of the server that leads to the device.
type Tunnel struct {
	Host    string // where it listens
	Port    int
	Address string // the only one it lets in: this computer's
	Reused  bool
}

// Addr is host:port of the tunnel.
func (t *Tunnel) Addr() string { return net.JoinHostPort(t.Host, strconv.Itoa(t.Port)) }

// Error is a refusal of the server, which isn't to be tried another way. Code is the server's, if it gave one.
type Error struct{ Code, Message string }

// Codes of the server for a tunnel that the organization's public ports or the device refuse.
const (
	CodePortsOff          = "ERR_CODE_PUBLIC_PORTS_OFF"
	codePortsListRequired = "ERR_CODE_PUBLIC_PORTS_LIST_REQUIRED"
	codePortsListTooWide  = "ERR_CODE_PUBLIC_PORTS_LIST_TOO_WIDE"
	codePortsUnknown      = "ERR_CODE_PUBLIC_PORTS_UNKNOWN"
	codeRefusesServer     = "ERR_CODE_DEVICE_REFUSES_SERVER"
	codeExists            = "ERR_CODE_TUNNEL_TO_PORT_EXIST"
)

// MsgPortsOffFallback is said when public ports are off: a tunnel is only used where the server can't connect
// through a sign-in, so procy forward can't help either.
const MsgPortsOffFallback = "This Procy server can't connect through a sign-in, and public ports are off in your organization. Ask an administrator."

// refused is the Error for a tunnel that public ports or the device refuse, or nil for any other answer.
func refused(code, message string) *Error {
	switch code {
	case CodePortsOff:
		return &Error{Code: code, Message: MsgPortsOffFallback}
	case codePortsListRequired, codePortsListTooWide, codePortsUnknown, codeRefusesServer:
		return &Error{Code: code, Message: message}
	}
	return nil
}

func (e *Error) Error() string { return e.Message }

// number is a port, which the server may write as a string.
type number string

func (n *number) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*n = number(s)
		return nil
	}
	var i json.Number
	if err := json.Unmarshal(b, &i); err != nil {
		return err
	}
	*n = number(i.String())
	return nil
}

// record is a tunnel as the server lists it with the client.
type record struct {
	LPort      number `json:"lport"`
	RPort      number `json:"rport"`
	RHost      string `json:"rhost"`
	ACL        string `json:"acl"`
	TunnelHost string `json:"tunnel_host"`
}

type client struct {
	ConnectionState string   `json:"connection_state"`
	Tunnels         []record `json:"tunnels"`
}

// toDevice tells whether host means the device itself.
func toDevice(host string) bool {
	switch strings.ToLower(host) {
	case "", "localhost", "127.0.0.1", "::1", "0.0.0.0":
		return true
	}
	return false
}

func ipv4(s string) (uint32, bool) {
	ip := net.ParseIP(s)
	if ip == nil || ip.To4() == nil || strings.Contains(s, ":") {
		return 0, false
	}
	b := ip.To4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]), true
}

// rank says how well a tunnel's ACL fits: 0 this address alone, 1 a list that has it, 2 open to all; -1 not at all.
func rank(acl, me string) int {
	var entries []string
	for _, e := range strings.Split(acl, ",") {
		if e = strings.TrimSpace(e); e != "" {
			entries = append(entries, e)
		}
	}
	if len(entries) == 1 && entries[0] == me {
		return 0
	}
	if len(entries) == 0 {
		return 2
	}
	for _, e := range entries {
		if e == "0.0.0.0/0" || e == "::/0" || e == "0.0.0.0" || e == "::" {
			return 2
		}
	}
	addr, ok := ipv4(me)
	for _, e := range entries {
		if e == me {
			return 1
		}
		network, bits, found := strings.Cut(e, "/")
		if !found {
			bits = "32"
		}
		n, ok2 := ipv4(network)
		size, err := strconv.Atoi(bits)
		if ok && ok2 && err == nil && size >= 0 && size <= 32 && (size == 0 || n>>(32-size) == addr>>(32-size)) {
			return 1
		}
	}
	return -1
}

// find returns the best tunnel to port of host for this address, or nil. Host is as the server has it, or "" for the
// device itself.
func find(c *client, host string, port int, me string) *record {
	var best *record
	bestRank := 3
	for i := range c.Tunnels {
		t := &c.Tunnels[i]
		rp, err := strconv.Atoi(string(t.RPort))
		if err != nil || rp != port {
			continue
		}
		if host == "" && !toDevice(t.RHost) || host != "" && t.RHost != host {
			continue
		}
		if r := rank(t.ACL, me); r >= 0 && r < bestRank {
			best, bestRank = t, r
		}
	}
	return best
}

// asker is how the server is asked: as procy tunnel does (people.go), or as procy forward does (Open). Its errors are
// for the person.
type asker interface {
	// client asks for the device with its tunnels.
	client(ctx context.Context) (*client, error)
	// address asks which address this computer has, over IPv4: tunnels listen on IPv4 only.
	address(ctx context.Context) (string, error)
	// create asks once for a tunnel.
	create(ctx context.Context, path string) answer
	// again is called before the server is asked whether an unclear answer made a tunnel all the same.
	again(a answer)
}

// answer is what came of a request for a tunnel.
type answer struct {
	made       *record
	status     int // HTTP; 0 without an answer
	code, text string
	err        error // without an answer, or with one that isn't from a Procy server
	unclear    bool  // the server may have made the tunnel although the request failed
}

func unclearStatus(status int) bool { return status >= 502 && status <= 504 }

// want is a tunnel to port of host on the device's side ("" for the device itself), as remote names it.
type want struct {
	id, host, remote, scheme string
	port, idle               int // idle: minutes
}

func (w want) path(me string) string {
	return "/clients/" + url.PathEscape(w.id) + "/tunnels?remote=" + people.URI(w.remote) + "&scheme=" + w.scheme +
		"&acl=" + me + "&idle-timeout-minutes=" + strconv.Itoa(w.idle) + "&protocol=tcp"
}

// get reuses a tunnel of c that lets this computer in, or makes one for its address only. Without a tunnel, the answer
// says why.
func get(ctx context.Context, s asker, c *client, w want) (*Tunnel, *answer, error) {
	ip, err := s.address(ctx)
	if err != nil {
		return nil, nil, err
	}
	t := &Tunnel{Address: ip}
	found := func(r *record, reused bool) (*Tunnel, *answer, error) {
		port, err := strconv.Atoi(string(r.LPort))
		if err != nil || port < 1 || port > 65535 || !goodHost(r.TunnelHost) {
			return nil, &answer{status: http.StatusOK}, nil
		}
		t.Host, t.Port, t.Reused = r.TunnelHost, port, reused
		return t, nil, nil
	}
	if r := find(c, w.host, w.port, ip); r != nil {
		return found(r, true)
	}
	for try := 1; ; try++ {
		a := s.create(ctx, w.path(ip))
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if a.made != nil {
			return found(a.made, false)
		}
		exists := a.status == http.StatusBadRequest && a.code == codeExists
		again := try == 1 && a.unclear && a.code != codePortsUnknown
		if !exists && !again {
			return nil, &a, nil
		}
		if again {
			s.again(a)
			if err := people.RetryPause(ctx, 3); err != nil {
				return nil, nil, err
			}
		}
		if c, err = s.client(ctx); err != nil {
			return nil, nil, err
		}
		if r := find(c, w.host, w.port, ip); r != nil {
			return found(r, exists)
		}
		if exists {
			return nil, &a, nil
		}
	}
}

// goodHost tells whether the name of a tunnel's host can be a part of "user|host|port" and an argument of a program.
func goodHost(s string) bool {
	return !strings.HasPrefix(s, "-") && !strings.ContainsFunc(s, func(r rune) bool { return r == '|' || r <= ' ' || r == 0x7f })
}

// ownAddress is an address of this computer as the server said it, with an IPv4 one written as that; or "".
func ownAddress(ip string) string {
	if v4, ok := strings.CutPrefix(ip, "::ffff:"); ok && strings.Contains(v4, ".") {
		ip = v4
	}
	if net.ParseIP(ip) == nil {
		return ""
	}
	return ip
}

// forwarder asks for procy forward.
type forwarder struct {
	s, s4    *api.Server
	id, name string
}

func (f *forwarder) client(ctx context.Context) (*client, error) {
	var c client
	return &c, f.s.Get(ctx, "/clients/"+url.PathEscape(f.id), &c)
}

func (f *forwarder) address(ctx context.Context) (string, error) {
	var a struct {
		IP string `json:"ip"`
	}
	if err := f.s4.Get(ctx, "/me/ip", &a); err != nil {
		return "", fmt.Errorf("can't find the address of this computer, which a tunnel is limited to: %w", err)
	}
	if ip := ownAddress(a.IP); ip != "" {
		return ip, nil
	}
	return "", errors.New("the server didn't say which address this computer has, which a tunnel is limited to")
}

func (f *forwarder) create(ctx context.Context, path string) answer {
	var made record
	err := f.s.Do(ctx, http.MethodPut, path, nil, &made)
	if err == nil {
		return answer{made: &made}
	}
	a := answer{err: err}
	var e *api.Error
	if errors.As(err, &e) {
		a.status, a.code, a.text, a.unclear = e.Status, e.Code, e.Message, unclearStatus(e.Status)
	}
	return a
}

func (f *forwarder) again(answer) {}

// Open opens a tunnel to port of host on the device's side ("" for the device itself), or reuses one that lets this
// computer in. s4 is the server over IPv4 (see netcfg.ClientIPv4), for the address of this computer.
func Open(ctx context.Context, s, s4 *api.Server, clientID, deviceName, host string, port int) (*Tunnel, error) {
	f := &forwarder{s: s, s4: s4, id: clientID, name: deviceName}
	c, err := f.client(ctx)
	if err != nil {
		return nil, err
	}
	if c.ConnectionState != "" && c.ConnectionState != "connected" {
		return nil, &Error{Message: deviceName + " is not connected."}
	}
	w := want{id: clientID, port: port, remote: strconv.Itoa(port), scheme: "ssh", idle: 5}
	if !toDevice(host) {
		w.host, w.remote, w.scheme, w.idle = host, net.JoinHostPort(host, strconv.Itoa(port)), "other", 60
	}
	if port == 3389 {
		w.scheme = "rdp"
	}
	t, a, err := get(ctx, f, c, w)
	switch {
	case err != nil:
		return nil, err
	case t != nil:
		if t.Host == "" {
			t.Host = hostOf(s.Host)
		}
		return t, nil
	case a.err == nil:
		return nil, errors.New("the server answered a tunnel without a port")
	}
	if e := refused(a.code, a.text); e != nil {
		return nil, e
	}
	if unclearStatus(a.status) || a.status >= 400 && a.status < 500 && a.status != 401 && a.status != 429 {
		return nil, &Error{Message: fmt.Sprintf("Failed to create a tunnel to %s on %s: %s", w.remote, deviceName, a.text)}
	}
	return nil, a.err
}

// hostOf is the name of the server without its port or scheme.
func hostOf(host string) string {
	if u, err := url.Parse(host); err == nil && u.Scheme != "" && u.Host != "" {
		host = u.Host
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

// ServerIPv4 is s with connections over IPv4.
func ServerIPv4(s *api.Server) (*api.Server, error) {
	c, err := netcfg.ClientIPv4()
	if err != nil {
		return nil, err
	}
	return &api.Server{Host: s.Host, Header: s.Header, Client: c}, nil
}
