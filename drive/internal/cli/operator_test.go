package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

func operatorSetup(t *testing.T) *fakeserver.API {
	s, api := setup(t)
	signIn(t, s)
	api.Change(func() {
		api.Orgs = append(api.Orgs, map[string]string{"id": "_system", "name": "_system"})
		api.Operator = fakeserver.NewOperator()
	})
	return api
}

func TestOperatorOrgShow(t *testing.T) {
	api := operatorSetup(t)
	api.Change(func() {
		api.Operator.Features["o2"] = []map[string]any{
			{"key": "procy_storage", "enabled": true, "operator_controlled": true, "settings": map[string]any{"limit_bytes": 50000000000}, "request": nil},
			{"key": "desktop_recordings", "enabled": false, "operator_controlled": true, "settings": map[string]any{},
				"request": map[string]any{"id": "r1", "status": "open", "message": "for audits", "created_at": "2026-12-20T10:00:00Z", "created_by": "admin@example.com"}},
		}
	})
	out := ok(t, "operator", "org", "show", "second")
	require.Contains(t, out, "Second (o2)")
	require.Contains(t, out, "procy-storage       on     50 GB  -")
	require.Contains(t, out, "desktop-recordings  off    -      open by admin@example.com on 2026-12-20: for audits")
	require.Contains(t, ok(t, "operator", "org", "show", "o2", "--json"), `"key": "procy_storage"`)
	fails(t, "There is no organization nope", "operator", "org", "show", "nope")
}

func TestOperatorSetLimit(t *testing.T) {
	api := operatorSetup(t)
	require.Contains(t, ok(t, "operator", "org", "set", "First", "procy-storage", "on", "--limit", "50GB"),
		"procy-storage is on for First, with a limit of 50 GB.")
	require.Contains(t, ok(t, "operator", "org", "set", "o1", "desktop-recordings", "off"), "desktop-recordings is off for First.")
	require.Contains(t, ok(t, "operator", "org", "set", "o1", "procy-storage", "off"), "deleted in 30 days")
	fails(t, "--limit is for", "operator", "org", "set", "o1", "desktop-recordings", "on", "--limit", "5GB")
	fails(t, "isn't a size", "operator", "org", "set", "o1", "procy-storage", "on", "--limit", "big")
	fails(t, "Unknown feature", "operator", "org", "set", "o1", "frob", "on")
	fails(t, "on|off", "operator", "org", "set", "o1", "procy-storage", "maybe")
	var sent []string
	api.Change(func() { sent = api.Operator.Sent })
	require.Equal(t, []string{
		`PUT /api/v1/operator/organizations/o1/features/procy_storage {"enabled":true,"limit_bytes":50000000000}`,
		`PUT /api/v1/operator/organizations/o1/features/desktop_recordings {"enabled":false}`,
		`PUT /api/v1/operator/organizations/o1/features/procy_storage {"enabled":false}`,
	}, sent)
}

func TestOperatorRequests(t *testing.T) {
	api := operatorSetup(t)
	out, status := procy("operator", "requests")
	require.Equal(t, 0, status)
	require.Contains(t, out, "No open requests.")
	api.Change(func() {
		api.Operator.Requests = []map[string]any{{"id": "r1", "organization_id": "o2", "organization_name": "Second", "feature": "procy_storage",
			"status": "open", "message": "no cloud account", "created_at": "2026-12-20T10:00:00Z", "created_by": "admin@example.com"}}
	})
	out = ok(t, "operator", "requests")
	require.Contains(t, out, "r1  Second        procy-storage  2026-12-20  admin@example.com  no cloud account")
	require.Contains(t, ok(t, "operator", "requests", "--decline", "r1", "--answer", "not yet"), "Request r1 is declined")
	var sent []string
	api.Change(func() { sent = api.Operator.Sent })
	require.Equal(t, []string{`POST /api/v1/operator/feature-requests/r1/decline {"answer":"not yet"}`}, sent)
	fails(t, "no such request", "operator", "requests", "--decline", "r9", "--answer", "x")
	fails(t, "--answer goes with --decline", "operator", "requests", "--answer", "x")
}

func TestOperatorNotOperator(t *testing.T) {
	api := operatorSetup(t)
	api.Change(func() { api.Operator.Admin = false })
	fails(t, "Only Procy's operators", "operator", "org", "show", "o1")
	api.Change(func() { api.Orgs = api.Orgs[:2] }) // not a member of _system at all
	fails(t, "Only Procy's operators", "operator", "requests")
	api.Change(func() {
		api.Operator = nil
		api.Orgs = append(api.Orgs, map[string]string{"id": "_system", "name": "_system"})
	})
	fails(t, "needs a newer Procy server", "operator", "requests")
	require.Contains(t, ok(t, "help", "operator"), "desktop-recordings on|off")
	require.True(t, strings.Contains(ok(t, "help"), "operator org show"))
}

// An operator signed in with procy login: the session is the organization _system's.
func TestOperatorSessionInSystem(t *testing.T) {
	s, api := setup(t)
	_, err := auth.SaveSession(&auth.Session{Host: s.URL, Token: "operator-session", Username: "op", Org: "_system", Default: "_system",
		Expires: time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	api.Change(func() {
		api.Tokens["operator-session"] = "_system"
		api.Orgs = []map[string]string{{"id": "_system", "name": "_system"}}
		api.Operator = fakeserver.NewOperator()
	})
	require.Contains(t, ok(t, "operator", "requests"), "No open requests.")
	t.Setenv("PROCY_ORG", "First") // the operator API is _system's whatever organization is chosen
	require.Contains(t, ok(t, "operator", "requests"), "No open requests.")
}

// An API token of an operator (made in _system) is bound to _system: PROCY_CREDENTIALS, PROCY_TOKEN and a profile
// work, without a session.
func TestOperatorAPIToken(t *testing.T) {
	s, api := setup(t)
	api.Change(func() {
		api.Tokens["op:secret"] = "_system" // HTTP basic
		api.Tokens["op-bearer"] = "_system"
		api.Tokens["user:secret"] = "o1"
		api.Operator = fakeserver.NewOperator()
	})
	t.Setenv("PROCY_HOST", s.URL)
	t.Setenv("PROCY_CREDENTIALS", "op:secret")
	require.Contains(t, ok(t, "operator", "requests"), "No open requests.")
	require.Contains(t, ok(t, "operator", "org", "set", "o1", "desktop-recordings", "off"), "desktop-recordings is off for First.")

	// a token of another organization isn't an operator's
	t.Setenv("PROCY_CREDENTIALS", "user:secret")
	fails(t, "Only Procy's operators", "operator", "requests")
	fails(t, "Only Procy's operators", "operator", "org", "show", "o1")
	// PROCY_ORG with an API token is refused, as for every command
	t.Setenv("PROCY_CREDENTIALS", "op:secret")
	t.Setenv("PROCY_ORG", "o1")
	fails(t, "needs a session", "operator", "requests")
	t.Setenv("PROCY_ORG", "")

	t.Setenv("PROCY_CREDENTIALS", "")
	t.Setenv("PROCY_TOKEN", "op-bearer")
	require.Contains(t, ok(t, "operator", "requests"), "No open requests.")
}
