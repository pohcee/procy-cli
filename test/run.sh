#!/bin/bash
# Test harness for procy-cli. Plain bash, no server needed: curl, ssh, scp, rsync and sshfs are stubbed (test/stubs).
# Usage: bash test/run.sh                             tests the Go program, which it builds
#        PROCY_TEST_PROGRAM=FILE bash test/run.sh     tests one built with "go build -tags procytest"
#        PROCY_TEST_BASH=1 bash test/run.sh           runs the same checks against the Bash commands it replaced (test/bash)

set -uo pipefail
unset XDG_CONFIG_HOME XDG_DATA_HOME XDG_CACHE_HOME XDG_STATE_HOME XDG_RUNTIME_DIR

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
STUBS="${ROOT}/test/stubs"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

# The commands under test: the Go program under their names, or the Bash files.
BASH_COMMANDS="${ROOT}/test/bash"
CMD="$BASH_COMMANDS"
if [ -z "${PROCY_TEST_BASH:-}" ]; then
    CMD="${WORK}/commands"
    mkdir -p "$CMD"
    if [ -z "${PROCY_TEST_PROGRAM:-}" ]; then
        # Its requests go through the curl of test/stubs.
        PROCY_TEST_PROGRAM="${WORK}/procy-test"
        (cd "${ROOT}/drive" && go build -tags procytest -o "$PROCY_TEST_PROGRAM" \
            -ldflags "-X github.com/pohcee/procy-cli/drive/internal/cli.Version=$(jq -r .version ../package.json)" ./cmd/procy-drive) || exit 1
    fi
    PROCY_TEST_PROGRAM="$(readlink -f "$PROCY_TEST_PROGRAM")"
    while read -r c; do ln -s "$PROCY_TEST_PROGRAM" "${CMD}/${c}.sh"; done <"${ROOT}/commands.txt"
fi

# bash_only WHAT, go_only WHAT: whether to run checks that are about the old Bash files, or about the files of today.
bash_only() {
    [ -n "${PROCY_TEST_BASH:-}" ] && return 0
    printf 'skip %s: only for the Bash files\n' "$1"
    return 1
}
go_only() {
    [ -z "${PROCY_TEST_BASH:-}" ] && return 0
    printf 'skip %s: not for the Bash files\n' "$1"
    return 1
}

PASS=0
FAIL=0

ok() { PASS=$((PASS + 1)); printf 'ok   %s\n' "$1"; }
not_ok() { FAIL=$((FAIL + 1)); printf 'FAIL %s\n' "$1"; [ -n "${2:-}" ] && printf '     %s\n' "$2"; }

# assert_eq NAME EXPECTED ACTUAL
assert_eq() {
    if [ "$2" == "$3" ]; then ok "$1"; else not_ok "$1" "expected [$2] got [$3]"; fi
}
# assert_contains NAME HAYSTACK NEEDLE
assert_contains() {
    if [[ "$2" == *"$3"* ]]; then ok "$1"; else not_ok "$1" "[$3] not in [$2]"; fi
}
assert_not_contains() {
    if [[ "$2" != *"$3"* ]]; then ok "$1"; else not_ok "$1" "[$3] unexpectedly in [$2]"; fi
}

# Run a command in a clean environment: only the stubs and the system tools on PATH, no PROCY_*/RPORT_* unless
# given as VAR=value arguments before the command. stdout -> $OUT, stderr -> $ERR, exit code -> $RC.
# Fresh stub log per run.
run() {
    : >"${WORK}/curl.log"
    : >"${WORK}/curl.argv"
    : >"${WORK}/curl.body"
    : >"${WORK}/jq.argv"
    : >"${WORK}/ssh.log"
    : >"${WORK}/sleep.log"
    : >"${WORK}/go.log"
    rm -f "${WORK}/login.count" "${WORK}/flaky.count" "${WORK}/tunnel.created" "${WORK}/ipv4"
    local envs=()
    while [[ "${1:-}" == *=* ]]; do envs+=("$1"); shift; done
    env -i PATH="${STUBS}:/usr/local/bin:/usr/bin:/bin" HOME="${WORK}/home" STUB_LOG_DIR="${WORK}" \
        "${envs[@]}" "$@" >"${WORK}/out" 2>"${WORK}/err"
    RC=$?
    OUT="$(cat "${WORK}/out")"
    ERR="$(cat "${WORK}/err")"
    CURL_LOG="$(cat "${WORK}/curl.log")"
    CURL_ARGV="$(cat "${WORK}/curl.argv")"
    CURL_BODY="$(cat "${WORK}/curl.body")"
    ARGV="${CURL_ARGV}$(cat "${WORK}/jq.argv")"
    SSH_LOG="$(cat "${WORK}/ssh.log")"
    SLEEP_LOG="$(cat "${WORK}/sleep.log")"
    GO_LOG="$(cat "${WORK}/go.log")"
}

# The Go program is the stub (test/stubs/procy-drive): by default it says the server is too old for connections, so
# the commands use a tunnel as before.
GO=(PROCY_DRIVE_PROGRAM="${STUBS}/procy-drive")
NEW=(PROCY_HOST=new.example PROCY_CREDENTIALS=newuser:newpass "${GO[@]}")
OLD=(RPORT_HOST=old.example RPORT_CREDENTIALS=olduser:oldpass "${GO[@]}")
mkdir -p "${WORK}/home"

if bash_only "the library that other scripts sourced"; then
run "${NEW[@]}" bash -c 'source "$1"; procy_require_env; procy_get_client_id_by_name dev1; procy_api_raw GET /clients' _ "${BASH_COMMANDS}/procy-utils.sh"
assert_eq "its functions are there" "0:c1" "$RC:$(head -n 1 <<<"$OUT")"
assert_contains "and ask the server" "$CURL_LOG" "GET https://new.example/api/v1/clients -u newuser:newpass"
fi

echo "# secrets that end with a line break"
if go_only "secrets that end with a line break"; then
    run PROCY_HOST=new.example PROCY_TOKEN=$'tok\r\n' "${CMD}/procy-clients.sh" --json
    assert_contains "PROCY_TOKEN is used without it" "$RC:$CURL_LOG" "-H Bearer tok"
    run PROCY_HOST=new.example PROCY_TOKEN=$'t\nok' "${CMD}/procy-clients.sh" --json
    assert_eq "one in the middle is an error" "1::❌ Error: PROCY_TOKEN has a line break or another control character in it." "$RC:$CURL_LOG:$ERR"
fi

echo "# clients --json"
run "${NEW[@]}" "${CMD}/procy-clients.sh" --json
assert_eq "procy-clients --json exits 0 with PROCY_*" 0 "$RC"
assert_eq "procy-clients --json prints the API body" "$(cat "${ROOT}/test/fixtures/clients.json")" "$OUT"
assert_contains "procy-clients uses PROCY_CREDENTIALS" "$CURL_LOG" "-u newuser:newpass"
assert_contains "procy-clients uses PROCY_HOST" "$CURL_LOG" "https://new.example/api/v1/clients"
assert_not_contains "PROCY_CREDENTIALS is not on curl's command line" "$CURL_ARGV" "newpass"
NEW_JSON_OUT="$(cat "${WORK}/out")"

run "${OLD[@]}" "${CMD}/rport-clients.sh" --json
assert_eq "rport-clients --json exits 0 with RPORT_* only" 0 "$RC"
assert_contains "rport-clients falls back to RPORT_CREDENTIALS" "$CURL_LOG" "-u olduser:oldpass"
assert_contains "rport-clients falls back to RPORT_HOST" "$CURL_LOG" "https://old.example/api/v1/clients"
assert_eq "rport-clients --json stdout is byte-identical to procy-clients --json" "$NEW_JSON_OUT" "$(cat "${WORK}/out")"
assert_eq "rport-clients prints nothing on stderr when stderr is not a terminal" "" "$ERR"
assert_eq "rport-clients --json stdout is exactly the API body (golden)" "$(cat "${ROOT}/test/fixtures/clients.json")" "$OUT"

run "${OLD[@]}" "${CMD}/procy-clients.sh" --json
assert_eq "procy-clients works with RPORT_* only" 0 "$RC"
assert_contains "procy-clients falls back to RPORT_HOST" "$CURL_LOG" "https://old.example/api/v1/clients"

run "${NEW[@]}" "${OLD[@]}" "${CMD}/rport-clients.sh" --json
assert_contains "PROCY_HOST wins over RPORT_HOST" "$CURL_LOG" "https://new.example/api/v1/clients"
assert_contains "PROCY_CREDENTIALS wins over RPORT_CREDENTIALS" "$CURL_LOG" "-u newuser:newpass"

run PROCY_HOST= RPORT_HOST=old.example PROCY_CREDENTIALS=c:c "${CMD}/procy-clients.sh" --json
assert_contains "an empty PROCY_HOST falls back to RPORT_HOST" "$CURL_LOG" "https://old.example/api/v1/clients"

run "${CMD}/procy-clients.sh" --json
assert_eq "missing settings exit 1" 1 "$RC"
assert_contains "missing settings name PROCY_HOST and the legacy name" "$ERR" "PROCY_HOST environment variable not set (legacy name: RPORT_HOST)"
run PROCY_HOST=h "${CMD}/procy-clients.sh" --json
assert_contains "missing credentials name PROCY_CREDENTIALS" "$ERR" "PROCY_CREDENTIALS environment variable not set"

run "${NEW[@]}" "${CMD}/procy-clients.sh" --status=online --json
assert_eq "procy-clients --status=online --json filters" '["dev1"]' "$(jq -c '[.data[].name]' <<<"$OUT")"
run "${OLD[@]}" "${CMD}/rport-clients.sh" --status=online --json
assert_eq "rport-clients --status=online --json filters" '["dev1"]' "$(jq -c '[.data[].name]' <<<"$OUT")"

run "${NEW[@]}" STUB_HTTP_CODE=401 "${CMD}/procy-clients.sh" --json
assert_contains "HTTP 401 names PROCY_CREDENTIALS" "$ERR" "Check PROCY_CREDENTIALS"

echo "# tunnel"
# Existing tunnel on a cluster node: connect to its tunnel_host.
run "${NEW[@]}" STUB_TUNNEL_HOST=node2.example "${CMD}/procy-tunnel.sh" dev1
assert_eq "procy-tunnel exits 0" 0 "$RC"
assert_eq "procy-tunnel uses the existing tunnel's tunnel_host" "admin|node2.example|20001" "$OUT"
NEW_TUNNEL_OUT="$(cat "${WORK}/out")"
run "${OLD[@]}" STUB_TUNNEL_HOST=node2.example "${CMD}/rport-tunnel.sh" dev1
assert_eq "rport-tunnel stdout is byte-identical to procy-tunnel" "$NEW_TUNNEL_OUT" "$(cat "${WORK}/out")"
assert_eq "rport-tunnel prints nothing on stderr when stderr is not a terminal" "" "$ERR"
assert_eq "rport-tunnel stdout is exactly user|host|port (golden)" "admin|node2.example|20001" "$OUT"

# Standalone server: no tunnel_host, use the API host.
run "${NEW[@]}" "${CMD}/procy-tunnel.sh" dev1
assert_eq "procy-tunnel without tunnel_host uses PROCY_HOST" "admin|new.example|20001" "$OUT"
run "${OLD[@]}" "${CMD}/rport-tunnel.sh" dev1
assert_eq "rport-tunnel without tunnel_host uses RPORT_HOST fallback" "admin|old.example|20001" "$OUT"
run "${NEW[@]}" STUB_TUNNEL_HOST=null "${CMD}/procy-tunnel.sh" dev1
assert_eq "procy-tunnel with tunnel_host null uses PROCY_HOST" "admin|new.example|20001" "$OUT"

# The remote desktop of a Windows device needs no SSH username.
run "${NEW[@]}" STUB_SSH_USERNAME= STUB_NO_TUNNELS=1 "${CMD}/procy-tunnel.sh" dev1 3389
assert_eq "procy-tunnel to 3389 works without an SSH username" 0 "$RC"
assert_eq "and leaves it empty" "|new.example|20002" "$OUT"
assert_contains "its tunnel is for remote desktop" "$CURL_LOG" "remote=3389&scheme=rdp&"
if grep -q ssh-username <<<"$CURL_LOG"; then assert_eq "it doesn't ask for an SSH username" "" "asked"; fi

# New tunnel (PUT) on a cluster: tunnel_host from the PUT response.
run "${NEW[@]}" STUB_NO_TUNNELS=1 STUB_TUNNEL_HOST=node3.example "${CMD}/procy-tunnel.sh" dev1 2222
assert_eq "procy-tunnel creates a tunnel and uses its tunnel_host" "admin|node3.example|20002" "$OUT"
assert_contains "procy-tunnel PUTs with the caller's IP as ACL" "$CURL_LOG" "PUT https://new.example/api/v1/clients/c1/tunnels?remote=2222&scheme=ssh&acl=203.0.113.9"
run "${NEW[@]}" STUB_NO_TUNNELS=1 "${CMD}/procy-tunnel.sh" dev1 2222
assert_eq "procy-tunnel created tunnel without tunnel_host uses PROCY_HOST" "admin|new.example|20002" "$OUT"

# Remote-host mode: host|port.
run "${NEW[@]}" STUB_NO_TUNNELS=1 STUB_TUNNEL_HOST=node3.example "${CMD}/procy-tunnel.sh" dev1 104 192.168.1.50
assert_eq "procy-tunnel remote_host prints host|port" "node3.example|20002" "$OUT"
NEW_REMOTE_OUT="$(cat "${WORK}/out")"
run "${OLD[@]}" STUB_NO_TUNNELS=1 STUB_TUNNEL_HOST=node3.example "${CMD}/rport-tunnel.sh" dev1 104 192.168.1.50
assert_eq "rport-tunnel remote_host stdout is byte-identical" "$NEW_REMOTE_OUT" "$(cat "${WORK}/out")"
assert_eq "rport-tunnel remote_host stdout is exactly host|port (golden)" "node3.example|20002" "$OUT"
assert_contains "remote_host mode PUTs remote=host:port, scheme=other, the ACL and a 60 min idle timeout" "$CURL_LOG" "PUT https://old.example/api/v1/clients/c1/tunnels?remote=192.168.1.50%3A104&scheme=other&acl=203.0.113.9&idle-timeout-minutes=60&protocol=tcp"

# An existing tunnel is used only if it lets this address in and leads to the machine asked for.
# tunnel LPORT RHOST ACL: one tunnel to port 22 as JSON; ACL is a JSON value.
tunnel() { printf '{"id":"t%s","lport":"%s","rhost":"%s","rport":"22","acl":%s}' "$1" "$1" "$2" "$3"; }
puts() { grep -c '^PUT' <<<"$CURL_LOG"; }
for acl in '"198.51.100.1"' '"203.0.113.0/29"' '"203.0.113.90"' \
    '"203.0.113.9/33"' '"2001:db8::1"'; do
    run "${NEW[@]}" STUB_TUNNELS="[$(tunnel 20005 127.0.0.1 "$acl")]" "${CMD}/procy-tunnel.sh" dev1
    assert_eq "a tunnel for ${acl} is not reused" "0:admin|new.example|20002:1" "$RC:$OUT:$(puts)"
done
run "${NEW[@]}" STUB_TUNNELS='[{"id":"t5","lport":"20005","rhost":"127.0.0.1","rport":"22"}]' "${CMD}/procy-tunnel.sh" dev1
assert_eq "a tunnel without a list is reused" "0:admin|new.example|20005:0" "$RC:$OUT:$(puts)"
for acl in null '""' '"0.0.0.0/0"' '"203.0.113.9"' '"203.0.113.9/32"' '"203.0.113.0/24"' '"198.51.100.1, 203.0.113.9"'; do
    run "${NEW[@]}" STUB_TUNNELS="[$(tunnel 20005 127.0.0.1 "$acl")]" "${CMD}/procy-tunnel.sh" dev1
    assert_eq "a tunnel for ${acl} is reused" "0:admin|new.example|20005:0" "$RC:$OUT:$(puts)"
done
run "${NEW[@]}" STUB_IP=2001:db8::1 STUB_TUNNELS="[$(tunnel 20005 127.0.0.1 '"2001:db8::1"')]" "${CMD}/procy-tunnel.sh" dev1
assert_eq "a tunnel for the same IPv6 address is reused" "0:admin|new.example|20005:0" "$RC:$OUT:$(puts)"
MINE='"203.0.113.9"' OTHER='"198.51.100.1"'
run "${NEW[@]}" STUB_TUNNELS="[$(tunnel 20005 127.0.0.1 '"203.0.113.0/24"'),$(tunnel 20006 127.0.0.1 "$MINE")]" "${CMD}/procy-tunnel.sh" dev1
assert_eq "the one for this address alone comes first" "0:admin|new.example|20006:0" "$RC:$OUT:$(puts)"
run "${NEW[@]}" STUB_TUNNELS="[$(tunnel 20005 192.168.1.50 "$MINE")]" "${CMD}/procy-tunnel.sh" dev1
assert_eq "a tunnel to another machine is not taken for the device's" "0:admin|new.example|20002:1" "$RC:$OUT:$(puts)"
ALL="[$(tunnel 20005 127.0.0.1 null),$(tunnel 20006 127.0.0.1 '"198.51.100.1"'),$(tunnel 20007 192.168.1.50 "$MINE"),$(tunnel 20008 127.0.0.1 "$MINE")]"
run "${NEW[@]}" STUB_TUNNELS="$ALL" "${CMD}/procy-tunnel.sh" dev1
assert_eq "of several, the one for this address is reused, not the open one" "0:admin|new.example|20008:0" "$RC:$OUT:$(puts)"
run "${NEW[@]}" STUB_TUNNELS="$ALL" "${CMD}/procy-tunnel.sh" dev1 22 192.168.1.50
assert_eq "also to a machine behind the device" "0:new.example|20007:0" "$RC:$OUT:$(puts)"
run "${NEW[@]}" STUB_TUNNELS="[$(tunnel 20005 192.168.1.50 null)]" "${CMD}/procy-tunnel.sh" dev1 22 192.168.1.50
assert_eq "where an open one is reused too" "0:new.example|20005:0" "$RC:$OUT:$(puts)"
PUT="PUT https://new.example/api/v1/clients/c1/tunnels*"
run "${NEW[@]}" STUB_TUNNELS="[$(tunnel 20005 127.0.0.1 "$OTHER")]" STUB_FLAKY="$PUT" STUB_FLAKY_SEQ=e56,ok "${CMD}/procy-tunnel.sh" dev1
assert_eq "one for another address is not used after an unclear answer" "admin|new.example|20002:2" "$OUT:$(puts)"
run "${NEW[@]}" STUB_TUNNELS="[$(tunnel 20005 127.0.0.1 "$OTHER")]" STUB_FLAKY="$PUT" STUB_FLAKY_SEQ=exist "${CMD}/procy-tunnel.sh" dev1
assert_eq "nor when the server says that one exists" "1::1" "$RC:$OUT:$(puts)"
run "${NEW[@]}" STUB_NO_TUNNELS=1 STUB_FLAKY="$PUT" STUB_FLAKY_SEQ=lost+exist "${CMD}/procy-tunnel.sh" dev1
assert_eq "then one that fits is used" "admin|new.example|20002:1" "$OUT:$(puts)"

