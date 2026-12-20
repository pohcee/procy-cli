#!/bin/bash

# procy: one command for the Procy CLI. Signs in (procy login), picks the organization and runs every procy-*
# command as a subcommand with the resolved credentials: procy [--org ORG] [--profile NAME] [--host HOST] <command>.

set -euo pipefail

# readlink -f resolves symlinks to find the true script directory
SCRIPT_DIR=$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")
UTILS_FILE="${SCRIPT_DIR}/procy-utils.sh"
if [ ! -f "$UTILS_FILE" ]; then
    echo "Error: Missing procy-utils.sh. It should be in the same directory as the script." >&2
    exit 1
fi
# shellcheck source=procy-utils.sh
source "$UTILS_FILE"

# The commands of the Go program (procy-drive), which procy runs with the resolved options in the environment.
PROCY_GO_COMMANDS=(forward connect service)

# The procy-* commands procy runs as subcommands.
PROCY_SUBCOMMANDS=(clients ssh rdp scp rsync sshfs tunnel mount unmount mounts status metadata credentials)

usage() {
    local exit_code="${1:-0}"
    cat <<EOF
Usage: procy [--org ORG] [--profile NAME] [--host HOST] <command> [args]

Sign in:
  login [--host HOST] [--lifetime 30d] [--no-browser]
                     Sign this computer in: confirm a code in the browser (any device).
  logout             Revoke the stored session and its organization tokens.
  whoami             Show the server, user, organization and credentials in use.
  orgs [--json]      List your organizations (* = default).
  org use ORG        Make ORG (id or name) the default organization.
  org                Show the default organization.

Commands (the procy-* commands, same arguments):
  clients            List clients.
  ssh CLIENT [cmd]   SSH to a client.
  rdp CLIENT [port] [host]
                     Open this computer's remote desktop program on a client.
  scp SRC DST        Copy files (CLIENT:path on one side).
  rsync [-d] SRC DST Sync files over SSH.
  sshfs CLIENT:path MOUNTPOINT
                     Mount a client directory.
  forward DEVICE [HOST:]PORT [--local PORT] [--end-to-end]
                     Reach a port of a device, or of a host on its network, on this computer
                     (localhost:PORT), through your sign-in, without a port on the server.
  connect --stdio DEVICE [HOST:]PORT
                     The same for one connection on stdin and stdout, e.g. as an SSH ProxyCommand.
  tunnel CLIENT [port] [host]
                     Create or reuse a tunnel.
  mount CLIENT:path FOLDER
                     Map a folder of a client, or a share on its network (CLIENT://nas/share), as a drive.
  unmount FOLDER     Unmap it, when all is saved.
  mounts             List the mapped drives, and what isn't saved yet.
  status             Server status.
  status --switches  The switches of this computer: connect out, accept connections, be managed.
  service status     The Procy client of this device. Also start, stop, restart, logs, install, update and
                     uninstall: see procy help service.
  metadata CLIENT    A client's metadata.
  credentials CLIENT [--json]
                     A client's saved credentials, without their secrets.
  help [COMMAND]     This help, or a command's.
  version            Show the version of this CLI (also: procy --version).

Options:
  --org ORG          Organization (id or name) for this command; needs a session (procy login).
                     Default: PROCY_ORG, else your default organization.
  --profile NAME     Use profile NAME from ~/.config/procy/credentials (default: PROCY_PROFILE).
  --host HOST        The Procy server (default: PROCY_HOST, the profile's or the session's host).

Connections (forward, connect, and ssh, scp, rsync, sshfs and rdp built on them) are encrypted from this computer
to the device when its Procy client is up to date; --end-to-end or PROCY_END_TO_END=1 refuses any other.

Credentials, first match wins: PROCY_CREDENTIALS (user:token, HTTP basic), PROCY_TOKEN (bearer),
--profile / PROCY_PROFILE, then the session of 'procy login'.
EOF
    exit "$exit_code"
}

# The path of procy-NAME: next to this script (procy-NAME.sh in a checkout, procy-NAME when copied into a bin
# directory without the suffix), else whatever is on PATH.
procy_subcommand_path() {
    local name="$1" target
    for target in "${SCRIPT_DIR}/procy-${name}.sh" "${SCRIPT_DIR}/procy-${name}"; do
        if [ -x "$target" ]; then
            printf '%s' "$target"
            return 0
        fi
    done
    command -v "procy-${name}" || fail "procy-${name} not found."
}

is_go_command() {
    local c
    for c in "${PROCY_GO_COMMANDS[@]}"; do
        [ "$c" == "$1" ] && return 0
    done
    return 1
}

is_subcommand() {
    local c
    for c in "${PROCY_SUBCOMMANDS[@]}"; do
        [ "$c" == "$1" ] && return 0
    done
    return 1
}

# "30d", "12h", "90m", "3600s" or seconds -> seconds.
parse_lifetime() {
    local value="$1" n unit
    [[ "$value" =~ ^([0-9]+)([smhd]?)$ ]] || fail "Invalid --lifetime '${value}': use e.g. 30d, 12h, 90m or seconds."
    [ "${#BASH_REMATCH[1]}" -le 9 ] || fail "Invalid --lifetime '${value}': too long."
    n=$((10#${BASH_REMATCH[1]}))
    unit="${BASH_REMATCH[2]}"
    case "$unit" in
        d) n=$((n * 86400)) ;;
        h) n=$((n * 3600)) ;;
        m) n=$((n * 60)) ;;
    esac
    [ "$n" -gt 0 ] || fail "Invalid --lifetime '${value}': must be more than 0."
    printf '%s' "$n"
}

