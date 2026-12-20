package auth

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/secret"
)

// Session is what procy login stored. The Bash commands use the same file, so it is read as they read it: a field that
// isn't what it should be counts as missing.
type Session struct {
	Version   int
	Host      string
	Username  string
	Token     string
	Org       string // the id of the organization that Token is for
	Expires   int64  // epoch seconds; 0 if it isn't a number
	ExpiresAt string // as the server sent it
	Default   string // the id of the default organization
	Orgs      []Org  // nil if they were never asked for
	Tokens    map[string]Token

	// What was read: all fields, also those of a newer version, and how write would have written the known ones.
	rest, read map[string]json.RawMessage
}

// Org is an organization of the user.
type Org struct {
	ID   string
	Name string
}

// Token is one for an organization.
type Token struct {
	Token   string
	Expires int64
}

// text is a JSON string, or "".
func text(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

var epoch = regexp.MustCompile(`^[0-9]{1,15}$`)

// number is a plain number, or 0.
func number(raw json.RawMessage) int64 {
	if !epoch.Match(raw) {
		return 0
	}
	n, _ := strconv.ParseInt(string(raw), 10, 64)
	return n
}

type orgJSON struct {
	ID   *string `json:"id"`
	Name *string `json:"name"`
}

// UnmarshalJSON reads an organization; a missing field is "".
func (o *Org) UnmarshalJSON(b []byte) error {
	var v orgJSON
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*o = Org{}
	if v.ID != nil {
		o.ID = *v.ID
	}
	if v.Name != nil {
		o.Name = *v.Name
	}
	return nil
}

// MarshalJSON writes null for what is missing, as the Bash commands do.
func (o Org) MarshalJSON() ([]byte, error) {
	var v orgJSON
	if o.ID != "" {
		v.ID = &o.ID
	}
	if o.Name != "" {
		v.Name = &o.Name
	}
	return json.Marshal(v)
}

func parseSession(b []byte) (*Session, error) {
	s := &Session{}
	if err := json.Unmarshal(b, &s.rest); err != nil {
		return nil, err
	}
	if s.rest == nil {
		return nil, errors.New("no session")
	}
	s.Version = int(number(s.rest["version"]))
	s.Host, s.Username, s.Token = text(s.rest["host"]), text(s.rest["username"]), text(s.rest["token"])
	s.Org, s.Default = text(s.rest["organization"]), text(s.rest["default_organization"])
	s.ExpiresAt = text(s.rest["expires_at"])
	// the Bash commands take a number in a string too
	s.Expires = number([]byte(cmp.Or(text(s.rest["expires"]), string(s.rest["expires"]))))
	_ = json.Unmarshal(s.rest["organizations"], &s.Orgs)
	var tokens map[string]json.RawMessage
	if json.Unmarshal(s.rest["org_tokens"], &tokens) == nil && tokens != nil {
		s.Tokens = map[string]Token{}
		for org, raw := range tokens {
			s.Tokens[org] = parseToken(raw)
		}
	}
	s.read = s.fields(nil)
	return s, nil
}

func parseToken(raw json.RawMessage) Token {
	var t struct{ Token, Expires json.RawMessage }
	_ = json.Unmarshal(raw, &t)
	return Token{Token: text(t.Token), Expires: number(t.Expires)}
}

// fields are the known fields as they are written. A token that didn't change stays as it was in old.
func (s *Session) fields(old map[string]json.RawMessage) map[string]json.RawMessage {
	set := func(v any) json.RawMessage {
		b, _ := json.Marshal(v)
		return b
	}
	tokens := map[string]json.RawMessage{}
	for org, t := range s.Tokens {
		if raw, ok := old[org]; ok && parseToken(raw) == t {
			tokens[org] = raw
			continue
		}
		tokens[org] = set(map[string]any{"token": t.Token, "expires": t.Expires})
	}
	all := map[string]json.RawMessage{
		"version": set(s.Version), "host": set(s.Host), "username": set(s.Username), "token": set(s.Token), "organization": set(s.Org),
		"expires": set(s.Expires), "expires_at": set(s.ExpiresAt), "default_organization": set(s.Default), "org_tokens": set(tokens),
	}
	if s.Orgs != nil {
		all["organizations"] = set(s.Orgs)
	}
	return all
}

func (s *Session) write() error {
	all := maps.Clone(s.rest)
	if all == nil {
		all = map[string]json.RawMessage{}
	}
	var old map[string]json.RawMessage
	_ = json.Unmarshal(s.rest["org_tokens"], &old)
	plain, kept := s.fields(nil), s.fields(old)
	for name, v := range kept {
		// What didn't change stays as it was written.
		if before, ok := s.read[name]; !ok || !bytes.Equal(before, plain[name]) {
			all[name] = v
		}
	}
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	path, err := sessionFile()
	if err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(filepath.Dir(path), 0o700) //nolint:gosec // G302: a folder
	}
	return secret.Write(path, append(b, '\n'))
}