echo "# passing network failures"
LIST="GET https://new.example/api/v1/clients"
run "${NEW[@]}" STUB_FLAKY="$LIST" STUB_FLAKY_SEQ=e7,503,cut,ok "${CMD}/procy-clients.sh" --json
assert_eq "a GET works on the fourth try" 0 "$RC"
assert_eq "nothing of the failed tries gets through" "$NEW_JSON_OUT" "$OUT"
assert_eq "it says why it takes longer" "procy: no answer from new.example (curl error 7); trying again (2 of 4)...
procy: new.example answered HTTP 503; trying again (3 of 4)...
procy: no answer from new.example (curl error 18); trying again (4 of 4)..." "$ERR"
assert_eq "the pauses grow: 0.5, 1 and 2 s, and up to half more" yes "$(awk '{ b = 0.5 * 2 ^ (NR - 1); if ($2 < b || $2 >= b * 1.5) bad = 1 } END { print NR == 3 && !bad ? "yes" : "no" }' <<<"$SLEEP_LOG")"
assert_not_contains "no credentials on a command line" "$CURL_ARGV" "newpass"
for code in 5 6 7 16 18 28 35 52 55 56 92; do
    run "${NEW[@]}" STUB_FLAKY="$LIST" STUB_FLAKY_SEQ="e${code},ok" "${CMD}/procy-clients.sh" --json
    assert_eq "curl error ${code} is tried again" "0:2" "$RC:$(wc -l <"${WORK}/curl.log")"
done
for code in 408 500 502 503 504; do
    run "${NEW[@]}" STUB_FLAKY="$LIST" STUB_FLAKY_SEQ="${code},ok" "${CMD}/procy-clients.sh" --json
    assert_eq "HTTP ${code} is tried again" "0:2" "$RC:$(wc -l <"${WORK}/curl.log")"
done
for code in e60 400 401 403 404 423 429; do
    for args in --json --status=online; do
        [[ "$code$args" == 40[04]--status* ]] && continue # an older server: asks without the fields
        run "${NEW[@]}" STUB_FLAKY="${LIST}*" STUB_FLAKY_SEQ="$code" "${CMD}/procy-clients.sh" "$args"
        assert_eq "${code} ends 'procy clients ${args}' after one request" "1:1::1" "$RC:$(wc -l <"${WORK}/curl.log"):$SLEEP_LOG:$(wc -l <"${WORK}/err")"
    done
done
run "${NEW[@]}" STUB_FLAKY="$LIST" STUB_FLAKY_SEQ=503,e6 "${CMD}/procy-clients.sh" --json
assert_eq "a lasting failure ends after four tries" "1::4" "$RC:$OUT:$(wc -l <"${WORK}/curl.log")"
assert_contains "with the last error" "$ERR" "❌ Error: Cannot reach new.example (curl error 6)."
run "${NEW[@]}" STUB_FLAKY="$LIST" STUB_FLAKY_SEQ=503 "${CMD}/procy-clients.sh" --json
assert_contains "a lasting HTTP 503 is the error shown" "$ERR" "❌ Error: API request failed for /clients: HTTP 503"
run "${NEW[@]}" STUB_FLAKY="$LIST" STUB_FLAKY_SEQ=e7 PROCY_CURL_TRIES=1 "${CMD}/procy-clients.sh" --json
assert_eq "PROCY_CURL_TRIES=1 (shell completion) tries once" "1:1" "$RC:$(wc -l <"${WORK}/curl.log")"

PUT="PUT https://new.example/api/v1/clients/c1/tunnels*"
NT=("${NEW[@]}" STUB_NO_TUNNELS=1)
for step in e28 e52 e55 e56 502 503 504; do
    run "${NT[@]}" STUB_FLAKY="$PUT" STUB_FLAKY_SEQ="lost+${step}" "${CMD}/procy-tunnel.sh" dev1
    assert_eq "a tunnel created although the answer was ${step} is used" "admin|new.example|20002" "$OUT"
    assert_eq "and not asked for again (${step})" 1 "$(grep -c '^PUT' <<<"$CURL_LOG")"
done
run "${NT[@]}" STUB_FLAKY="$PUT" STUB_FLAKY_SEQ=e56,ok "${CMD}/procy-tunnel.sh" dev1
assert_eq "a tunnel that wasn't created is asked for once more" "admin|new.example|20002:2" "$OUT:$(grep -c '^PUT' <<<"$CURL_LOG")"
assert_contains "it says so" "$ERR" "no clear answer when creating the tunnel (curl error 56); checking whether it exists..."
run "${NT[@]}" STUB_FLAKY="$PUT" STUB_FLAKY_SEQ=e28 "${CMD}/procy-tunnel.sh" dev1
assert_eq "and not a third time" "1::2" "$RC:$OUT:$(grep -c '^PUT' <<<"$CURL_LOG")"
assert_contains "then it fails" "$ERR" "Cannot reach new.example to create a tunnel (curl error 28)."
run "${NT[@]}" STUB_FLAKY="$PUT" STUB_FLAKY_SEQ=502 "${CMD}/procy-tunnel.sh" dev1
assert_contains "an HTML error page is no reason to end without a message" "$ERR" "Failed to create tunnel for dev1: HTTP 502 - <html>"
for step in e60 400 401 403 423 429 500; do
    run "${NT[@]}" STUB_FLAKY="$PUT" STUB_FLAKY_SEQ="$step" "${CMD}/procy-tunnel.sh" dev1
    assert_eq "${step} to the tunnel request is final" "1::1" "$RC:$OUT:$(grep -c '^PUT' <<<"$CURL_LOG")"
    assert_contains "with a message (${step})" "$ERR" "❌ Error:"
done

IP="GET https://new.example/api/v1/me/ip"
run "${NT[@]}" "${CMD}/procy-tunnel.sh" dev1
assert_eq "the address comes from the Procy server, and nobody else is asked" "1:0" \
    "$(grep -cF "$IP" <<<"$CURL_LOG"):$(grep -cv ' https://new.example/api/v1/' <<<"$CURL_LOG")"
if [ -e "${WORK}/ipv4" ]; then ok "it asks over IPv4, as tunnels have no IPv6"; else not_ok "it asks over IPv4, as tunnels have no IPv6"; fi
run "${NEW[@]}" "${CMD}/procy-clients.sh" --json
if [ -e "${WORK}/ipv4" ]; then not_ok "other requests may use IPv6"; else ok "other requests may use IPv6"; fi
run "${NT[@]}" STUB_FLAKY="$IP" STUB_FLAKY_SEQ=e6,503,ok "${CMD}/procy-tunnel.sh" dev1
assert_eq "the address is asked for again after a passing failure" "admin|new.example|20002" "$OUT"
run "${NT[@]}" STUB_FLAKY="$IP" STUB_FLAKY_SEQ=e28 "${CMD}/procy-tunnel.sh" dev1
assert_eq "without it there is no tunnel" "1::4:0" "$RC:$OUT:$(grep -cF "$IP" <<<"$CURL_LOG"):$(grep -c '^PUT' <<<"$CURL_LOG")"
assert_contains "and it says why" "$ERR" "Cannot reach new.example (curl error 28)."
run "${NT[@]}" STUB_IP=::ffff:203.0.113.9 "${CMD}/procy-tunnel.sh" dev1
assert_contains "an IPv4 address written as IPv6 is used as IPv4" "$CURL_LOG" "acl=203.0.113.9&"
for ip in 198.51.100.255 2001:db8::1 ::ffff:c000:201 1:2:3:4:5:6:7:8; do
    run "${NT[@]}" STUB_IP="$ip" "${CMD}/procy-tunnel.sh" dev1
    assert_contains "${ip} is an address" "$CURL_LOG" "acl=${ip}&"
done
for ip in '' 256.1.1.1 1.2.3 1.2.3.4.5 '<html>Sign in</html>' 1:2 $'1.2.3.4\n5.6.7.8' 1.2.3.4,0.0.0.0/0; do
    run "${NT[@]}" STUB_IP="$ip" "${CMD}/procy-tunnel.sh" dev1
    assert_eq "$(printf %q "$ip") is not an address" "1:0" "$RC:$(grep -c '^PUT' <<<"$CURL_LOG")"
done
echo "# public ports"
OFF1="❌ Error: Public ports are off in your organization. Use procy forward"
for case in "22|dev1 22|(procy ssh dev1 connects without a port.)" "3389|dev1 3389|(procy rdp dev1 connects without a port.)" \
    "8080|dev1 8080|" "3389 192.168.1.50|dev1 192.168.1.50:3389|(procy rdp dev1 3389 192.168.1.50 connects without a port.)" \
    "22 192.168.1.50|dev1 192.168.1.50:22|" "22 fe80::1|dev1 [fe80::1]:22|"; do
    IFS='|' read -r args target second <<<"$case"
    want="${OFF1} ${target} instead."
    [ -n "$second" ] && want+=$'\n'"${second}"
    # shellcheck disable=SC2086 # the port and host
    run "${NT[@]}" STUB_SSH_USERNAME=ubuntu STUB_TUNNEL_REFUSE=off "${CMD}/procy-tunnel.sh" dev1 $args
    assert_eq "procy tunnel dev1 ${args} with public ports off names procy forward, exits 2, asks once" "2::${want}:1" \
        "$RC:$OUT:$ERR:$(grep -c '^PUT' <<<"$CURL_LOG")"
done
run "${NT[@]}" STUB_TUNNEL_REFUSE=off "${CMD}/procy.sh" tunnel dev1 8080
assert_eq "procy tunnel through procy.sh too" "2:${OFF1} dev1 8080 instead." "$RC:$ERR"
for r in "list_required|This organization allows public ports only with an IP list. Add the addresses that may connect." \
    "too_wide|203.0.0.0/7 is wider than this organization allows (at most /8 for IPv4, /32 for IPv6)." \
    "device_refuses|dev1 doesn't accept connections made by the Procy server (its [connections] accept_from_server setting)."; do
    run "${NT[@]}" STUB_TUNNEL_REFUSE="${r%%|*}" "${CMD}/procy-tunnel.sh" dev1 8080
    assert_eq "procy tunnel refused (${r%%|*}) says the server's message and exits 2, asking once" "2::❌ Error: ${r#*|}:1" \
        "$RC:$OUT:$ERR:$(grep -c '^PUT' <<<"$CURL_LOG")"
done
run "${NT[@]}" STUB_TUNNEL_REFUSE=unknown "${CMD}/procy-tunnel.sh" dev1 8080
assert_eq "a setting the server couldn't read is a clear answer: no second request" "1:1" "$RC:$(grep -c '^PUT' <<<"$CURL_LOG")"
assert_contains "and its message is shown" "$ERR" "The server couldn't check this organization's public ports setting. Try again in a minute."
assert_not_contains "and nothing is said about checking again" "$ERR" "no clear answer"
run "${NEW[@]}" STUB_TUNNEL_REFUSE=off "${CMD}/procy-tunnel.sh" dev1
assert_eq "a tunnel that is there still serves with ports off (the server decides)" "0:admin|new.example|20001" "$RC:$OUT"

FALLBACK="This Procy server can't connect through a sign-in, and public ports are off in your organization. Ask an administrator."
mkdir -p "${WORK}/mnt"
for c in "procy-ssh.sh dev1 uptime" "procy-scp.sh dev1:/etc/hosts ${WORK}/x" "procy-rsync.sh ${WORK}/x dev1:/tmp/" "procy-sshfs.sh dev1:/home ${WORK}/mnt"; do
    n="${c%%.sh*}"
    # shellcheck disable=SC2086 # the command and its arguments
    run "${NT[@]}" STUB_GO_EXIT=3 STUB_TUNNEL_REFUSE=off "${CMD}/"$c
    assert_eq "${n}: an old server whose tunnel is refused by public ports exits 2 and runs nothing" "2:" "$RC:$SSH_LOG"
    assert_contains "${n}: it says that neither way works" "$OUT$ERR" "$FALLBACK"
    assert_not_contains "${n}: and doesn't name procy forward, which can't work there" "$OUT$ERR" "procy forward"
    assert_eq "${n}: the tunnel is asked for once" 1 "$(grep -c '^PUT' <<<"$CURL_LOG")"
done

run "${NT[@]}" STUB_FLAKY="GET */clients/c1" STUB_FLAKY_SEQ=503,ok "${CMD}/procy-ssh.sh" dev1 uptime
assert_eq "procy-ssh works after a passing failure" "0:ssh://admin@new.example:20002 uptime" "$RC:$(grep -o 'ssh://.*' <<<"$SSH_LOG")"
assert_eq "and passes the message on, once" 1 "$(grep -c "trying again" <<<"$ERR")"
run "${NT[@]}" STUB_FLAKY="GET */vault/7" STUB_FLAKY_SEQ=429 "${CMD}/procy-metadata.sh" dev1
assert_eq "procy-metadata ends with the one error" "1::1" "$RC:$OUT:$(wc -l <"${WORK}/err")"

echo "# the real curl against a local server that fails"
if bash_only "the real curl"; then
# ~/.curlrc sends every connection to the local server, whatever the host name: nothing leaves this computer.
if command -v python3 >/dev/null 2>&1 && command -v openssl >/dev/null 2>&1; then
    F="${WORK}/flaky"
    mkdir -p "${F}/home" "${F}/bin"
    openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=flaky.example -keyout "${F}/key" -out "${F}/cert" \
        -addext "subjectAltName=DNS:flaky.example" 2>/dev/null
    python3 "${ROOT}/test/flaky-server.py" "${F}/cert" "${F}/key" "$F" &
    FLAKY_PID=$!
    trap 'kill "${FLAKY_PID}" 2>/dev/null; rm -rf "${WORK}"' EXIT
    for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do [ -e "${F}/port" ] && break; /bin/sleep 0.2; done
    ln -sf "${STUBS}/sleep" "${F}/bin/sleep"
    # flaky "STEPS" CMD [args...]: run with the real curl (without real pauses); STEPS is the server's plan.
    flaky() {
        tr ' ' '\n' <<<"$1" >"${F}/plan"
        : >"${F}/requests"
        shift
        run PROCY_HOST=flaky.example PROCY_CREDENTIALS=u:p HOME="${F}/home" PATH="${F}/bin:/usr/local/bin:/usr/bin:/bin" "$@"
        REQUESTS="$(tr '\n' ';' <"${F}/requests")"
    }
    curlrc() { printf 'connect-to = "::127.0.0.1:%s"\n' "$1"; printf 'cacert = "%s"\n' "$2"; }
    curlrc "$(cat "${F}/port")" "${F}/cert" >"${F}/home/.curlrc"

    flaky "drop cut 503 ok" "${CMD}/procy-clients.sh" --json
    assert_eq "a dropped connection, half an answer and HTTP 503, then it works" '0:{"data": [{"id": "c1", "name": "dev1"}]}' "$RC:$OUT"
    assert_eq "after four requests" "GET /clients;GET /clients;GET /clients;GET /clients;" "$REQUESTS"
    flaky "drop drop drop cut ok" "${CMD}/procy-clients.sh" --json
    assert_eq "a lasting failure prints nothing on stdout" "1:" "$RC:$OUT"
    assert_contains "and says so" "$ERR" "Cannot reach flaky.example (curl error"
    for code in 401 403 404 423 429; do
        flaky "$code" "${CMD}/procy-clients.sh" --json
        assert_eq "HTTP ${code}: exactly one request" "1:GET /clients;" "$RC:$REQUESTS"
    done
    flaky "ok ok ok ok lost" "${CMD}/procy-tunnel.sh" dev1
    assert_eq "a tunnel whose answer got lost is found" "admin|flaky.example|20002" "$OUT"
    assert_eq "and not created twice" "GET /clients;GET /clients/c1;GET /clients/c1/ssh-username;GET /me/ip;PUT /clients/c1/tunnels;GET /clients/c1;" "$REQUESTS"
    flaky "ok drop 503 cut ok" "${CMD}/procy.sh" login --host flaky.example
    assert_eq "procy login survives failed polls" 0 "$RC"
    assert_contains "and signs in" "$ERR" "Signed in to flaky.example as jo"
    curlrc "$(cat "${F}/port")" /dev/null >"${F}/home/.curlrc"
    flaky ok "${CMD}/procy-clients.sh" --json
    assert_eq "a certificate that isn't trusted is not tried again" "1::" "$RC:$REQUESTS:$SLEEP_LOG"
    kill "${FLAKY_PID}"
    wait "${FLAKY_PID}" 2>/dev/null
    trap 'rm -rf "${WORK}"' EXIT
    curlrc "$(cat "${F}/port")" "${F}/cert" >"${F}/home/.curlrc"
    flaky ok "${CMD}/procy-clients.sh" --json
    assert_contains "nothing listening: four tries, then the error" "$ERR" "trying again (4 of 4)...
❌ Error: Cannot reach flaky.example (curl error 7)."
else
    echo "skip the tests with the real curl (no python3 or openssl)"
fi
fi

echo "# ssh / scp"
run "${NEW[@]}" STUB_TUNNEL_HOST=node2.example "${CMD}/procy-ssh.sh" dev1 uptime
assert_eq "procy-ssh exits 0" 0 "$RC"
assert_contains "procy-ssh connects to the tunnel_host" "$SSH_LOG" "ssh://admin@node2.example:20001 uptime"
assert_contains "procy-ssh prints its connect line on stderr" "$ERR" "ssh: connecting to dev1 via ssh://admin@node2.example:20001"
run "${OLD[@]}" "${CMD}/rport-ssh.sh" dev1 uptime
assert_contains "rport-ssh works with RPORT_* only" "$SSH_LOG" "ssh://admin@old.example:20001 uptime"
assert_eq "rport-ssh stderr is the tunnel notice and the connect line" \
    $'This Procy server can\'t connect through a sign-in yet; using a tunnel.\nssh: connecting to dev1 via ssh://admin@old.example:20001' "$ERR"
