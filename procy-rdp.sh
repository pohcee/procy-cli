#!/bin/bash

# Opens this computer's own remote desktop program on a Procy client, through a tunnel.
# The username is the one of the client's default remote desktop credential, if it has one; saved passwords are not
# used: the remote desktop program asks.

set -euo pipefail

# Source the utility functions
# readlink -f resolves symlinks to find the true script directory
SCRIPT_DIR=$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")
UTILS_FILE="${SCRIPT_DIR}/procy-utils.sh"
if [ ! -f "$UTILS_FILE" ]; then
    echo "Error: Missing procy-utils.sh. It should be in the same directory as the script." >&2
    exit 1
fi
# shellcheck source=procy-utils.sh
source "$UTILS_FILE"

PROCY_TUNNEL="${SCRIPT_DIR}/procy-tunnel.sh"
[ -x "$PROCY_TUNNEL" ] || PROCY_TUNNEL="${PROCY_TUNNEL%.sh}" # scripts copied into a bin dir without .sh

usage() {
    local exit_code="${1:-1}"
    cat <<EOF
Usage: $0 [-u USER] <client_name> [remote_port] [remote_host]
  Open this computer's remote desktop program on a Procy client via tunnel.

  remote_port defaults to 3389. With remote_host, connect through the client to another host reachable on its network.

  -u, --user USER  Sign in as USER (DOMAIN\\USER works too). Default: the username of the client's default remote
                   desktop credential. The remote desktop program asks for the password.
  -h, --help       Show this help message.

  Uses the first one found: Remote Desktop Connection (Windows, also from WSL), FreeRDP, Remmina, KRDC, rdesktop, or
  the app for .rdp files on macOS (Windows App).
EOF
    exit "$exit_code"
}

# The remote desktop program of this computer, or nothing.
find_rdp_program() {
    local program
    for program in mstsc.exe xfreerdp3 xfreerdp remmina krdc rdesktop; do
        if command -v "$program" >/dev/null 2>&1; then
            echo "$program"
            return 0
        fi
    done
    if [ "$(uname -s)" == Darwin ] && command -v open >/dev/null 2>&1; then
        echo open
    fi
}

# The username of the client's default remote desktop credential ("DOMAIN\user" with a domain), or nothing: it only
# saves typing, so a server without credentials or a user who may not list them is no error.
saved_username() {
    local response http_code
    response=$(procy_api_raw "GET" "/clients/${PROCY_CLIENT_ID}/credentials") || exit 1
    http_code=$(procy_uint "$(tail -n1 <<<"$response")" 0)
    [[ "$http_code" -ge 200 && "$http_code" -lt 300 ]] || return 0
    sed '$ d' <<<"$response" | jq -r '
        first(.data[]? | select(.type == "rdp" and .default and (.username // "") != ""))
        | (if (.domain // "") != "" then .domain + "\\" else "" end) + .username' 2>/dev/null || true
}

# An rdp:// address for Remmina and KRDC.
rdp_uri() {
    local user="$1" address="$2"
    [ -n "$user" ] && user="$(urlencode "$user")@"
    printf 'rdp://%s%s' "$user" "$address"
}

open_rdp() {
    local program="$1" user="$2" address="$3"
    case "$program" in
        mstsc.exe)
            # A .rdp file could carry the username, but Windows warns about files from an unknown publisher.
            [ -n "$user" ] && echo "Sign in as: ${user}" >&2
            # Git Bash would turn /v: into a path.
            MSYS2_ARG_CONV_EXCL='*' mstsc.exe "/v:${address}"
            ;;
        xfreerdp3|xfreerdp)
            # In the foreground: it asks for the password and about an unknown certificate in this terminal.
            local args=("/v:${address}" /dynamic-resolution +clipboard)
            [ -n "$user" ] && args+=("/u:${user}")
            "$program" "${args[@]}"
            ;;
        remmina) remmina -c "$(rdp_uri "$user" "$address")" ;;
        krdc) krdc "$(rdp_uri "$user" "$address")" ;;
        rdesktop)
            if [ -n "$user" ]; then rdesktop -u "$user" "$address"; else rdesktop "$address"; fi
            ;;
        open)
            # Not removed here: the app reads it after `open` has returned. It holds no password.
            local file
            file="$(mktemp -d)/procy.rdp"
            {
                printf 'full address:s:%s\r\n' "$address"
                [ -n "$user" ] && printf 'username:s:%s\r\n' "$user"
                printf 'prompt for credentials:i:1\r\n'
            } >"$file"
            open "$file" ||
                fail "No app opens .rdp files. Install Windows App (by Microsoft), or connect to ${address} yourself."
            ;;
    esac
}

# --- Main Script ---
main() {
    local user="" user_given=""
    while [ $# -gt 0 ]; do
        case "$1" in
            -h|--help) usage 0 ;;
            -u|--user)
                [ -n "${2:-}" ] || fail "$1 needs a value."
                user="$2" user_given=1
                shift 2
                ;;
            --user=*) user="${1#--user=}" user_given=1; shift ;;
            --) shift; break ;;
            -*) fail "Unknown option: $1" ;;
            *) break ;;
        esac
    done
    if [ $# -lt 1 ] || [ $# -gt 3 ]; then
        usage 1 >&2
    fi
    local client_name="$1" remote_port="${2:-3389}" remote_host="${3:-}"

    command -v jq >/dev/null || fail "'jq' is required but not installed. Please install it."
    command -v curl >/dev/null || fail "'curl' is required but not installed. Please install it."

    # Before any tunnel is opened
    local program
    program=$(find_rdp_program)
    [ -z "$program" ] && fail "No remote desktop program found on this computer. Install FreeRDP or Remmina, for example."

    procy_require_env
    procy_resolve_client "${client_name}"
    # The client may be in another organization: procy-tunnel must look there too, without asking again.
    if [ "${PROCY_AUTH_SOURCE}" == session ] && [ -n "${PROCY_AUTH_ORG}" ]; then
        export PROCY_ORG="${PROCY_AUTH_ORG}"
    fi

    # The saved username is for the client itself, not for hosts behind it.
    if [ -z "$user_given" ] && [ -z "$remote_host" ]; then
        user=$(saved_username)
    fi
    [[ "$user" == -* || "$user" =~ [[:cntrl:]] ]] && fail "The username '$(procy_printable "$user")' can't be used."

    # With a host, procy-tunnel needs no SSH username.
    local connection address
    connection=$("$PROCY_TUNNEL" "${client_name}" "${remote_port}" "${remote_host:-127.0.0.1}")
    address="${connection/|/:}"

    echo "rdp: connecting to \"${client_name}\" via ${address}" >&2
    open_rdp "$program" "$user" "$address"
}

main "$@"
