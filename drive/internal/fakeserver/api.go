package fakeserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// API is the part of the server that isn't about drives.
type API struct {
	mu sync.Mutex
	// Tokens are those that are good, with the organization each is for: bearer tokens, and "user:secret" of HTTP
	// basic (an API token, bound to one organization).
	Tokens      map[string]string
	Orgs        []map[string]string
	Devices     map[string][]map[string]string // by organization
	Credentials []map[string]any
	NoDrives    bool
	SSHKeys     bool     // the capability ssh_key_signing
	Login       []string // the codes to answer a login with, before it is approved
	Revoked     []string
	// Down answers every request of the API with this status, as a load balancer while the server restarts.
	Down int
	// MintFails answers the making of an organization's token with this status, as a server that restarts.
	MintFails int
	// Shared is the organization's shared storage; nil: the server has none (an older one).
	Shared *Shared
	// Operator is what the operator routes answer; nil: they are missing.
	Operator *Operator
	minted   int
}

// Change lets a test look at or change the API while it is used.
func (a *API) Change(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f()
}

// API adds the rest of the server: two organizations, with the devices nas and -rf in o1 and office-pc in o2.
func (s *Server) API() *API {
	a := &API{
		Tokens: map[string]string{"session": "o1"},
		Orgs:   []map[string]string{{"id": "o1", "name": "First"}, {"id": "o2", "name": "Second"}},
		Devices: map[string][]map[string]string{
			"o1": {{"id": "c1", "name": "nas"}, {"id": "c2", "name": "-rf"}, {"id": "t1", "name": "twin"}, {"id": "t2", "name": "twin"}},
			"o2": {{"id": "c9", "name": "office-pc"}},
		},
	}
	answer := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	refuse := func(w http.ResponseWriter, status int, code, title string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]string{"code": code, "title": title}}})
	}
	org := func(r *http.Request) string {
		if user, secret, ok := r.BasicAuth(); ok {
			return a.Tokens[user+":"+secret]
		}
		return a.Tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	}
	handle := func(path string, public bool, f func(w http.ResponseWriter, r *http.Request, org string)) {
		s.Mux.HandleFunc("/api/v1"+path, func(w http.ResponseWriter, r *http.Request) {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.Down != 0 {
				w.WriteHeader(a.Down)
				return
			}
			o := org(r)
			if o == "" && !public {
				refuse(w, 401, "", "unauthorized")
				return
			}
			f(w, r, o)
		})
	}
	s.Auth = func(r *http.Request) int {
		a.mu.Lock()
		defer a.mu.Unlock()
		if org(r) == "" {
			return 401
		}
		return 0
	}
	handle("/status", false, func(w http.ResponseWriter, _ *http.Request, _ string) {
		capabilities := map[string]bool{"drives": !a.NoDrives}
		if a.SSHKeys {
			capabilities["ssh_key_signing"] = true
		}
		answer(w, map[string]any{"capabilities": capabilities})
	})
	handle("/me", false, func(w http.ResponseWriter, _ *http.Request, _ string) {
		answer(w, map[string]string{"username": "user"})
	})
	handle("/me/organizations", false, func(w http.ResponseWriter, _ *http.Request, _ string) { answer(w, a.Orgs) })
	handle("/me/organization", false, func(w http.ResponseWriter, r *http.Request, o string) {
		if r.Method != http.MethodPost {
			answer(w, map[string]string{"id": o})
			return
		}
		if a.MintFails != 0 {
			w.WriteHeader(a.MintFails)
			return
		}
		var in struct{ Organization string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		a.minted++
		token := fmt.Sprintf("minted-%d", a.minted)
		a.Tokens[token] = in.Organization
		answer(w, map[string]string{"token": token})
	})
	handle("/clients", false, func(w http.ResponseWriter, r *http.Request, o string) {
		found := []map[string]string{}
		for _, d := range a.Devices[o] {
			if strings.EqualFold(d["name"], r.URL.Query().Get("filter[name]")) {
				found = append(found, d)
			}
		}
		answer(w, found)
	})
	handle("/clients/{id}", false, func(w http.ResponseWriter, r *http.Request, o string) {
		for _, d := range a.Devices[o] {
			if d["id"] == r.PathValue("id") {
				answer(w, d)
				return
			}
		}
		refuse(w, 404, "", "client not found")
	})
	handle("/clients/{id}/credentials", false, func(w http.ResponseWriter, _ *http.Request, _ string) { answer(w, a.Credentials) })
	handle("/cli-login", true, func(w http.ResponseWriter, _ *http.Request, _ string) {
		answer(w, map[string]any{
			"device_code": "device", "user_code": "ABCD-EFGH", "expires_in": 600, "interval": 1,
			"verification_uri": s.URL + "/cli", "verification_uri_complete": s.URL + "/cli?code=" + url.QueryEscape("ABCD-EFGH"),
		})
	})
	handle("/cli-login/token", true, func(w http.ResponseWriter, _ *http.Request, _ string) {
		if len(a.Login) > 0 {
			code := a.Login[0]
			a.Login = a.Login[1:]
			refuse(w, 400, code, code)
			return
		}
		a.Tokens["signed-in"] = "o1"
		answer(w, map[string]string{"token": "signed-in", "username": "user", "organization": "o1"})
	})
	handle("/logout", false, func(_ http.ResponseWriter, r *http.Request, _ string) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		a.Revoked = append(a.Revoked, token)
		delete(a.Tokens, token)
	})
	a.sharedRoutes(handle, answer, refuse)
	a.operatorRoutes(handle, answer, refuse)
	return a
}