run "${NEW[@]}" STUB_CLIENT_STATE=disconnected "${CMD}/procy-ssh.sh" dev1 uptime
assert_eq "procy-ssh fails when the tunnel fails" 1 "$RC"
assert_contains "procy-ssh failure keeps its message" "$OUT" "Error: Failed to establish tunnel for client 'dev1'"
assert_contains "procy-ssh failure shows the root cause" "$OUT" "Client dev1 is not connected."
run "${OLD[@]}" STUB_CLIENT_STATE=disconnected "${CMD}/rport-ssh.sh" dev1 uptime
assert_eq "rport-ssh fails when the tunnel fails" 1 "$RC"
assert_eq "rport-ssh failure stdout starts with the line release tooling matches (golden)" \
    "Error: Failed to establish tunnel for client 'dev1'" "$(head -n1 <<<"$OUT")"

# Scripts copied (not symlinked) into a bin dir without their .sh suffix still find each other.
CBIN="${WORK}/copied-bin"
mkdir -p "${CBIN}"
for f in "${BASH_COMMANDS}"/procy-*.sh "${BASH_COMMANDS}"/rport-*.sh; do
    b="$(basename "$f" .sh)"
    if [[ "$b" == *-utils ]]; then cp "$f" "${CBIN}/${b}.sh"; else install -m 755 "$f" "${CBIN}/${b}"; fi
done
run "${OLD[@]}" PATH="${CBIN}:${STUBS}:/usr/bin:/bin" rport-ssh dev1 uptime
assert_contains "copied rport-ssh (no .sh) reaches procy-ssh and procy-tunnel" "$SSH_LOG" "ssh://admin@old.example:20001 uptime"

run "${OLD[@]}" STUB_TUNNEL_HOST=node2.example "${CMD}/rport-scp.sh" dev1:/etc/hosts "${WORK}/x"
assert_contains "rport-scp copies via the tunnel_host" "$SSH_LOG" "scp -r -P 20001"
assert_contains "rport-scp remote spec" "$SSH_LOG" "admin@node2.example:/etc/hosts"
run "${NEW[@]}" "${CMD}/procy-scp.sh" "${WORK}/x" dev1:/tmp/
assert_contains "procy-scp copies local to remote" "$SSH_LOG" "${WORK}/x admin@new.example:/tmp/"
run "${NEW[@]}" "${CMD}/procy-rsync.sh" -d dev1:/data/ "${WORK}/d/"
assert_contains "procy-rsync syncs over ssh on the tunnel port" "$SSH_LOG" "rsync -a --info=progress2 --delete -e ssh -p 20001"
assert_contains "procy-rsync remote spec" "$SSH_LOG" "admin@new.example:/data/ ${WORK}/d/"
mkdir -p "${WORK}/mnt"
run "${NEW[@]}" STUB_TUNNEL_HOST=node2.example "${CMD}/procy-sshfs.sh" dev1:/home "${WORK}/mnt"
assert_contains "procy-sshfs mounts via the tunnel_host" "$SSH_LOG" "sshfs -p 20001"
assert_contains "procy-sshfs remote spec" "$SSH_LOG" "admin@node2.example:/home ${WORK}/mnt"

echo "# ssh, scp, rsync and sshfs through procy connect"
PC="ProxyCommand='${STUBS}/procy-drive' connect --stdio --scheme"
HK="-o HostKeyAlias=procy-c1 -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no -o LogLevel=quiet"
CONNECT=("${NEW[@]}" STUB_GO_EXIT=0 STUB_SSH_USERNAME=ubuntu)
run "${CONNECT[@]}" "${CMD}/procy-ssh.sh" dev1 uptime
assert_eq "procy-ssh exits 0 through connect" 0 "$RC"
assert_eq "procy-ssh runs ssh with connect as its ProxyCommand" "ssh -o ${PC} ssh -- 'c1' 22 ${HK} ubuntu@procy-c1 uptime" "$SSH_LOG"
assert_contains "it checks first that the device can be reached" "$GO_LOG" "<connect><--check><--><c1><22>"
assert_not_contains "it opens no tunnel" "$CURL_LOG" "/tunnels"
assert_not_contains "nor asks for this computer's address" "$CURL_LOG" "/me/ip"
assert_eq "and prints nothing of its own" "" "$ERR"
run "${CONNECT[@]}" "${CMD}/procy-scp.sh" dev1:/etc/hosts "${WORK}/x"
assert_eq "procy-scp copies through connect" "0:scp -r -o ${PC} scp -- 'c1' 22 ${HK} ubuntu@procy-c1:/etc/hosts ${WORK}/x" "$RC:$SSH_LOG"
assert_not_contains "procy-scp opens no tunnel" "$CURL_LOG" "/tunnels"
run "${CONNECT[@]}" "${CMD}/procy-rsync.sh" -d "${WORK}/x" dev1:/tmp/
assert_eq "procy-rsync syncs through connect" \
    "0:rsync -a --info=progress2 --delete -e ssh -o \"${PC} rsync -- 'c1' 22\" ${HK} ${WORK}/x ubuntu@procy-c1:/tmp/" "$RC:$SSH_LOG"
assert_not_contains "procy-rsync opens no tunnel" "$CURL_LOG" "/tunnels"
run "${CONNECT[@]}" "${CMD}/procy-sshfs.sh" dev1:/home "${WORK}/mnt"
assert_eq "procy-sshfs mounts through connect" \
    "0:sshfs -o ${PC} sshfs -- 'c1' 22 ${HK} -o reconnect -o ServerAliveInterval=15 ubuntu@procy-c1:/home ${WORK}/mnt" "$RC:$SSH_LOG"
assert_not_contains "procy-sshfs opens no tunnel" "$CURL_LOG" "/tunnels"
run "${CONNECT[@]}" "${CMD}/procy-ssh.sh" -v dev1 uptime
assert_contains "procy-ssh -v prints the ProxyCommand" "$OUT" "[verbose] ProxyCommand: '${STUBS}/procy-drive' connect --stdio --scheme ssh -- 'c1' 22"

REFUSES_PEOPLE="dev1 doesn't accept connections from people's procy (its [connections] accept_people setting)."
for c in "procy-ssh.sh dev1 uptime" "procy-scp.sh dev1:/etc/hosts ${WORK}/x" "procy-rsync.sh ${WORK}/x dev1:/tmp/" "procy-sshfs.sh dev1:/home ${WORK}/mnt"; do
    n="${c%%.sh*}"
    # shellcheck disable=SC2086 # the command and its arguments
    run "${NEW[@]}" STUB_GO_EXIT=2 "${CMD}/"$c
    assert_eq "${n}: a refused connection exits 2 and runs nothing" "2:" "$RC:$SSH_LOG"
    assert_not_contains "${n}: no tunnel was tried, and none is talked of" "$OUT$ERR" "tunnel"
    assert_not_contains "${n}: a refused connection is never tried through a tunnel" "$CURL_LOG" "/tunnels"
    assert_contains "${n}: the refusal is shown" "$OUT$ERR" "There is no such device, or you don't have access to it."
    # shellcheck disable=SC2086
    run "${NEW[@]}" STUB_GO_EXIT=2 STUB_GO_MSG="$REFUSES_PEOPLE" "${CMD}/"$c
    assert_eq "${n}: a device that refuses people exits 2 and runs nothing" "2:" "$RC:$SSH_LOG"
    assert_contains "${n}: with the server's message" "$OUT$ERR" "$REFUSES_PEOPLE"
    assert_not_contains "${n}: and no tunnel" "$CURL_LOG" "/tunnels"
    # shellcheck disable=SC2086
    run "${NEW[@]}" STUB_GO_EXIT=4 "${CMD}/"$c
    assert_eq "${n}: a connection that wouldn't be encrypted under --end-to-end exits 4" "4:" "$RC:$SSH_LOG"
    assert_not_contains "${n}: and talks of no tunnel" "$OUT$ERR" "Failed to establish tunnel"
    assert_not_contains "${n}: and opens no tunnel" "$CURL_LOG" "/tunnels"
    # shellcheck disable=SC2086
    run "${NEW[@]}" STUB_GO_EXIT=1 "${CMD}/"$c
    assert_eq "${n}: a network error exits 1" "1:" "$RC:$SSH_LOG"
    assert_not_contains "${n}: and opens no tunnel" "$CURL_LOG" "/tunnels"
    # shellcheck disable=SC2086
    run "${NEW[@]}" STUB_GO_EXIT=3 PROCY_END_TO_END=1 "${CMD}/"$c
    assert_eq "${n}: PROCY_END_TO_END=1 on an old server exits 4" "4:" "$RC:$SSH_LOG"
    assert_not_contains "${n}: PROCY_END_TO_END=1 never uses a tunnel" "$CURL_LOG" "/tunnels"
    assert_contains "${n}: and says why" "$OUT$ERR" "PROCY_END_TO_END is set, so no tunnel is used."
    # shellcheck disable=SC2086
    run "${NEW[@]}" STUB_GO_EXIT=3 RPORT_END_TO_END=1 "${CMD}/"$c
    assert_eq "${n}: the legacy RPORT_END_TO_END=1 counts too" "4:" "$RC:$SSH_LOG"
    assert_not_contains "${n}: and never uses a tunnel" "$CURL_LOG" "/tunnels"
    # shellcheck disable=SC2086
    run "${NEW[@]}" STUB_GO_EXIT=3 STUB_NO_TUNNELS=1 "${CMD}/"$c
    assert_eq "${n}: an old server uses a tunnel, as before" 0 "$RC"
    assert_contains "${n}: the tunnel is for this computer's address" "$CURL_LOG" "acl=203.0.113.9"
    assert_contains "${n}: it says so" "$ERR" "This Procy server can't connect through a sign-in yet; using a tunnel."
    # shellcheck disable=SC2086
    run "${NEW[@]}" PROCY_DRIVE_PROGRAM="${WORK}/none" "${CMD}/"$c
    assert_eq "${n}: without the program it uses a tunnel" 0 "$RC"
    assert_contains "${n}: and says why" "$ERR" "${WORK}/none is not a program; using a tunnel."
done
# -- ends the options, for a device whose name begins with "-" (the website shows procy ssh -- '-x').
for c in "procy.sh ssh -- -x uptime" "procy.sh scp -- ${WORK}/x -x:/tmp/" "procy.sh rsync -d -- ${WORK}/x -x:/tmp/" \
    "procy.sh sshfs -- -x:/home ${WORK}/mnt"; do
    # shellcheck disable=SC2086 # the command and its arguments
    run "${CONNECT[@]}" "${CMD}/"$c
    assert_contains "procy ${c#procy.sh } looks the device -x up" "$CURL_LOG" "filter%5Bname%5D=-x"
    assert_not_contains "procy ${c#procy.sh } takes no option after --" "$ERR" "Usage"
done
for c in "procy.sh ssh -- dev1 uptime" "procy.sh scp -- ${WORK}/x dev1:/tmp/" "procy.sh rsync -- ${WORK}/x dev1:/tmp/" \
    "procy.sh sshfs -- dev1:/home ${WORK}/mnt"; do
    # shellcheck disable=SC2086 # the command and its arguments
    run "${CONNECT[@]}" "${CMD}/"$c
    assert_eq "procy ${c#procy.sh } works" 0 "$RC"
    assert_contains "procy ${c#procy.sh } connects" "$SSH_LOG" "ubuntu@procy-c1"
done
# The username from the ssh-user vault entry (a user who may not ask the server) is checked as the server's is: a
# newline would add lines to what procy_ssh_via prints (the ProxyCommand among them), a leading - would be an option.
for c in "procy-ssh.sh dev1 uptime" "procy-scp.sh dev1:/etc/hosts ${WORK}/x" "procy-rsync.sh ${WORK}/x dev1:/tmp/" "procy-sshfs.sh dev1:/home ${WORK}/mnt"; do
    n="${c%%.sh*}"
    for bad in $'admin\nprocy-c1\ntouch '"${WORK}/pwned" '-oProxyCommand=touch' 'a|b' $'a\rb'; do
        rm -f "${WORK}/pwned"
        # shellcheck disable=SC2086 # the command and its arguments
        run "${NEW[@]}" STUB_GO_EXIT=0 STUB_ROUTE_ERR=forbidden STUB_VAULT_USER="$bad" "${CMD}/"$c
        assert_eq "${n}: the vault username $(printf %q "$bad") is refused and nothing runs" "1:" "$RC:$SSH_LOG"
        assert_contains "${n}: and it says why" "$OUT$ERR" "can't be used"
        [ -e "${WORK}/pwned" ] && not_ok "${n}: the vault username ran a command"
    done
    # shellcheck disable=SC2086
    run "${NEW[@]}" STUB_GO_EXIT=0 STUB_ROUTE_ERR=forbidden "${CMD}/"$c
    assert_eq "${n}: a plain vault username works" 0 "$RC"
    assert_contains "${n}: and is used" "$SSH_LOG" "admin@procy-c1"
done
# What procy_ssh_via prints is taken only with as many lines as it prints.
via() { bash -c 'source "$1"; procy_read_via "$2" && printf "%s|" "${VIA[@]}"' _ "${BASH_COMMANDS}/procy-utils.sh" "$1" 2>&1; }
assert_eq "procy_read_via takes connect's 5 lines" "connect||u|procy-c1|pc|" "$(via $'connect\n\nu\nprocy-c1\npc')"
assert_eq "and tunnel's" "tunnel|o2|" "$(via $'tunnel\no2')"
assert_contains "and refuses a line more" "$(via $'connect\n\nu\nx\nprocy-c1\npc')" "Unexpected answer"
assert_contains "or less" "$(via $'connect\n\nu\nprocy-c1')" "Unexpected answer"
run "${NEW[@]}" PROCY_DRIVE_PROGRAM="${WORK}/none" PROCY_END_TO_END=1 "${CMD}/procy-ssh.sh" dev1 uptime
assert_eq "without the program and with PROCY_END_TO_END=1 nothing runs (exit 4)" "4:" "$RC:$SSH_LOG"
assert_not_contains "and no tunnel is opened" "$CURL_LOG" "/tunnels"

