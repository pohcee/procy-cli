//go:build !windows

package cli

// The Bash commands and this program side by side: the same arguments, environment and stubs have to give the same
// standard output, errors, exit status, requests, and command lines of the programs they run.

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// logArgs is a program that writes its arguments and what it finds in the environment.
const logArgs = `#!/bin/bash
{ printf '%s' "${0##*/}"; printf '<%s>' "$@"
printf ' org=%s profile=%s host=%s conv=%s\n' "${PROCY_ORG:-}" "${PROCY_PROFILE:-}" "${PROCY_HOST_ARG:-}" "${MSYS2_ARG_CONV_EXCL:-}"; } >>"${STUB_LOG_DIR}/argv"
exit "${FAKE_EXIT:-0}"
`

// fakeCurl answers FAKE_1 to FAKE_4 ("glob of the URL|status|body"), and leaves the rest to the stub.
const fakeCurl = `#!/bin/bash
for f in "${FAKE_1:-}" "${FAKE_2:-}" "${FAKE_3:-}" "${FAKE_4:-}"; do
    [ -n "$f" ] || continue
    rest="${f#*|}"
    if [[ "${!#}" == ${f%%|*} ]]; then
        echo "fake ${!#}" >>"${STUB_LOG_DIR}/curl.log"
        printf '%s\n%s' "${rest#*|}" "${rest%%|*}"
        exit 0
    fi
done
exec "$STUBS/curl" "$@"
`

const reachSession = `{"version":1,"host":"srv.example","username":"alice@example.com","token":"sess-tok","organization":"o1",
"expires":4070908800,"default_organization":"o1","org_tokens":{},
"organizations":[{"id":"o1","name":"Acme"},{"id":"o2","name":"Beta"},{"id":"o3","name":"Gamma"}]}`

// reachCall is one call.
type reachCall struct {
	args    []string
	env     []string
	session bool
	typed   string // at a terminal, with this answer
	without string // a program that isn't there
	only    string // the one remote desktop program
	odd     bool   // an id that no server has
}

type reachResult struct {
	Out, Err, Argv, Curl, Go, Session string
	Status                            int
}