# Epoch seconds of an RFC 3339 time ("2026-12-12T10:00:00.123456Z", "...+01:00"), or nothing.
rfc3339_epoch() {
    jq -rn --arg t "$1" '
        $t | sub("\\.[0-9]+"; "")
        | if test("Z$") then fromdateiso8601
          elif test("[+-][0-9]{2}:[0-9]{2}$") then
            (.[0:19] + "Z" | fromdateiso8601)
              - ((if .[19:20] == "-" then -1 else 1 end) * ((.[20:22] | tonumber) * 3600 + (.[23:25] | tonumber) * 60))
          else empty end' 2>/dev/null || true
}

# Whether URI (from the server) is a sign-in page we may print and open: on https://HOST/, or a local
# development server (http://127.0.0.1 or http://localhost, any port). No control characters or spaces.
verification_uri_ok() {
    local uri="$1" host="$2"
    [ -n "$uri" ] || return 1
    [[ "$uri" =~ [[:cntrl:][:space:]] ]] && return 1
    [[ "$uri" == "https://${host}/"* ]] && return 0
    [[ "$uri" =~ ^http://(127\.0\.0\.1|localhost)(:[0-9]+)?/ ]]
}

# Open URL in a browser when this computer has one; never required (a headless box over SSH prints the URL).
open_browser() {
    local url="$1"
    [ -n "${PROCY_NO_BROWSER:-}" ] && return 0
    if [ "$(uname -s)" == Darwin ]; then
        [ -n "${SSH_CONNECTION:-}" ] && return 0
        command -v open >/dev/null 2>&1 && { open "$url" </dev/null >/dev/null 2>&1 || true; }
        return 0
    fi
    if [ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ] && command -v xdg-open >/dev/null 2>&1; then
        (xdg-open "$url" </dev/null >/dev/null 2>&1 &)
    fi
    return 0
}

cmd_login() {
    local host="" lifetime_arg="30d" no_browser=""
    while [ $# -gt 0 ]; do
        case "$1" in
            --host) host="${2:-}"; [ -z "$host" ] && fail "--host needs a value."; shift ;;
            --host=*) host="${1#--host=}" ;;
            --lifetime) lifetime_arg="${2:-}"; shift ;;
            --lifetime=*) lifetime_arg="${1#--lifetime=}" ;;
            --no-browser) no_browser=1 ;;
            -h|--help)
                cat <<EOF
