package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/connect"
)

const directTestKey = "11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo"

func TestDirect(t *testing.T) {
	s, _ := setup(t)
	signIn(t, s)
	setting := map[string]any{"keys": []any{}, "origins": []any{}}
	puts := 0
	status := http.StatusOK
	s.Mux.HandleFunc("/api/v1/organization/direct", func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"errors":[{"title":"at most 4 keys"}]}`))
			return
		}
		if r.Method == http.MethodPut {
			puts++
			setting = map[string]any{}
			_ = json.NewDecoder(r.Body).Decode(&setting)
		}
		out := map[string]any{"path": "/api/v1/direct/o1/connect"}
		for k, v := range setting {
			out[k] = v
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": out})
	})

	require.Contains(t, ok(t, "direct"), "No web application is set up")
	require.Contains(t, ok(t, "direct", "key", "add", "2026-12", directTestKey), "Key 2026-12 is accepted")
	require.Contains(t, ok(t, "direct"), "Without a page no browser can connect")
	require.Contains(t, ok(t, "direct", "page", "add", "https://App.example.com:443/start?x=1"), "Pages of https://app.example.com may ask.")
	require.Equal(t, map[string]any{"keys": []any{map[string]any{"id": "2026-12", "key": directTestKey}}, "origins": []any{"https://app.example.com"}}, setting)
	out := ok(t, "direct", "show")
	require.Contains(t, out, "Pages send their offers to "+s.URL+"/api/v1/direct/o1/connect\n")
	require.Contains(t, out, "2026-12  "+directTestKey)
	require.Contains(t, ok(t, "direct", "--json"), `"path": "/api/v1/direct/o1/connect"`)

	require.Equal(t, 2, puts)
	require.Contains(t, ok(t, "direct", "key", "add", "2026-12", directTestKey), "there already")
	require.Contains(t, ok(t, "direct", "page", "add", "https://app.example.com"), "there already")
	fails(t, "another key 2026-12", "direct", "key", "add", "2026-12", "O2onvM62pC1io6jQKm8Nc2UyFXcd4kOmOsBIoYtZ2ik")
	fails(t, "no key nope", "direct", "key", "remove", "nope")
	fails(t, "aren't in the list", "direct", "page", "remove", "https://other.example.com")
	require.Equal(t, 2, puts, "nothing was sent for these")

	ok(t, "direct", "key", "remove", "2026-12")
	ok(t, "direct", "page", "remove", "https://app.example.com/")
	require.Equal(t, map[string]any{"keys": []any{}, "origins": []any{}}, setting)

	require.Contains(t, ok(t, "direct", "path", "direct-first"), "Connections of procy: directly when the networks allow it")
	require.Equal(t, "direct_first", setting["procy_path"])
	require.Contains(t, ok(t, "direct"), "Connections of procy: directly when")
	require.Contains(t, ok(t, "direct", "path", "direct-first"), "there already")
	fails(t, "use relay, direct-first or direct", "direct", "path", "fast")

	fails(t, "Unknown command", "direct", "frob")
	fails(t, "isn't the address of a page", "direct", "page", "add", "app.example.com")
	status = http.StatusForbidden
	fails(t, "Only administrators", "direct")
	status = http.StatusBadRequest
	fails(t, "at most 4 keys", "direct")
}

func TestDirectWithAnOlderServer(t *testing.T) {
	s, _ := setup(t)
	signIn(t, s)
	fails(t, "has no direct connections", "direct")
}

func TestPublicKey(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(text), 0o600))
		return p
	}
	good := write("public.pem", "-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEA11qYAYKxCrfVS/7TyWQHOg7hcvPapiMlrwIaaPcHURo=\n-----END PUBLIC KEY-----\n")
	for _, typed := range []string{directTestKey, "11qYAYKxCrfVS/7TyWQHOg7hcvPapiMlrwIaaPcHURo=", good} {
		k, err := publicKey(typed)
		require.NoError(t, err)
		require.Equal(t, directTestKey, k)
	}
	private := write("private.pem", "-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VwBCIEIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n-----END PRIVATE KEY-----\n")
	for typed, why := range map[string]string{private: "is a private key", write("other.pem", "x"): "isn't an Ed25519 public key", "abc": "neither"} {
		_, err := publicKey(typed)
		require.ErrorContains(t, err, why)
	}
}

func TestDirectDevices(t *testing.T) {
	s, api := setup(t)
	signIn(t, s)
	s.Connect(api)
	device := map[string]any{"client_id": "p1", "client_name": "erp-gateway", "tunnel": nil, "forwarded": nil,
		"check": map[string]any{"result": "unavailable", "reason": "not_set_up"}, "state": nil}
	answer := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	s.Mux.HandleFunc("GET /api/v1/clients/p1/direct", func(w http.ResponseWriter, _ *http.Request) { answer(w, device) })
	s.Mux.HandleFunc("GET /api/v1/direct-tunnels", func(w http.ResponseWriter, _ *http.Request) {
		if device["tunnel"] == nil {
			answer(w, []any{})
			return
		}
		answer(w, []any{device})
	})
	s.Mux.HandleFunc("PUT /api/v1/clients/p1/direct", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		for k, v := range in {
			device[k] = v
		}
		answer(w, device)
	})
	check := map[string]any{"result": "ready", "checked_at": "2026-12-31T00:00:00Z"}
	s.Mux.HandleFunc("POST /api/v1/clients/p1/direct/check", func(w http.ResponseWriter, _ *http.Request) { answer(w, check) })

	require.Contains(t, ok(t, "direct", "devices"), "No device has a tunnel")
	require.Contains(t, ok(t, "direct", "device", "erp-gateway"), "no tunnel")
	fails(t, "has no tunnel for web pages", "direct", "tunnel", "erp-gateway", "on")
	out := ok(t, "direct", "tunnel", "erp-gateway", "8090", "--name", "Files", "--group", "files")
	require.Contains(t, out, "reach 127.0.0.1:8090 on erp-gateway")
	require.Contains(t, out, "make sure that it is the right port")
	require.Equal(t, map[string]any{"name": "Files", "target": "127.0.0.1:8090", "enabled": true, "program_group": "files", "path": "direct_first"}, device["tunnel"])
	ok(t, "direct", "tunnel", "erp-gateway", "[::1]:9000")
	require.Equal(t, map[string]any{"name": "Files", "target": "[::1]:9000", "enabled": true, "program_group": "files", "path": "direct_first"}, device["tunnel"], "the rest stays")
	ok(t, "direct", "tunnel", "erp-gateway", "off")
	require.Contains(t, ok(t, "direct", "devices"), "[::1]:9000  off")
	fails(t, "isn't a port", "direct", "tunnel", "erp-gateway", "abc")

	ok(t, "direct", "port", "erp-gateway", "47000:3478", "203.0.113.10")
	require.Equal(t, map[string]any{"udp_port": 47000., "outside_port": 3478., "outside_addresses": []any{"203.0.113.10"}}, device["forwarded"])
	require.Contains(t, ok(t, "direct", "device", "erp-gateway"), "UDP 47000, outside 3478 of 203.0.113.10")
	fails(t, "isn't a UDP port", "direct", "port", "erp-gateway", "70000")
	ok(t, "direct", "port", "erp-gateway", "remove")
	require.Nil(t, device["forwarded"])

	require.Contains(t, ok(t, "direct", "check", "erp-gateway"), "Ready: most browsers can connect.")
	check = map[string]any{"result": "unavailable", "reason": "device_udp"}
	out, status := procy("direct", "check", "erp-gateway")
	require.Equal(t, 1, status)
	require.Contains(t, out, "blocks UDP")
	ok(t, "direct", "tunnel", "erp-gateway", "remove")
	require.Nil(t, device["tunnel"])
}

// --path is for every connection of the command, also of the programs that it starts.
func TestPathOption(t *testing.T) {
	_, c, port := connectServer(t)
	useSession(t)
	t.Setenv(connect.EnvPath, "")
	at := strconv.Itoa(port)
	_, errs, status := procyIn(strings.NewReader("x"), "--path", "direct", "connect", "--stdio", "erp-gateway", at)
	require.Equal(t, connect.ExitNoDirect, status, errs)
	require.Contains(t, errs, "This Procy server can't introduce direct connections yet.")
	require.Equal(t, "direct", os.Getenv(connect.EnvPath))
	require.Empty(t, c.Queries, "nothing was opened")
	_, errs, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "--path=direct-first", "erp-gateway", at)
	require.Equal(t, 0, status, errs)
	_, errs, status = procyIn(strings.NewReader("x"), "connect", "--stdio", "--path=fast", "erp-gateway", at)
	require.NotEqual(t, 0, status)
	require.Contains(t, errs, "use relay, direct-first or direct")
}