func (p reachCall) run(t *testing.T, command, program string) reachResult {
	root, err := filepath.Abs("../../..")
	require.NoError(t, err)
	dir := t.TempDir()
	commands, bin, home, logs := filepath.Join(dir, "commands"), filepath.Join(dir, "bin"), filepath.Join(dir, "home"), filepath.Join(dir, "logs")
	config := filepath.Join(home, ".config", "procy")
	for _, d := range []string{commands, bin, logs, filepath.Join(dir, "mnt"), config} {
		require.NoError(t, os.MkdirAll(d, 0o700))
	}
	write := func(path, text string, mode os.FileMode) {
		require.NoError(t, os.WriteFile(path, []byte(text), mode)) //nolint:gosec // G306: programs
	}
	programs := []string{"ssh", "scp", "rsync", "sshfs"}
	if p.only != "" {
		programs = append(programs, p.only)
	}
	for _, name := range programs {
		if name != p.without {
			write(filepath.Join(bin, name), logArgs, 0o755)
		}
	}
	write(filepath.Join(bin, "curl"), fakeCurl, 0o755)
	write(filepath.Join(config, "credentials"), "[ci]\nhost=ci.example\ncredentials=ciuser:secret\n", 0o600)
	if p.session {
		write(filepath.Join(config, "session.json"), reachSession, 0o600)
	}
	if program == "" {
		scripts, err := filepath.Glob(filepath.Join(root, "test", "bash", "procy*.sh"))
		require.NoError(t, err)
		for _, s := range scripts {
			require.NoError(t, os.Symlink(s, filepath.Join(commands, filepath.Base(s))))
		}
	} else {
		require.NoError(t, os.Symlink(program, filepath.Join(commands, command)))
	}
	// only the tools that the commands need: this computer may have an ssh or a remote desktop program
	for _, tool := range []string{"awk", "basename", "bash", "cat", "chmod", "date", "dirname", "env", "flock", "find", "grep", "head", "jq",
		"mkdir", "mkfifo", "mktemp", "mv", "od", "readlink", "rm", "script", "sed", "sh", "tail", "touch", "tr", "uname", "wc"} {
		if path, err := exec.LookPath(tool); err == nil {
			require.NoError(t, os.Symlink(path, filepath.Join(bin, tool)))
		}
	}
	stubs := filepath.Join(root, "test", "stubs")
	require.NoError(t, os.Symlink(filepath.Join(stubs, "sleep"), filepath.Join(bin, "sleep")))

	require.NoError(t, os.Symlink(filepath.Join(stubs, "procy-drive"), filepath.Join(bin, "a\nb")))

	fill := strings.NewReplacer("DIR", dir).Replace
	argv := []string{filepath.Join(commands, command)}
	for _, a := range p.args {
		argv = append(argv, fill(a))
	}
	if p.typed != "" {
		var line []string
		for _, a := range argv {
			line = append(line, "'"+strings.ReplaceAll(a, "'", `'\''`)+"'")
		}
		argv = []string{"script", "-qec", strings.Join(line, " "), "/dev/null"}
	}
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // G204: the commands under test
	if p.typed != "" {
		cmd.Path, err = exec.LookPath("script")
		if err != nil {
			t.Skip("no script(1)")
		}
		// the terminal keeps what is typed until it is read
		cmd.Stdin = strings.NewReader(p.typed + "\n")
	}
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + bin, "HOME=" + home, "STUB_LOG_DIR=" + logs, "STUBS=" + stubs, "TMPDIR=" + dir, "LANG=C.UTF-8",
		"PROCY_DRIVE_PROGRAM=" + filepath.Join(stubs, "procy-drive"),
		envSSHKeys + "=0"} // the SSH keys stored in Procy are new (sshkeys_unix_test.go)
	if !p.session {
		cmd.Env = append(cmd.Env, "PROCY_HOST=new.example", "PROCY_CREDENTIALS=newuser:newpass")
	}
	for _, e := range p.env {
		cmd.Env = append(cmd.Env, fill(e))
	}
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	_ = cmd.Run()
	read := func(path string) string {
		b, _ := os.ReadFile(path) //nolint:gosec // G304: the test's own
		return strings.ReplaceAll(string(b), dir, "DIR")
	}
	// the stub of forward says this after its port, at the same time as the remote desktop program starts
	said := strings.ReplaceAll(errs.String(), "Connected to dev1 as alice. Encrypted from this computer to dev1.\n", "")
	r := reachResult{Out: strings.ReplaceAll(out.String(), dir, "DIR"), Err: strings.ReplaceAll(said, dir, "DIR"),
		Argv: read(filepath.Join(logs, "argv")), Curl: read(filepath.Join(logs, "curl.log")), Go: read(filepath.Join(logs, "go.log")),
		Status: cmd.ProcessState.ExitCode()}
	if p.session {
		b, err := exec.Command("jq", "-Sc", ".org_tokens | map_values(.token)", filepath.Join(config, "session.json")).Output() //nolint:gosec // G204: the test's own
		require.NoError(t, err)
		r.Session = string(b)
	}
	return r
}

// same runs all calls with both, and returns what Bash did.
func same(t *testing.T, command string, calls map[string]reachCall) {
	if runtime.GOOS != "linux" {
		t.Skip("the Bash commands are compared on Linux")
	}
	for _, tool := range []string{"bash", "jq", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("no " + tool)
		}
	}
	program := filepath.Join(t.TempDir(), "procy")                                                                         // with the tag its requests go through the curl on the PATH
	out, err := exec.Command("go", "build", "-tags", "procytest", "-o", program, "../../cmd/procy-drive").CombinedOutput() //nolint:gosec // G204: the test's own
	require.NoError(t, err, "%s", out)
	for name, p := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want, got := p.run(t, command, ""), p.run(t, command, program)
			if p.odd { // this program writes the id in an address as it has to be
				want.Curl, got.Curl = "", ""
			}
			require.Equal(t, want, got)
		})
	}
}

