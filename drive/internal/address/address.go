// Package address reads what is to be mounted, as people and the web page write it:
//
//	web-01:            the home folder of the device
//	web-01:/var/www    a folder
//	pc:C:\Data         a folder of Windows, through its share C$
//	web-01://nas/data  a share on the network of the device; with localhost, one of the device itself
package address

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// Source is a folder of a device, or a share that it can reach.
type Source struct {
	Device string // a name or an id
	Kind   string // remote.KindSFTP or KindSMB
	Host   string // "" is the device itself
	Port   int    // 0 is the usual one
	Share  string
	Path   string // SFTP: absolute, or "" for the home folder; SMB: inside of the share
}

var disk = regexp.MustCompile(`^([A-Za-z]):(?:[\\/](.*))?$`)

// Parse reads a source. The first colon ends the name of the device.
func Parse(s string) (*Source, error) {
	device, where, ok := strings.Cut(s, ":")
	if !ok || device == "" {
		return nil, fmt.Errorf("%q isn't DEVICE:FOLDER, such as web-01:/var/www, pc:C:\\Data or web-01://nas/projects", s)
	}
	src := &Source{Device: device, Kind: remote.KindSFTP}
	if strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return nil, errors.New("a device or folder can't have control characters in its name")
	}
	if m := disk.FindStringSubmatch(where); m != nil {
		src.Kind, src.Share = remote.KindSMB, strings.ToUpper(m[1])+"$"
		return src, src.sub(m[2])
	}
	if strings.HasPrefix(where, "//") || strings.HasPrefix(where, `\\`) {
		return src, src.network(strings.ReplaceAll(where, `\`, "/")[2:])
	}
	if where == "" || where == "~" || where == "~/" {
		return src, nil
	}
	if !strings.HasPrefix(where, "/") {
		return nil, fmt.Errorf("the folder must begin with a slash, as in %s:/var/www", device)
	}
	for strings.HasSuffix(where, "/") && where != "/" {
		where = strings.TrimSuffix(where, "/")
	}
	src.Path = where
	return src, nil
}

// sub takes a folder in a share.
func (s *Source) sub(path string) error {
	var parts []string
	for p := range strings.SplitSeq(strings.ReplaceAll(path, `\`, "/"), "/") {
		switch {
		case p == "":
			continue
		case p == "." || p == "..":
			return errors.New(`a folder in a share can't have "." or ".." in it`)
		case strings.ContainsAny(p, `<>:"|?*`):
			return fmt.Errorf("Windows has no folder named %q", p) //nolint:staticcheck // ST1005: a name
		}
		parts = append(parts, p)
	}
	s.Path = strings.Join(parts, "/")
	return nil
}

func (s *Source) network(address string) error {
	s.Kind = remote.KindSMB
	host, rest, _ := strings.Cut(address, "/")
	share, path, _ := strings.Cut(strings.TrimLeft(rest, "/"), "/")
	port := ""
	if strings.HasPrefix(host, "[") {
		end := strings.IndexByte(host, ']')
		if end < 0 || net.ParseIP(strings.Split(host[1:end], "%")[0]) == nil {
			return fmt.Errorf("%q isn't an address", host)
		}
		host, port = host[1:end], host[end+1:]
		if port != "" && port[0] != ':' {
			return fmt.Errorf("%q isn't a port", port)
		}
		port = strings.TrimPrefix(port, ":")
	} else if strings.Count(host, ":") == 1 {
		host, port, _ = strings.Cut(host, ":")
	} else if strings.Contains(host, ":") {
		return errors.New("an IPv6 address needs brackets, as in //[fd00::1]/share")
	}
	if host == "" || share == "" {
		return errors.New("a share needs a computer and a name, as in web-01://nas/projects")
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return fmt.Errorf("%q isn't a port", port)
		}
		if n != 445 {
			s.Port = int(n)
		}
	}
	if strings.ContainsAny(host, ` "<>|*?@#`) {
		return fmt.Errorf("%q isn't the name of a computer", host)
	}
	if strings.ContainsAny(share, `"[]:|<>+=;,*?`) || share == "." || share == ".." {
		return fmt.Errorf("%q isn't the name of a share", share)
	}
	s.Host, s.Share = host, share
	if OnDevice(host) {
		s.Host = ""
	}
	return s.sub(path)
}

// OnDevice tells whether a host means the device itself.
func OnDevice(host string) bool {
	switch strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")) {
	case "", "localhost", "127.0.0.1", "::1", "0.0.0.0":
		return true
	}
	return false
}

// String writes the source so that Parse reads it again.
func (s *Source) String() string {
	if s.Kind == remote.KindSFTP {
		return s.Device + ":" + s.Path
	}
	if s.Host == "" && s.Port == 0 && len(s.Share) == 2 && s.Share[1] == '$' {
		return s.Device + ":" + s.Share[:1] + `:\` + strings.ReplaceAll(s.Path, "/", `\`)
	}
	host := s.Host
	if host == "" {
		host = "localhost"
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if s.Port != 0 {
		host += ":" + strconv.Itoa(s.Port)
	}
	out := s.Device + "://" + host + "/" + s.Share
	if s.Path != "" {
		out += "/" + s.Path
	}
	return out
}
