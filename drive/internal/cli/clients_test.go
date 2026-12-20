package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/people"
)

// The table is that of procy-clients.sh for the same answer (test/fixtures/clients.json; test/run.sh checks the Bash
// one).
func TestClients(t *testing.T) {
	setup(t)
	fixture, err := os.ReadFile(filepath.Join("..", "..", "..", "test", "fixtures", "clients.json"))
	require.NoError(t, err)
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RequestURI()+" "+r.Header.Get("Authorization"))
		if r.URL.Path != "/api/v1/clients" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(fixture)
	}))
	defer srv.Close()
	t.Setenv("PROCY_HOST", srv.URL)
	t.Setenv("PROCY_CREDENTIALS", "user:secret")

	require.Equal(t, strings.Join([]string{
		"CLIENT_NAME  CLIENT_ID  STATUS   HOSTNAME  TUNNELS",
		"dev1         c1         online   dev1.lan  0",
		"dev2         c2         offline  dev2.lan  0",
	}, "\n")+"\n", ok(t, "clients"))
	require.Equal(t, strings.TrimRight(string(fixture), "\n")+"\n", ok(t, "clients", "--json"))
	ok(t, "clients", "--", "-x")
	require.Contains(t, asked[len(asked)-1], "/api/v1/clients?filter%5Bname%5D=-x Basic ")
	require.Contains(t, ok(t, "clients", "--help"), "Usage: procy clients")
}

func TestClientStatus(t *testing.T) {
	for in, want := range map[string]string{
		`{"connection_state":"connected"}`: "online", `{"connection_state":"disconnected"}`: "offline",
		`{"connected":false}`: "offline", `{"online":true}`: "online", `{"disconnected_at":null}`: "online",
		`{"disconnected_at":"2026-01-01"}`: "offline", `{}`: "online", `{"state":"Active"}`: "online",
		`{"connection_state":""}`: "offline", `{"connection_state":false,"state":null,"status":"up"}`: "online",
	} {
		c, err := people.ParseJSON([]byte(in))
		require.NoError(t, err)
		require.Equal(t, want, status(c), in)
	}
}