Usage: procy login [--host HOST] [--lifetime 30d] [--no-browser]
  Sign the Procy CLI in: open the printed page in a browser on any device, check the code and approve.
  The session is stored in $(procy_session_file) (only you can read it).
  --host HOST      The Procy server (default: procy --host, PROCY_HOST, else the current session's).
  --lifetime TIME  How long the session lasts, e.g. 30d, 12h (default 30d; the server may cap it).
  --no-browser     Don't try to open a browser (also: PROCY_NO_BROWSER=1).
EOF
                exit 0
                ;;
            *) fail "Unknown option for procy login: $1" ;;
        esac
        shift
    done
    [ -n "$no_browser" ] && PROCY_NO_BROWSER=1
    if [ -z "$host" ]; then
        host="${PROCY_HOST_ARG:-${PROCY_HOST:-}}"
    fi
    if [ -z "$host" ] && [ -f "$(procy_session_file)" ]; then
        host="$(procy_session_get .host 2>/dev/null || true)"
    fi
    [ -z "$host" ] && fail "Which server? Run: procy login --host procy.example.com"
    local lifetime
    lifetime="$(parse_lifetime "$lifetime_arg")"
    local root
    root="$(procy_api_root "$host")"

    local client_name
    client_name="procy-cli on ${HOSTNAME:-$(uname -n)}"
    client_name="${client_name:0:64}"
    local response code body
    response="$(procy_curl POST "${root}/cli-login" none "" "$(jq -nc --arg n "$client_name" '{client_name: $n}')")" ||
        fail "Cannot reach ${host} (curl error $?)."
    code="$(procy_uint "$(tail -n1 <<<"$response")" 0)"
    body="$(sed '$ d' <<<"$response")"
    case "$code" in
        2??) ;;
        404|405) fail "${host} does not support 'procy login' (it needs a newer Procy server). Use an API token: PROCY_CREDENTIALS or a profile." ;;
        423|429) procy_fail_banned "$code" ;;
        *) fail "Cannot start the sign-in: HTTP ${code} - $(procy_printable "$(procy_error_text "$body")")" ;;
    esac
    local data device_code user_code uri uri_complete expires_in interval
    data="$(jq -c '.data // .' <<<"$body" 2>/dev/null)" || fail "Unexpected answer from ${host}/api/v1/cli-login."
    device_code="$(jq -r '.device_code // empty' <<<"$data")"
    user_code="$(jq -r '.user_code // empty' <<<"$data")"
    uri="$(jq -r '.verification_uri // empty' <<<"$data")"
    uri_complete="$(jq -r '.verification_uri_complete // empty' <<<"$data")"
    # numbers from the server are checked before any arithmetic; text is stripped of control characters
    expires_in="$(procy_uint "$(jq -r '.expires_in // 600' <<<"$data")" 600 60 1800)"
    interval="$(procy_uint "$(jq -r '.interval // 5' <<<"$data")" 5 1 60)"
    user_code="$(procy_printable "$user_code")"
    [ -n "$device_code" ] && [ -n "$user_code" ] && [ -n "$uri" ] || fail "Unexpected answer from ${host}/api/v1/cli-login."
    local page=""
    if verification_uri_ok "$uri_complete" "$host"; then
        page="$(procy_printable "$uri_complete")"
    elif verification_uri_ok "$uri" "$host"; then
        page="$(procy_printable "$uri")"
    else
        fail "${host} sent a sign-in page that is not on https://${host}/ ('$(procy_printable "${uri_complete:-$uri}")'); not opening it."
    fi

    {
        echo "To sign in, open this page in a browser (on this or any other device):"
        echo
        echo "    ${page}"
        echo
        echo "and check that it shows the code: ${user_code}"
        echo
        echo "Waiting for approval (the code expires in $((expires_in / 60)) minutes; Ctrl-C to cancel)..."
    } >&2
    open_browser "${page}"

    local deadline
    deadline=$(($(procy_now) + expires_in))
    local poll_body
    # secrets reach jq through its environment, not its command line
    poll_body="$(PROCY_JQ_DEVICE_CODE="$device_code" jq -nc --argjson l "$lifetime" '{device_code: $ENV.PROCY_JQ_DEVICE_CODE, token_lifetime: $l}')"
    # A failed poll is no reason to stop, the code stays valid until the deadline: ask again, a little later each time.
    local rc problem="" last_problem extra=0
    while :; do
        sleep "$((interval + extra))"
        if [ "$(procy_now)" -gt "$deadline" ]; then
            [ -n "$problem" ] && fail "The sign-in code expired, and the last answer was missing: ${problem}. Run 'procy login' again."
            fail "The sign-in code expired before it was approved. Run 'procy login' again."
        fi
        rc=0
        response="$(procy_curl POST "${root}/cli-login/token" none "" "$poll_body")" || rc=$?
        code="$(procy_uint "$(tail -n1 <<<"$response")" 0)"
        body="$(sed '$ d' <<<"$response")"
        if [ "$rc" -ne 0 ] || procy_http_transient "$code"; then
            if [ "$rc" -ne 0 ] && ! procy_curl_transient "$rc"; then
                fail "Lost the connection to ${host} (curl error ${rc})."
            fi
            last_problem="$problem"
            if [ "$rc" -ne 0 ]; then
                problem="no answer from ${host} (curl error ${rc})"
            else
                problem="${host} answered HTTP ${code}"
            fi
            [ -z "$last_problem" ] && procy_notice "${problem}; still waiting for approval..."
            [ "$extra" -lt 15 ] && extra=$((extra + 3))
            continue
        fi
        last_problem="$problem" problem="" extra=0
        case "$code" in
            2??) break ;;
            423|429) procy_fail_banned "$code" ;;
        esac
        case "$(procy_error_code "$body")" in
            authorization_pending) ;;
            slow_down) interval="$(procy_uint "$((interval + 5))" 60 1 60)" ;;
            expired_token)
                # the server forgets the code when it hands out the session, also if that answer got lost
                [ -n "$last_problem" ] && fail "The connection to ${host} failed during the sign-in, and the code is no longer valid. Run 'procy login' again."
                fail "The sign-in code expired before it was approved. Run 'procy login' again."
                ;;
            access_denied) fail "The sign-in was denied in the browser." ;;
            *) fail "Sign-in failed: HTTP ${code} - $(procy_printable "$(procy_error_text "$body")")" ;;
        esac
    done

    data="$(jq -c '.data // .' <<<"$body" 2>/dev/null)" || fail "Unexpected answer from ${host}/api/v1/cli-login/token."
    local token username org expires_at expires
    token="$(jq -r '.token // empty' <<<"$data")"
    username="$(jq -r '.username // empty' <<<"$data")"
    org="$(jq -r '.organization // empty' <<<"$data")"
    expires_at="$(jq -r '.expires_at // empty' <<<"$data")"
    [ -n "$token" ] || fail "Unexpected answer from ${host}/api/v1/cli-login/token."
    expires="$(rfc3339_epoch "$expires_at")"
    [[ "$expires" =~ ^[0-9]{1,15}$ ]] || expires=""
    [ -z "$expires" ] && expires=$(($(procy_now) + lifetime))

    # Revoke the session this one replaces (best effort).
    local old=""
    if [ -f "$(procy_session_file)" ]; then
        old="$(cat "$(procy_session_file)" 2>/dev/null || true)"
    fi

    procy_session_locked procy_session_write "$(PROCY_JQ_TOKEN="$token" jq -nc --arg h "$host" --arg u "$username" --arg o "$org" \
        --arg ea "$expires_at" --argjson e "$expires" \
        '{version: 1, host: $h, username: $u, token: $ENV.PROCY_JQ_TOKEN, organization: $o, expires: $e, expires_at: $ea,
          default_organization: $o, org_tokens: {}}')"

    if [ -n "$old" ] && jq -e '.token and .host' >/dev/null 2>&1 <<<"$old"; then
        local old_host t
        old_host="$(jq -r .host <<<"$old")"
        while IFS= read -r t; do
            [ -n "$t" ] && [ "$t" != "$token" ] && { procy_revoke_token "$old_host" "$t" || true; }
        done < <(jq -r '.token, (.org_tokens // {} | .[].token)' <<<"$old")
    fi

    # Organization names for the messages and completion (best effort: older servers have no organizations).
    (PROCY_CURL_TRIES=2 procy_session_fetch_orgs >/dev/null 2>&1) || true

    echo "Signed in to ${host} as ${username:-?} in organization $(procy_org_label "$org")." >&2
    local name
    for name in PROCY_CREDENTIALS PROCY_TOKEN PROCY_PROFILE; do
        if [ -n "${!name:-}" ]; then
            echo "Note: ${name} is set and takes precedence over this session; unset it to use the session." >&2
            break
        fi
    done
}

