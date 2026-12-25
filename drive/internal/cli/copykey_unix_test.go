//go:build !windows

package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/people"
	"github.com/pohcee/procy-cli/drive/internal/sshkeys"
)

func newPublicKey(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
}

// The script adds each key once, after a last line without its line break, and only in ~/.ssh/authorized_keys.
func TestAddKeysScript(t *testing.T) {
	home := t.TempDir()
	one, two := newPublicKey(t), newPublicKey(t)
	run := func(in string) string {
		t.Helper()
		cmd := exec.Command("sh", "-c", addKeysScript) //nolint:gosec // G204: the script under test
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader(in)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	require.Equal(t, "+\n", run(one+" procy:laptop\n"))
	info, err := os.Stat(filepath.Join(home, ".ssh"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	file := filepath.Join(home, ".ssh", "authorized_keys")
	info, err = os.Stat(file)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// a line someone added without a line break, and the same key with another comment: there already
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("ssh-rsa AAAAold old@host")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, "=\n+\n", run(one+" procy:other\n"+two+" procy:work\n"))
	b, err := os.ReadFile(file) //nolint:gosec // G304: the test's own
	require.NoError(t, err)
	require.Equal(t, one+" procy:laptop\nssh-rsa AAAAold old@host\n"+two+" procy:work\n", string(b))
}

func TestAuthorizedLine(t *testing.T) {
	public := newPublicKey(t)
	line, err := authorizedLine(sshkeys.Key{Name: "my laptop; rm -rf /", PublicKey: public + " jo@laptop"})
	require.NoError(t, err)
	require.Equal(t, public+" procy:my-laptop-rm-rf", line)
}

// fakeCopySSH stands in for ssh: the try of the keys (BatchMode) is refused with the ways in FAKE_METHODS, or
// accepted with FAKE_ACCEPT; else it keeps its input and says that it added the key.
const fakeCopySSH = `#!/bin/sh
[ "$1" = -G ] && exit 0
for a in "$@"; do printf '%s\n' "$a"; done >>"$FAKE_DIR/args"
echo -- >>"$FAKE_DIR/args"
case " $* " in
*BatchMode=yes*)
    echo probe >>"$FAKE_DIR/calls"
    [ -n "$FAKE_ACCEPT" ] && exit 0
    echo "ubuntu@procy-c1: Permission denied ($FAKE_METHODS)." >&2
    exit 255 ;;
esac
echo copy >>"$FAKE_DIR/calls"
cat >"$FAKE_DIR/stdin"
echo +
`

func TestOfferCopy(t *testing.T) {
	public := newPublicKey(t)
	setup := func(t *testing.T, answer string) (*app, *sshVia, string, *strings.Builder) {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ssh"), []byte(fakeCopySSH), 0o755)) //nolint:gosec // G306: a program
		t.Setenv("PATH", dir+":/usr/bin:/bin")
		t.Setenv("FAKE_DIR", dir)
		t.Setenv("FAKE_METHODS", "publickey,password")
		t.Setenv("FAKE_ACCEPT", "")
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		var errs strings.Builder
		a := &app{name: "procy", out: &errs, err: &errs, terminal: func() (*os.File, func(), error) {
			r, w, err := os.Pipe()
			if err != nil {
				return nil, nil, err
			}
			_, _ = w.WriteString(answer)
			_ = w.Close()
			return r, func() { _ = r.Close() }, nil
		}}
		v := &sshVia{user: "ubuntu", host: "procy-c1", proxy: "loud", quietProxy: "quiet", id: "c1",
			login: &people.Login{Host: "https://procy.example"},
			keys:  &keyAgent{list: []sshkeys.Key{{Name: "laptop", PublicKey: public}}, running: &sshkeys.Running{Socket: "/tmp/agent"}}}
		return a, v, dir, &errs
	}
	calls := func(dir string) string {
		b, _ := os.ReadFile(filepath.Join(dir, "calls")) //nolint:gosec // G304: the test's own
		return strings.TrimSpace(string(b))
	}
	ctx := context.Background()

	t.Run("yes adds the key, once", func(t *testing.T) {
		a, v, dir, errs := setup(t, "\n")
		a.offerCopy(ctx, "nas", v, os.Environ(), false)
		require.Equal(t, "probe\ncopy", calls(dir))
		require.Contains(t, errs.String(), `ubuntu on nas doesn't accept your SSH key "laptop" stored in Procy, so it asks for a password.`)
		require.Contains(t, errs.String(), `Added your SSH key "laptop" stored in Procy for ubuntu on nas`)
		require.Equal(t, public+" procy:laptop\n", fileOf(t, filepath.Join(dir, "stdin"))+"\n")
		args := fileOf(t, filepath.Join(dir, "args"))
		require.Contains(t, args, "ProxyCommand=quiet\n")
		require.NotContains(t, args, "ProxyCommand=loud")
		require.Contains(t, args, "IdentityAgent=/tmp/agent\n")
		require.Contains(t, args, "ubuntu@procy-c1\n"+addKeysScript+"\n")
		require.Equal(t, keysAccepted, loadKeyMemory()["https://procy.example c1 ubuntu"])

		errs.Reset()
		a.offerCopy(ctx, "nas", v, os.Environ(), false)
		require.Equal(t, "probe\ncopy", calls(dir), "not tried again")
		require.Empty(t, errs.String())
	})

	t.Run("no is remembered", func(t *testing.T) {
		a, v, dir, errs := setup(t, "n\n")
		a.offerCopy(ctx, "nas", v, os.Environ(), false)
		require.Equal(t, "probe", calls(dir))
		require.Contains(t, errs.String(), "Not added; procy ssh --copy-key nas adds it later.")
		require.Equal(t, keysDeclined, loadKeyMemory()["https://procy.example c1 ubuntu"])
		errs.Reset()
		a.offerCopy(ctx, "nas", v, os.Environ(), false)
		require.Equal(t, "probe", calls(dir), "not asked again")
		require.Empty(t, errs.String())
	})

	t.Run("a key that is accepted: nothing asked", func(t *testing.T) {
		a, v, dir, errs := setup(t, "y\n")
		t.Setenv("FAKE_ACCEPT", "1")
		a.offerCopy(ctx, "nas", v, os.Environ(), false)
		require.Equal(t, "probe", calls(dir))
		require.Empty(t, errs.String())
		require.Equal(t, keysAccepted, loadKeyMemory()["https://procy.example c1 ubuntu"])
	})

	t.Run("no password to add them with: nothing asked", func(t *testing.T) {
		a, v, dir, errs := setup(t, "y\n")
		t.Setenv("FAKE_METHODS", "publickey")
		a.offerCopy(ctx, "nas", v, os.Environ(), false)
		require.Equal(t, "probe", calls(dir))
		require.Empty(t, errs.String())
		require.Empty(t, loadKeyMemory())
	})

	t.Run("no terminal: no", func(t *testing.T) {
		a, v, dir, _ := setup(t, "")
		a.terminal = nil
		a.offerCopy(ctx, "nas", v, os.Environ(), false)
		require.Equal(t, "probe", calls(dir))
	})

	t.Run("no stored keys: nothing tried", func(t *testing.T) {
		a, v, dir, _ := setup(t, "y\n")
		v.keys = nil
		a.offerCopy(ctx, "nas", v, os.Environ(), false)
		require.Empty(t, calls(dir))
	})
}

// procy ssh --copy-key adds the keys through a quiet connection, without trying them first.
func TestSSHCopyKey(t *testing.T) {
	public := newPublicKey(t)
	k := &storedKeys{}
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv(envSSHKeys, "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, start := reachedWith(t, map[string]string{"self": fakeSelf, "ssh": fakeCopySSH}, func(s *fakeserver.Server, api *fakeserver.API) {
		api.Change(func() { api.SSHKeys = true })
		k.serve(s, nil, public)
	})
	cmd, out := start("ssh", "--copy-key", "nas")
	require.NoError(t, cmd.Wait(), out.String())
	require.Contains(t, out.String(), `Added your SSH key "laptop" stored in Procy for ubuntu on nas`)
	require.Equal(t, "copy", fileOf(t, filepath.Join(dir, "calls")))
	require.Equal(t, public+" procy:laptop", fileOf(t, filepath.Join(dir, "stdin")))
	require.Contains(t, fileOf(t, filepath.Join(dir, "args")), " connect --quiet --stdio --scheme ssh -- 'c1' 22\n")
	require.Equal(t, keysAccepted, loadKeyMemory()[firstKey(t)])
}

func firstKey(t *testing.T) string {
	t.Helper()
	for k := range loadKeyMemory() {
		return k
	}
	t.Fatal("nothing remembered")
	return ""
}
