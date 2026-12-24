//go:build !windows

package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

// fakeKeysSSH stands in for ssh and scp: it lists the keys of the agent it is given (IdentityAgent), has it sign, and
// exits 7, or waits for a signal with FAKE_WAIT. ssh -G (the config) says nothing.
const fakeKeysSSH = `#!/bin/sh
[ "$1" = -G ] && exit 0
trap 'exit 42' TERM
trap 'exit 5' INT
for a in "$@"; do echo "$a"; done >"$FAKE_DIR/$(basename "$0").args"
sock=$(sed -n 's/^IdentityAgent=//p' "$FAKE_DIR/$(basename "$0").args")
if [ -n "$sock" ]; then
    SSH_AUTH_SOCK="$sock" ssh-add -L >"$FAKE_DIR/keys" 2>&1
    echo hello | SSH_AUTH_SOCK="$sock" ssh-keygen -q -Y sign -U -f "$FAKE_DIR/key.pub" -n test >"$FAKE_DIR/sig" 2>&1
fi
echo "$sock" >"$FAKE_DIR/sock"
echo $$ >"$FAKE_DIR/pid"
if [ -n "$FAKE_WAIT" ]; then while :; do /bin/sleep 0.05; done; fi
exit 7
`

type storedKeys struct {
	mu     sync.Mutex
	signed []map[string]any
}

// serve answers the server's routes of the stored keys: one for the CLI, one not; signatures with signer.
func (k *storedKeys) serve(s *fakeserver.Server, signer ssh.Signer, public string) {
	s.Mux.HandleFunc("GET /api/v1/me/ssh-keys", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":5,"name":"laptop","public_key":"` + public + ` jo@laptop","fingerprint":"SHA256:x","cli":true,"default":true},` +
			`{"id":6,"name":"web","public_key":"` + public + `","cli":false}]}`))
	})
	s.Mux.HandleFunc("POST /api/v1/me/ssh-keys/{id}/sign", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		k.mu.Lock()
		k.signed = append(k.signed, body)
		k.mu.Unlock()
		data, _ := base64.StdEncoding.DecodeString(body["data"].(string))
		sig, _ := signer.Sign(rand.Reader, data)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"format": sig.Format, "blob": base64.StdEncoding.EncodeToString(sig.Blob)}})
	})
}

func (k *storedKeys) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.signed)
}

// fakeKeysRepeatSSH is fakeSSH that also lists and signs with the agent it is given, per run in DIR/keys.N, sig.N
// and sock.N.
const fakeKeysRepeatSSH = `#!/bin/sh
[ "$1" = -G ] && exit 0
n=$(cat "$FAKE_DIR/runs" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" >"$FAKE_DIR/runs"
sock=
for a; do
    case "$a" in
        ProxyCommand=*) p="${a#ProxyCommand=}" ;;
        IdentityAgent=*) sock="${a#IdentityAgent=}" ;;
    esac
done
if [ -n "$sock" ]; then
    SSH_AUTH_SOCK="$sock" ssh-add -L >"$FAKE_DIR/keys.$n" 2>&1
    echo hello | SSH_AUTH_SOCK="$sock" ssh-keygen -q -Y sign -U -f "$FAKE_DIR/key.pub" -n test >"$FAKE_DIR/sig.$n" 2>&1
fi
echo "$sock" >"$FAKE_DIR/sock.$n"
p=$(printf '%s' "$p" | sed 's/%%/%/g')
sh -c "$p" </dev/null >"$FAKE_DIR/out.$n" 2>>"$FAKE_DIR/proxy.err" || exit 255
`

// A shell opened again, or a copy made again, after a lost connection still offers the stored keys: the same agent
// for every run, a signature from the server for each, and no agent left after the end.
func TestRepeatOffersStoredKeys(t *testing.T) {
	for _, p := range []string{"ssh-add", "ssh-keygen"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p + " isn't installed")
		}
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	for _, what := range []string{"ssh", "scp"} {
		t.Run(what, func(t *testing.T) {
			t.Setenv("SSH_AUTH_SOCK", "")
			t.Setenv(envSSHKeys, "")
			k := &storedKeys{}
			c, dir := repeatingWith(t, 1, func(s *fakeserver.Server, api *fakeserver.API) {
				api.Change(func() { api.SSHKeys = true })
				k.serve(s, signer, public)
			})
			for _, name := range []string{"ssh", "scp"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(fakeKeysRepeatSSH), 0o755)) //nolint:gosec // G306: programs
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "key.pub"), []byte(public+"\n"), 0o600))
			args := []string{"ssh", "erp-gateway"}
			if what == "scp" {
				src := filepath.Join(t.TempDir(), "file")
				require.NoError(t, os.WriteFile(src, []byte("x"), 0o600))
				args = []string{"scp", src, "erp-gateway:/tmp/"}
			}
			done := goProcy(args...)
			waitRuns(t, c, dir, 1)
			c.EndAll("device_gone")
			r := waitProcy(t, done)
			require.Equal(t, 0, r.status, r.out)
			require.Equal(t, 2, runs(dir))
			socket := fileOf(t, filepath.Join(dir, "sock.1"))
			require.NotEmpty(t, socket, "the agent is offered")
			require.Equal(t, socket, fileOf(t, filepath.Join(dir, "sock.2")), "the same agent for the second run")
			for _, n := range []string{"1", "2"} {
				require.Equal(t, public+" laptop (Procy)", fileOf(t, filepath.Join(dir, "keys."+n)))
				require.Contains(t, fileOf(t, filepath.Join(dir, "sig."+n)), "BEGIN SSH SIGNATURE")
			}
			require.Equal(t, 2, k.count(), "each signature from the server")
			require.NoDirExists(t, filepath.Dir(socket), "no agent left after the end")
		})
	}
}

