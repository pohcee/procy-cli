package fakeserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"
)

// Shared is the organization's shared storage of the fake server (the routes /shared-storage...). A test changes it
// with API.Change.
type Shared struct {
	Enabled bool
	Name    string
	Place   string // "procy" or "location"
	Access  string // my_access: write, read or none
	Bucket  string
	Root    string
	Rules   []SharedRule
	Full    bool // Procy storage is over its limit
	// Old is a server before storage_full (procy-server 0.45.0): while Full, every token is read only, and the answer
	// has no storage_full.
	Old      bool
	Lifetime time.Duration // of tokens; default 15 minutes
	// Refuse answers POST /shared-storage/token with this status and code, such as 403 no_access.
	Refuse     int
	RefuseCode string
	Sessions   map[string]*SharedSession
	Tokens     int // that were made
	next       int
}

// SharedRule is a rule of a token's answer.
type SharedRule struct {
	Folder string `json:"folder"`
	Write  bool   `json:"write"`
}

// SharedSession is a drive of shared storage on a computer.
type SharedSession struct {
	ID       string `json:"id"`
	Computer string `json:"computer"`
	Mount    string `json:"mount"`
	ReadOnly bool   `json:"read_only"`
	// Capabilities are what the computer said it can do, such as storage_full.
	Capabilities []string `json:"capabilities"`
	Written      int64    `json:"bytes_written"`
	Read         int64    `json:"bytes_read"`
	Reports      int      `json:"-"` // heartbeats
	Ended        bool     `json:"-"` // an administrator disconnected it: 410
	Closed       bool     `json:"-"` // the computer closed it
}

// NewShared is shared storage that is on, where the person may change everything.
func NewShared(bucket, root string) *Shared {
	return &Shared{Enabled: true, Name: "Shared storage", Place: "location", Access: "write", Bucket: bucket, Root: root,
		Rules: []SharedRule{{Folder: "", Write: true}}, Sessions: map[string]*SharedSession{}}
}

// sharedRoutes adds the routes; without a.Shared they are missing, as on an older server.
func (a *API) sharedRoutes(handle func(path string, public bool, f func(w http.ResponseWriter, r *http.Request, org string)),
	answer func(w http.ResponseWriter, v any), refuse func(w http.ResponseWriter, status int, code, title string)) {
	missing := func(w http.ResponseWriter) { http.Error(w, "404 page not found", http.StatusNotFound) }
	handle("/shared-storage", false, func(w http.ResponseWriter, _ *http.Request, _ string) {
		sh := a.Shared
		if sh == nil {
			missing(w)
			return
		}
		answer(w, map[string]any{"enabled": sh.Enabled, "name": sh.Name, "place": sh.Place, "my_access": sh.Access})
	})
	handle("/shared-storage/sessions", false, func(w http.ResponseWriter, r *http.Request, _ string) {
		sh := a.Shared
		if sh == nil {
			missing(w)
			return
		}
		if r.Method != http.MethodPost {
			list := []*SharedSession{}
			for _, s := range sh.Sessions {
				list = append(list, s)
			}
			answer(w, list)
			return
		}
		var in SharedSession
		_ = json.NewDecoder(r.Body).Decode(&in)
		sh.next++
		in.ID = fmt.Sprintf("ss%d", sh.next)
		sh.Sessions[in.ID] = &in
		w.WriteHeader(http.StatusCreated)
		answer(w, map[string]string{"id": in.ID})
	})
	handle("/shared-storage/sessions/{id}", false, func(w http.ResponseWriter, r *http.Request, _ string) {
		sh := a.Shared
		if sh == nil {
			missing(w)
			return
		}
		s := sh.Sessions[r.PathValue("id")]
		switch {
		case s == nil:
			refuse(w, 404, "not_found", "no such session")
		case s.Ended:
			refuse(w, 410, "session_ended", "an administrator ended this session")
		case r.Method == http.MethodDelete:
			s.Closed = true
			w.WriteHeader(http.StatusNoContent)
		default:
			var in struct {
				Written int64 `json:"bytes_written"`
				Read    int64 `json:"bytes_read"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			s.Written, s.Read = in.Written, in.Read
			s.Reports++
			w.WriteHeader(http.StatusNoContent)
		}
	})
	handle("/shared-storage/token", false, func(w http.ResponseWriter, r *http.Request, _ string) {
		sh := a.Shared
		if sh == nil {
			missing(w)
			return
		}
		var in struct {
			Session  string `json:"session_id"`
			ReadOnly bool   `json:"read_only"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		s := sh.Sessions[in.Session]
		switch {
		case s == nil:
			refuse(w, 404, "not_found", "no such session")
			return
		case s.Ended:
			refuse(w, 410, "session_ended", "an administrator ended this session")
			return
		case sh.Refuse != 0:
			refuse(w, sh.Refuse, sh.RefuseCode, sh.RefuseCode)
			return
		}
		lifetime := sh.Lifetime
		if lifetime == 0 {
			lifetime = 15 * time.Minute
		}
		// while full, a session that refuses new data itself (storage_full) keeps write access, so that files can be deleted
		readOnly := in.ReadOnly || sh.Full && (sh.Old || !slices.Contains(s.Capabilities, "storage_full"))
		rules := []SharedRule{}
		for _, x := range sh.Rules {
			x.Write = x.Write && !readOnly
			rules = append(rules, x)
		}
		sh.Tokens++
		out := map[string]any{
			"bucket": sh.Bucket, "root": sh.Root, "token": fmt.Sprintf("shared-token-%d", sh.Tokens),
			"expires_at": time.Now().Add(lifetime).UTC().Format(time.RFC3339Nano), "rules": rules, "full": sh.Full,
		}
		if !sh.Old {
			out["storage_full"] = sh.Full
		}
		answer(w, out)
	})
}