const (
	viaConnect = "STUB_GO_EXIT=0"
	noTunnels  = "STUB_NO_TUNNELS=1"
	ubuntu     = "STUB_SSH_USERNAME=ubuntu"
	html       = "<html>\n<head><title>502 Bad Gateway</title></head>\r\n<body>\n\n</body></html>"
	lookup     = "FAKE_1=*/clients\\?filter*|200|"
)

func TestParityTunnel(t *testing.T) {
	calls := map[string]reachCall{
		"none": {}, "help": {args: []string{"--help"}}, "h": {args: []string{"-h", "x"}}, "many": {args: []string{"a", "1", "b", "c"}},
		"empty name": {args: []string{""}}, "dashes": {args: []string{"--", "dev1"}}, "dash name": {args: []string{"-x"}},
		"empty port": {args: []string{"dev1", ""}}, "empty port and host": {args: []string{"dev1", "", ""}},
		"no port": {args: []string{"dev1", "0"}},
		"high":    {args: []string{"dev1", "65536"}}, "word": {args: []string{"dev1", "ssh"}}, "negative": {args: []string{"dev1", "-1"}},
		"reuse": {args: []string{"dev1"}}, "create": {args: []string{"dev1", "8080"}, env: []string{noTunnels}},
		"ipv6 host":         {args: []string{"dev1", "443", "2001:db8::5"}, env: []string{noTunnels}},
		"ipv6 tunnel host":  {args: []string{"dev1"}, env: []string{"STUB_TUNNEL_HOST=2001:db8::9"}},
		"odd host":          {args: []string{"dev1", "443", "a b&c=$(x)'\""}, env: []string{noTunnels}},
		"loopback":          {args: []string{"dev1", "22", "127.0.0.1"}},
		"loopback other":    {args: []string{"dev1", "22", "localhost"}},
		"disconnected":      {args: []string{"dev1"}, env: []string{"STUB_CLIENT_STATE=disconnected"}},
		"unknown":           {args: []string{"it's 100% \"x\""}},
		"two":               {args: []string{"dev1"}, env: []string{lookup + `{"data":[{"id":"a"},{"id":"b"}]}`}},
		"username":          {args: []string{"dev1"}, env: []string{`STUB_SSH_USERNAME=CORP\jo smith é`}},
		"dash user":         {args: []string{"dev1"}, env: []string{"STUB_SSH_USERNAME=-oProxyCommand=x"}},
		"control user":      {args: []string{"dev1"}, env: []string{"STUB_SSH_USERNAME=a\x1b[31m\nb\tc"}},
		"newline at end":    {args: []string{"dev1"}, env: []string{"STUB_SSH_USERNAME=jo\n"}},
		"pipe user":         {args: []string{"dev1"}, env: []string{"STUB_SSH_USERNAME=a|b"}},
		"no user":           {args: []string{"dev1"}, env: []string{"STUB_SSH_USERNAME="}},
		"no vault value":    {args: []string{"dev1"}, env: []string{"STUB_VAULT_USER="}},
		"no vault entry":    {args: []string{"dev1"}, env: []string{`FAKE_1=*/vault\?*|200|{"data":[{"id":3,"key":"x"}]}`}},
		"empty vault":       {args: []string{"dev1"}, env: []string{`FAKE_1=*/vault\?*|200|{"data":[]}`}},
		"route down":        {args: []string{"dev1"}, env: []string{"STUB_ROUTE_ERR=down"}},
		"route error":       {args: []string{"dev1"}, env: []string{"STUB_ROUTE_ERR=server"}},
		"route html 404":    {args: []string{"dev1"}, env: []string{"FAKE_1=*/ssh-username|404|" + html}},
		"route html 502":    {args: []string{"dev1"}, env: []string{"FAKE_1=*/ssh-username|502|" + html}},
		"html 403":          {args: []string{"dev1"}, env: []string{"FAKE_1=*/clients\\?filter*|403|" + html}},
		"html 503":          {args: []string{"dev1"}, env: []string{"FAKE_1=*/clients\\?filter*|503|" + html}},
		"html tunnel":       {args: []string{"dev1"}, env: []string{noTunnels, "FAKE_1=*/tunnels\\?*|502|" + html}},
		"html 400 tunnel":   {args: []string{"dev1"}, env: []string{noTunnels, "FAKE_1=*/tunnels\\?*|400|" + html}},
		"json error tunnel": {args: []string{"dev1"}, env: []string{noTunnels, `FAKE_1=*/tunnels\?*|409|{"error":{"text":"older text"}}`}},
		"401":               {args: []string{"dev1"}, env: []string{"FAKE_1=*/clients/c1|401|{}"}},
		"429":               {args: []string{"dev1"}, env: []string{"FAKE_1=*/me/ip|429|{}"}},
		"no address":        {args: []string{"dev1"}, env: []string{"STUB_IP="}},
		"address 500":       {args: []string{"dev1"}, env: []string{`FAKE_1=*/me/ip|500|{"errors":[{"title":"no"}]}`}},
		"unclear":           {args: []string{"dev1"}, env: []string{noTunnels, "STUB_FLAKY=PUT *", "STUB_FLAKY_SEQ=lost+e56"}},
		"unclear twice":     {args: []string{"dev1"}, env: []string{noTunnels, "STUB_FLAKY=PUT *", "STUB_FLAKY_SEQ=504"}},
		"exists":            {args: []string{"dev1"}, env: []string{noTunnels, "STUB_FLAKY=PUT *", "STUB_FLAKY_SEQ=exist"}},
		"exists behind":     {args: []string{"dev1", "80", "2001:db8::5"}, env: []string{noTunnels, "STUB_FLAKY=PUT *", "STUB_FLAKY_SEQ=exist"}},
		"unclear exists":    {args: []string{"dev1"}, env: []string{noTunnels, "STUB_FLAKY=PUT *", "STUB_FLAKY_SEQ=502,exist"}},
		"no host":           {args: []string{"dev1"}, env: []string{"PROCY_HOST="}},
		"profile unused":    {args: []string{"dev1"}, env: []string{"PROCY_PROFILE=ci"}},
		"profile":           {args: []string{"dev1"}, env: []string{"PROCY_PROFILE=ci", "PROCY_CREDENTIALS="}},
		"org with token":    {args: []string{"dev1"}, env: []string{"PROCY_ORG=o2"}},
		"fallback":          {args: []string{"dev1"}, env: []string{noTunnels, "STUB_TUNNEL_REFUSE=off", "PROCY_TUNNEL_FALLBACK=1"}},
	}
	for _, ports := range []string{"off", "list_required", "too_wide", "unknown", "device_refuses"} {
		for _, args := range [][]string{{"dev1"}, {"dev1", "3389"}, {"dev1", "3389", "a b"}, {"dev1", "22", "2001:db8::5"}, {"dev1", "80", "x;y,~z"}} {
			calls["ports "+ports+" "+strings.Join(args, " ")] = reachCall{args: args, env: []string{noTunnels, "STUB_TUNNEL_REFUSE=" + ports}}
		}
	}
	for i, name := range []string{"it's", "a b", "~x", "#1", "a,b", "a%b", "é", "a\tb", "a=b", "{a}", "a!b", "^", "a\\b", "x~", "a:~b", "*?", "\x1b[1m"} {
		calls["quote "+strconv.Itoa(i)] = reachCall{args: []string{name, "80"}, env: []string{noTunnels, "STUB_TUNNEL_REFUSE=off", lookup + `{"data":[{"id":"c1"}]}`}}
	}
	same(t, "procy-tunnel.sh", calls)
}