# The ProxyCommand runs the program with the device's id, through the shell, whatever the path of the program is.
PCBIN="${WORK}/pcbin"
mkdir -p "${PCBIN}" "${WORK}/my dir"
cp "${STUBS}/procy-drive" "${WORK}/my dir/it's 100% procy"
cat >"${PCBIN}/ssh" <<'EOF2'
#!/bin/bash
# runs the ProxyCommand as ssh does: %% is %, through sh -c
while [ $# -gt 0 ]; do [[ "$1" == ProxyCommand=* ]] && pc="${1#ProxyCommand=}"; shift; done
STUB_GO_EXIT=0 sh -c "${pc//%%/%}" </dev/null
EOF2
chmod +x "${PCBIN}/ssh"
run "${CONNECT[@]}" PROCY_DRIVE_PROGRAM="${WORK}/my dir/it's 100% procy" PATH="${PCBIN}:${STUBS}:/usr/bin:/bin" "${CMD}/procy-ssh.sh" dev1
assert_eq "a program path with a space, a quote and a % works in the ProxyCommand" 0 "$RC"
assert_contains "the ProxyCommand runs connect --stdio with the device's id" "$GO_LOG" "<connect><--stdio><--scheme><ssh><--><c1><22>"
pq="$(bash -c 'source "$1"; procy_proxy_command "/opt/a b/procy" "o 2" ssh "c'"'"'1 %h"' _ "${BASH_COMMANDS}/procy-utils.sh")"
assert_eq "ids and organizations are quoted for the shell and for ssh" \
    "'/opt/a b/procy' --org 'o 2' connect --stdio --scheme ssh -- 'c'\\''1 %%h' 22" "$pq"
run "${CONNECT[@]}" PROCY_DRIVE_PROGRAM="${WORK}/my dir/it's 100% procy" "${CMD}/procy-rsync.sh" "${WORK}/x" dev1:/tmp/
assert_contains "rsync gets the ProxyCommand in its own quotes" "$SSH_LOG" "-e ssh -o \"ProxyCommand='${WORK}/my dir/it'\\''s 100%% procy' connect"

echo "# status / metadata"
run "${NEW[@]}" "${CMD}/procy-status.sh"
assert_eq "procy-status prints .data" '{"version":"0.16.1"}' "$(jq -c . <<<"$OUT")"
run "${OLD[@]}" "${CMD}/rport-metadata.sh" dev1
assert_eq "rport-metadata prints vault key/values" '{"ssh-user":"admin"}' "$(jq -c . <<<"$OUT")"
run "${NEW[@]}" STUB_SSH_USERNAME=ubuntu STUB_CREDENTIALS='[]' "${CMD}/procy-metadata.sh" dev1
assert_eq "procy-metadata prints the same on a server with credentials" '{"ssh-user":"admin"}' "$(jq -c . <<<"$OUT")"
assert_not_contains "procy-metadata doesn't use the new routes" "$CURL_LOG" "/clients/c1/"

echo "# SSH username"
UNAME="GET https://new.example/api/v1/clients/c1/ssh-username -u newuser:newpass"
run "${NEW[@]}" STUB_SSH_USERNAME=ubuntu "${CMD}/procy-tunnel.sh" dev1
assert_eq "procy-tunnel uses the server's SSH username" "ubuntu|new.example|20001" "$OUT"
assert_contains "it asks for it with GET /clients/{id}/ssh-username" "$CURL_LOG" "$UNAME"
assert_not_contains "a server that knows the username is not asked for the vault" "$CURL_LOG" "/vault"
run "${NEW[@]}" STUB_SSH_USERNAME=ubuntu "${CMD}/procy-ssh.sh" dev1 uptime
assert_contains "procy-ssh signs in with it" "$SSH_LOG" "ssh://ubuntu@new.example:20001 uptime"
run "${NEW[@]}" STUB_SSH_USERNAME=ubuntu "${CMD}/procy-scp.sh" "${WORK}/x" dev1:/tmp/
assert_contains "procy-scp signs in with it" "$SSH_LOG" "ubuntu@new.example:/tmp/"
run "${NEW[@]}" STUB_SSH_USERNAME=ubuntu "${CMD}/procy-rsync.sh" "${WORK}/x" dev1:/tmp/
assert_contains "procy-rsync signs in with it" "$SSH_LOG" "ubuntu@new.example:/tmp/"
run "${NEW[@]}" STUB_SSH_USERNAME=ubuntu "${CMD}/procy-sshfs.sh" dev1:/home "${WORK}/mnt"
assert_contains "procy-sshfs signs in with it" "$SSH_LOG" "ubuntu@new.example:/home"
run "${NEW[@]}" STUB_SSH_USERNAME='CORP\jo smith' "${CMD}/procy-tunnel.sh" dev1
assert_eq "a domain and spaces in the username are kept" 'CORP\jo smith|new.example|20001' "$OUT"

run "${NEW[@]}" "${CMD}/procy-tunnel.sh" dev1
assert_eq "on an older server (no such route) the username is the ssh-user vault entry" "admin|new.example|20001" "$OUT"
assert_eq "an older server gets one request more: the devices, the device, the route, the entry and its value, the address" 6 "$(wc -l <"${WORK}/curl.log")"
assert_eq "the fallback prints nothing on stderr" "" "$ERR"
run "${NEW[@]}" STUB_ROUTE_ERR=method "${CMD}/procy-tunnel.sh" dev1
assert_eq "a 405 for the route means an older server too" "admin|new.example|20001" "$OUT"
run "${NEW[@]}" STUB_ROUTE_ERR=forbidden "${CMD}/procy-tunnel.sh" dev1
assert_eq "a user who may not use the route falls back to ssh-user" "admin|new.example|20001" "$OUT"

run "${NEW[@]}" STUB_ROUTE_ERR=no_device "${CMD}/procy-ssh.sh" dev1 uptime
assert_eq "an unknown device is an error, not an older server" 1 "$RC"
assert_contains "it shows the server's message" "$OUT" "HTTP 404 - Client with id=c1 not found."
assert_not_contains "it doesn't fall back to the vault" "$CURL_LOG" "/vault"
assert_eq "it doesn't run ssh" "" "$SSH_LOG"
run "${NEW[@]}" STUB_ROUTE_ERR=server "${CMD}/procy-tunnel.sh" dev1
assert_eq "a server error is an error" "1:" "$RC:$OUT"
assert_contains "the server error is shown" "$ERR" "HTTP 500 - internal failure"
assert_not_contains "a server error doesn't fall back to the vault" "$CURL_LOG" "/vault"
run "${NEW[@]}" STUB_ROUTE_ERR=down "${CMD}/procy-ssh.sh" dev1 uptime
assert_eq "a network failure is an error" 1 "$RC"
assert_contains "the network failure is shown" "$OUT" "Cannot reach new.example"
assert_not_contains "a network failure doesn't fall back to the vault" "$CURL_LOG" "/vault"
assert_eq "a network failure doesn't run ssh without a username" "" "$SSH_LOG"
run "${NEW[@]}" STUB_SSH_USERNAME= "${CMD}/procy-tunnel.sh" dev1
assert_eq "a device without a username is an error" "1:" "$RC:$OUT"
assert_contains "it says what to do" "$ERR" "No SSH username is saved for client dev1. Add an SSH credential"
for u in '-oProxyCommand=x' 'a|b' $'a\nb'; do
    run "${NEW[@]}" STUB_SSH_USERNAME="$u" "${CMD}/procy-tunnel.sh" dev1
    assert_eq "a username that would change the command is refused ($(printf %q "$u"))" "1:" "$RC:$OUT"
done
run "${NEW[@]}" STUB_SSH_USERNAME=ubuntu STUB_NO_TUNNELS=1 "${CMD}/procy-tunnel.sh" dev1 104 192.168.1.50
assert_not_contains "remote_host mode doesn't ask for a username" "$CURL_LOG" "ssh-username"

echo "# credentials"
CREDS='[{"id":1,"client_id":"c1","type":"ssh","username":"ubuntu","domain":"","label":"Admin","secret_kind":"private_key","default":true,"settings":{}},
{"id":2,"client_id":"c1","type":"ssh","username":"deploy","domain":"","label":"","secret_kind":"none","default":false,"settings":{}},
{"id":3,"client_id":"c1","type":"rdp","username":"jo","domain":"CORP","label":"Desk\u001b[31m","secret_kind":"password","default":true,"settings":{}}]'
CREDS_TABLE="$(cat <<'EOF'
TYPE  USERNAME  SECRET       DEFAULT  LABEL
ssh   ubuntu    private key  yes      Admin
ssh   deploy    none         no
rdp   CORP\jo   password     yes      Desk[31m
EOF
)"
run "${NEW[@]}" STUB_CREDENTIALS="$CREDS" "${CMD}/procy-credentials.sh" dev1
assert_eq "procy-credentials exits 0" 0 "$RC"
assert_eq "procy-credentials lists them, without control characters" "$CREDS_TABLE" "$OUT"
assert_contains "procy-credentials looks the device up by name" "$CURL_LOG" "GET https://new.example/api/v1/clients/c1/credentials -u newuser:newpass"
assert_not_contains "procy-credentials never asks for a secret" "$CURL_LOG" "reveal"
run "${NEW[@]}" STUB_CREDENTIALS="$CREDS" "${CMD}/procy.sh" credentials dev1 --json
assert_eq "procy credentials --json prints the list" "$(jq -c . <<<"$CREDS")" "$(jq -c . <<<"$OUT")"
run "${NEW[@]}" STUB_CREDENTIALS="$CREDS" "${CMD}/procy.sh" credentials --json dev1
assert_eq "--json may come first" "$(jq -c . <<<"$CREDS")" "$(jq -c . <<<"$OUT")"
run "${NEW[@]}" STUB_CREDENTIALS='[]' "${CMD}/procy-credentials.sh" dev1
assert_eq "no credentials exits 0 and prints nothing on stdout" "0:" "$RC:$OUT"
assert_eq "no credentials says so" "No credentials are saved for client dev1." "$ERR"
run "${NEW[@]}" STUB_CREDENTIALS='[]' "${CMD}/procy-credentials.sh" dev1 --json
assert_eq "no credentials with --json is an empty list" "[]" "$OUT"
for args in dev1 "dev1 --json"; do
    # shellcheck disable=SC2086 # two arguments
    run "${NEW[@]}" "${CMD}/procy-credentials.sh" $args
    assert_eq "on an older server 'procy credentials ${args}' exits 1 without output" "1:" "$RC:$OUT"
    assert_contains "it says the server is too old" "$ERR" "new.example does not support 'procy credentials' (it needs a newer Procy server)."
done
run "${NEW[@]}" STUB_ROUTE_ERR=no_device "${CMD}/procy-credentials.sh" dev1
assert_contains "a missing device is not an older server" "$ERR" "HTTP 404 - Client with id=c1 not found."
run "${NEW[@]}" STUB_ROUTE_ERR=forbidden "${CMD}/procy-credentials.sh" dev1
assert_eq "without permission procy-credentials exits 1" 1 "$RC"
assert_contains "without permission the server's reason is shown" "$ERR" "HTTP 403 - current user should belong"
run "${NEW[@]}" STUB_ROUTE_ERR=down "${CMD}/procy-credentials.sh" dev1
assert_contains "procy-credentials shows a network failure" "$ERR" "Cannot reach new.example"
run "${NEW[@]}" "${CMD}/procy-credentials.sh" nosuch
assert_contains "an unknown device name is an error" "$ERR" "Unable to find exact match for client: nosuch"
run "${CMD}/procy-credentials.sh"
assert_eq "procy-credentials without a device exits 1" 1 "$RC"
run "${CMD}/procy-credentials.sh" dev1 --reveal
assert_contains "an unknown option is refused" "$ERR" "Unknown option: --reveal"
run "${CMD}/procy.sh" help credentials
assert_eq "procy help credentials exits 0" 0 "$RC"
assert_contains "procy help credentials shows its help" "$OUT" "never shows a password or key"

echo "# deprecation notice on a terminal"
# script(1) gives the command a pty, so stderr is a terminal.
if command -v script >/dev/null 2>&1; then
    tty_out="$(env -i PATH="${STUBS}:/usr/bin:/bin" STUB_LOG_DIR="${WORK}" "${OLD[@]}" \
        script -qec "${CMD}/rport-tunnel.sh dev1" /dev/null 2>&1 | tr -d '\r')"
    assert_contains "rport-tunnel prints a deprecation notice when stderr is a terminal" "$tty_out" "rport-tunnel is deprecated; use procy-tunnel"
    assert_contains "rport-tunnel still prints its output on a terminal" "$tty_out" "admin|old.example|20001"
    tty_out="$(env -i PATH="${STUBS}:/usr/bin:/bin" STUB_LOG_DIR="${WORK}" "${NEW[@]}" \
        script -qec "${CMD}/procy-tunnel.sh dev1" /dev/null 2>&1 | tr -d '\r')"
    assert_not_contains "procy-tunnel prints no deprecation notice" "$tty_out" "deprecated"
else
    echo "skip deprecation-notice tty tests (no script(1))"
fi

echo "# remote desktop"
# rdp_bin PROGRAM [OS]: prints a bin dir with the curl stub, the needed system tools and only that remote desktop program.
rdp_bin() {
    local dir="${WORK}/rdp-$1" tool
    mkdir -p "$dir"
    for tool in basename bash cat dirname env grep head jq mkfifo mktemp readlink rm sed tail tr wc; do
        ln -sf "$(command -v "$tool")" "${dir}/${tool}"
    done
    ln -sf "${STUBS}/curl" "${dir}/curl"
    printf '#!/bin/bash\necho "%s"\n' "${2:-Linux}" >"${dir}/uname"
    chmod +x "${dir}/uname"
    [ "$1" == none ] || ln -sf "${STUBS}/stub-cmd" "${dir}/$1"
    echo "$dir"
}
RDP=("${NEW[@]}" STUB_NO_TUNNELS=1 STUB_TUNNEL_HOST=node2.example STUB_CREDENTIALS="$CREDS")
run "${RDP[@]}" PATH="$(rdp_bin xfreerdp)" "${CMD}/procy-rdp.sh" dev1
assert_eq "procy-rdp exits 0" 0 "$RC"
assert_eq "procy-rdp runs FreeRDP with the saved username" 'xfreerdp /v:node2.example:20002 /dynamic-resolution +clipboard /u:CORP\jo' "$SSH_LOG"
assert_contains "it opens a tunnel to port 3389 of the client" "$CURL_LOG" "tunnels?remote=127.0.0.1%3A3389&scheme=rdp&acl=203.0.113.9"
assert_not_contains "it needs no SSH username" "$CURL_LOG" "ssh-username"
assert_not_contains "it never asks for a secret" "$CURL_LOG" "reveal"
run "${RDP[@]}" PATH="$(rdp_bin xfreerdp)" "${CMD}/procy.sh" rdp -u 'jo smith' dev1 3390
assert_contains "procy rdp -u" "$SSH_LOG" "/u:jo smith"
assert_contains "procy rdp with another port" "$CURL_LOG" "remote=127.0.0.1%3A3390"
run "${RDP[@]}" PATH="$(rdp_bin xfreerdp)" "${CMD}/procy.sh" rdp -u jo -- -x
assert_contains "procy rdp -- -x looks the device -x up" "$CURL_LOG" "filter%5Bname%5D=-x"
run "${RDP[@]}" PATH="$(rdp_bin xfreerdp)" "${CMD}/procy.sh" rdp -- dev1
assert_eq "procy rdp -- dev1 works" 0 "$RC"
run "${RDP[@]}" PATH="$(rdp_bin xfreerdp)" "${CMD}/procy-rdp.sh" dev1 3389 192.168.1.50
assert_contains "another host behind the client" "$CURL_LOG" "remote=192.168.1.50%3A3389"
assert_not_contains "the client's saved username isn't used for it" "$SSH_LOG" "/u:"
run "${NEW[@]}" STUB_NO_TUNNELS=1 PATH="$(rdp_bin xfreerdp)" "${CMD}/procy-rdp.sh" dev1
assert_eq "an older server without credentials works, without a username" "0:xfreerdp /v:new.example:20002 /dynamic-resolution +clipboard" "$RC:$SSH_LOG"
run "${RDP[@]}" PATH="$(rdp_bin remmina)" "${CMD}/procy-rdp.sh" dev1
assert_eq "Remmina gets an address with the username" 'remmina -c rdp://CORP%5Cjo@node2.example:20002' "$SSH_LOG"
run "${RDP[@]}" PATH="$(rdp_bin rdesktop)" "${CMD}/procy-rdp.sh" dev1
assert_eq "rdesktop gets the username" 'rdesktop -u CORP\jo node2.example:20002' "$SSH_LOG"
run "${RDP[@]}" PATH="$(rdp_bin mstsc.exe)" "${CMD}/procy-rdp.sh" dev1
assert_eq "Windows (WSL, Git Bash) opens mstsc" 'mstsc.exe /v:node2.example:20002' "$SSH_LOG"
assert_contains "the username to type is shown" "$ERR" 'Sign in as: CORP\jo'
run "${RDP[@]}" PATH="$(rdp_bin open Darwin)" "${CMD}/procy-rdp.sh" dev1
RDP_FILE="${SSH_LOG#open }"
assert_contains "macOS opens a .rdp file" "$RDP_FILE" "/procy.rdp"
assert_eq "it has the address and username" $'full address:s:node2.example:20002\nusername:s:CORP\\jo\nprompt for credentials:i:1' "$(tr -d '\r' <"$RDP_FILE")"
rm -f "$RDP_FILE" && rmdir "$(dirname "$RDP_FILE")"
run "${NEW[@]}" STUB_NO_TUNNELS=1 PATH="$(rdp_bin open Darwin)" "${CMD}/procy-rdp.sh" dev1
RDP_FILE="${SSH_LOG#open }"
assert_eq "macOS without a username" $'0:full address:s:new.example:20002\nprompt for credentials:i:1' "$RC:$(tr -d '\r' <"$RDP_FILE")"
rm -f "$RDP_FILE" && rmdir "$(dirname "$RDP_FILE")"
RDPC=("${NEW[@]}" STUB_GO_EXIT=0 STUB_CREDENTIALS="$CREDS")
run "${RDPC[@]}" STUB_FORWARD_STAY=1 PATH="$(rdp_bin xfreerdp)" "${CMD}/procy-rdp.sh" dev1
assert_eq "procy-rdp through forward exits 0" 0 "$RC"
assert_eq "FreeRDP connects to the random local port of the forward" 'xfreerdp /v:127.0.0.1:49152 /dynamic-resolution +clipboard /u:CORP\jo' "$SSH_LOG"
assert_contains "the forward has a random local port and prints it" "$GO_LOG" "<forward><--local><0><--print-port><--scheme><rdp><--><c1><3389>"
assert_contains "the forward is stopped after the program exits" "$GO_LOG" "stopped"
assert_not_contains "no tunnel is opened" "$CURL_LOG" "/tunnels"
assert_contains "what the forward says is shown" "$ERR" "Encrypted from this computer to dev1."
run "${RDPC[@]}" PATH="$(rdp_bin xfreerdp)" "${CMD}/procy-rdp.sh" dev1 3390 192.168.1.50
assert_contains "another host and port behind the client" "$GO_LOG" "<--><c1><192.168.1.50:3390>"
run "${RDPC[@]}" PATH="$(rdp_bin open Darwin)" "${CMD}/procy-rdp.sh" dev1
RDP_FILE="${SSH_LOG#open }"
assert_eq "the .rdp file of macOS has the local port" $'0:full address:s:127.0.0.1:49152\nusername:s:CORP\\jo\nprompt for credentials:i:1' "$RC:$(tr -d '\r' <"$RDP_FILE")"
rm -f "$RDP_FILE" && rmdir "$(dirname "$RDP_FILE")"
assert_contains "on macOS the forward stays until Ctrl+C" "$ERR" "Ctrl+C"
for code in 1 2 4; do
    run "${RDPC[@]}" STUB_GO_EXIT=$code PATH="$(rdp_bin xfreerdp)" "${CMD}/procy-rdp.sh" dev1
    want=1
    [ "$code" -eq 2 ] && want=2
    assert_eq "procy-rdp: exit ${code} of the forward exits ${want} and opens no program" "${want}:" "$RC:$SSH_LOG"
    assert_not_contains "procy-rdp: exit ${code} of the forward opens no tunnel" "$CURL_LOG" "/tunnels"
done
run "${RDPC[@]}" STUB_GO_EXIT=2 STUB_GO_MSG="$REFUSES_PEOPLE" PATH="$(rdp_bin xfreerdp)" "${CMD}/procy-rdp.sh" dev1
assert_contains "procy-rdp: a device that refuses people is said" "$ERR" "$REFUSES_PEOPLE"
assert_not_contains "procy-rdp: and nothing about SSH" "$ERR" "ssh"
run "${RDP[@]}" STUB_TUNNEL_REFUSE=off PATH="$(rdp_bin xfreerdp)" "${CMD}/procy-rdp.sh" dev1
assert_eq "procy-rdp: an old server whose tunnel is refused by public ports exits 2 and opens no program" "2:" "$RC:$SSH_LOG"
assert_contains "procy-rdp: it says that neither way works" "$ERR" "$FALLBACK"
assert_not_contains "procy-rdp: and nothing about SSH" "$ERR" "ssh"
run "${RDP[@]}" PROCY_END_TO_END=1 PATH="$(rdp_bin xfreerdp)" "${CMD}/procy-rdp.sh" dev1
assert_eq "procy-rdp: PROCY_END_TO_END=1 on an old server exits 1" "1:" "$RC:$SSH_LOG"
assert_not_contains "procy-rdp: and opens no tunnel" "$CURL_LOG" "/tunnels"
run "${RDP[@]}" RPORT_END_TO_END=1 PATH="$(rdp_bin xfreerdp)" "${CMD}/procy-rdp.sh" dev1
assert_eq "procy-rdp: the legacy RPORT_END_TO_END=1 counts too" "1:" "$RC:$SSH_LOG"
run "${RDP[@]}" PATH="$(rdp_bin xfreerdp)" "${CMD}/procy-rdp.sh" dev1
assert_contains "procy-rdp on an old server says it uses a tunnel" "$ERR" "This Procy server can't connect through a sign-in yet; using a tunnel."
run "${RDP[@]}" PATH="$(rdp_bin none)" "${CMD}/procy-rdp.sh" dev1
assert_eq "without a remote desktop program it fails" 1 "$RC"
assert_contains "it says so" "$ERR" "No remote desktop program found"
assert_eq "it opens no tunnel then" "" "$CURL_LOG"
run "${RDP[@]}" PATH="$(rdp_bin xfreerdp)" STUB_CLIENT_STATE=disconnected "${CMD}/procy-rdp.sh" dev1
assert_eq "an offline client starts nothing" "1:" "$RC:$SSH_LOG"
assert_contains "it says the client is offline" "$ERR" "not connected"
run "${RDP[@]}" PATH="$(rdp_bin xfreerdp)" "${CMD}/procy-rdp.sh" -u $'a\nb' dev1
assert_eq "a username with control characters is refused" "1:" "$RC:$SSH_LOG"

