package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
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

	require.Contains(t, ok(t, "direct"), "No application is set up")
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