func TestParityTunnelElsewhere(t *testing.T) {
	calls := map[string]reachCall{}
	for _, name := range []string{"dev1", "far2", "dup", "none"} {
		calls[name] = reachCall{args: []string{name}, session: true}
		calls[name+" yes"] = reachCall{args: []string{name}, session: true, typed: "y"}
		calls[name+" org"] = reachCall{args: []string{name}, session: true, env: []string{"PROCY_ORG=beta"}}
	}
	for _, answer := range []string{"n", "", "Yes", "yes!", " y"} {
		calls["answer "+answer] = reachCall{args: []string{"far2"}, session: true, typed: answer + " "[:0]}
	}
	delete(calls, "answer ")
	for i, flaky := range []string{
		"GET */me/organizations|e6", "GET */me/organizations|500", "GET */me/organizations|403", "POST *|e7", "POST *|403,ok", "POST *|401",
		"GET *filter*|ok,e7", "GET *filter*|ok,403,ok", "GET *filter*|ok,ok,500",
		// not "ok,401": the Bash command blamed the session for the refused token of another organization (test/run.sh has it)
	} {
		glob, seq, _ := strings.Cut(flaky, "|")
		for _, typed := range []string{"", "y"} {
			calls["flaky "+strconv.Itoa(i)+typed] = reachCall{args: []string{"far2"}, session: true, typed: typed, env: []string{"STUB_FLAKY=" + glob, "STUB_FLAKY_SEQ=" + seq}}
		}
	}
	calls["denied"] = reachCall{args: []string{"far2"}, session: true, env: []string{"STUB_MINT_DENY=o2"}}
	calls["no orgs"] = reachCall{args: []string{"far2"}, session: true, env: []string{"STUB_NO_ORGS=1"}}
	same(t, "procy-tunnel.sh", calls)
}

