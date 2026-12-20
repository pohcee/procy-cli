// Package tunnel opens or reuses a port tunnel of the Procy server for this computer, as procy-tunnel.sh does: for
// a server too old to connect through a sign-in. The tunnel lets only this computer's address in.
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
	"time"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/netcfg"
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
)

// MsgPortsOffFallback is said when public ports are off: a tunnel is only used where the server can't connect
// through a sign-in, so procy forward can't help either.
const MsgPortsOffFallback = "This Procy server can't connect through a sign-in, and public ports are off in your organization. Ask an administrator."

// refused is the Error for a tunnel that public ports or the device refuse, or nil for any other answer.
func refused(e *api.Error) *Error {
	switch e.Code {
	case CodePortsOff:
		return &Error{Code: e.Code, Message: MsgPortsOffFallback}
	case codePortsListRequired, codePortsListTooWide, codePortsUnknown, codeRefusesServer:
		return &Error{Code: e.Code, Message: e.Message}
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

// find returns the best tunnel to host:port for this address, or nil.
func find(c *client, host string, port int, me string) *record {
	var best *record
	bestRank := 3
	for i := range c.Tunnels {
		t := &c.Tunnels[i]
		rp, err := strconv.Atoi(string(t.RPort))
		if err != nil || rp != port {
			continue
		}
		if toDevice(host) && !toDevice(t.RHost) || !toDevice(host) && t.RHost != host {
			continue
		}
		if r := rank(t.ACL, me); r >= 0 && r < bestRank {
			best, bestRank = t, r
		}
	}
	return best
}

// Open opens a tunnel to port of host on the device's side ("" for the device itself), or reuses one that lets this
// computer in. s4 is the server over IPv4 (see netcfg.ClientIPv4), for the address of this computer.
func Open(ctx context.Context, s, s4 *api.Server, clientID, deviceName, host string, port int) (*Tunnel, error) {
	var ip struct {
		IP string `json:"ip"`
	}
	if err := s4.Get(ctx, "/me/ip", &ip); err != nil {
		return nil, fmt.Errorf("can't find the address of this computer, which a tunnel is limited to: %w", err)
	}
	me := strings.TrimPrefix(ip.IP, "::ffff:")
	if net.ParseIP(me) == nil {
		return nil, errors.New("the server didn't say which address this computer has, which a tunnel is limited to")
	}
	var c client
	if err := s.Get(ctx, "/clients/"+url.PathEscape(clientID), &c); err != nil {
		return nil, err
	}
	if c.ConnectionState != "" && c.ConnectionState != "connected" {
		return nil, &Error{Message: deviceName + " is not connected."}
	}
	scheme, remote, idle := "ssh", strconv.Itoa(port), 5
	if !toDevice(host) {
		scheme, remote, idle = "other", net.JoinHostPort(host, strconv.Itoa(port)), 60
	}
	if port == 3389 {
		scheme = "rdp"
	}
	t := find(&c, host, port, me)
	reused := t != nil
	if t == nil {
		q := url.Values{"remote": {remote}, "scheme": {scheme}, "acl": {me}, "idle-timeout-minutes": {strconv.Itoa(idle)}, "protocol": {"tcp"}}
		var made record
		path := "/clients/" + url.PathEscape(clientID) + "/tunnels?" + q.Encode()
		err := s.Do(ctx, http.MethodPut, path, nil, &made)
		var e *api.Error
		switch {
		case err == nil:
			t = &made
		case errors.As(err, &e) && refused(e) != nil:
			return nil, refused(e)
		case errors.As(err, &e) && (e.Status == 400 && e.Code == "ERR_CODE_TUNNEL_TO_PORT_EXIST" || e.Status >= 502 && e.Status <= 504):
			// It exists, or may have been made all the same: look.
			if e.Status != 400 {
				select {
				case <-time.After(3 * time.Second):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			if err2 := s.Get(ctx, "/clients/"+url.PathEscape(clientID), &c); err2 != nil {
				return nil, err2
			}
			if t = find(&c, host, port, me); t == nil {
				return nil, &Error{Message: fmt.Sprintf("Failed to create a tunnel to %s on %s: %s", remote, deviceName, e.Message)}
			}
			reused = e.Status == 400
		case errors.As(err, &e) && e.Status >= 400 && e.Status < 500 && e.Status != 401 && e.Status != 429:
			return nil, &Error{Message: fmt.Sprintf("Failed to create a tunnel to %s on %s: %s", remote, deviceName, e.Message)}
		default:
			return nil, err
		}
	}
	lport, err := strconv.Atoi(string(t.LPort))
	if err != nil || lport < 1 || lport > 65535 {
		return nil, errors.New("the server answered a tunnel without a port")
	}
	tunnelHost := t.TunnelHost
	if tunnelHost == "" {
		tunnelHost = hostOf(s.Host)
	}
	return &Tunnel{Host: tunnelHost, Port: lport, Address: me, Reused: reused}, nil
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
