package auth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/secret"
)

func stored(t *testing.T) (path string, read func() map[string]any) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := sessionFile()
	require.NoError(t, err)
	return path, func() map[string]any {
		b, err := secret.Read(path)
		require.NoError(t, err)
		v := map[string]any{}
		require.NoError(t, json.Unmarshal(b, &v))
		return v
	}
}

// A change keeps all that it isn't about, also inside the organizations' tokens and what isn't as expected.
func TestChangeKeepsTheRest(t *testing.T) {
	path, read := stored(t)
	const before = `{"version":7,"host":"h","username":5,"token":"t","expires":"99","new":{"a":[1]},` +
		`"organizations":[{"id":"o1","name":null,"role":"x"}],"org_tokens":{"a":{"token":"1","expires":5,"x":true},"b":{"token":"2","expires":"soon"}}}`
	require.NoError(t, secret.Write(path, []byte(before)))
	require.NoError(t, Change(func(s *Session) {
		require.Equal(t, int64(99), s.Expires)
		require.Equal(t, Token{Token: "2"}, s.Tokens["b"])
		s.Tokens["c"] = Token{Token: "3", Expires: 6}
		s.Default = "o1"
	}))
	var want map[string]any
	require.NoError(t, json.Unmarshal([]byte(before), &want))
	want["default_organization"] = "o1"
	want["org_tokens"].(map[string]any)["c"] = map[string]any{"token": "3", "expires": 6.0}
	require.Equal(t, want, read())

	// An empty list isn't the same as none
	require.NoError(t, Change(func(s *Session) { s.Orgs = []Org{} }))
	require.Equal(t, []any{}, read()["organizations"])
	s, err := Load()
	require.NoError(t, err)
	require.NotNil(t, s.Orgs)
}

func TestFolderIsClosed(t *testing.T) {
	path, _ := stored(t)
	if os.PathSeparator != '/' {
		t.Skip("no modes")
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	_, err := SaveSession(&Session{Host: "h", Token: "t"})
	require.NoError(t, err)
	st, err := os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), st.Mode().Perm())
}

// A command that hangs with the lock doesn't stop the others.
func TestLockedByAnother(t *testing.T) {
	path, _ := stored(t)
	_, err := SaveSession(&Session{Host: "h", Token: "t"})
	require.NoError(t, err)
	lock := filepath.Join(filepath.Dir(path), ".session.lock")
	unlock, err := secret.Lock(lock, true)
	require.NoError(t, err)
	oldTime, oldWarn := lockTime, warn
	t.Cleanup(func() { lockTime, warn = oldTime, oldWarn })
	var said []string
	warn = func(text string) { said = append(said, text) }

	lockTime = 50 * time.Millisecond
	require.NoError(t, Change(func(s *Session) { s.Default = "o2" }))
	require.Equal(t, []string{"could not lock " + lock + "; going on without the lock."}, said)

	lockTime = time.Minute
	time.AfterFunc(50*time.Millisecond, unlock)
	require.NoError(t, Change(func(s *Session) { s.Default += "x" }))
	require.Len(t, said, 1)
	s, err := Load()
	require.NoError(t, err)
	require.Equal(t, "o2x", s.Default)
}