echo "# drives"
if bash_only "the download of the program"; then
# A release with a program that prints its arguments, one to a line.
DRIVES="${WORK}/drives"
mkdir -p "${DRIVES}/bin" "${DRIVES}/release"
DRIVE_VERSION="$(jq -r .version "${BASH_COMMANDS}/package.json")"
cat >"${DRIVES}/release/procy-drive-linux-amd64" <<EOF2
#!/bin/bash
if [ "\$1" == version ]; then echo "${DRIVE_VERSION}"; exit; fi
echo "org=\${PROCY_ORG:-}"
printf '<%s>\n' "\$@"
EOF2
(cd "${DRIVES}/release" && sha256sum procy-drive-linux-amd64 >checksums.txt)
cat >"${DRIVES}/bin/curl" <<'EOF2'
#!/bin/bash
echo "$*" >>"${STUB_LOG_DIR}/curl.log"
while [ $# -gt 1 ]; do [ "$1" == -o ] && to="$2"; shift; done
cp "${RELEASE}/${1##*/}" "$to" 2>/dev/null || exit 22
EOF2
cat >"${DRIVES}/bin/uname" <<'EOF2'
#!/bin/bash
if [ "$1" == -s ]; then echo "${SYSTEM:-Linux}"; else echo "${MACHINE:-x86_64}"; fi
EOF2
chmod +x "${DRIVES}/bin/"*
DENV=(PATH="${DRIVES}/bin:/usr/bin:/bin" RELEASE="${DRIVES}/release" XDG_DATA_HOME="${DRIVES}/data")
PROGRAM="${DRIVES}/data/procy/bin/procy-drive"
run "${DENV[@]}" "${CMD}/procy.sh" mounts
assert_eq "procy mounts needs no program when nothing is mapped" "0:No drives are mapped.::" "$RC:$OUT:$ERR:$CURL_LOG"
run "${DENV[@]}" "${CMD}/procy.sh" mounts --json
assert_eq "nor with --json" "0:[]:" "$RC:$OUT:$CURL_LOG"
run "${DENV[@]}" "${CMD}/procy.sh" unmount /mnt/x
assert_eq "nor does procy unmount" "1:" "$RC:$CURL_LOG"
run "${DENV[@]}" "${CMD}/procy.sh" help mount
assert_contains "nor does the help" "$RC:$OUT" "0:Usage: procy mount"
run "${DENV[@]}" SYSTEM=Darwin "${CMD}/procy.sh" mount dev1:/x y
assert_contains "macOS has no drives yet" "$RC:$ERR" "macOS"
run "${DENV[@]}" SYSTEM=MINGW64_NT-10.0 "${CMD}/procy.sh" mount dev1:/x y
assert_contains "Windows has another program" "$RC:$ERR" "install.ps1"
run "${DENV[@]}" MACHINE=riscv64 "${CMD}/procy.sh" mount dev1:/x y
assert_contains "an unknown processor is named" "$RC:$ERR" "riscv64"
run "${DENV[@]}" MACHINE=aarch64 "${CMD}/procy.sh" mount dev1:/x y
assert_contains "a missing file is explained" "$RC:$ERR" "try again in a few minutes"
echo "$(printf '0%.0s' {1..64})  procy-drive-linux-arm64" >>"${DRIVES}/release/checksums.txt"
cp "${DRIVES}/release/procy-drive-linux-amd64" "${DRIVES}/release/procy-drive-linux-arm64"
run "${DENV[@]}" MACHINE=aarch64 "${CMD}/procy.sh" mount dev1:/x y
assert_contains "a wrong checksum is refused" "$RC:$ERR" "damaged"
assert_eq "and nothing is left of it" "" "$(find "${DRIVES}/data" -type f)"
run "${DENV[@]}" "${CMD}/procy.sh" --org Beta mount --read-only --as 'CORP\jo' -- '-rf:/a b' '~/it'\''s'
assert_eq "procy mount downloads the program and passes all on" \
    "0:org=Beta|<mount>|<--read-only>|<--as>|<CORP\jo>|<-->|<-rf:/a b>|<~/it's>" "$RC:$(paste -sd'|' <<<"$OUT")"
assert_contains "from the release of this version" "$CURL_LOG" "https://github.com/pohcee/procy-cli/releases/download/${DRIVE_VERSION}/procy-drive-linux-amd64"
assert_eq "with nothing left but the program" "$PROGRAM" "$(find "${DRIVES}/data" -type f)"
run "${DENV[@]}" "${CMD}/procy-mount.sh" dev1:/x y
assert_eq "the second time it is there" "0:" "$RC:$CURL_LOG"
sed -i 's/echo "[0-9.]*"; exit/echo "0.0.1"; exit/' "$PROGRAM"
run "${DENV[@]}" "${CMD}/procy.sh" unmount --all
assert_eq "an older one still unmaps" "0:" "$RC:$CURL_LOG"
run "${DENV[@]}" "${CMD}/procy.sh" mount dev1:/x y
assert_contains "and is replaced for the next drive" "$RC:$CURL_LOG" "procy-drive-linux-amd64"
run PATH=/usr/bin:/bin PROCY_DRIVE_PROGRAM=/bin/echo "${CMD}/procy.sh" mount a b
assert_eq "PROCY_DRIVE_PROGRAM names another program" "mount a b" "$OUT"
run PATH=/usr/bin:/bin PROCY_DRIVE_PROGRAM="${STUBS}/procy-drive" STUB_GO_EXIT=2 \
    STUB_GO_MSG="dev1 doesn't accept connections made by the Procy server (its [connections] accept_from_server setting). Use procy sshfs dev1 instead." \
    "${CMD}/procy.sh" mount dev1:/x y
assert_eq "procy mount passes on a device's refusal and its exit status" \
    "2:Error: dev1 doesn't accept connections made by the Procy server (its [connections] accept_from_server setting). Use procy sshfs dev1 instead." "$RC:$ERR"
fi

echo "# the Go program for connections"
if bash_only "the download of the program"; then
GREL="${WORK}/go-release"
mkdir -p "$GREL"
for sys in linux-amd64 linux-arm linux-386 darwin-arm64 darwin-amd64; do
    cat >"${GREL}/procy-drive-${sys}" <<EOF2
#!/bin/bash
if [ "\$1" == version ]; then echo "${DRIVE_VERSION}"; exit; fi
echo "${sys} org=\${PROCY_ORG:-} profile=\${PROCY_PROFILE:-} host=\${PROCY_HOST_ARG:-}"
printf '<%s>' "\$@"
echo
EOF2
done
(cd "$GREL" && sha256sum procy-drive-* >checksums.txt)
gorun() { local data="${WORK}/godata-$1"; shift; rm -rf "$data"; run PATH="${DRIVES}/bin:/usr/bin:/bin" RELEASE="$GREL" XDG_DATA_HOME="$data" "$@"; }
gorun 1 "${CMD}/procy.sh" forward web-01 8080
assert_eq "procy forward runs the program's forward" "0:linux-amd64 org= profile= host=|<forward><web-01><8080>" "$RC:$(paste -sd'|' <<<"$OUT")"
assert_contains "it downloads the program of this version first" "$CURL_LOG" "releases/download/${DRIVE_VERSION}/procy-drive-linux-amd64"
gorun 2 "${CMD}/procy.sh" --org Beta --profile ops --host h.example forward --local 9000 -- -x 127.0.0.1:80
assert_eq "procy forward passes the options and what procy resolved on" \
    "0:linux-amd64 org=Beta profile=ops host=h.example|<forward><--local><9000><--><-x><127.0.0.1:80>" "$RC:$(paste -sd'|' <<<"$OUT")"
gorun 3 "${CMD}/procy.sh" connect --stdio web-01 22
assert_eq "procy connect runs the program's connect" "0:<connect><--stdio><web-01><22>" "$RC:$(tail -n1 <<<"$OUT")"
gorun 11 "${CMD}/procy.sh" service restart --yes
assert_eq "procy service runs the program's service" "0:<service><restart><--yes>" "$RC:$(tail -n1 <<<"$OUT")"
gorun 12 "${CMD}/procy.sh" status --switches --json
assert_eq "procy status --switches runs the program's status" "0:<status><--switches><--json>" "$RC:$(tail -n1 <<<"$OUT")"
gorun 13 "${CMD}/procy.sh" status --json --switches
assert_eq "in any order" "0:<status><--json><--switches>" "$RC:$(tail -n1 <<<"$OUT")"
gorun 14 "${CMD}/procy.sh" help service
assert_eq "procy help service is the program's" "0:<service><--help>" "$RC:$(tail -n1 <<<"$OUT")"
gorun 4 MACHINE=armv7l "${CMD}/procy.sh" forward web-01 8080
assert_contains "32-bit ARM gets procy-drive-linux-arm" "$RC:$OUT" "0:linux-arm "
gorun 5 MACHINE=i686 "${CMD}/procy.sh" forward web-01 8080
assert_contains "32-bit x86 gets procy-drive-linux-386" "$RC:$OUT" "0:linux-386 "
gorun 6 SYSTEM=Darwin MACHINE=arm64 "${CMD}/procy.sh" forward web-01 8080
assert_contains "a Mac with Apple silicon gets procy-drive-darwin-arm64" "$RC:$OUT" "0:darwin-arm64 "
gorun 7 SYSTEM=Darwin MACHINE=x86_64 "${CMD}/procy.sh" connect --check web-01 22
assert_contains "an Intel Mac gets procy-drive-darwin-amd64" "$RC:$OUT" "0:darwin-amd64 "
gorun 8 MACHINE=mips "${CMD}/procy.sh" forward web-01 8080
assert_eq "on a processor without a program, procy forward exits 1" "1:" "$RC:$OUT"
assert_contains "and says there is no program for this computer" "$ERR" "There is no procy-drive for this computer (mips)."
gorun 9 SYSTEM=Darwin MACHINE=arm64 "${CMD}/procy.sh" mount dev1:/x y
assert_contains "procy mount on a Mac still refuses" "$RC:$ERR" "1:❌ Error: Drives work on Linux and Windows, not on macOS yet."
assert_eq "and downloads nothing" "" "$CURL_LOG"
gorun 10 MACHINE=armv7l "${CMD}/procy.sh" mount dev1:/x y
assert_contains "nor on 32-bit Linux" "$RC:$ERR" "1:❌ Error: There is no procy-drive for this computer (armv7l)"
run "${GO[@]}" "${CMD}/procy.sh" forward --help
assert_contains "procy forward --help is the program's" "$GO_LOG" "<forward><--help>"
run "${CMD}/procy.sh" help
assert_contains "procy help lists forward" "$OUT" "  forward DEVICE [HOST:]PORT"
assert_contains "procy help lists connect" "$OUT" "  connect --stdio DEVICE [HOST:]PORT"
fi

echo "# completion"
if bash_only "completion (the Go tests have it)"; then
comp_out="$(PATH="${STUBS}:/usr/bin:/bin" bash -c '
    source "$1"
    _procy_get_clients() { printf "dev1\ndev2\nother\n"; }
    for c in procy-ssh rport-ssh procy-rdp procy-tunnel rport-tunnel procy-scp rport-scp procy-metadata rport-metadata procy-credentials procy-rsync rport-rsync procy-sshfs rport-sshfs; do
        complete -p "$c" >/dev/null 2>&1 || echo "missing:$c"
    done
    for c in procy-ssh rport-ssh; do
        COMP_WORDS=("$c" "de"); COMP_CWORD=1; _procy_completion; echo "$c:${COMPREPLY[*]}"
    done
    for c in procy-scp rport-scp; do
        COMP_WORDS=("$c" "dev1:/tmp/x" "de"); COMP_CWORD=2; _procy_completion; echo "$c:${COMPREPLY[*]:-none}"
    done
    d() { COMP_WORDS=("$@"); COMP_CWORD=$((${#COMP_WORDS[@]} - 1)); _procy_completion; echo "${COMP_WORDS[*]}=>${COMPREPLY[*]:-none}"; }
    cd "$2" && mkdir -p a-folder
    d procy-mount de
    d procy-mount --read-only de
    d procy-mount dev1 : /x
    d procy-mount dev1 : /x a-f
    d procy-mount --as de
    d procy-mount --r
    d procy-unmount --f
    d procy-unmount /mnt/
    for w in de --; do
        COMP_WORDS=(procy-credentials "$w"); COMP_CWORD=1; _procy_completion; echo "procy-credentials $w:${COMPREPLY[*]}"
    done
    for c in procy-sshfs rport-sshfs; do
        COMP_WORDS=("$c" "dev1:/x" "de"); COMP_CWORD=2; _procy_completion; echo "$c:${COMPREPLY[*]:-none}"
    done
' _ "${BASH_COMMANDS}/completion.sh" "${WORK}")"
assert_not_contains "completion is registered for both names" "$comp_out" "missing:"

assert_contains "procy-ssh completes client names" "$comp_out" "procy-ssh:dev1 dev2"
assert_contains "rport-ssh completes client names" "$comp_out" "rport-ssh:dev1 dev2"
assert_contains "procy-mount completes client names" "$comp_out" "procy-mount de=>dev1 dev2"
assert_contains "procy-mount completes client names after options" "$comp_out" "procy-mount --read-only de=>dev1 dev2"
assert_contains "procy-mount completes no remote folder" "$comp_out" "procy-mount dev1 : /x=>none"
assert_contains "procy-mount completes where the drive goes" "$comp_out" "procy-mount dev1 : /x a-f=>a-folder"
assert_contains "procy-mount completes no account" "$comp_out" "procy-mount --as de=>none"
assert_contains "procy-mount completes options" "$comp_out" "procy-mount --r=>--read-only"
assert_contains "procy-unmount completes options" "$comp_out" "procy-unmount --f=>--forget"
assert_contains "procy-unmount completes nothing without the program" "$comp_out" "procy-unmount /mnt/=>none"
assert_contains "procy-credentials completes client names" "$comp_out" "procy-credentials de:dev1 dev2"
assert_contains "procy-credentials completes --json" "$comp_out" "procy-credentials --:--json"
assert_contains "procy-scp stops after a remote arg" "$comp_out" "procy-scp:none"
assert_contains "rport-scp stops after a remote arg" "$comp_out" "rport-scp:none"
assert_contains "procy-sshfs completes only the first arg" "$comp_out" "procy-sshfs:none"
assert_contains "rport-sshfs completes only the first arg" "$comp_out" "rport-sshfs:none"
CHOME="${WORK}/chome"
mkdir -p "${CHOME}/.config/procy"
echo '{"host":"h","token":"t","organizations":[{"id":"o1","name":"Acme"},{"id":"o2","name":"Beta"}]}' >"${CHOME}/.config/procy/session.json"
printf '[ci]\ncredentials=a:b\n[ops]\ncredentials=c:d\n' >"${CHOME}/.config/procy/credentials"
pcomp_out="$(HOME="${CHOME}" PATH="${STUBS}:/usr/bin:/bin" bash -c '
    source "$1"
    complete -p procy >/dev/null 2>&1 || echo "missing:procy"
    _procy_get_clients() { printf "dev1\ndev2\nother\n"; echo "org=${_PROCY_COMP_ORG:-}" >&2; }
    c() { COMP_WORDS=("$@"); COMP_CWORD=$((${#COMP_WORDS[@]} - 1)); _procy_main_completion; echo "${COMP_WORDS[*]}=>${COMPREPLY[*]:-none}"; }
    c procy ss
    c procy --org Beta ssh de
    c procy --org ""
    c procy --profile ""
    c procy org use B
    c procy --org=Acme scp dev1:/x de
    c procy help tu
    c procy cre
    c procy vers
    c procy --vers
    c procy credentials de
    c procy forw
    c procy con
    c procy forward de
    c procy connect --stdio de
    c procy serv
    c procy service re
    c procy service logs re
    c procy status --s
' _ "${BASH_COMMANDS}/completion.sh" 2>&1)"
assert_not_contains "completion is registered for procy" "$pcomp_out" "missing:procy"
assert_contains "procy completes commands" "$pcomp_out" "procy ss=>ssh sshfs"
assert_contains "procy ssh completes client names" "$pcomp_out" "procy --org Beta ssh de=>dev1 dev2"
assert_contains "procy ssh completion lists the clients of --org" "$pcomp_out" "org=Beta"
assert_contains "procy --org completes organizations" "$pcomp_out" "procy --org =>Acme o1 Beta o2"
assert_contains "procy --profile completes profiles" "$pcomp_out" "procy --profile =>ci ops"
assert_contains "procy org use completes organizations" "$pcomp_out" "procy org use B=>Beta"
assert_contains "procy scp stops after a remote arg" "$pcomp_out" "procy --org=Acme scp dev1:/x de=>none"
assert_contains "procy completes the credentials command" "$pcomp_out" "procy cre=>credentials"
assert_contains "procy completes the version command" "$pcomp_out" "procy vers=>version"
assert_contains "procy completes --version" "$pcomp_out" "procy --vers=>--version"
assert_contains "procy credentials completes client names" "$pcomp_out" "procy credentials de=>dev1 dev2"
assert_contains "procy help completes commands" "$pcomp_out" "procy help tu=>tunnel"
assert_contains "procy completes forward" "$pcomp_out" "procy forw=>forward"
assert_contains "procy completes connect" "$pcomp_out" "procy con=>connect"
assert_contains "procy forward completes client names" "$pcomp_out" "procy forward de=>dev1 dev2"
assert_contains "procy connect completes client names after options" "$pcomp_out" "procy connect --stdio de=>dev1 dev2"
assert_contains "procy completes service" "$pcomp_out" "procy serv=>service"
assert_contains "procy service completes its commands" "$pcomp_out" "procy service re=>restart"
assert_contains "and only once" "$pcomp_out" "procy service logs re=>none"
assert_contains "procy status completes --switches" "$pcomp_out" "procy status --s=>--switches"
fi

echo "# procy dispatcher"
P="${CMD}/procy.sh"
run "${NEW[@]}" "$P" clients --json
assert_eq "procy clients --json exits 0" 0 "$RC"
assert_eq "procy clients --json prints what procy-clients prints" "$NEW_JSON_OUT" "$OUT"
assert_contains "procy clients uses PROCY_CREDENTIALS" "$CURL_LOG" "-u newuser:newpass"
run "${NEW[@]}" "$P" status
assert_eq "procy status prints .data" '{"version":"0.16.1"}' "$(jq -c . <<<"$OUT")"
DISPATCHED="$RC:$OUT:$ERR"
run "${NEW[@]}" "${CMD}/procy-status.sh"
assert_eq "procy status prints what procy-status prints" "$RC:$OUT:$ERR" "$DISPATCHED"
run "${NEW[@]}" "$P" status --json
assert_eq "procy status still refuses other options" 1 "$RC"
assert_eq "and doesn't run the program" "" "$GO_LOG"
run "${NEW[@]}" STUB_TUNNEL_HOST=node2.example "$P" ssh dev1 uptime
assert_contains "procy ssh connects through the tunnel" "$SSH_LOG" "ssh://admin@node2.example:20001 uptime"
run "$P" help
assert_eq "procy help exits 0" 0 "$RC"
for c in login logout whoami orgs "org use" clients ssh rdp scp rsync sshfs tunnel status metadata credentials version; do
    assert_contains "procy help lists ${c}" "$OUT" "  ${c}"
done
run "$P" help tunnel
assert_contains "procy help tunnel shows procy-tunnel's help" "$OUT" "Create or reuse a tunnel"
VERSION="$(jq -r .version "${ROOT}/package.json")"
# the Bash files stay at their last release
[ -z "${PROCY_TEST_BASH:-}" ] || VERSION="$(jq -r .version "${BASH_COMMANDS}/package.json")"
run "$P" version
assert_eq "procy version prints the version" "0:${VERSION}" "$RC:$OUT"
run "$P" --version
assert_eq "procy --version prints the version" "0:${VERSION}" "$RC:$OUT"
ln -s "$P" "${WORK}/procy-link"
run "${WORK}/procy-link" version
assert_eq "procy version works through a link" "0:${VERSION}" "$RC:$OUT"
run "$P" version extra
assert_contains "procy version takes no arguments" "$RC:$ERR" "procy version takes no arguments"
run "$P" help version
assert_contains "procy help version shows its help" "$RC:$OUT" "0:Usage: procy version"
if bash_only "a missing package.json"; then
mkdir "${WORK}/nopackage"
cp "${BASH_COMMANDS}/procy.sh" "${BASH_COMMANDS}/procy-utils.sh" "${WORK}/nopackage"
run "${WORK}/nopackage/procy.sh" version
assert_contains "procy version without package.json fails" "$RC:$ERR" "1:❌ Error: package.json is missing"
fi
run "$P" frobnicate
assert_eq "procy with an unknown command exits 1" 1 "$RC"
assert_contains "procy names the unknown command" "$ERR" "Unknown command: frobnicate"
run "$P"
assert_eq "procy without a command exits 1" 1 "$RC"

echo "# PROCY_TOKEN and precedence"
run PROCY_HOST=new.example PROCY_TOKEN=bearer-secret "${CMD}/procy-clients.sh" --json
assert_eq "PROCY_TOKEN works" 0 "$RC"
assert_contains "PROCY_TOKEN is sent as a bearer token" "$CURL_LOG" "GET https://new.example/api/v1/clients -H Bearer bearer-secret"
assert_not_contains "PROCY_TOKEN is not on curl's command line" "$CURL_ARGV" "bearer-secret"
run PROCY_HOST=new.example PROCY_TOKEN=bearer-secret STUB_HTTP_CODE=401 "${CMD}/procy-clients.sh" --json
assert_contains "HTTP 401 with PROCY_TOKEN names PROCY_TOKEN" "$ERR" "Check PROCY_TOKEN"
run "${NEW[@]}" PROCY_TOKEN=bearer-secret "${CMD}/procy-clients.sh" --json
assert_contains "PROCY_CREDENTIALS wins over PROCY_TOKEN" "$CURL_LOG" "-u newuser:newpass"
run "${NEW[@]}" PROCY_ORG=o2 "${CMD}/procy-clients.sh" --json
assert_eq "PROCY_ORG with PROCY_CREDENTIALS is refused" 1 "$RC"
assert_contains "the refusal says an API token is bound to one organization" "$ERR" "PROCY_CREDENTIALS is an API token bound to one organization"
assert_eq "the refusal sends no request" "" "$CURL_LOG"
run "${NEW[@]}" "$P" --org o2 clients --json
assert_eq "procy --org with PROCY_CREDENTIALS is refused" 1 "$RC"

echo "# profiles"
CFG="${WORK}/home/.config/procy"
mkdir -p "${CFG}"
cat >"${CFG}/credentials" <<'EOF'
# automation tokens
[ci]
host = ci.example
credentials = ciuser:ci=secret

[nohost]
credentials=nh:pw
EOF
chmod 600 "${CFG}/credentials"
run "$P" --profile ci clients --json
assert_eq "procy --profile exits 0" 0 "$RC"
assert_contains "the profile's credentials are used (values may contain =)" "$CURL_LOG" "GET https://ci.example/api/v1/clients -u ciuser:ci=secret"
assert_not_contains "profile credentials are not on curl's command line" "$CURL_ARGV" "ci=secret"
assert_eq "a 0600 credentials file gives no warning" "" "$ERR"
run PROCY_PROFILE=ci "${CMD}/procy-clients.sh" --json
assert_contains "PROCY_PROFILE works for procy-* commands" "$CURL_LOG" "https://ci.example/api/v1/clients -u ciuser:ci=secret"
run PROCY_HOST=env.example "$P" --profile ci --host other.example clients --json
assert_contains "procy --host wins over the profile's host" "$CURL_LOG" "https://other.example/api/v1/clients -u ciuser:ci=secret"
run PROCY_HOST=env.example "$P" --profile nohost clients --json
assert_contains "a profile without host= uses PROCY_HOST" "$CURL_LOG" "https://env.example/api/v1/clients -u nh:pw"
run "$P" --profile nope clients --json
assert_eq "an unknown profile exits 1" 1 "$RC"
assert_contains "an unknown profile is named" "$ERR" "Profile 'nope' not found"
run "${NEW[@]}" PROCY_PROFILE=ci "${CMD}/procy-clients.sh" --json
assert_contains "PROCY_CREDENTIALS wins over a profile" "$CURL_LOG" "-u newuser:newpass"
assert_contains "the ignored profile is reported" "$ERR" "used instead of profile 'ci'"
run PROCY_HOST=new.example PROCY_TOKEN=t1 PROCY_PROFILE=ci "${CMD}/procy-clients.sh" --json
assert_contains "PROCY_TOKEN wins over a profile" "$CURL_LOG" "-H Bearer t1"
run PROCY_PROFILE=ci PROCY_ORG=o2 "${CMD}/procy-clients.sh" --json
assert_eq "PROCY_ORG with a profile is refused" 1 "$RC"
chmod 644 "${CFG}/credentials"
run "$P" --profile ci clients --json
assert_contains "a world-readable credentials file is warned about" "$ERR" "readable by other users"
chmod 600 "${CFG}/credentials"

echo "# login"
SESSION="${CFG}/session.json"
run STUB_LOGIN_SEQ=denied "$P" login --host srv.example
assert_eq "a denied login exits 1" 1 "$RC"
assert_contains "a denied login says so" "$ERR" "The sign-in was denied in the browser."
assert_eq "a denied login stores no session" no "$([ -e "${SESSION}" ] && echo yes || echo no)"
run STUB_LOGIN_SEQ=pending,expired "$P" login --host srv.example
assert_eq "an expired login exits 1" 1 "$RC"
assert_contains "an expired login says so" "$ERR" "The sign-in code expired before it was approved"
assert_eq "an expired login stores no session" no "$([ -e "${SESSION}" ] && echo yes || echo no)"
run "$P" login
assert_eq "login without a host exits 1" 1 "$RC"
assert_contains "login without a host asks for one" "$ERR" "procy login --host"

POLL="POST */cli-login/token"
run STUB_FLAKY="POST */cli-login" STUB_FLAKY_SEQ=e7 "$P" login --host srv.example
assert_eq "login without a connection exits 1" 1 "$RC"
assert_eq "it says so" "❌ Error: Cannot reach srv.example (curl error 7)." "$ERR"
assert_eq "starting a sign-in is not repeated" 1 "$(wc -l <"${WORK}/curl.log")"
run STUB_FLAKY="$POLL" STUB_FLAKY_SEQ=e60 "$P" login --host srv.example
assert_contains "a certificate error ends the wait" "$ERR" "Lost the connection to srv.example (curl error 60)."
assert_eq "at once" "sleep 5" "$SLEEP_LOG"
for code in 423 429; do
    run STUB_FLAKY="$POLL" STUB_FLAKY_SEQ=$code "$P" login --host srv.example
    assert_contains "HTTP ${code} ends the wait" "$ERR" "temporarily banned (HTTP ${code})"
    assert_eq "at once (${code})" "sleep 5" "$SLEEP_LOG"
done
run STUB_FLAKY="$POLL" STUB_FLAKY_SEQ=e56,ok STUB_LOGIN_SEQ=expired "$P" login --host srv.example
assert_contains "an approval whose answer got lost is not called expired" "$ERR" "The connection to srv.example failed during the sign-in"
# A clock that moves 100 s with every look, for the deadline.
mkdir -p "${WORK}/clock"
# shellcheck disable=SC2016 # for the script that is written
printf '#!/bin/bash\nn=$(($(cat "%s/clock/n" 2>/dev/null || echo 1000) + 100)); echo $n | tee "%s/clock/n"\n' "${WORK}" "${WORK}" >"${WORK}/clock/date"
chmod +x "${WORK}/clock/date"
run PATH="${WORK}/clock:${STUBS}:/usr/local/bin:/usr/bin:/bin" STUB_FLAKY="$POLL" STUB_FLAKY_SEQ=e7 "$P" login --host srv.example
assert_eq "login without a connection ends at the deadline" 1 "$RC"
assert_contains "and names the failure" "$ERR" "The sign-in code expired, and the last answer was missing: no answer from srv.example (curl error 7)."
assert_eq "the failure is reported once while waiting" 1 "$(grep -c "still waiting" <<<"$ERR")"
assert_eq "a login that failed stores no session" no "$([ -e "${SESSION}" ] && echo yes || echo no)"

run STUB_FLAKY="$POLL" STUB_FLAKY_SEQ=ok,e28,503,e7,ok STUB_LOGIN_SEQ=pending,slow_down,ok "$P" login --host srv.example
assert_eq "login goes on after failed polls" 0 "$RC"
assert_eq "it waits longer after each, and as usual once it has an answer" "$(printf 'sleep %s\n' 5 5 8 11 14 10)" "$SLEEP_LOG"
assert_contains "it says that it still waits" "$ERR" "procy: no answer from srv.example (curl error 28); still waiting for approval..."
rm -f "${SESSION}"

run STUB_LOGIN_SEQ=pending,slow_down,ok "$P" login --host srv.example --lifetime 7d
assert_eq "login exits 0 after pending, slow_down, approval" 0 "$RC"
assert_eq "login waits the interval, and 5 s longer after slow_down" "$(printf 'sleep 5\nsleep 5\nsleep 10')" "$SLEEP_LOG"
assert_contains "login prints the verification URL" "$ERR" "https://srv.example/cli-login?code=ABCD-EFGH"
assert_contains "login prints the code" "$ERR" "ABCD-EFGH"
assert_contains "login reports who signed in" "$ERR" "Signed in to srv.example as alice@example.com in organization Acme (o1)."
assert_contains "login names this computer as the client" "$CURL_BODY" '"client_name":"procy-cli on '
assert_contains "login polls with the device code and the lifetime in seconds" "$CURL_BODY" '{"device_code":"dc-secret","token_lifetime":604800}'
assert_not_contains "the device code is on no command line (curl, jq)" "$ARGV" "dc-secret"
assert_not_contains "the session token is on no command line (curl, jq)" "$ARGV" "sess-tok"
assert_not_contains "login prints no token" "$OUT$ERR" "sess-tok"
assert_eq "no browser is opened without a display" "" "$SSH_LOG"
assert_eq "session.json is 0600" 600 "$(stat -c %a "${SESSION}")"
assert_eq "the procy config directory is 0700" 700 "$(stat -c %a "${CFG}")"
assert_eq "the session stores host, user, token, organization and expiry" \
    '{"host":"srv.example","username":"alice@example.com","token":"sess-tok","organization":"o1","default_organization":"o1","expires":4070908800}' \
    "$(jq -c '{host, username, token, organization, default_organization, expires}' "${SESSION}")"
SESSION_SAVED="$(cat "${SESSION}")"

jq '.token = "old-tok" | .org_tokens = {"o2": {"token": "old-o2-tok", "expires": 4070908800}}' "${SESSION}" >"${WORK}/s" && cat "${WORK}/s" >"${SESSION}"
run DISPLAY=:0 "$P" login --host srv.example
for _ in 1 2 3 4 5 6 7 8 9 10; do grep -q xdg-open "${WORK}/ssh.log" && break; /bin/sleep 0.2; done
assert_contains "login opens the browser when there is a display" "$(cat "${WORK}/ssh.log")" "xdg-open https://srv.example/cli-login?code=ABCD-EFGH"
assert_contains "a new login revokes the session it replaces" "$CURL_LOG" "DELETE https://srv.example/api/v1/logout -H Bearer old-tok"
assert_contains "a new login revokes the replaced session's organization tokens" "$CURL_LOG" "DELETE https://srv.example/api/v1/logout -H Bearer old-o2-tok"
run DISPLAY=:0 "$P" login --host srv.example --no-browser
/bin/sleep 0.3
assert_not_contains "login --no-browser opens no browser" "$(cat "${WORK}/ssh.log")" "xdg-open"

PWNED="${WORK}/pwned"
run STUB_EXPIRES_IN="\"a[\$(touch ${PWNED})]\"" STUB_INTERVAL="\"a[\$(touch ${PWNED}2)]\"" "$P" login --host srv.example
assert_eq "login with non-numeric expires_in/interval from the server exits 0" 0 "$RC"
assert_eq "server numbers are never evaluated as shell arithmetic" no "$([ -e "${PWNED}" ] || [ -e "${PWNED}2" ] && echo yes || echo no)"
assert_eq "a non-numeric interval falls back to 5 s" "sleep 5" "$SLEEP_LOG"
run STUB_INTERVAL=1000 STUB_EXPIRES_IN=99999 STUB_LOGIN_SEQ=slow_down,ok "$P" login --host srv.example
assert_eq "the interval is clamped to 60 s, slow_down included" "$(printf 'sleep 60\nsleep 60')" "$SLEEP_LOG"
assert_contains "expires_in is clamped to 30 minutes" "$ERR" "expires in 30 minutes"
run STUB_INTERVAL=0 "$P" login --host srv.example
assert_eq "the interval is at least 1 s" "sleep 1" "$SLEEP_LOG"
run STUB_VERIFY_URI=https://evil.example/cli-login "$P" login --host srv.example
assert_eq "a sign-in page on another host is refused" 1 "$RC"
assert_contains "the refusal says why" "$ERR" "sent a sign-in page that is not on https://srv.example/"
assert_not_contains "a refused sign-in page is not polled" "$CURL_LOG" "cli-login/token"
run DISPLAY=:0 STUB_VERIFY_URI_COMPLETE=https://srv.example.evil.example/x "$P" login --host srv.example --no-browser
assert_contains "a bad verification_uri_complete falls back to verification_uri" "$ERR" "    https://srv.example/cli-login"
assert_not_contains "the bad one is not shown" "$ERR" "evil"
run STUB_VERIFY_URI=http://localhost:8080/cli-login "$P" login --host srv.example
assert_contains "a local development page (http://localhost) is allowed" "$ERR" "    http://localhost:8080/cli-login?code=ABCD-EFGH"
run STUB_USER_CODE=$'AB\e]0;x\aCD-EF\e[31mGH' "$P" login --host srv.example
assert_contains "control characters are stripped from the code" "$ERR" "the code: AB]0;xCD-EF[31mGH"
assert_not_contains "no escape character reaches the terminal" "$ERR" $'\e'
printf '%s\n' "${SESSION_SAVED}" >"${SESSION}"
jq --arg x "a[\$(touch ${PWNED}3)]" '.expires = $x' "${SESSION}" >"${WORK}/s" && cat "${WORK}/s" >"${SESSION}"
run "${CMD}/procy-clients.sh" --json
assert_eq "a non-numeric session expiry counts as expired" 1 "$RC"
assert_eq "a session expiry is never evaluated as shell arithmetic" no "$([ -e "${PWNED}3" ] && echo yes || echo no)"
printf '%s\n' "${SESSION_SAVED}" >"${SESSION}"
jq --arg x "a[\$(touch ${PWNED}4)]" '.org_tokens.o2 = {token: "orgtok-o2-99", expires: $x}' "${SESSION}" >"${WORK}/s" && cat "${WORK}/s" >"${SESSION}"
run "$P" --org o2 clients --json
assert_contains "a cached token with a non-numeric expiry is minted again" "$CURL_LOG" "MINT o2"
assert_eq "a cached token expiry is never evaluated as shell arithmetic" no "$([ -e "${PWNED}4" ] && echo yes || echo no)"
printf '%s\n' "${SESSION_SAVED}" >"${SESSION}"

XDG="${WORK}/xdg"
run XDG_CONFIG_HOME="${XDG}" "$P" login --host srv.example
assert_eq "login respects XDG_CONFIG_HOME" 600 "$(stat -c %a "${XDG}/procy/session.json" 2>/dev/null)"
run "${NEW[@]}" "$P" login --host srv.example
assert_contains "login warns when PROCY_CREDENTIALS will take precedence" "$ERR" "PROCY_CREDENTIALS is set and takes precedence"
printf '%s\n' "${SESSION_SAVED}" >"${SESSION}"

echo "# session and organizations"
run "${CMD}/procy-clients.sh" --json
assert_eq "procy-clients works with the stored session" 0 "$RC"
assert_contains "the session token is sent as a bearer token to the session's host" "$CURL_LOG" "GET https://srv.example/api/v1/clients -H Bearer sess-tok"
assert_not_contains "the session token is not on curl's command line" "$CURL_ARGV" "sess-tok"
run PROCY_HOST=elsewhere.example "${CMD}/procy-clients.sh" --json
assert_contains "a PROCY_HOST left in the environment doesn't redirect the session" "$CURL_LOG" "https://srv.example/api/v1/clients"
run "$P" --host elsewhere.example clients --json
assert_eq "procy --host for a server not signed in to exits 1" 1 "$RC"
assert_contains "it names the server signed in to" "$ERR" "Signed in to srv.example, not elsewhere.example"
run "$P" --profile ci clients --json
assert_contains "a profile wins over the session" "$CURL_LOG" "-u ciuser:ci=secret"

run "$P" orgs
assert_eq "procy orgs lists the organizations, * on the default" \
    "$(printf '  ID  NAME\n* o1  Acme\n  o2  Beta\n  o3  Gamma')" "$OUT"
run "$P" orgs --json
assert_eq "procy orgs --json marks the default" '[true,false,false]' "$(jq -c 'map(.default)' <<<"$OUT")"

run "$P" --org Beta clients --json
assert_eq "procy --org NAME exits 0" 0 "$RC"
assert_contains "--org mints an organization token with the session token" "$CURL_LOG" "POST https://srv.example/api/v1/me/organization?token-lifetime="
assert_contains "--org asks for the organization's id" "$CURL_BODY" '{"organization":"o2"}'
assert_contains "--org uses the minted token" "$CURL_LOG" "GET https://srv.example/api/v1/clients -H Bearer orgtok-o2-"
assert_eq "the minted token is cached in the session" "1" "$(jq '.org_tokens | length' "${SESSION}")"
assert_not_contains "organization tokens are on no command line (curl, jq)" "$ARGV" "orgtok-"
assert_not_contains "the session token is on no command line while switching" "$ARGV" "sess-tok"
O2_TOKEN="$(jq -r '.org_tokens.o2.token' "${SESSION}")"
run "$P" --org o2 clients --json
assert_not_contains "a cached organization token is reused (by id too)" "$CURL_LOG" "MINT"
assert_contains "the cached token is sent" "$CURL_LOG" "-H Bearer ${O2_TOKEN}"
run PROCY_ORG=beta "${CMD}/procy-clients.sh" --json
assert_contains "PROCY_ORG works for procy-* commands (names match case-insensitively)" "$CURL_LOG" "-H Bearer ${O2_TOKEN}"
jq --argjson e "$(($(date +%s) + 100))" '.org_tokens.o2.expires = $e' "${SESSION}" >"${WORK}/s" && cat "${WORK}/s" >"${SESSION}"
run "$P" --org o2 clients --json
assert_contains "a token near its expiry is minted again" "$CURL_LOG" "MINT o2"
assert_not_contains "the token near expiry is not sent" "$CURL_LOG" "-H Bearer ${O2_TOKEN}"
run "$P" --org Nope clients --json
assert_eq "an organization the login isn't in exits 1" 1 "$RC"
assert_contains "it says so" "$ERR" "You are not a member of an organization 'Nope'"
run STUB_MINT_DENY=o3 "$P" --org Gamma clients --json
assert_eq "a refused organization switch exits 1" 1 "$RC"
assert_contains "the refusal shows the server's message" "$ERR" "Cannot use organization o3: HTTP 403 - you are not a member of an active organization"

run "$P" org use Gamma
assert_eq "procy org use exits 0" 0 "$RC"
assert_eq "procy org use stores the default organization's id" o3 "$(jq -r .default_organization "${SESSION}")"
run "$P" org
assert_eq "procy org shows the default organization" "Gamma (o3)" "$OUT"
run "${CMD}/procy-clients.sh" --json
assert_contains "commands use the default organization" "$CURL_LOG" "-H Bearer orgtok-o3-"
run "$P" whoami
assert_contains "procy whoami shows the host" "$OUT" "host:         srv.example"
assert_contains "procy whoami shows the user" "$OUT" "user:         alice@example.com"
assert_contains "procy whoami shows the organization" "$OUT" "organization: Gamma (o3)"
assert_contains "procy whoami shows the session" "$OUT" "credentials:  session (procy login), expires 2099-01-01T00:00:00Z"
run "${NEW[@]}" "$P" whoami
assert_contains "procy whoami with PROCY_CREDENTIALS names them" "$OUT" "credentials:  PROCY_CREDENTIALS (API token)"
assert_contains "procy whoami with PROCY_CREDENTIALS shows its user" "$OUT" "user:         newuser"
run "$P" org use o1

echo "# concurrent commands"
jq '.org_tokens = {}' "${SESSION}" >"${WORK}/s" && cat "${WORK}/s" >"${SESSION}"
mkdir -p "${WORK}/par"
for _ in 1 2 3 4 5 6; do
    env -i PATH="${STUBS}:/usr/local/bin:/usr/bin:/bin" HOME="${WORK}/home" STUB_LOG_DIR="${WORK}/par" "$P" --org Beta clients --json >/dev/null 2>&1 &
    env -i PATH="${STUBS}:/usr/local/bin:/usr/bin:/bin" HOME="${WORK}/home" STUB_LOG_DIR="${WORK}/par" "$P" --org Gamma clients --json >/dev/null 2>&1 &
done
wait
assert_eq "concurrent commands keep each other's organization tokens (session lock)" '["o2","o3"]' "$(jq -c '.org_tokens | keys' "${SESSION}")"
assert_eq "the session is still valid JSON with its token after concurrent writes" sess-tok "$(jq -r .token "${SESSION}")"

echo "# cross-organization client lookup"
# run_tty INPUT [VAR=value...] CMD [args...]: like run, with the command on a terminal (script(1)) and INPUT typed
# into it. stdout and stderr both land in $OUT.
run_tty() {
    local input="$1"
    shift
    : >"${WORK}/curl.log"
    : >"${WORK}/ssh.log"
    local envs=()
    while [[ "${1:-}" == *=* ]]; do envs+=("$1"); shift; done
    local cmd
    cmd="$(printf '%q ' "$@")"
    OUT="$( (/bin/sleep 1; printf '%s\n' "$input") | env -i PATH="${STUBS}:/usr/local/bin:/usr/bin:/bin" HOME="${WORK}/home" \
        STUB_LOG_DIR="${WORK}" "${envs[@]}" script -qec "${cmd}" /dev/null 2>&1 | tr -d '\r')"
    CURL_LOG="$(cat "${WORK}/curl.log")"
    SSH_LOG="$(cat "${WORK}/ssh.log")"
}
jq '.org_tokens = {}' "${SESSION}" >"${WORK}/s" && cat "${WORK}/s" >"${SESSION}"
MINT="POST https://srv.example/api/v1/me/organization"
run STUB_FLAKY="${MINT}" STUB_FLAKY_SEQ=e7,ok "$P" tunnel far2
assert_eq "an organization whose token request fails: exits 1" 1 "$RC"
assert_contains "it says which organization wasn't searched and why" "$ERR" "Some organizations could not be searched (Beta (o2): no answer, curl error 7)."
assert_not_contains "it doesn't claim that the client doesn't exist" "$ERR" "Unable to find"
assert_eq "a token request is sent once" 2 "$(grep -c "^${MINT}" <<<"$CURL_LOG")"
run STUB_FLAKY="${MINT}" STUB_FLAKY_SEQ=ok,503 "$P" tunnel far2
assert_contains "a client found while another organization failed is still reported" "$ERR" "$(if [ -n "${PROCY_TEST_BASH:-}" ]; then echo "it is in Beta (o2). To use it, pass --org o2"; else echo "using the one in Beta (o2)"; fi)"
assert_contains "with the organization that wasn't searched" "$ERR" "could not be searched (Gamma (o3): HTTP 503"
for code in 401 423 429; do
    run STUB_FLAKY="${MINT}" STUB_FLAKY_SEQ=$code "$P" tunnel far2
    assert_eq "HTTP ${code} to a token request ends the search" 1 "$(grep -c "^${MINT}" <<<"$CURL_LOG")"
    assert_eq "HTTP ${code} is the only error" 1 "$(grep -c "Error:" <<<"$ERR")"
done
LOOKUP="GET https://srv.example/api/v1/clients?filter*"
run STUB_FLAKY="$LOOKUP" STUB_FLAKY_SEQ=ok,e52,cut,ok "$P" tunnel far2
assert_contains "a passing failure of the search itself is tried again" "$ERR" "$(if [ -n "${PROCY_TEST_BASH:-}" ]; then echo "it is in Beta (o2). To use it, pass --org o2"; else echo "using the one in Beta (o2)"; fi)"
assert_not_contains "and then every organization was searched" "$ERR" "could not be searched"
run STUB_FLAKY="$LOOKUP" STUB_FLAKY_SEQ=ok,e7 "$P" tunnel far2
assert_contains "a lasting failure names every organization that wasn't searched" "$ERR" "(Beta (o2): no answer, curl error 7, Gamma (o3): no answer, curl error 7)"
assert_eq "the second one is tried once only" 6 "$(grep -c 'filter%5Bname' <<<"$CURL_LOG")"
if go_only "a token that is refused in another organization"; then
    jq '.org_tokens = {o2: {token: "orgtok-o2-77", expires: 4070908800}, o3: {token: "orgtok-o3-77", expires: 4070908800}}' \
        "${SESSION}" >"${WORK}/s" && cat "${WORK}/s" >"${SESSION}"
    run STUB_FLAKY="$LOOKUP" STUB_FLAKY_SEQ=ok,401 "$P" tunnel far2
    assert_contains "a token refused in the search is said to be that organization's" "$RC:$ERR" "(HTTP 401) in organization o2: its token was revoked"
    assert_eq "only that token is forgotten" '["o3"]' "$(jq -c '.org_tokens | keys' "${SESSION}")"
    jq '.org_tokens = {}' "${SESSION}" >"${WORK}/s" && cat "${WORK}/s" >"${SESSION}"
fi
run STUB_FLAKY="GET */me/organizations" STUB_FLAKY_SEQ=e6 "$P" tunnel far2
assert_eq "without the list of organizations there is one error" 1 "$(grep -c "Error:" <<<"$ERR")"
assert_contains "which says that the server can't be reached" "$ERR" "Cannot reach srv.example (curl error 6)"
run STUB_FLAKY="GET */me/organizations" STUB_FLAKY_SEQ=429 "$P" --org Nope clients --json
assert_eq "a refused list of organizations is asked for once" 1 "$(grep -c '/me/organizations' <<<"$CURL_LOG")"
assert_contains "and is the error shown" "$ERR" "(HTTP 429)"
assert_not_contains "not a missing membership" "$ERR" "not a member"
if bash_only "asking before another organization's client"; then
run "$P" tunnel far2
assert_eq "without a terminal, a client only in another organization is not used" 1 "$RC"
assert_contains "the error names the organization and --org" "$ERR" "Client 'far2' is not in Acme (o1); it is in Beta (o2). To use it, pass --org o2"
assert_not_contains "nothing runs on the client in the other organization" "$CURL_LOG" "clients/c1"
assert_contains "search tokens are minted with the server's default (short) lifetime" "$CURL_LOG" "POST https://srv.example/api/v1/me/organization -H Bearer sess-tok"
assert_not_contains "search tokens ask for no long lifetime" "$CURL_LOG" "token-lifetime"
assert_eq "search tokens are not cached" '{}' "$(jq -c '.org_tokens' "${SESSION}")"
assert_not_contains "no organization token is on a command line during the lookup" "$ARGV" "orgtok-"
assert_not_contains "the session token is not on a command line during the lookup" "$ARGV" "sess-tok"
run "${CMD}/procy-metadata.sh" far2
assert_eq "procy-metadata without a terminal doesn't use another organization's client" 1 "$RC"
run "$P" ssh far2 uptime
assert_eq "procy ssh without a terminal doesn't connect to another organization's client" "" "$SSH_LOG"
assert_contains "procy ssh shows why" "$OUT" "To use it, pass --org o2"
if command -v script >/dev/null 2>&1; then
    run_tty n "$P" tunnel far2
    assert_contains "at a terminal, procy asks before using another organization's client" "$OUT" "'far2' is not in Acme (o1); use the one in Beta (o2)? [y/N]"
    assert_contains "answering no stops" "$OUT" "Not using 'far2' in Beta (o2)"
    assert_not_contains "answering no runs nothing on the client" "$CURL_LOG" "clients/c1"
    run_tty n STUB_FLAKY="${LOOKUP}" STUB_FLAKY_SEQ=ok,ok,403 "$P" tunnel far2
    rm -f "${WORK}/flaky.count"
    assert_contains "the question names the organizations that weren't searched" "$OUT" "could not be searched (Gamma (o3): HTTP 403)."
    run_tty y "$P" tunnel far2
    assert_contains "answering yes uses it" "$OUT" "admin|srv.example|20001"
    assert_contains "the rest of the command runs in that organization" "$CURL_LOG" "GET https://srv.example/api/v1/clients/c1 -H Bearer orgtok-o2-"
    assert_not_contains "nothing else runs with the default organization's token" "$CURL_LOG" "clients/c1 -H Bearer sess-tok"
    assert_eq "only the chosen organization's token is cached" '["o2"]' "$(jq -c '.org_tokens | keys' "${SESSION}")"
    exp="$(jq '.org_tokens.o2.expires' "${SESSION}")"
    now="$(date +%s)"
    assert_eq "the cached search token keeps its short lifetime" yes "$([ "$exp" -le $((now + 600)) ] && [ "$exp" -gt $((now + 500)) ] && echo yes || echo no)"
    run_tty y "$P" ssh far2 uptime
    if bash_only "a tunnel because the program can't be downloaded"; then
    assert_contains "procy ssh asks at a terminal and connects" "$SSH_LOG" "ssh://admin@srv.example:20001 uptime"
    fi
    assert_eq "it asks once" 1 "$(grep -c 'use the one in Beta' <<<"$OUT")"
    : >"${WORK}/go.log"
    run_tty y "${GO[@]}" STUB_GO_EXIT=0 STUB_SSH_USERNAME=ubuntu "$P" ssh far2 uptime
    assert_contains "through connect, the program looks in that organization" "$(cat "${WORK}/go.log")" "<--org><o2><connect><--check><--><c1><22>"
    assert_contains "and so does the ProxyCommand" "$SSH_LOG" "ProxyCommand='${STUBS}/procy-drive' --org 'o2' connect --stdio --scheme ssh -- 'c1' 22"
else
    echo "skip interactive cross-organization tests (no script(1))"
fi
fi
if go_only "another organization's client is used and said so"; then
    run "$P" tunnel far2
    assert_eq "a client only in another organization is used" 0 "$RC"
    assert_contains "and said so" "$ERR" "procy: 'far2' is not in Acme (o1); using the one in Beta (o2)."
    assert_contains "the rest of the command runs in that organization" "$CURL_LOG" "GET https://srv.example/api/v1/clients/c1 -H Bearer orgtok-o2-"
    assert_not_contains "nothing else runs with the default organization's token" "$CURL_LOG" "clients/c1 -H Bearer sess-tok"
    assert_contains "search tokens are minted with the server's default (short) lifetime" "$CURL_LOG" "POST https://srv.example/api/v1/me/organization -H Bearer sess-tok"
    assert_not_contains "search tokens ask for no long lifetime" "$CURL_LOG" "token-lifetime"
    assert_eq "only the organization used has its token cached" '["o2"]' "$(jq -c '.org_tokens | keys' "${SESSION}")"
    assert_not_contains "no organization token is on a command line during the lookup" "$ARGV" "orgtok-"
    assert_not_contains "the session token is not on a command line during the lookup" "$ARGV" "sess-tok"
    jq '.org_tokens = {}' "${SESSION}" >"${WORK}/s" && cat "${WORK}/s" >"${SESSION}"
    run STUB_FLAKY="${LOOKUP}" STUB_FLAKY_SEQ=ok,ok,403 "$P" tunnel far2
    rm -f "${WORK}/flaky.count"
    assert_contains "the notice names the organizations that weren't searched" "$ERR" "could not be searched (Gamma (o3): HTTP 403)."
    jq '.org_tokens = {}' "${SESSION}" >"${WORK}/s" && cat "${WORK}/s" >"${SESSION}"
    : >"${WORK}/go.log"
    run "${GO[@]}" STUB_GO_EXIT=0 STUB_SSH_USERNAME=ubuntu "$P" ssh far2 uptime
    assert_contains "through connect, the program looks in that organization" "$(cat "${WORK}/go.log")" "<--org><o2><connect><--check><--><c1><22>"
    assert_contains "and so does the ProxyCommand" "$SSH_LOG" "ProxyCommand='${STUBS}/procy-drive' --org 'o2' connect --stdio --scheme ssh -- 'c1' 22"
    assert_eq "it says so once" 1 "$(grep -c 'using the one in Beta' <<<"$ERR")"
fi
run "$P" tunnel dup
assert_eq "a client in several other organizations exits 1" 1 "$RC"
assert_contains "the error names the organizations" "$ERR" "Client 'dup' is not in Acme (o1); it is in several organizations: Beta (o2), Gamma (o3). Choose one with --org"
run "$P" --org Acme tunnel far2
assert_eq "with --org, other organizations are not searched" 1 "$RC"
assert_contains "with --org, the usual not-found error" "$ERR" "Unable to find exact match for client: far2"
run "$P" tunnel dev1
assert_not_contains "a client in the default organization needs no search" "$CURL_LOG" "/me/organizations"
run "${NEW[@]}" "${CMD}/procy-tunnel.sh" far2
assert_eq "API tokens don't search other organizations" 1 "$RC"

echo "# expired session and logout"
jq '.expires = 1000' "${SESSION}" >"${WORK}/s" && cp "${WORK}/s" "${WORK}/expired.json"
cp "${WORK}/expired.json" "${SESSION}"
run "${CMD}/procy-clients.sh" --json
assert_eq "an expired session exits 1" 1 "$RC"
assert_contains "an expired session says to log in" "$ERR" "has expired: run 'procy login'"
assert_eq "an expired session sends nothing" "" "$CURL_LOG"
printf '%s\n' "${SESSION_SAVED}" >"${SESSION}"
run "$P" --org Beta clients --json
run STUB_HTTP_CODE=401 "$P" clients --json
assert_contains "HTTP 401 with a session says to log in again" "$ERR" "Run 'procy login'"
run STUB_HTTP_CODE=401 "$P" --org Beta clients --json
assert_contains "HTTP 401 with an organization token says it was revoked" "$ERR" "its token was revoked"
assert_eq "the revoked organization token is dropped from the session" null "$(jq -c '.org_tokens.o2' "${SESSION}")"
run "$P" --org Beta clients --json
assert_contains "the next command mints a new organization token" "$CURL_LOG" "MINT o2"
run "$P" logout
assert_eq "procy logout exits 0" 0 "$RC"
assert_contains "logout revokes the session token" "$CURL_LOG" "DELETE https://srv.example/api/v1/logout -H Bearer sess-tok"
assert_contains "logout revokes the organization tokens" "$CURL_LOG" "DELETE https://srv.example/api/v1/logout -H Bearer orgtok-o2-"
assert_eq "logout deletes the session" no "$([ -e "${SESSION}" ] && echo yes || echo no)"
assert_not_contains "logout prints no token" "$OUT$ERR" "tok"
assert_not_contains "logout puts no session token on a command line" "$ARGV" "sess-tok"
assert_not_contains "logout puts no organization token on a command line" "$ARGV" "orgtok-"
run "$P" logout
assert_contains "logout when signed out says so" "$ERR" "Not signed in."
run "${CMD}/procy-clients.sh" --json
assert_contains "signed out with nothing set suggests procy login" "$ERR" "procy login"

echo "# login against a server without organizations"
run STUB_NO_ORGS=1 "$P" login --host srv.example
assert_eq "login works when the server has no organizations" 0 "$RC"
run STUB_NO_ORGS=1 "$P" orgs
assert_eq "procy orgs then lists the session's own" "* o1  o1" "$(tail -n1 <<<"$OUT")"
run STUB_NO_ORGS=1 "$P" tunnel far2
assert_contains "no cross-organization match without organizations" "$ERR" "Unable to find exact match for client: far2"
rm -f "${SESSION}"

echo "# the files of a clone"
if go_only "the files of a clone"; then
    CLONE="${WORK}/clone"
    CREL="${WORK}/clone-release"
    mkdir -p "${CLONE}" "${CREL}" "${WORK}/clone-bin"
    cp "${ROOT}"/*.sh "${ROOT}/commands.txt" "${ROOT}/package.json" "$CLONE"
    CVERSION="$(jq -r .version "${ROOT}/package.json")"
    # A program that tells its name and arguments. Its last line says what it is: "SYSTEM VERSION". (A script wouldn't
    # do: it can't see the name that it was started with.)
    mkdir "${WORK}/teller"
    cat >"${WORK}/teller/main.go" <<'EOF2'
package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	self, _ := os.Executable()
	data, _ := os.ReadFile(self)
	var system, version string
	fmt.Sscan(string(data[bytes.LastIndexByte(data, '\n')+1:]), &system, &version)
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Println(version)
		return
	}
	fmt.Println(system, filepath.Base(os.Args[0]))
	for _, a := range os.Args[1:] {
		fmt.Printf("<%s>", a)
	}
}
EOF2
    (cd "${WORK}/teller" && GO111MODULE=off CGO_ENABLED=0 go build -ldflags '-s -w' -o teller main.go)
    for sys in linux-amd64 linux-arm64 linux-armv6 linux-armv7 linux-386 darwin-amd64 darwin-arm64 freebsd-amd64; do
        { cat "${WORK}/teller/teller"; printf '\n%s %s' "$sys" "$CVERSION"; } >"${CREL}/procy-${sys}"
    done
    (cd "$CREL" && sha256sum procy-* >checksums.txt)
    cat >"${WORK}/clone-bin/curl" <<'EOF2'
#!/bin/bash
echo "$*" >>"${STUB_LOG_DIR}/curl.log"
while [ $# -gt 1 ]; do [ "$1" == -o ] && to="$2"; shift; done
cp "${RELEASE}/${1##*/}" "$to" 2>/dev/null || exit 22
EOF2
    cat >"${WORK}/clone-bin/uname" <<'EOF2'
#!/bin/bash
if [ "$1" == -s ]; then echo "${SYSTEM:-Linux}"; else echo "${MACHINE:-x86_64}"; fi
EOF2
    chmod +x "${WORK}/clone-bin/"*
    CDATA="${WORK}/clone-data"
    clone() { run PATH="${WORK}/clone-bin:/usr/bin:/bin" RELEASE="$CREL" XDG_DATA_HOME="$CDATA" "$@"; }
    fresh() { rm -rf "$CDATA"; clone "$@"; }
    fresh "${CLONE}/procy.sh" --org Beta ssh -- '-x' "a b"
    assert_eq "procy.sh runs the program with all arguments" "0:linux-amd64 procy.sh|<--org><Beta><ssh><--><-x><a b>" "$RC:$(paste -sd'|' <<<"$OUT")"
    assert_contains "it downloads that of this version" "$CURL_LOG" "https://github.com/pohcee/procy-cli/releases/download/${CVERSION}/procy-linux-amd64"
    assert_eq "with nothing left but the program" "${CDATA}/procy/bin/procy-drive" "$(find "$CDATA" -type f)"
    ln -s "${CLONE}/procy.sh" "${WORK}/procy-tunnel"
    clone "${WORK}/procy-tunnel" dev1
    assert_eq "the second time it is there" "0::linux-amd64 procy-tunnel|<dev1>" "$RC:$CURL_LOG:$(paste -sd'|' <<<"$OUT")"
    ln -s "${CLONE}/procy.sh" "${WORK}/rport-ssh"
    clone "${WORK}/rport-ssh" dev1
    assert_contains "a link's name is the command" "$OUT" "linux-amd64 rport-ssh"
    ln -s "${CLONE}/procy.sh" "${WORK}/pssh"
    clone "${WORK}/pssh" dev1
    assert_contains "unless it is none of ours" "$OUT" "linux-amd64 procy.sh"
    printf '\nlinux-amd64 0.0.1' >>"${CDATA}/procy/bin/procy-drive"
    clone "${CLONE}/procy.sh" mounts
    assert_contains "a program of another version is replaced" "$RC:$CURL_LOG" "procy-linux-amd64"
    for c in "Linux aarch64 linux-arm64" "Linux armv7l linux-armv7" "Linux armv6l linux-armv6" "Linux i686 linux-386" \
        "Darwin arm64 darwin-arm64" "Darwin x86_64 darwin-amd64" "FreeBSD amd64 freebsd-amd64"; do
        read -r system machine want <<<"$c"
        fresh SYSTEM="$system" MACHINE="$machine" "${CLONE}/procy.sh" clients
        assert_contains "${system} on ${machine} gets ${want}" "$RC:$OUT" "0:${want} "
    done
    fresh MACHINE=mips "${CLONE}/procy.sh" clients
    assert_eq "an unknown processor is named" "1::❌ Error: There is no procy for this computer (mips)." "$RC:$OUT:$ERR"
    fresh SYSTEM=MINGW64_NT-10.0 "${CLONE}/procy.sh" clients
    assert_contains "Windows has another installer" "$RC:$ERR" "install.ps1"
    sed -i 's/^[0-9a-f]*  procy-linux-arm64$/0000  procy-linux-arm64/' "${CREL}/checksums.txt"
    fresh MACHINE=aarch64 "${CLONE}/procy.sh" clients
    assert_contains "a wrong checksum is refused" "$RC:$ERR" "damaged"
    assert_eq "and nothing is left of it" "" "$(find "$CDATA" -type f)"
    run PROCY_DRIVE_PROGRAM=/bin/echo "${CLONE}/procy.sh" a b
    assert_eq "PROCY_DRIVE_PROGRAM names another program" "a b" "$OUT"
    run PROCY_DRIVE_PROGRAM="${WORK}/none" "${CLONE}/procy.sh" a
    assert_eq "which has to be one" "1:❌ Error: ${WORK}/none is not a program." "$RC:$ERR"
    rm "${CLONE}/package.json"
    clone "${CLONE}/procy.sh" version
    assert_contains "without package.json it says what is missing" "$RC:$ERR" "1:❌ Error: package.json is missing"
    # install.sh of a clone links the commands of commands.txt to its procy.sh.
    CHOME="${WORK}/clone-home"
    mkdir -p "$CHOME"
    HOME="$CHOME" SHELL=/bin/bash PATH="${WORK}/clone-bin:/usr/bin:/bin" bash "${CLONE}/install.sh" >/dev/null 2>&1
    assert_eq "install.sh of a clone exits 0" 0 "$?"
    links=""
    for x in "${CHOME}/.local/bin/"*; do [ "$(readlink "$x")" == "${CLONE}/procy.sh" ] && links+=x; done
    assert_eq "every command of a clone is a link to its procy.sh" "$(wc -l <"${ROOT}/commands.txt") $(wc -l <"${ROOT}/commands.txt")" \
        "${#links} $(find "${CHOME}/.local/bin" -mindepth 1 | wc -l)"
    chmod +x "${CREL}/procy-linux-amd64"
    clone PATH="${CHOME}/.local/bin:${WORK}/clone-bin:/usr/bin:/bin" PROCY_DRIVE_PROGRAM="${CREL}/procy-linux-amd64" procy-scp a b
    assert_contains "and runs as the command of its name" "$OUT" " procy-scp"
    # A clone before 1.11.0 linked each command to a file of its name, which is gone now.
    ln -sfn "${CLONE}/procy-scp.sh" "${CHOME}/.local/bin/procy-scp"
    HOME="$CHOME" SHELL=/bin/bash PATH="${WORK}/clone-bin:/usr/bin:/bin" bash "${CLONE}/uninstall.sh" >/dev/null 2>&1
    assert_eq "uninstall.sh of a clone removes all its links, also those to the files of before" "" "$(find "${CHOME}/.local/bin" -mindepth 1)"
fi

echo "# the installer of a release"
if go_only "the installer"; then
    WHOME="${WORK}/whome"
    REL="${WORK}/release"
    WDIR="${WHOME}/.local/share/procy"
    mkdir -p "${WHOME}" "${REL}"
    sed 's/@VERSION@/1.2.3/' "${ROOT}/web-install.sh" >"${REL}/install.sh"
    (cd "$ROOT" && tar -czf "${REL}/procy-cli.tar.gz" ./*.sh commands.txt package.json)
    # The program under test, as version 1.2.3.
    for sys in linux-amd64 linux-arm64; do
        printf '#!/bin/bash\nif [ "$*" == version ]; then echo 1.2.3; exit; fi\nexec -a "$0" %q "$@"\n' "$PROCY_TEST_PROGRAM" >"${REL}/procy-${sys}"
    done
    (cd "$REL" && sha256sum procy* >checksums.txt)
    # The commands were installed from a clone before, which may be gone.
    printf 'alias a=b\n\n# procy-cli shell completion\nsource %s\n\nalias c=d\n' "'/gone/completion.sh'" >"${WHOME}/.bashrc"
    # Only what every system has: no jq, column or curl.
    mkdir -p "${WORK}/few"
    for c in bash sh cat cp tar gzip mktemp mkdir mv rm ln readlink dirname basename chmod awk grep sed uname id sha256sum find; do
        ln -s "$(command -v "$c")" "${WORK}/few/${c}"
    done
    web_env=(env -i PATH="${WORK}/few" HOME="${WHOME}" SHELL=/bin/bash PROCY_INSTALL_FROM="${REL}")
    web_install() { "${web_env[@]}" bash <"${REL}/install.sh" >"${WORK}/web.out" 2>&1; }
    web_install
    assert_eq "the installer works through a pipe, without jq, column and curl" 0 "$?"
    missing=""
    for x in procy procy-{clients,ssh,rdp,scp,rsync,sshfs,tunnel,mount,unmount,mounts,status,metadata,credentials} \
        rport-{clients,ssh,scp,rsync,sshfs,tunnel,status,metadata}; do
        [ "$(readlink "${WHOME}/.local/bin/${x}")" == "${WDIR}/bin/procy" ] || missing+=" ${x}"
    done
    assert_eq "every command is the program" "" "$missing"
    assert_eq "and nothing else is installed" 22 "$(find "${WHOME}/.local/bin" -mindepth 1 | wc -l)"
    assert_contains "it tells which packages some commands need" "$(cat "${WORK}/web.out")" "openssh"
    web_rc="$(cat "${WHOME}/.bashrc")"
    assert_contains "completion is that of the release" "$web_rc" "source '${WDIR}/cli/completion.sh'"
    assert_not_contains "completion of a clone before is gone" "$web_rc" "/gone/"
    assert_contains "the rest of .bashrc stays" "$web_rc" $'alias a=b\n\n\nalias c=d'
    assert_contains "the commands are on the PATH" "$web_rc" 'export PATH="$HOME/.local/bin:$PATH"'
    assert_eq "completion works in a new shell" "complete -F _procy_complete procy-ssh" \
        "$("${web_env[@]}" bash -c 'source "$HOME/.bashrc"; complete -p procy-ssh' 2>&1)"
    IPATH="${WHOME}/.local/bin:${STUBS}:/usr/bin:/bin"
    run "${OLD[@]}" PATH="$IPATH" rport-tunnel dev1
    assert_eq "installed rport-tunnel runs" "admin|old.example|20001" "$OUT"
    run "${NEW[@]}" PATH="$IPATH" procy tunnel dev1
    assert_eq "installed procy runs its commands" "admin|new.example|20001" "$OUT"
    run "${NEW[@]}" PATH="$IPATH" rport-ssh dev1 true
    assert_contains "installed rport-ssh runs" "$SSH_LOG" "ssh://admin@new.example:20001 true"
    # A device's procy of 1.9.0 hands some commands on to this file.
    run "${NEW[@]}" PATH="$IPATH" PROCY_DRIVE_PROGRAM="${WDIR}/bin/procy-drive" PROCY_HANDOFF=1 bash "${WDIR}/cli/procy.sh" tunnel dev1
    assert_eq "the file that an older procy hands commands on to works" "0:admin|new.example|20001" "$RC:$OUT"
    assert_eq "the name that drives of 1.9.0 are started with is the same program" same \
        "$(cmp -s "${WDIR}/bin/procy" "${WDIR}/bin/procy-drive" && echo same)"
    # A clone of another version gets its program, and leaves that of the commands.
    CLONE2="${WORK}/clone2"
    mkdir "$CLONE2"
    cp "${ROOT}"/*.sh "${ROOT}/commands.txt" "$CLONE2"
    printf '{\n  "version": "4.5.6"\n}\n' >"${CLONE2}/package.json"
    mkdir "${WORK}/rel2" "${WORK}/clone2-bin"
    printf '#!/bin/bash\n[ "$*" == "mounts --json" ] && echo "[]" || echo 4.5.6\n' >"${WORK}/rel2/procy-linux-amd64"
    cp "${WORK}/rel2/procy-linux-amd64" "${WORK}/rel2/procy-linux-arm64"
    (cd "${WORK}/rel2" && sha256sum procy-linux-* >checksums.txt)
    cat >"${WORK}/clone2-bin/curl" <<'EOF2'
#!/bin/bash
while [ $# -gt 1 ]; do [ "$1" == -o ] && to="$2"; shift; done
cp "${RELEASE}/${1##*/}" "$to"
EOF2
    chmod +x "${WORK}/clone2-bin/curl"
    clone2() { "${web_env[@]}" PATH="${WORK}/clone2-bin:/usr/bin:/bin" RELEASE="${WORK}/rel2" "$@" 2>/dev/null; }
    assert_eq "a clone of another version runs its program" 4.5.6 "$(clone2 bash "${CLONE2}/procy.sh" version)"
    assert_eq "and the installed commands stay as they are" 1.2.3 "$(clone2 "${WHOME}/.local/bin/procy" version)"
    clone2 bash "${CLONE2}/uninstall.sh" >/dev/null
    assert_eq "removing the clone leaves the installed commands" "1.2.3 22" \
        "$(clone2 "${WHOME}/.local/bin/procy" version) $(find "${WHOME}/.local/bin" -mindepth 1 | wc -l)"
    : >"${WDIR}/cli/old-file"
    web_install
    assert_eq "the installer updates" "0 no" "$? $([ -e "${WDIR}/cli/old-file" ] && echo yes || echo no)"
    assert_eq "an update adds nothing to .bashrc" "$web_rc" "$(cat "${WHOME}/.bashrc")"
    # What 1.9.0 left: the Bash commands, and links to them.
    rm "${WHOME}/.local/bin/"*
    cp "${ROOT}"/test/bash/*.sh "${WDIR}/cli/"
    for x in procy procy-ssh rport-ssh; do ln -s "${WDIR}/cli/${x}.sh" "${WHOME}/.local/bin/${x}"; done
    web_install
    assert_eq "an update from the Bash commands replaces their links and files" "${WDIR}/bin/procy ${WDIR}/bin/procy no" \
        "$(readlink "${WHOME}/.local/bin/procy") $(readlink "${WHOME}/.local/bin/rport-ssh") $(grep -qs jq "${WDIR}/cli/procy-clients.sh" && echo yes || echo no)"
    mkdir "${WORK}/other-bin"
    printf '#!/bin/bash\n' >"${WORK}/other-bin/procy"
    chmod +x "${WORK}/other-bin/procy"
    "${web_env[@]}" PATH="${WORK}/other-bin:${WORK}/few" bash <"${REL}/install.sh" >"${WORK}/web.out" 2>&1
    assert_contains "another procy that comes first is named" "$(cat "${WORK}/web.out")" "another procy, ${WORK}/other-bin/procy"
    for damaged in procy-cli.tar.gz "procy-linux-*"; do
        : >"${WDIR}/cli/old-file"
        for x in "${REL}"/$damaged; do cp "$x" "${x}.good"; echo x >>"$x"; done
        web_install
        assert_eq "a damaged download is refused (${damaged})" 1 "$?"
        assert_contains "and it says so (${damaged})" "$(cat "${WORK}/web.out")" "damaged"
        assert_eq "what was installed before stays, and nothing else (${damaged})" "bin cli old-file" "$(ls "$WDIR" | paste -sd' ') $(ls "${WDIR}/cli" | grep old-file)"
        for x in "${REL}"/$damaged; do [ -e "${x}.good" ] && mv "${x}.good" "$x"; done
    done
    ln -sfn "${WORK}/other-bin/procy" "${WHOME}/.local/bin/procy-rdp"
    "${web_env[@]}" bash "${WDIR}/cli/uninstall.sh" >"${WORK}/web.out" 2>&1
    assert_eq "uninstall.sh exits 0" 0 "$?"
    assert_eq "it leaves a link to something else" "${WORK}/other-bin/procy" "$(readlink "${WHOME}/.local/bin/procy-rdp")"
    rm "${WHOME}/.local/bin/procy-rdp"
    assert_eq "and removes the program under both names" "" "$(find "${WDIR}/bin" -type f)"
    assert_eq "uninstall.sh takes its lines out of .bashrc" "" "$(grep -E 'procy|local/bin' "${WHOME}/.bashrc")"
    assert_eq "and removes all commands" "" "$(find "${WHOME}/.local/bin" -mindepth 1)"
    # A profile written by an old rport-scripts install is cleaned up too.
    printf '\n# rport-scripts shell completion\nsource %s\n' "'/x/completion.sh'" >"${WHOME}/.bashrc"
    "${web_env[@]}" bash "${WDIR}/cli/uninstall.sh" >/dev/null 2>&1
    assert_not_contains "uninstall.sh removes a legacy rport-scripts completion header" "$(cat "${WHOME}/.bashrc")" "rport-scripts"
fi

echo
echo "passed: ${PASS}  failed: ${FAIL}"
[ "${FAIL}" -eq 0 ]
