// Package sshkeys offers the SSH keys stored on a person's Procy account to the OpenSSH client of this computer, through
// an ssh-agent of this program: the server signs with them, and their private keys never leave it.
package sshkeys

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"golang.org/x/crypto/ssh"

	"github.com/pohcee/procy-cli/drive/internal/people"
)

// Capability is the one of GET /status for servers that sign with stored keys.
const Capability = "ssh_key_signing"

// The error codes of the signing endpoint.
const (
	CodePassphraseNeeded = "passphrase_needed"
	CodeWrongPassphrase  = "wrong_passphrase"
)

// Key is an SSH key stored on the person's account. Only those with CLI may be offered by this program.
type Key struct {
	ID            int    `json:"id"`
	Name          string `json:"name"`
	PublicKey     string `json:"public_key"`
	Fingerprint   string `json:"fingerprint"`
	HasPassphrase bool   `json:"has_passphrase"`
	Default       bool   `json:"default"`
	Username      string `json:"username"`
	CLI           bool   `json:"cli"`

	pub ssh.PublicKey
}

// Error is an answer of the server that isn't 2xx.
type Error struct {
	Status int
	Code   string
	Text   string
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("HTTP %d (%s) - %s", e.Status, e.Code, e.Text)
	}
	return fmt.Sprintf("HTTP %d - %s", e.Status, e.Text)
}

// Code is the error code of an answer of the server, or "".
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// Server is the API of the server for stored keys, with a sign-in.
type Server struct {
	Login *people.Login
}

func (s Server) do(ctx context.Context, method, endpoint string, body any) (*people.Answer, error) {
	r := s.Login.Request(method, endpoint)
	r.Body = body
	r.Tries = 1
	a, err := r.Do(ctx)
	if err != nil {
		return nil, people.CantReach(s.Login.Host, err)
	}
	if !a.OK() {
		return nil, &Error{Status: a.Status, Code: a.ErrorCode(), Text: a.ErrorText()}
	}
	return a, nil
}

// CanSign tells whether the server signs with stored keys.
func (s Server) CanSign(ctx context.Context) (bool, error) {
	a, err := s.do(ctx, http.MethodGet, "/status", nil)
	if err != nil {
		return false, err
	}
	var st struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	if err := a.Data(&st); err != nil {
		return false, fmt.Errorf("unexpected answer for /status: %w", err)
	}
	return st.Capabilities[Capability] == true, nil
}

// Keys are the stored keys that this program may offer, the default one first. Those whose public key can't be read
// are left out, and returned apart.
func (s Server) Keys(ctx context.Context) (keys []Key, bad []Key, err error) {
	a, err := s.do(ctx, http.MethodGet, "/me/ssh-keys", nil)
	if err != nil {
		return nil, nil, err
	}
	var all []Key
	if err := a.Data(&all); err != nil {
		return nil, nil, fmt.Errorf("unexpected answer for /me/ssh-keys: %w", err)
	}
	var first, rest []Key
	for _, k := range all {
		if !k.CLI {
			continue
		}
		k.Name = people.Printable(k.Name)
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(k.PublicKey))
		if err != nil {
			bad = append(bad, k)
			continue
		}
		k.pub = pub
		if k.Default {
			first = append(first, k)
		} else {
			rest = append(rest, k)
		}
	}
	return append(first, rest...), bad, nil
}

// Sign asks the server for the signature of data with a stored key, for SSH to a device.
func (s Server) Sign(ctx context.Context, k Key, device string, data []byte, flags uint32, passphrase string) (*ssh.Signature, error) {
	// the target of procy connect for SSH (sshProxyCommand): the server checks access to that service
	body := map[string]any{"client_id": device, "host": "127.0.0.1", "port": 22, "data": base64.StdEncoding.EncodeToString(data), "flags": flags}
	if passphrase != "" {
		body["passphrase"] = passphrase
	}
	endpoint := "/me/ssh-keys/" + url.PathEscape(strconv.Itoa(k.ID)) + "/sign"
	a, err := s.do(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, err
	}
	var sig struct {
		Format string `json:"format"`
		Blob   string `json:"blob"`
	}
	if err := a.Data(&sig); err != nil || sig.Format == "" || sig.Blob == "" {
		return nil, fmt.Errorf("unexpected answer for %s", endpoint)
	}
	blob, err := base64.StdEncoding.DecodeString(sig.Blob)
	if err != nil {
		return nil, fmt.Errorf("unexpected answer for %s: %w", endpoint, err)
	}
	return &ssh.Signature{Format: sig.Format, Blob: blob}, nil
}
