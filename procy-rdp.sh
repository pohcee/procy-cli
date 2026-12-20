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
  Open this computer's remote desktop program on a Procy client, through a random port of this computer that
  procy forward listens on while it runs (no port on the server). On a Procy server too old for that, through a
  tunnel open to this computer's address only. PROCY_END_TO_END=1: only if encrypted to the device.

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

# --- The forward ---
#
# The remote desktop program connects to 127.0.0.1:PORT, a random port of this computer where `procy-drive forward`
# listens while it runs: no port is opened on the server. Only without the program for this computer, or on a server
# too old for it, a tunnel for this computer's address is used, as before.

FORWARD_PID=""
FORWARD_DIR=""

stop_forward() {
    if [ -n "$FORWARD_PID" ]; then
        kill "$FORWARD_PID" 2>/dev/null || true
        wait "$FORWARD_PID" 2>/dev/null || true
        FORWARD_PID=""
    fi
    [ -n "$FORWARD_DIR" ] && rm -rf "$FORWARD_DIR"
    FORWARD_DIR=""
}

# start_forward TARGET: sets FORWARD_ADDRESS to 127.0.0.1:PORT, or to nothing when a tunnel is to be used.
# TARGET is [HOST:]PORT behind the client. Fails when the connection is refused: then nothing else is tried.
start_forward() {
    local target="$1" program errors rc=0 why port=""
    FORWARD_ADDRESS=""
    errors="$(mktemp)"
    program="$(procy_go_program 2>"$errors")" || rc=$?
    if [ "$rc" -ne 0 ]; then
        why="$(sed -n 's/^❌ Error: //p' "$errors" | tail -n1)"
        rm -f "$errors"
    else
        rm -f "$errors"
        FORWARD_DIR="$(mktemp -d)"
        mkfifo "${FORWARD_DIR}/port"
        trap stop_forward EXIT
        trap 'exit 130' INT TERM
        "$program" forward --local 0 --print-port --scheme rdp -- "${PROCY_CLIENT_ID}" "$target" >"${FORWARD_DIR}/port" &
        FORWARD_PID=$!
        exec 4<"${FORWARD_DIR}/port"
        IFS= read -r port <&4 || port=""
        if [[ "$port" =~ ^[0-9]{1,5}$ ]]; then
            FORWARD_ADDRESS="127.0.0.1:${port}"
            return 0
        fi
        wait "$FORWARD_PID" || rc=$?
        FORWARD_PID=""
        # refused (2), not encrypted under --end-to-end (4), an error (1): the forward has said why
        [ "$rc" -eq 2 ] && fail_with 2 "Can't connect to the remote desktop of the client."
        [ "$rc" -eq 3 ] || fail "Can't connect to the remote desktop of the client."
        why="This Procy server can't connect through a sign-in yet."
    fi
    procy_end_to_end && fail "${why} PROCY_END_TO_END is set, so no tunnel is used."
    printf '%s; using a tunnel.\n' "${why%.}" >&2
    # for procy-tunnel: if public ports refuse its tunnel, there is no other way
    export PROCY_TUNNEL_FALLBACK=1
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

    local target="$remote_port"
    if [ -n "$remote_host" ]; then
        target="${remote_host}:${remote_port}"
        [[ "$remote_host" == *:* ]] && target="[${remote_host}]:${remote_port}"
    fi
    start_forward "$target"
    if [ -n "$FORWARD_ADDRESS" ]; then
        open_rdp "$program" "$user" "$FORWARD_ADDRESS"
        if [ "$program" == open ]; then
            # The app reads the file after `open` has returned, and its session needs the forward.
            echo "rdp: the connection to \"${client_name}\" stays open until Ctrl+C." >&2
            wait "$FORWARD_PID" || true
            FORWARD_PID=""
        fi
        stop_forward
        return 0
    fi

    # With a host, procy-tunnel needs no SSH username.
    local connection address
    connection=$("$PROCY_TUNNEL" "${client_name}" "${remote_port}" "${remote_host:-127.0.0.1}")
    address="${connection/|/:}"

    echo "rdp: connecting to \"${client_name}\" via ${address}" >&2
    open_rdp "$program" "$user" "$address"
}

main "$@"