// reachCalls are the calls that ssh, scp, rsync and sshfs have in common; args are for the device dev1.
func reachCalls(args ...string) map[string]reachCall {
	calls := map[string]reachCall{
		"connect":           {env: []string{viaConnect, ubuntu}},
		"connect vault":     {env: []string{viaConnect}},
		"old":               {env: []string{noTunnels, ubuntu}},
		"old reuse":         {env: []string{"STUB_TUNNEL_HOST=node2.example"}},
		"old ipv6":          {env: []string{"STUB_TUNNEL_HOST=2001:db8::9"}},
		"old end to end":    {env: []string{"PROCY_END_TO_END=1"}},
		"old end to end no": {env: []string{"PROCY_END_TO_END= No "}},
		"old offline":       {env: []string{"STUB_CLIENT_STATE=disconnected"}},
		"old no user":       {env: []string{"STUB_SSH_USERNAME="}},
		"old html":          {env: []string{noTunnels, "FAKE_1=*/tunnels\\?*|502|" + html}},
		"old again":         {env: []string{"STUB_FLAKY=GET *", "STUB_FLAKY_SEQ=503,ok,e7,ok"}},
		"old profile":       {env: []string{"PROCY_PROFILE=ci"}},
		"error":             {env: []string{"STUB_GO_EXIT=1"}},
		"refused":           {env: []string{"STUB_GO_EXIT=2"}},
		"refused text":      {env: []string{"STUB_GO_EXIT=2", "STUB_GO_MSG=No. \"x\" 100%"}},
		"not end to end":    {env: []string{"STUB_GO_EXIT=4"}},
		"odd status":        {env: []string{"STUB_GO_EXIT=9"}},
		"no program":        {env: []string{"PROCY_DRIVE_PROGRAM=DIR/none"}},
		"no program e2e":    {env: []string{"PROCY_DRIVE_PROGRAM=DIR/none", "RPORT_END_TO_END=yes"}},
		"control program":   {env: []string{viaConnect, "PROCY_DRIVE_PROGRAM=DIR/bin/a\nb"}},
		"profile unused":    {env: []string{viaConnect, ubuntu, "PROCY_PROFILE=ci"}},
		"profile":           {env: []string{viaConnect, ubuntu, "PROCY_PROFILE=ci", "PROCY_CREDENTIALS="}},
		"host":              {env: []string{viaConnect, ubuntu, "PROCY_HOST_ARG=other.example"}},
		"no sign-in":        {env: []string{"PROCY_CREDENTIALS="}},
		"user space":        {env: []string{viaConnect, `STUB_SSH_USERNAME=CORP\jo smith`}},
		"user dash":         {env: []string{viaConnect, "STUB_SSH_USERNAME=-oProxyCommand=x"}},
		"user newline":      {env: []string{viaConnect, "STUB_SSH_USERNAME=a\nb"}},
		"user shell":        {env: []string{viaConnect, "STUB_SSH_USERNAME=$(touch x);`y`"}},
		"exit":              {env: []string{viaConnect, ubuntu, "FAKE_EXIT=23"}},
		"old exit":          {env: []string{"FAKE_EXIT=23"}},
		"session":           {env: []string{viaConnect, ubuntu}, session: true},
		"session org":       {env: []string{viaConnect, ubuntu, "PROCY_ORG=Acme"}, session: true},
		"session old org":   {env: []string{"PROCY_ORG=Acme"}, session: true},
	}
	// ids that a shell, ssh, rsync or sshfs could take for something else
	for i, id := range []string{`it's`, `-oX=y`, `a b;$(touch x)`, `100%h`, `a,b\\c`, `q\"q`, `a|b`} {
		e := []string{viaConnect, lookup + `{"data":[{"id":"` + id + `"}]}`, `FAKE_2=*/ssh-username|200|{"data":{"username":"u"}}`}
		calls["id "+strconv.Itoa(i)] = reachCall{env: e, odd: true}
	}
	for name, p := range calls {
		p.args = args
		calls[name] = p
	}
	for _, typed := range []string{"y", "n"} {
		far := make([]string, len(args))
		for i := range args {
			far[i] = strings.ReplaceAll(args[i], "dev1", "far2")
		}
		calls["far "+typed] = reachCall{args: far, env: []string{viaConnect, ubuntu}, session: true, typed: typed}
		calls["far old "+typed] = reachCall{args: far, session: true, typed: typed}
	}
	return calls
}