cmd_logout() {
    case "${1:-}" in
        -h|--help) echo "Usage: procy logout"; echo "  Revoke the stored session (and its organization tokens) and delete it."; exit 0 ;;
        "") ;;
        *) fail "procy logout takes no arguments." ;;
    esac
    local file
    file="$(procy_session_file)"
    if [ ! -f "$file" ]; then
        echo "Not signed in." >&2
        return 0
    fi
    local s host t total=0 revoked=0
    s="$(cat "$file")"
    host="$(jq -r '.host // empty' <<<"$s" 2>/dev/null || true)"
    if [ -n "$host" ]; then
        while IFS= read -r t; do
            [ -z "$t" ] && continue
            total=$((total + 1))
            procy_revoke_token "$host" "$t" && revoked=$((revoked + 1))
        done < <(jq -r '.token // empty, (.org_tokens // {} | .[].token)' <<<"$s" 2>/dev/null || true)
    fi
    rm -f "$file"
    if [ "$revoked" -eq "$total" ]; then
        echo "Signed out of ${host:-the server}." >&2
    else
        echo "Signed out: removed the stored session; the server confirmed ${revoked} of ${total} token revocations (the others had expired or could not be reached)." >&2
    fi
}

cmd_whoami() {
    case "${1:-}" in
        -h|--help) echo "Usage: procy whoami"; echo "  Show the server, user, organization and credentials in use."; exit 0 ;;
        "") ;;
        *) fail "procy whoami takes no arguments." ;;
    esac
    procy_require_env
    local me username
    me="$(procy_api GET /me)"
    username="$(jq -r '.data.username // empty' <<<"$me")"
    echo "host:         ${PROCY_HOST}"
    echo "user:         ${username}"
    case "${PROCY_AUTH_SOURCE}" in
        session)
            echo "organization: $(procy_org_label "${PROCY_AUTH_ORG}")"
            echo "credentials:  session (procy login), expires $(jq -rn --argjson e "$(procy_session_expires)" '$e | todate')"
            ;;
        *)
            local raw code org
            raw="$(procy_api_raw GET /me/organization)"
            code="$(procy_uint "$(tail -n1 <<<"$raw")" 0)"
            if [[ "$code" -ge 200 && "$code" -lt 300 ]]; then
                org="$(sed '$ d' <<<"$raw" | jq -r '.data | if .name and .name != .id then "\(.name) (\(.id))" else .id end')"
                echo "organization: ${org}"
            fi
            case "${PROCY_AUTH_SOURCE}" in
                credentials) echo "credentials:  PROCY_CREDENTIALS (API token)" ;;
                token) echo "credentials:  PROCY_TOKEN" ;;
                profile) echo "credentials:  profile ${PROCY_PROFILE} ($(procy_credentials_file))" ;;
            esac
            ;;
    esac
}

