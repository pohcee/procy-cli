package sshkeys

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/pohcee/procy-cli/drive/internal/people"
)

// privates are the private keys of newSigner, by public key.
var privates sync.Map

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	s, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	privates.Store(string(s.PublicKey().Marshal()), priv)
	return s
}

func authorized(s ssh.Signer, comment string) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey()))) + " " + comment
}

// fake is a server with stored keys, which signs with them.
type fake struct {
	mu         sync.Mutex
	signers    map[int]ssh.Signer
	passphrase map[int]string
	keys       []map[string]any
	canSign    bool
	signed     []map[string]any // the bodies of the requests to sign
	refuse     map[int][2]any   // status and code
}

func (f *fake) serve(t *testing.T) *people.Login {
	t.Helper()
	mux := http.NewServeMux()
	answer := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	fail := func(w http.ResponseWriter, status int, code string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]string{"code": code, "title": code}}})
	}
	mux.HandleFunc("GET /api/v1/status", func(w http.ResponseWriter, _ *http.Request) {
		caps := map[string]bool{"drives": true}
		if f.canSign {
			caps[Capability] = true
		}
		answer(w, map[string]any{"capabilities": caps})
	})
	mux.HandleFunc("GET /api/v1/me/ssh-keys", func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer session", r.Header.Get("Authorization"))
		answer(w, f.keys)
	})
	mux.HandleFunc("POST /api/v1/me/ssh-keys/{id}/sign", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		f.signed = append(f.signed, body)
		var id int
		for i := range f.signers {
			if r.PathValue("id") == strconv.Itoa(i) {
				id = i
			}
		}
		if no, ok := f.refuse[id]; ok {
			fail(w, no[0].(int), no[1].(string))
			return
		}
		signer := f.signers[id]
		if signer == nil {
			fail(w, 404, "not_found")
			return
		}
		if want := f.passphrase[id]; want != "" {
			switch got, _ := body["passphrase"].(string); got {
			case "":
				fail(w, 400, CodePassphraseNeeded)
				return
			case want:
			default:
				fail(w, 400, CodeWrongPassphrase)
				return
			}
		}
		data, err := base64.StdEncoding.DecodeString(body["data"].(string))
		require.NoError(t, err)
		sig, err := signer.Sign(rand.Reader, data)
		require.NoError(t, err)
		answer(w, map[string]string{"format": sig.Format, "blob": base64.StdEncoding.EncodeToString(sig.Blob)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &people.Login{Host: srv.URL, Kind: people.Bearer, Secret: "session"}
}

func TestKeys(t *testing.T) {
	a, b, c := newSigner(t), newSigner(t), newSigner(t)
	f := &fake{keys: []map[string]any{
		{"id": 1, "name": "laptop", "public_key": authorized(a, "x"), "cli": true},
		{"id": 2, "name": "web only", "public_key": authorized(b, "y"), "cli": false},
		{"id": 3, "name": "work\x1b[31m", "public_key": authorized(c, "z"), "cli": true, "default": true, "has_passphrase": true, "username": "jo"},
		{"id": 4, "name": "broken", "public_key": "ssh-ed25519 nope", "cli": true},
	}}
	s := Server{Login: f.serve(t)}
	keys, bad, err := s.Keys(t.Context())
	require.NoError(t, err)
	require.Len(t, keys, 2)
	require.Equal(t, 3, keys[0].ID, "the default key first")
	require.Equal(t, "work[31m", keys[0].Name, "no control characters")
	require.True(t, keys[0].HasPassphrase)
	require.Equal(t, "jo", keys[0].Username)
	require.Equal(t, 1, keys[1].ID)
	require.Len(t, bad, 1)
	require.Equal(t, "broken", bad[0].Name)

	can, err := s.CanSign(t.Context())
	require.NoError(t, err)
	require.False(t, can, "an old server")
	f.canSign = true
	can, err = s.CanSign(t.Context())
	require.NoError(t, err)
	require.True(t, can)
}

// setupAgent is an agent with the stored keys of f, and a keyring as the person's own agent, served on a socket.
func setupAgent(t *testing.T, f *fake, upstream agent.ExtendedAgent, prompt func(string) (string, error)) (agent.ExtendedAgent, *Agent) {
	t.Helper()
	s := Server{Login: f.serve(t)}
	keys, _, err := s.Keys(t.Context())
	require.NoError(t, err)
	ag := &Agent{
		Keys: keys, Upstream: upstream, Prompt: prompt, Log: t.Logf,
		SignWith: func(ctx context.Context, k Key, data []byte, flags uint32, passphrase string) (*ssh.Signature, error) {
			return s.Sign(ctx, k, "c1", data, flags, passphrase)
		},
	}
	r, err := Listen(ag)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	if runtime.GOOS != "windows" { // Windows has no unix permission bits
		st, err := os.Stat(filepath.Dir(r.Socket))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o700), st.Mode().Perm())
		st, err = os.Stat(r.Socket)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	}
	conn, err := net.Dial("unix", r.Socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return agent.NewClient(conn), ag
}

func TestAgentListsAndSigns(t *testing.T) {
	stored, mine, both := newSigner(t), newSigner(t), newSigner(t)
	f := &fake{
		signers: map[int]ssh.Signer{1: stored, 2: both},
		keys: []map[string]any{
			{"id": 1, "name": "laptop", "public_key": authorized(stored, "x"), "cli": true, "fingerprint": "SHA256:x"},
			{"id": 2, "name": "both", "public_key": authorized(both, "y"), "cli": true, "default": true},
		},
	}
	ring := agent.NewKeyring().(agent.ExtendedAgent)
	for _, s := range []ssh.Signer{mine, both} {
		require.NoError(t, ring.Add(agent.AddedKey{PrivateKey: privateOf(t, s), Comment: "mine"}))
	}
	client, _ := setupAgent(t, f, ring, nil)

	list, err := client.List()
	require.NoError(t, err)
	require.Len(t, list, 3, "the person's own copy of a stored key isn't listed twice")
	require.Equal(t, "both (Procy)", list[0].Comment)
	require.Equal(t, "laptop (Procy)", list[1].Comment)
	require.Equal(t, mine.PublicKey().Marshal(), list[2].Blob)
	require.Equal(t, "mine", list[2].Comment)

	data := []byte("session id and userauth request")
	sig, err := client.SignWithFlags(stored.PublicKey(), data, agent.SignatureFlagRsaSha256)
	require.NoError(t, err)
	require.NoError(t, stored.PublicKey().Verify(data, sig))
	require.Len(t, f.signed, 1)
	require.Equal(t, "c1", f.signed[0]["client_id"])
	require.Equal(t, base64.StdEncoding.EncodeToString(data), f.signed[0]["data"])
	require.InDelta(t, float64(agent.SignatureFlagRsaSha256), f.signed[0]["flags"], 0)
	require.NotContains(t, f.signed[0], "passphrase")

	for _, s := range []ssh.Signer{mine, both} {
		sig, err = client.Sign(s.PublicKey(), data)
		require.NoError(t, err)
		require.NoError(t, s.PublicKey().Verify(data, sig))
	}
	require.Len(t, f.signed, 1, "the person's own keys are signed with by their agent")

	_, err = client.Sign(newSigner(t).PublicKey(), data)
	require.Error(t, err)
	require.Error(t, client.Add(agent.AddedKey{PrivateKey: privateOf(t, mine)}))
	require.Error(t, client.RemoveAll())
	require.Error(t, client.Lock([]byte("x")))
}

func TestAgentWithoutUpstream(t *testing.T) {
	stored := newSigner(t)
	f := &fake{signers: map[int]ssh.Signer{1: stored}, keys: []map[string]any{{"id": 1, "name": "k", "public_key": authorized(stored, ""), "cli": true}}}
	client, _ := setupAgent(t, f, brokenAgent{}, nil)
	list, err := client.List()
	require.NoError(t, err)
	require.Len(t, list, 1, "an agent that fails is left out")
	_, err = client.Sign(stored.PublicKey(), []byte("x"))
	require.NoError(t, err)
}

func TestPassphrase(t *testing.T) {
	stored := newSigner(t)
	newFake := func() *fake {
		return &fake{
			signers: map[int]ssh.Signer{1: stored}, passphrase: map[int]string{1: "right"},
			keys: []map[string]any{{"id": 1, "name": "laptop", "public_key": authorized(stored, ""), "cli": true, "has_passphrase": true}},
		}
	}
	data := []byte("x")

	t.Run("asked until right, then kept", func(t *testing.T) {
		var asked []string
		answers := []string{"wrong", "also wrong", "right"}
		f := newFake()
		client, _ := setupAgent(t, f, nil, func(q string) (string, error) {
			asked = append(asked, q)
			a := answers[0]
			answers = answers[1:]
			return a, nil
		})
		sig, err := client.Sign(stored.PublicKey(), data)
		require.NoError(t, err)
		require.NoError(t, stored.PublicKey().Verify(data, sig))
		require.Equal(t, []string{
			`Passphrase of SSH key "laptop" (stored in Procy): `,
			`Wrong passphrase, try again. Passphrase of SSH key "laptop" (stored in Procy): `,
			`Wrong passphrase, try again. Passphrase of SSH key "laptop" (stored in Procy): `,
		}, asked)
		require.Len(t, f.signed, 3, "asked before the first request")
		_, err = client.Sign(stored.PublicKey(), data)
		require.NoError(t, err)
		require.Len(t, asked, 3, "kept in memory")
		require.Equal(t, "right", f.signed[3]["passphrase"])
	})

	t.Run("three tries", func(t *testing.T) {
		f := newFake()
		tries := 0
		client, _ := setupAgent(t, f, nil, func(string) (string, error) { tries++; return "wrong", nil })
		_, err := client.Sign(stored.PublicKey(), data)
		require.Error(t, err)
		require.Equal(t, MaxPassphraseTries, tries)
		require.Len(t, f.signed, MaxPassphraseTries)
	})

	t.Run("no terminal", func(t *testing.T) {
		f := newFake()
		client, _ := setupAgent(t, f, nil, func(string) (string, error) { return "", errors.New("no terminal") })
		_, err := client.Sign(stored.PublicKey(), data)
		require.Error(t, err)
		require.Empty(t, f.signed, "nothing is asked of the server")
	})

	t.Run("a key without one that now has one", func(t *testing.T) {
		f := newFake()
		f.keys[0]["has_passphrase"] = false
		asked := 0
		client, _ := setupAgent(t, f, nil, func(string) (string, error) { asked++; return "right", nil })
		_, err := client.Sign(stored.PublicKey(), data)
		require.NoError(t, err)
		require.Equal(t, 1, asked)
		require.Len(t, f.signed, 2)
	})
}

func TestSignErrors(t *testing.T) {
	stored := newSigner(t)
	f := &fake{
		signers: map[int]ssh.Signer{1: stored}, refuse: map[int][2]any{1: {403, "ssh_key_not_for_cli"}},
		keys: []map[string]any{{"id": 1, "name": "k", "public_key": authorized(stored, ""), "cli": true}},
	}
	asked := false
	_, ag := setupAgent(t, f, nil, func(string) (string, error) { asked = true; return "", nil })
	_, err := ag.Sign(stored.PublicKey(), []byte("x"))
	require.Error(t, err)
	require.Equal(t, "ssh_key_not_for_cli", Code(err))
	var e *Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, 403, e.Status)
	require.False(t, asked)

	f.refuse[1] = [2]any{429, "rate_limited"}
	_, err = ag.Sign(stored.PublicKey(), []byte("x"))
	require.ErrorAs(t, err, &e)
	require.Equal(t, 429, e.Status)

	// a signature that isn't one of the key
	delete(f.refuse, 1)
	f.signers[1] = newSigner(t)
	_, err = ag.Sign(stored.PublicKey(), []byte("x"))
	require.ErrorContains(t, err, "signature from Procy is wrong")
}

func TestListenCleansUp(t *testing.T) {
	r, err := Listen(&Agent{})
	require.NoError(t, err)
	dir := filepath.Dir(r.Socket)
	r.Close()
	require.NoDirExists(t, dir)
}

// privateOf is the private key of a signer made by newSigner.
func privateOf(t *testing.T, s ssh.Signer) any {
	t.Helper()
	k, ok := privates.Load(string(s.PublicKey().Marshal()))
	require.True(t, ok)
	return k
}

type brokenAgent struct{ agent.ExtendedAgent }

func (brokenAgent) List() ([]*agent.Key, error) { return nil, errors.New("gone") }