// with adds calls that differ in their arguments only.
func withArgs(calls map[string]reachCall, all ...[]string) map[string]reachCall {
	for _, args := range all {
		calls["args "+strings.Join(args, " ")] = reachCall{args: args, env: []string{viaConnect, ubuntu}}
	}
	return calls
}

func TestParitySSH(t *testing.T) {
	calls := withArgs(reachCalls("dev1", "uptime", "a b", "-x"),
		nil, []string{"-h"}, []string{"-v", "--help"}, []string{"--"}, []string{"-v"}, []string{"dev1"}, []string{"--", "dev1", "--", "ls"},
		[]string{"-v", "dev1"}, []string{"--verbose", "--", "dev1", "-v"}, []string{"dev1", "-v", "--help"}, []string{"-x", "dev1"},
		[]string{"--", "-x"}, []string{"-v", "--", "-x"}, []string{""}, []string{"dev1", ""})
	for name, p := range reachCalls("-v", "dev1", "uptime") {
		calls["verbose "+name] = p
	}
	same(t, "procy-ssh.sh", calls)
}

func TestParitySCP(t *testing.T) {
	same(t, "procy-scp.sh", withArgs(reachCalls("dev1:/a b/$(c)", "DIR/x"),
		nil, []string{"-h"}, []string{"--help", "x"}, []string{"--"}, []string{"a"}, []string{"a", "b"}, []string{"a:b", "c:d"}, []string{"a", "b", "c"},
		[]string{"--", "x", "dev1:"}, []string{"-x", "dev1:/y"}, []string{"dev1:a:b", "y"}, []string{":x", "y"}, []string{"--", "-x:/y", "z"}))
}

func TestParityRsync(t *testing.T) {
	same(t, "procy-rsync.sh", withArgs(reachCalls("DIR/x", "dev1:/a b/"),
		nil, []string{"-h"}, []string{"--help"}, []string{"-d"}, []string{"-dh"}, []string{"-dx", "a", "dev1:b"}, []string{"--delete", "a", "dev1:b"},
		[]string{"-dd", "a", "dev1:b"}, []string{"-d", "-d", "--", "a", "dev1:b"}, []string{"--", "-d", "dev1:b"}, []string{"-", "dev1:b"},
		[]string{"a", "b"}, []string{"a:b", "c:d"}, []string{"-d", "--help"}, []string{"a", "dev1:b", "-d"}, []string{"-é"}))
}

func TestParitySSHFS(t *testing.T) {
	same(t, "procy-sshfs.sh", withArgs(reachCalls("dev1:/a, b", "DIR/mnt"),
		nil, []string{"-h"}, []string{"--help"}, []string{"--"}, []string{"dev1", "DIR/mnt"}, []string{"dev1:/x", "DIR/none"},
		[]string{"dev1:/x", "DIR/bin/curl"}, []string{"--", "-x:/y", "DIR/mnt"}, []string{"-x:/y", "DIR/mnt"}, []string{"dev1:a:b", "DIR/mnt"}))
}