func TestSSHOffersStoredKeys(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))

	setupKeys := func(t *testing.T, capability bool) (string, func(args ...string) (*exec.Cmd, *strings.Builder), *storedKeys) {
		t.Helper()
		for _, p := range []string{"ssh-add", "ssh-keygen"} {
			if _, err := exec.LookPath(p); err != nil {
				t.Skip(p + " isn't installed")
			}
		}
		t.Setenv("SSH_AUTH_SOCK", "")
		t.Setenv(envSSHKeys, "")
		k := &storedKeys{}
		dir, start := reachedWith(t, map[string]string{"self": fakeSelf, "ssh": fakeKeysSSH, "scp": fakeKeysSSH}, func(s *fakeserver.Server, api *fakeserver.API) {
			api.Change(func() { api.SSHKeys = capability })
			k.serve(s, signer, public)
		})
		require.NoError(t, os.WriteFile(filepath.Join(dir, "key.pub"), []byte(public+"\n"), 0o600))
		return dir, start, k
	}

	t.Run("ssh is a child, with the agent", func(t *testing.T) {
		dir, start, k := setupKeys(t, true)
		cmd, out := start("ssh", "-v", "nas", "uptime")
		_ = cmd.Wait()
		require.Equal(t, 7, cmd.ProcessState.ExitCode(), "ssh's exit status: %s", out.String())
		require.NotEqual(t, strconv.Itoa(cmd.Process.Pid), fileOf(t, filepath.Join(dir, "pid")), "not in procy's place")
		keys := fileOf(t, filepath.Join(dir, "keys"))
		require.Equal(t, public+" laptop (Procy)", keys, "only the key for the CLI")
		require.Contains(t, fileOf(t, filepath.Join(dir, "sig")), "BEGIN SSH SIGNATURE", "signed through the agent")
		k.mu.Lock()
		require.Len(t, k.signed, 1)
		require.Equal(t, "c1", k.signed[0]["client_id"])
		k.mu.Unlock()
		args := fileOf(t, filepath.Join(dir, "ssh.args"))
		socket := fileOf(t, filepath.Join(dir, "sock"))
		require.Contains(t, args, "\n-o\nIdentityAgent="+socket+"\n")
		require.True(t, strings.HasSuffix(args, "ubuntu@procy-c1\nuptime"), args)
		require.NoDirExists(t, filepath.Dir(socket), "removed when ssh has ended")
		require.Contains(t, out.String(), `[verbose] Offering SSH key "laptop" stored in Procy (SHA256:x)`)
		require.Contains(t, out.String(), `[verbose] Procy signed with SSH key "laptop"`)
		require.NotContains(t, out.String(), k.signed[0]["data"])
	})

	t.Run("scp too", func(t *testing.T) {
		dir, start, _ := setupKeys(t, true)
		cmd, out := start("scp", "nas:/etc/hosts", "here")
		_ = cmd.Wait()
		require.Equal(t, 7, cmd.ProcessState.ExitCode(), out.String())
		require.Contains(t, fileOf(t, filepath.Join(dir, "scp.args")), "\n-o\nIdentityAgent=")
		require.Equal(t, public+" laptop (Procy)", fileOf(t, filepath.Join(dir, "keys")))
	})

	t.Run("a signal to procy only is passed on", func(t *testing.T) {
		dir, start, _ := setupKeys(t, true)
		t.Setenv("FAKE_WAIT", "1")
		cmd, out := start("ssh", "nas")
		fileOf(t, filepath.Join(dir, "pid"))
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		_ = cmd.Wait()
		require.Equal(t, 42, cmd.ProcessState.ExitCode(), out.String())
	})

	t.Run("ctrl+c is for ssh", func(t *testing.T) {
		dir, start, _ := setupKeys(t, true)
		t.Setenv("FAKE_WAIT", "1")
		cmd, out := start("ssh", "nas")
		fileOf(t, filepath.Join(dir, "pid"))
		require.NoError(t, syscall.Kill(-cmd.Process.Pid, syscall.SIGINT))
		_ = cmd.Wait()
		require.Equal(t, 5, cmd.ProcessState.ExitCode(), "ssh's status, not procy's 130: %s", out.String())
	})

	// Without the capability, or with PROCY_SSH_KEYS=0, ssh takes procy's place, as before.
	for name, env := range map[string]string{"an old server": "", "PROCY_SSH_KEYS=0": "0"} {
		t.Run(name, func(t *testing.T) {
			dir, start, k := setupKeys(t, env == "0")
			t.Setenv(envSSHKeys, env)
			cmd, out := start("ssh", "nas")
			_ = cmd.Wait()
			require.Equal(t, 7, cmd.ProcessState.ExitCode(), out.String())
			require.Equal(t, strconv.Itoa(cmd.Process.Pid), fileOf(t, filepath.Join(dir, "pid")), "in procy's place")
			require.NotContains(t, fileOf(t, filepath.Join(dir, "ssh.args")), "IdentityAgent")
			require.Empty(t, k.signed)
			require.Empty(t, out.String())
		})
	}
}
