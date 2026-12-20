package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
)

// completing is a person with two organizations, two profiles and some devices.
func completing(t *testing.T, names ...string) (asked *int) {
	setup(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("LocalAppData", os.Getenv("XDG_CACHE_HOME"))
	t.Setenv("HOME", t.TempDir())
	asked = new(int)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*asked++
		if r.URL.Path != "/api/v1/clients" {
			w.WriteHeader(404)
			return
		}
		list := ""
		for i, n := range names {
			list += fmt.Sprintf(`%s{"id":"c%d","name":%q}`, strings.Repeat(",", min(i, 1)), i, n)
		}
		_, _ = fmt.Fprintf(w, `{"data":[%s]}`, list)
	}))
	t.Cleanup(s.Close)
	_, err := auth.SaveSession(&auth.Session{Host: s.URL, Token: "session", Org: "o1", Default: "o1", Expires: time.Now().Add(time.Hour).Unix(),
		Orgs: []auth.Org{{ID: "o1", Name: "Acme"}, {ID: "o2", Name: "Beta"}}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "procy", "credentials"),
		[]byte("[ci]\ncredentials=a:b\n[ops]\ncredentials=c:d\n"), 0o600))
	return asked
}

func complete(t *testing.T, words ...string) string {
	out := ok(t, append([]string{"completion", "words", "zsh", fmt.Sprint(len(words) - 1)}, words...)...)
	return strings.Join(strings.Fields(out), " ")
}

func TestCompletion(t *testing.T) {
	asked := completing(t, "dev1", "dev2", "other")
	for line, want := range map[string]string{
		"procy ss":                            "words ssh sshfs",
		"procy cre":                           "words credentials",
		"procy vers":                          "words version",
		"procy --vers":                        "words --version",
		"procy forw":                          "words forward",
		"procy con":                           "words connect",
		"procy serv":                          "words service",
		"procy service re":                    "words restart",
		"procy service logs re":               "words",
		"procy status --s":                    "words --switches",
		"procy help tu":                       "words tunnel",
		"procy --org ":                        "words Acme o1 Beta o2",
		"procy --org = B":                     "words Beta",
		"procy --profile ":                    "words ci ops",
		"procy --host ":                       "words",
		"procy org use B":                     "words Beta",
		"procy org u":                         "words use",
		"procy ssh de":                        "words dev1 dev2",
		"procy ssh dev1 de":                   "words",
		"procy credentials de":                "words dev1 dev2",
		"procy credentials --":                "words --json",
		"procy forward --local 9000 de":       "words dev1 dev2",
		"procy forward --local 9":             "words",
		"procy connect --stdio de":            "words dev1 dev2",
		"procy rdp -u jo de":                  "words dev1 dev2",
		"procy scp de":                        "words dev1 dev2",
		"procy scp ./fi":                      "files",
		"procy scp dev1 : /x de":              "files",
		"procy scp dev1:/x de":                "files",
		"procy-ssh de":                        "words dev1 dev2",
		"rport-ssh de":                        "words dev1 dev2",
		"/home/jo/.local/bin/procy-scp.sh de": "words dev1 dev2",
		"procy-tunnel ot":                     "words other",
		"procy-sshfs dev1:/x de":              "folders",
		"procy-sshfs dev1 : /ho":              "words",
		"procy unknown-command de":            "words",
	} {
		if runtime.GOOS == "windows" && strings.Contains(line, "ss") {
			continue // no sshfs there
		}
		require.Equal(t, want, complete(t, strings.Split(line, " ")...), line)
	}
	require.Equal(t, 1, *asked, "the names are kept")
	if drivesBuilt {
		for line, want := range map[string]string{
			"procy-mount de": "words dev1 dev2", "procy-mount --read-only de": "words dev1 dev2", "procy-mount dev1 : /x": "words",
			"procy-mount dev1 : /x a-f": "folders", "procy-mount --as de": "words", "procy-mount --r": "words --read-only",
			"procy-unmount --f": "words --forget", "procy-unmount /mnt/": "words",
		} {
			require.Equal(t, want, complete(t, strings.Split(line, " ")...), line)
		}
	}
	// another sign-in has its own names
	t.Setenv("PROCY_HOST", "http://127.0.0.1:1")
	t.Setenv("PROCY_TOKEN", "t")
	require.Equal(t, "words", complete(t, "procy", "ssh", "de"))
	out, status := procy("completion", "fish")
	require.Equal(t, 1, status, out)
	require.Contains(t, ok(t, "help", "completion"), "Usage: procy completion bash|zsh|powershell")
}

// goFolders are go's caches of the person who runs the tests.
var goFolders = func() []string {
	out, _ := exec.Command("go", "env", "GOMODCACHE", "GOCACHE").Output()
	if l := strings.Split(strings.TrimSpace(string(out)), "\n"); len(l) == 2 {
		return []string{"GOMODCACHE=" + l[0], "GOCACHE=" + l[1]}
	}
	return nil
}()

// shellLine builds this program and completes a line in a real shell.
func shellLine(t *testing.T, shell, dir, script string) string {
	path, err := exec.LookPath(shell)
	if err != nil {
		t.Skip("no " + shell)
	}
	program := filepath.Join(t.TempDir(), "it's a program")
	build := exec.Command("go", "build", "-o", program, "../../cmd/procy-drive")
	build.Env = append(os.Environ(), goFolders...) // HOME is another one here
	b, err := build.CombinedOutput()
	require.NoError(t, err, string(b))
	cmd := exec.Command(path, "-c", script, "_", program)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return string(out)
}

func TestCompletionInBash(t *testing.T) {
	completing(t, "dev1", "dev 2", "de$(touch hacked)", "de;x")
	dir := t.TempDir()
	out := shellLine(t, "bash", dir, `source <("$1" completion bash)
		complete -p procy procy-ssh rport-tunnel >/dev/null || exit 1
		c() { COMP_WORDS=("$@"); COMP_CWORD=$(($# - 1)); _procy_complete; printf '%s|' "${COMPREPLY[@]}"; echo; }
		c procy ssh de; c procy-ssh dev1; c procy ss; c procy service logs x
		COMP_WORDS=(procy ssh de); COMP_CWORD=2; _procy_complete; eval "echo ${COMPREPLY[2]}"`)
	commands := "ssh|sshfs|"
	if runtime.GOOS == "windows" { // it has no sshfs
		commands = "ssh|"
	}
	require.Equal(t, "dev1|dev\\ 2|de\\$\\(touch\\ hacked\\)|de\\;x|\ndev1|\n"+commands+"\n|\nde$(touch hacked)\n", out)
	require.NoFileExists(t, filepath.Join(dir, "hacked"))
}

func TestCompletionInZsh(t *testing.T) {
	completing(t, "dev1", "dev2")
	out := shellLine(t, "zsh", t.TempDir(), `compdef() { : }; functions[compdef]='echo defined'
		source <("$1" completion zsh); compadd() { echo "$@" }
		words=(procy ssh de); CURRENT=3; _procy_complete`)
	require.Contains(t, out, "-- dev1 dev2")
}