func TestParityRDP(t *testing.T) {
	const creds = `STUB_CREDENTIALS=[{"id":1,"type":"ssh","username":"x","default":true},{"id":2,"type":"rdp","username":"","default":true},` +
		`{"id":3,"type":"rdp","username":"jo","domain":"CORP","default":true}]`
	calls := map[string]reachCall{"none installed": {args: []string{"dev1"}}}
	for _, only := range []string{"mstsc.exe", "xfreerdp3", "xfreerdp", "remmina", "krdc", "rdesktop"} {
		for name, env := range map[string][]string{"connect": {viaConnect}, "old": {noTunnels}, "exit": {viaConnect, "FAKE_EXIT=9"}, "old exit": {"FAKE_EXIT=9", noTunnels}} {
			calls[only+" "+name] = reachCall{args: []string{"dev1"}, env: env, only: only}
			calls[only+" saved "+name] = reachCall{args: []string{"dev1"}, env: append([]string{creds}, env...), only: only}
		}
	}
	for name, env := range map[string][]string{
		"error": {"STUB_GO_EXIT=1"}, "refused": {"STUB_GO_EXIT=2"}, "not end to end": {"STUB_GO_EXIT=4"}, "no port": {viaConnect, "STUB_GO_PORT="},
		"word": {viaConnect, "STUB_GO_PORT=abc"}, "no program": {"PROCY_DRIVE_PROGRAM=DIR/none", noTunnels}, "end to end": {"PROCY_END_TO_END=1"},
		"no program e2e": {"PROCY_DRIVE_PROGRAM=DIR/none", "PROCY_END_TO_END=1"}, "offline": {"STUB_CLIENT_STATE=disconnected"},
		"ports off": {noTunnels, "STUB_TUNNEL_REFUSE=off"}, "ipv6": {noTunnels, "STUB_TUNNEL_HOST=2001:db8::9"},
		"odd saved": {viaConnect, `STUB_CREDENTIALS=[{"type":"rdp","username":"a\nb","default":true}]`}, "credentials down": {viaConnect, "STUB_ROUTE_ERR=down"},
		"credentials forbidden": {viaConnect, "STUB_ROUTE_ERR=forbidden"}, "profile": {"PROCY_PROFILE=ci", "PROCY_CREDENTIALS=", noTunnels},
	} {
		calls[name] = reachCall{args: []string{"dev1"}, env: env, only: "xfreerdp"}
	}
	for _, args := range [][]string{
		nil, {"-h"}, {"-u"}, {"-u", ""}, {"--user", "x"}, {"--user=", "dev1"}, {"--user=a b", "dev1"}, {"-u", "-x", "dev1"}, {"-u", "a\nb", "dev1"},
		{"-x", "dev1"}, {"-"}, {"--", "-x"}, {"--", "dev1"}, {"dev1", ""}, {"dev1", "3390"}, {"dev1", "", "2001:db8::5"}, {"dev1", "3389", "a b"},
		{"dev1", "1", "2", "3"}, {"-u", `CORP\é&x`, "dev1"}, {"dev1", "abc"}, {"-h", "x"}, {"dev1", "-h"},
	} {
		calls["args "+strings.Join(args, " ")] = reachCall{args: args, env: []string{viaConnect, creds}, only: "remmina"}
		calls["old args "+strings.Join(args, " ")] = reachCall{args: args, env: []string{noTunnels, creds}, only: "remmina"}
	}
	for _, typed := range []string{"y", "n"} {
		calls["far "+typed] = reachCall{args: []string{"far2"}, session: true, typed: typed, env: []string{viaConnect}, only: "xfreerdp"}
		calls["far old "+typed] = reachCall{args: []string{"far2"}, session: true, typed: typed, only: "xfreerdp"}
	}
	calls["session"] = reachCall{args: []string{"dev1"}, session: true, env: []string{viaConnect}, only: "xfreerdp"}
	same(t, "procy-rdp.sh", calls)
}
