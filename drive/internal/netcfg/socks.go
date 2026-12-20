package netcfg

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
)

// The answers of a SOCKS5 proxy (RFC 1928).
var socksReplies = map[byte]string{
	1: "general failure", 2: "not allowed", 3: "network unreachable", 4: "host unreachable", 5: "connection refused",
	6: "timed out", 7: "command not supported", 8: "address not supported",
}

// SocksError is a SOCKS proxy's answer that it can't connect. It may be in passing, as that of the server itself.
type SocksError struct {
	Proxy string
	Reply byte
}

func (e *SocksError) Error() string {
	why := socksReplies[e.Reply]
	if why == "" {
		why = "unknown reason"
	}
	return fmt.Sprintf("The proxy at %s couldn't connect: %s (%d).", e.Proxy, why, e.Reply)
}

// socks asks a SOCKS5 proxy for a connection to addr. As with curl, the proxy resolves the name with socks5h, and this
// computer does with socks5; if it can't, the proxy has to.
func socks(ctx context.Context, c net.Conn, p *url.URL, addr string) error {
	passing := func(err error) error { return fmt.Errorf("the proxy at %s: %w", p.Host, err) }
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil && p.Scheme != "socks5h" {
		if all, err := net.DefaultResolver.LookupIP(ctx, "ip", host); err == nil {
			for _, one := range all {
				if ip == nil || ip.To4() == nil && one.To4() != nil {
					ip = one
				}
			}
		}
	}

	user := p.User.Username()
	pass, _ := p.User.Password()
	if len(user) > 255 || len(pass) > 255 || len(host) > 255 {
		return badSetting("the proxy at %s: the user, the password or the name of the server is too long for SOCKS", p.Host)
	}
	hello := []byte{5, 1, 0}
	if p.User != nil {
		hello = []byte{5, 2, 0, 2}
	}
	if _, err := c.Write(hello); err != nil {
		return passing(err)
	}
	var head [4]byte
	if _, err := io.ReadFull(c, head[:2]); err != nil {
		return passing(err)
	}
	switch {
	case head[0] != 5:
		return badSetting("the proxy at %s doesn't speak SOCKS5", p.Host)
	case head[1] == 2 && p.User != nil:
		login := append([]byte{1, byte(len(user))}, user...)    //nolint:gosec // G115: at most 255
		login = append(append(login, byte(len(pass))), pass...) //nolint:gosec // G115: at most 255
		if _, err := c.Write(login); err != nil {
			return passing(err)
		}
		if _, err := io.ReadFull(c, head[:2]); err != nil {
			return passing(err)
		}
		if head[1] != 0 {
			return badSetting("the proxy at %s didn't accept the user and password", p.Host)
		}
	case head[1] != 0:
		return badSetting("the proxy at %s wants a sign-in that procy doesn't have", p.Host)
	}

	ask := []byte{5, 1, 0}
	switch v4 := ip.To4(); {
	case v4 != nil:
		ask = append(append(ask, 1), v4...)
	case ip != nil:
		ask = append(append(ask, 4), ip.To16()...)
	default:
		ask = append(append(ask, 3, byte(len(host))), host...) //nolint:gosec // G115: at most 255
	}
	if _, err := c.Write(binary.BigEndian.AppendUint16(ask, uint16(port))); err != nil {
		return passing(err)
	}
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return passing(err)
	}
	if head[1] != 0 {
		return &SocksError{Proxy: p.Host, Reply: head[1]}
	}
	// the address that the proxy connects from, and its port
	left := 0
	switch head[3] {
	case 1:
		left = net.IPv4len
	case 4:
		left = net.IPv6len
	case 3:
		if _, err := io.ReadFull(c, head[:1]); err != nil {
			return passing(err)
		}
		left = int(head[0])
	default:
		return passing(errors.New("its answer isn't one of SOCKS5"))
	}
	if _, err := io.CopyN(io.Discard, c, int64(left+2)); err != nil {
		return passing(err)
	}
	return nil
}