cmd_orgs() {
    local json=""
    case "${1:-}" in
        -h|--help) echo "Usage: procy orgs [--json]"; echo "  List your organizations; * marks the default (procy org use ORG)."; exit 0 ;;
        --json) json=1 ;;
        "") ;;
        *) fail "Unknown option for procy orgs: $1" ;;
    esac
    [ -f "$(procy_session_file)" ] || fail "procy orgs needs a session: run 'procy login'."
    procy_session_check_expiry
    local orgs default
    orgs="$(procy_session_fetch_orgs)"
    default="$(procy_session_get '.default_organization // .organization')"
    if [ -n "$json" ]; then
        jq --arg d "$default" 'map(. + {default: (.id == $d)})' <<<"$orgs"
        return 0
    fi
    jq -r --arg d "$default" '(["", "ID", "NAME"] | @tsv), (.[] | [(if .id == $d then "*" else "" end), .id, .name] | @tsv)' <<<"$orgs" |
        awk -F'\t' '{ w[NR]=$2; n[NR]=$3; m[NR]=$1; if (length($2) > max) max = length($2) } END { for (i = 1; i <= NR; i++) printf "%-1s %-*s  %s\n", m[i], max, w[i], n[i] }'
}

cmd_org() {
    local sub="${1:-show}"
    case "$sub" in
        -h|--help|help)
            echo "Usage: procy org [show] | procy org use ORG"
            echo "  Show or set the default organization (id or name) for later commands."
            exit 0
            ;;
        show)
            [ -f "$(procy_session_file)" ] || fail "Not signed in: run 'procy login'."
            procy_org_label "$(procy_session_get '.default_organization // .organization')"
            ;;
        use)
            [ $# -eq 2 ] || fail "Usage: procy org use ORG"
            [ -f "$(procy_session_file)" ] || fail "procy org use needs a session: run 'procy login'."
            procy_session_check_expiry
            local id
            id="$(procy_session_resolve_org "$2")"
            # shellcheck disable=SC2016 # a jq filter: $o is a jq variable
            procy_session_update '.default_organization = $o' --arg o "$id"
            echo "Default organization: $(procy_org_label "$id")" >&2
            ;;
        *) fail "Unknown procy org command '${sub}': use 'procy org use ORG' or 'procy org'." ;;
    esac
}

