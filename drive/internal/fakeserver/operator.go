package fakeserver

import (
	"encoding/json"
	"net/http"
)

// Operator is the operator API of the fake server (/operator/...), which only the organization _system reaches. A test
// changes it with API.Change.
type Operator struct {
	Orgs     []map[string]any            // id, name
	Features map[string][]map[string]any // by organization id
	Requests []map[string]any            // id, organization_id, feature, status, message, created_at, created_by
	// Admin is false for a member of _system who isn't one of its administrators: 403.
	Admin bool
	Sent  []string // "PUT /operator/... {body}" and "POST ..."
}

// NewOperator is an operator API with the organizations of the fake server.
func NewOperator() *Operator {
	return &Operator{
		Orgs:     []map[string]any{{"id": "o1", "name": "First"}, {"id": "o2", "name": "Second"}},
		Features: map[string][]map[string]any{},
		Admin:    true,
	}
}

func (a *API) operatorRoutes(handle func(path string, public bool, f func(w http.ResponseWriter, r *http.Request, org string)),
	answer func(w http.ResponseWriter, v any), refuse func(w http.ResponseWriter, status int, code, title string)) {
	route := func(path string, f func(w http.ResponseWriter, r *http.Request, op *Operator)) {
		handle("/operator"+path, false, func(w http.ResponseWriter, r *http.Request, org string) {
			op := a.Operator
			switch {
			case op == nil:
				http.Error(w, "404 page not found", http.StatusNotFound)
			case org != "_system":
				refuse(w, 404, "", "not found")
			case !op.Admin:
				refuse(w, 403, "", "only platform operators (administrators of the system organization) may use the operator API")
			default:
				f(w, r, op)
			}
		})
	}
	sent := func(op *Operator, r *http.Request) {
		var body any
		_ = json.NewDecoder(r.Body).Decode(&body)
		b, _ := json.Marshal(body)
		op.Sent = append(op.Sent, r.Method+" "+r.URL.Path+" "+string(b))
	}
	route("/organizations", func(w http.ResponseWriter, _ *http.Request, op *Operator) { answer(w, op.Orgs) })
	route("/organizations/{id}/features", func(w http.ResponseWriter, r *http.Request, op *Operator) {
		list := op.Features[r.PathValue("id")]
		if list == nil {
			list = []map[string]any{}
		}
		answer(w, list)
	})
	route("/organizations/{id}/features/{key}", func(w http.ResponseWriter, r *http.Request, op *Operator) {
		sent(op, r)
		w.WriteHeader(http.StatusNoContent)
	})
	route("/feature-requests", func(w http.ResponseWriter, _ *http.Request, op *Operator) {
		list := op.Requests
		if list == nil {
			list = []map[string]any{}
		}
		answer(w, list)
	})
	route("/feature-requests/{id}/decline", func(w http.ResponseWriter, r *http.Request, op *Operator) {
		for _, x := range op.Requests {
			if x["id"] == r.PathValue("id") {
				sent(op, r)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		refuse(w, 404, "not_found", "no such request")
	})
}