func sessionFile() (string, error) {
	dir, err := ConfigDir()
	return filepath.Join(dir, "session.json"), err
}

// SessionTime returns when the session was last changed, to notice a new sign-in.
func SessionTime() time.Time {
	path, _ := sessionFile()
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// UnreadableError is for a session file that isn't one.
type UnreadableError struct{ Path string }

func (e *UnreadableError) Error() string {
	return e.Path + " can't be read: run procy login again"
}

// Stored returns what is in the session file, also if it has no token or host, or the session is over.
func Stored() (*Session, error) {
	path, err := sessionFile()
	if err != nil {
		return nil, err
	}
	b, err := secret.Read(path)
	if err != nil {
		return nil, err
	}
	s, err := parseSession(b)
	if err != nil {
		return nil, &UnreadableError{Path: path}
	}
	return s, nil
}

// Load returns the stored session, also if it is over.
func Load() (*Session, error) {
	s, err := Stored()
	if errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("you aren't signed in: run procy login")
	}
	if err == nil && (s.Token == "" || s.Host == "") {
		path, _ := sessionFile()
		return nil, &UnreadableError{Path: path}
	}
	return s, err
}

// LastHost returns the server of the stored session, also if it is over.
func LastHost() string {
	s, err := Load()
	if err != nil {
		return ""
	}
	return s.Host
}

// ReadSession returns the stored session if it isn't over.
func ReadSession() (*Session, error) {
	s, err := Load()
	if err == nil && s.Expires <= time.Now().Unix()+60 {
		return nil, ErrSignedOut
	}
	return s, err
}

// For the tests.
var (
	lockTime = 10 * time.Second
	warn     = func(text string) { _, _ = fmt.Fprintln(os.Stderr, "procy: warning: "+text) }
)

// locked runs do while no other command changes the session. Like the Bash commands it goes on without the lock after
// 10 seconds: a program that hangs doesn't lock the others out.
func locked(do func() error) error {
	dir, err := ConfigDir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, ".session.lock")
	for until := time.Now().Add(lockTime); ; time.Sleep(20 * time.Millisecond) {
		unlock, err := secret.Lock(path, false)
		if err != nil {
			return err
		}
		if unlock != nil {
			defer unlock()
			return do()
		}
		if time.Now().After(until) {
			warn(fmt.Sprintf("could not lock %s; going on without the lock.", path))
			return do()
		}
	}
}

// Change reads the session, changes and writes it, while no other command can.
func Change(do func(*Session)) error {
	return locked(func() error {
		s, err := Load()
		if err != nil {
			return err
		}
		do(s)
		return s.write()
	})
}

// SaveSession replaces the session, and returns the one that was there.
func SaveSession(s *Session) (old *Session, err error) {
	err = locked(func() error {
		old, _ = Load()
		return s.write()
	})
	return old, err
}

// DropSession deletes the session, and returns it.
func DropSession() (old *Session, err error) {
	err = locked(func() error {
		path, err := sessionFile()
		if err != nil {
			return err
		}
		old, _ = Load()
		if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
	return old, err
}

// AllTokens are the tokens of a session: its own first, then those of the organizations.
func (s *Session) AllTokens() []string {
	var all []string
	if s.Token != "" {
		all = append(all, s.Token)
	}
	for _, org := range slices.Sorted(maps.Keys(s.Tokens)) {
		if t := s.Tokens[org].Token; t != "" {
			all = append(all, t)
		}
	}
	return all
}