cmd_version() {
    case "${1:-}" in
        -h|--help) echo "Usage: procy version"; echo "  Show the version of this CLI."; exit 0 ;;
        "") ;;
        *) fail "procy version takes no arguments." ;;
    esac
    local version
    version="$(procy_version)"
    [ -n "$version" ] || fail "package.json is missing next to procy-utils.sh, so the version isn't known."
    echo "$version"
}

main() {
    while [ $# -gt 0 ]; do
        case "$1" in
            --org) [ -z "${2:-}" ] && fail "--org needs a value."; export PROCY_ORG="$2"; shift ;;
            --org=*) export PROCY_ORG="${1#--org=}" ;;
            --profile) [ -z "${2:-}" ] && fail "--profile needs a value."; export PROCY_PROFILE="$2"; shift ;;
            --profile=*) export PROCY_PROFILE="${1#--profile=}" ;;
            --host) [ -z "${2:-}" ] && fail "--host needs a value."; export PROCY_HOST_ARG="$2"; shift ;;
            --host=*) export PROCY_HOST_ARG="${1#--host=}" ;;
            -h|--help) usage 0 ;;
            --version) cmd_version; exit 0 ;;
            --) shift; break ;;
            -*) fail "Unknown option: $1 (see procy help)" ;;
            *) break ;;
        esac
        shift
    done
    [ $# -eq 0 ] && usage 1

    local cmd="$1"
    shift
    case "$cmd" in
        login) cmd_login "$@" ;;
        logout) cmd_logout "$@" ;;
        whoami) cmd_whoami "$@" ;;
        orgs) cmd_orgs "$@" ;;
        org) cmd_org "$@" ;;
        version) cmd_version "$@" ;;
        help)
            if [ $# -eq 0 ]; then usage 0; fi
            if is_go_command "$1"; then
                procy_go "$1" --help
            fi
            if is_subcommand "$1"; then
                local target
                target="$(procy_subcommand_path "$1")"
                exec "$target" --help
            fi
            case "$1" in
                login|logout|whoami|orgs|org|version) "cmd_$1" --help ;;
                *) fail "Unknown command: $1 (see procy help)" ;;
            esac
            ;;
        *)
            if is_go_command "$cmd"; then
                procy_go "$cmd" "$@"
            fi
            if [ "$cmd" == status ]; then
                local arg
                for arg in "$@"; do
                    if [ "$arg" == --switches ]; then procy_go status "$@"; fi
                done
            fi
            is_subcommand "$cmd" || fail "Unknown command: ${cmd} (see procy help)"
            local target
            target="$(procy_subcommand_path "$cmd")"
            exec "$target" "$@"
            ;;
    esac
}

main "$@"
