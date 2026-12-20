package devicesvc

import (
	"net"
	"strings"
)

// Origin is how the person reached this computer, as far as it can be seen.
type Origin int

// Not over the client; a remote command, which the client started; a connection from this computer to itself, as the
// client makes it for a person elsewhere; a session from elsewhere that may come through the client.
const (
	Elsewhere Origin = iota
	ClientCommand
	ClientConnection
	MaybeClient
)

// process is an ancestor of this one: its name, and the SSH_CONNECTION in its environment, "" if it can't be read.
type process struct{ name, ssh string }

// originOf finds the origin from the ancestors and this process' own SSH_CONNECTION ("client port server port"), which
// sudo removes. local tells whether an address is this computer's.
func originOf(ancestors []process, ssh string, local func(net.IP) bool) Origin {
	sshd := false
	for _, p := range ancestors {
		name := strings.TrimSuffix(strings.ToLower(p.name), ".exe")
		if name == "rport" {
			return ClientCommand
		}
		if strings.HasPrefix(name, "sshd") || name == "dropbear" {
			sshd = true
		}
		if ssh == "" {
			ssh = p.ssh
		}
	}
	if from := strings.Fields(ssh); len(from) > 0 {
		addr, _, _ := strings.Cut(from[0], "%")
		if ip := net.ParseIP(addr); ip != nil {
			if ip.IsLoopback() || local(ip) {
				return ClientConnection
			}
			return Elsewhere
		}
	}
	if sshd {
		return MaybeClient
	}
	return Elsewhere
}

// localIP tells whether an address is one of this computer's.
func localIP(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}
