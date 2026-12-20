package auth_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/secret"
)

func setup(t *testing.T) (*fakeserver.Server, *fakeserver.API, string) {
	for _, name := range []string{"CREDENTIALS", "TOKEN", "PROFILE", "ORG", "HOST", "HOST_ARG"} {
		t.Setenv("PROCY_"+name, "")
		t.Setenv("RPORT_"+name, "")
	}
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	s := fakeserver.New(t)
	return s, s.API(), filepath.Join(dir, "procy")
}

func signIn(t *testing.T, host string) {
	_, err := auth.SaveSession(&auth.Session{
		Version: 1, Host: host, Username: "user", Token: "session", Org: "o1", Default: "o1", Expires: time.Now().Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
}

func TestWhatCountsFirst(t *testing.T) {
	s, _, dir := setup(t)
	resolve := func(c auth.Choice) *auth.Auth {
		a, err := auth.Resolve(t.Context(), c)
		require.NoError(t, err)
		return a
	}
	_, err := auth.Resolve(t.Context(), auth.Choice{})
	require.ErrorContains(t, err, "procy login")

	signIn(t, s.URL)
	require.Equal(t, &auth.Auth{Host: s.URL, From: auth.FromSession, Org: "o1"}, resolve(auth.Choice{}))
	require.Equal(t, "o2", resolve(auth.Choice{Org: "second"}).Org)
	_, err = auth.Resolve(t.Context(), auth.Choice{Org: "third"})
	require.ErrorContains(t, err, "third")
	_, err = auth.Resolve(t.Context(), auth.Choice{Host: "other.example.com"})
	require.ErrorContains(t, err, "procy login --host other.example.com")

	require.NoError(t, secret.Write(filepath.Join(dir, "credentials"), []byte("# mine\n[a]\nhost = one.example.com\ncredentials=u:p=w\n\n[b]\ncredentials=x\n")))
	a := resolve(auth.Choice{Profile: "a"})
	require.Equal(t, "one.example.com", a.Host)
	h, err := a.Header(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Basic dTpwPXc=", h.Get("Authorization"))
	b, err := json.Marshal(a)
	require.NoError(t, err)
	require.NotContains(t, string(b), "p=w")
	_, err = auth.Resolve(t.Context(), auth.Choice{Profile: "b"})
	require.ErrorContains(t, err, "PROCY_HOST")
	_, err = auth.Resolve(t.Context(), auth.Choice{Profile: "c"})
	require.ErrorContains(t, err, `"c"`)
	_, err = auth.Resolve(t.Context(), auth.Choice{Profile: "a", Org: "o1"})
	require.ErrorContains(t, err, "--org")

	t.Setenv("PROCY_HOST", "two.example.com")
	t.Setenv("PROCY_TOKEN", "tok")
	h, err = resolve(auth.Choice{Profile: "a"}).Header(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Bearer tok", h.Get("Authorization"))
	t.Setenv("RPORT_CREDENTIALS", "old:one")
	a = resolve(auth.Choice{})
	require.Equal(t, auth.FromCredentials, a.From)
	b, err = json.Marshal(a)
	require.NoError(t, err)
	require.NotContains(t, string(b), "old:one")
}

// A token for another organization is made once, and again when the server doesn't take it any more.
func TestOtherOrganization(t *testing.T) {
	s, api, dir := setup(t)
	signIn(t, s.URL)
	a, err := auth.Resolve(t.Context(), auth.Choice{Org: "o2"})
	require.NoError(t, err)
	for range 2 {
		h, err := a.Header(t.Context())
		require.NoError(t, err)
		require.Equal(t, "Bearer minted-1", h.Get("Authorization"))
	}
	require.True(t, a.Refused())
	require.False(t, a.Refused())
	h, err := a.Header(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Bearer minted-2", h.Get("Authorization"))

	st, err := os.Stat(filepath.Join(dir, "session.json"))
	require.NoError(t, err)
	if st.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Errorf("others can read the session: %s", st.Mode())
	}

	api.Change(func() { delete(api.Tokens, "session") })
	require.True(t, a.Refused())
	_, err = a.Header(t.Context())
	require.ErrorIs(t, err, auth.ErrSignedOut)
}

func TestEndOfSession(t *testing.T) {
	s, _, dir := setup(t)
	signIn(t, s.URL)
	// What another version wrote stays.
	path := filepath.Join(dir, "session.json")
	b, err := secret.Read(path)
	require.NoError(t, err)
	require.NoError(t, secret.Write(path, []byte(strings.Replace(string(b), "{", `{"new_field":[1],`, 1))))
	session, err := auth.ReadSession()
	require.NoError(t, err)
	_, err = session.FetchOrgs(t.Context())
	require.NoError(t, err)
	b, err = secret.Read(path)
	require.NoError(t, err)
	require.Contains(t, string(b), `"new_field":[1]`)
	require.Contains(t, string(b), "Second")

	a, err := auth.Resolve(t.Context(), auth.Choice{Org: "Second"})
	require.NoError(t, err)
	_, err = a.Header(t.Context())
	require.NoError(t, err)
	old, err := auth.DropSession()
	require.NoError(t, err)
	require.Equal(t, []string{"session", "minted-1"}, old.AllTokens(), "what a logout revokes (TestLogoutRevokesAll)")
	old, err = auth.DropSession()
	require.NoError(t, err)
	require.Nil(t, old)

	_, err = auth.SaveSession(&auth.Session{Host: s.URL, Token: "x", Expires: time.Now().Unix()})
	require.NoError(t, err)
	_, err = auth.ReadSession()
	if !errors.Is(err, auth.ErrSignedOut) {
		t.Error(err)
	}
}

// A secret that was read from a file may end with its line break.
func TestLineBreaksOfSecrets(t *testing.T) {
	setup(t)
	t.Setenv("PROCY_HOST", "two.example.com")
	header := func() (string, error) {
		a, err := auth.Resolve(t.Context(), auth.Choice{})
		if err != nil {
			return "", err
		}
		h, err := a.Header(t.Context())
		return h.Get("Authorization"), err
	}
	t.Setenv("PROCY_TOKEN", "tok\r\n")
	h, err := header()
	require.NoError(t, err)
	require.Equal(t, "Bearer tok", h)
	t.Setenv("PROCY_TOKEN", "to\nk")
	_, err = header()
	require.ErrorContains(t, err, "PROCY_TOKEN has a line break")
	require.NotContains(t, err.Error(), "to\nk")
	t.Setenv("PROCY_TOKEN", "")
	t.Setenv("PROCY_CREDENTIALS", "u:p=w\n")
	h, err = header()
	require.NoError(t, err)
	require.Equal(t, "Basic dTpwPXc=", h)
}
