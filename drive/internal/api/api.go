// Package api asks the Procy server for what isn't part of a drive.
package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/netcfg"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// Server is a Procy server, with what authorizes us there.
type Server struct {
	Host   string
	Header http.Header // may be nil
	Client *http.Client
}

// Error is an answer that isn't 2xx.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e.Status == http.StatusLocked || e.Status == http.StatusTooManyRequests {
		return "the server refuses requests from here for a while, because of failed sign-ins or too many requests"
	}
	if e.Message != "" {
		return fmt.Sprintf("the server answered: %s (HTTP %d)", e.Message, e.Status)
	}
	return fmt.Sprintf("the server answered HTTP %d", e.Status)
}

// Status returns the HTTP status of an Error, or 0.
func Status(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// Local tells whether a host is a server for tests on this computer, such as "http://127.0.0.1:3000". Only there the
// connection may be without TLS.
func Local(host string) bool {
	u, err := url.Parse(host)
	return err == nil && u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost")
}

// CheckHost checks the name of a server.
func CheckHost(host string) error {
	if Local(host) {
		return nil
	}
	if u, err := url.Parse("https://" + host); err != nil || u.Host != host || host == "" || u.User != nil {
		return fmt.Errorf("%q isn't the name of a server, such as procy.example.com", host)
	}
	return nil
}

// Root returns the address of the API.
func Root(host string) string {
	if Local(host) {
		return strings.TrimSuffix(host, "/") + "/api/v1"
	}
	return "https://" + host + "/api/v1"
}

// Socket returns the address for drives.
func Socket(host string) string {
	return "ws" + strings.TrimPrefix(Root(host), "http") + "/ws/remote-sessions"
}

const (
	maxAnswer = 32 << 20
	tries     = 4
)

// Get asks for something, again if the network fails for a moment. The answer's "data" goes into out.
func (s *Server) Get(ctx context.Context, path string, out any) error {
	var err error
	for try, wait := 1, 500*time.Millisecond; ; try, wait = try+1, wait*2 {
		err = s.Do(ctx, http.MethodGet, path, nil, out)
		status := Status(err)
		if err == nil || try == tries || ctx.Err() != nil || status != 0 && status != 408 && status < 500 || status == 501 {
			return err
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Do sends one request.
func (s *Server) Do(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, Root(s.Host)+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	for k, v := range s.Header {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", "procy-cli")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := s.Client
	if client == nil {
		if client, err = netcfg.Client(); err != nil { // it follows no redirect, which could lead our secrets elsewhere
			return err
		}
	}
	res, err := client.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // without the address, which may be long
		}
		var pe *netcfg.ProxyError
		var ce *netcfg.CertError
		if errors.As(err, &pe) || errors.As(err, &ce) {
			return err // they say what it is
		}
		return fmt.Errorf("can't reach %s: %w", s.Host, err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err = io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if err != nil {
		return fmt.Errorf("can't reach %s: %w", s.Host, err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return errorOf(res.StatusCode, b)
	}
	if out == nil {
		return nil
	}
	var answer struct {
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(b, &answer) == nil && len(answer.Data) > 0 {
		b = answer.Data
	}
	if json.Unmarshal(b, out) != nil {
		return fmt.Errorf("%s answered something that isn't from a Procy server", s.Host)
	}
	return nil
}

func errorOf(status int, b []byte) error {
	e := &Error{Status: status}
	var answer struct {
		Errors []struct{ Code, Title, Detail string } `json:"errors"`
	}
	if json.Unmarshal(b, &answer) == nil && len(answer.Errors) > 0 {
		x := answer.Errors[0]
		e.Code, e.Message = x.Code, x.Title
		if e.Message == "" {
			e.Message = x.Detail
		}
	}
	if e.Message == "" {
		var old struct {
			Error json.RawMessage `json:"error"`
		}
		var text string
		var fields struct{ Code, Text string }
		_ = json.Unmarshal(b, &old)
		if json.Unmarshal(old.Error, &text) == nil {
			e.Code, e.Message = cmp.Or(e.Code, text), text
		} else if json.Unmarshal(old.Error, &fields) == nil {
			e.Code, e.Message = cmp.Or(e.Code, fields.Code), fields.Text
		}
	}
	e.Message = remote.Plain(e.Message)
	return e
}

// Device is a client of the server.
type Device struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Devices returns those with a name, or the one with this id.
func (s *Server) Devices(ctx context.Context, name string) ([]Device, error) {
	var found []Device
	if err := s.Get(ctx, "/clients?filter%5Bname%5D="+url.QueryEscape(name), &found); err != nil {
		return nil, err
	}
	same := found[:0]
	for _, d := range found { // the filter knows * and ignores the case
		if d.Name == name {
			same = append(same, d)
		}
	}
	if len(same) > 0 {
		return same, nil
	}
	var one Device
	err := s.Get(ctx, "/clients/"+url.PathEscape(name), &one)
	switch {
	case err == nil && one.ID != "":
		return []Device{one}, nil
	case err == nil, Status(err) == 404, Status(err) == 400, Status(err) == 403:
		// 403: a device of the organization that the person may not see, which is none to them
		return nil, nil
	}
	return nil, err
}

// Credential is a saved sign-in, without its secret.
type Credential struct {
	ID            int64  `json:"id"`
	Type          string `json:"type"`
	Username      string `json:"username"`
	Domain        string `json:"domain"`
	Label         string `json:"label"`
	SecretKind    string `json:"secret_kind"`
	HasPassphrase bool   `json:"has_passphrase"`
	Default       bool   `json:"default"`
	Settings      struct {
		Host  string `json:"host"`
		Port  int    `json:"port"`
		Share string `json:"share"`
	} `json:"settings"`
}

// Account returns the name as people write it: DOMAIN\user.
func (c *Credential) Account() string {
	if c.Domain != "" {
		return c.Domain + `\` + c.Username
	}
	return c.Username
}

// Credentials returns those that are saved for a device.
func (s *Server) Credentials(ctx context.Context, device string) (all []Credential, err error) {
	err = s.Get(ctx, "/clients/"+url.PathEscape(device)+"/credentials", &all)
	return all, err
}

// ErrNoDrives is for servers that are too old.
var ErrNoDrives = errors.New("this Procy server has no drives yet; it has to be updated")

// CheckDrives asks whether the server has drives.
func (s *Server) CheckDrives(ctx context.Context) error {
	var st struct {
		Capabilities struct {
			Drives bool `json:"drives"`
		} `json:"capabilities"`
	}
	if err := s.Get(ctx, "/status", &st); err != nil {
		return err
	}
	if !st.Capabilities.Drives {
		return ErrNoDrives
	}
	return nil
}
