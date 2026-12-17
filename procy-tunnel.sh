#!/bin/bash

# Creates or reuses a tunnel for a given Procy client.
#
# With no remote_host, creates an SSH tunnel to the client itself.
# On success, it prints the connection details pipe-separated:
# <ssh-user>|<tunnel-host>|<tunnel-port>
#
# With remote_host, forwards through the client to another host reachable
# on the client's network (e.g. a device on its LAN).
# On success, it prints the connection details pipe-separated:
# <tunnel-host>|<tunnel-port>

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

usage() {
    local exit_code="${1:-1}"
    cat <<EOF
Usage: $0 <client_name> [remote_port] [remote_host]
  Create or reuse a tunnel for a Procy client.

  With no remote_host, creates an SSH tunnel to the client itself:
    prints: <ssh-user>|<tunnel-host>|<tunnel-port>

  With remote_host, forwards through the client to another host reachable
  on the client's network (e.g. a device on its LAN):
    prints: <tunnel-host>|<tunnel-port>

  remote_port defaults to 22. For 3389 (remote desktop) no SSH username is
  needed, and <ssh-user> is empty.
  -h, --help  Show this help message.
EOF
    exit "$exit_code"
}

# Find an existing tunnel to the given port of the remote host, or of the client itself if none is given. Only a
# tunnel that lets my_ip in and isn't open to everyone counts: any other would turn the caller away, or leave the
# device open to more people than the caller expects. Prints the tunnel's JSON object, or nothing if not found.
find_tunnel() {
    local client_info_json="$1"
    local remote_port="$2"
    local remote_host="$3"
    local my_ip="$4"

    jq -c --arg remote_host "${remote_host}" --argjson remote_port "${remote_port}" --arg my_ip "${my_ip}" '
        # An IPv4 address as a number, or null for anything else.
        def ipv4: split(".") | if length == 4 and all(.[]; test("^[0-9]{1,3}$") and tonumber <= 255)
            then reduce .[] as $n (0; . * 256 + ($n | tonumber)) else null end;
        def entries: (.acl // "") | split(",") | map(gsub("^\\s+|\\s+$"; "")) | map(select(. != ""));
        def open_to_all: entries | length == 0 or any(.[]; . == "0.0.0.0/0" or . == "::/0" or . == "0.0.0.0" or . == "::");
        def lets_in($ip): any(entries[]; . == $ip or (split("/") as $e
            | ($e[0] | ipv4) as $network | ($ip | ipv4) as $address | ($e[1] // "32") as $bits
            | $network != null and $address != null and ($bits | test("^[0-9]{1,2}$")) and ($bits | tonumber) <= 32
            and (pow(2; 32 - ($bits | tonumber)) as $size | ($network / $size | floor) == ($address / $size | floor))));
        def to_host: if $remote_host != "" then .rhost == $remote_host
            else (.rhost // "" | ascii_downcase) as $h | any("", "localhost", "127.0.0.1", "::1", "0.0.0.0"; . == $h) end;
        first(.data.tunnels[]? | select((.rport | tonumber?) == $remote_port and to_host
            and (open_to_all | not) and lets_in($my_ip))) // empty' <<<"${client_info_json}"
}

# Whether the text is an IPv4 or IPv6 address (and not, say, the page of a hotel's network).
is_ip_address() {
    local n='(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])'
    local ipv4="^${n}\\.${n}\\.${n}\\.${n}\$"
    local ipv6='^([0-9A-Fa-f]{0,4}:){2,7}[0-9A-Fa-f]{0,4}$'
    [[ "$1" =~ $ipv4 || "$1" =~ $ipv6 ]]
}

# Print this computer's public IP address: only connections from it are let into the tunnel.
public_ip() {
    local try rc ip why
    for try in 1 2 3; do
        rc=0
        ip=$(curl -s -f --connect-timeout 5 --max-time 8 https://checkip.amazonaws.com) || rc=$?
        ip="${ip%$'\r'}"
        if [ "$rc" -ne 0 ]; then
            why="curl error ${rc}"
        elif is_ip_address "$ip"; then
            echo "$ip"
            return 0
        else
            why="the answer is not an IP address"
        fi
        # 22 is an HTTP error; anything else that won't pass (a certificate that isn't trusted) ends it
        [ "$rc" -eq 0 ] || [ "$rc" -eq 22 ] || procy_curl_transient "$rc" || break
        [ "$try" -eq 3 ] && break
        procy_notice "could not look up the public IP address (${why}); trying again ($((try + 1)) of 3)..."
        procy_retry_pause "$try"
    done
    fail "Could not determine public IP address, which the tunnel is limited to: no usable answer from checkip.amazonaws.com (${why})."
}

# Whether a request with this curl exit status and HTTP status may have been carried out although it failed.
request_unclear() {
    procy_curl_transient "$1" && return 0
    case "$2" in
        502|503|504) return 0 ;;
        *) return 1 ;;
    esac
}

# --- Main Script ---
main() {
    case "${1:-}" in
        -h|--help)
            usage 0
            ;;
    esac

    if [ $# -lt 1 ] || [ $# -gt 3 ]; then
        usage 1 >&2
    fi
    local client_name="$1"
    local remote_port="${2:-22}"
    local remote_host="${3:-}"

    [[ "${remote_port}" =~ ^[0-9]+$ ]] || fail "Invalid remote_port '${remote_port}': must be an integer between 1 and 65535."
    [ "${remote_port}" -ge 1 ] && [ "${remote_port}" -le 65535 ] || fail "Invalid remote_port '${remote_port}': must be between 1 and 65535."

    # Check for required environment variables (PROCY_*, falling back to legacy RPORT_*)
    procy_require_env

    # Check for required commands
    command -v jq >/dev/null || fail "'jq' is required but not installed. Please install it."
    command -v curl >/dev/null || fail "'curl' is required but not installed. Please install it."


    # 1. Get the client id from the name
    # (in this shell: with a session, a client found in another organization switches the credentials to it)
    procy_resolve_client "${client_name}"
    local client_id="${PROCY_CLIENT_ID}"

    # 2. Get client info and check connection state
    local client_info_json
    client_info_json=$(procy_api "GET" "/clients/${client_id}")
    [ "$(echo "${client_info_json}" | jq -r '.data.connection_state')" != "connected" ] && fail "Client ${client_name} is not connected."

    # 3. Get the SSH username (only needed when tunneling to the client itself, and not for its remote desktop)
    local ssh_user=""
    if [ -z "${remote_host}" ] && [ "${remote_port}" -ne 3389 ]; then
        ssh_user=$(procy_get_client_ssh_username "${client_id}" "${client_name}")
    fi

    # 4. Determine the tunnel target: the client itself (scheme=ssh) or a host
    # reachable through it (scheme=other, or rdp), and the matching idle timeout.
    local scheme="ssh"
    [ "${remote_port}" -eq 3389 ] && scheme="rdp" # so Procy offers to connect to it
    local remote_param="${remote_port}"
    local idle_timeout_minutes=5
    if [ -n "${remote_host}" ]; then
        [ "${remote_port}" -eq 3389 ] || scheme="other"
        remote_param="${remote_host}:${remote_port}"
        idle_timeout_minutes=60
    fi

    # 5. Check for an existing matching tunnel or create a new one
    local my_ip tunnel_info_json
    my_ip=$(public_ip)
    tunnel_info_json=$(find_tunnel "${client_info_json}" "${remote_port}" "${remote_host}" "${my_ip}")
    if [ -z "${tunnel_info_json}" ]; then
        local endpoint
        endpoint="/clients/${client_id}/tunnels?remote=$(urlencode "${remote_param}")&scheme=${scheme}&acl=${my_ip}&idle-timeout-minutes=${idle_timeout_minutes}&protocol=tcp"
        local tunnel_response_raw http_code tunnel_response rc try why
        for try in 1 2; do
            rc=0
            tunnel_response_raw=$(procy_curl "PUT" "${PROCY_URL_ROOT}${endpoint}" "${PROCY_AUTH_TYPE}" "${PROCY_AUTH_SECRET}") || rc=$?
            http_code=$(procy_uint "$(tail -n1 <<<"$tunnel_response_raw")" 0)
            tunnel_response=$(sed '$ d' <<<"$tunnel_response_raw")
            if [ "$try" -eq 2 ] || ! request_unclear "$rc" "$http_code"; then
                break
            fi

            # The server may have created the tunnel all the same: look before asking for it once more.
            why="HTTP ${http_code}"
            [ "$rc" -ne 0 ] && why="curl error ${rc}"
            procy_notice "no clear answer when creating the tunnel (${why}); checking whether it exists..."
            procy_retry_pause 3
            client_info_json=$(procy_api "GET" "/clients/${client_id}")
            tunnel_info_json=$(find_tunnel "${client_info_json}" "${remote_port}" "${remote_host}" "${my_ip}")
            [ -n "${tunnel_info_json}" ] && break
        done
    fi
    if [ -z "${tunnel_info_json}" ]; then
        [ "$rc" -ne 0 ] && fail "Cannot reach ${PROCY_HOST} to create a tunnel (curl error ${rc})."
        procy_check_fatal_status "$http_code"

        # If tunnel already exists, fetch it instead of treating it as an error
        if [ "$http_code" -eq 400 ] && echo "${tunnel_response}" | jq -e '.errors[] | select(.code == "ERR_CODE_TUNNEL_TO_PORT_EXIST")' >/dev/null 2>&1; then
            # Tunnel already exists, fetch fresh client info and get the tunnel
            client_info_json=$(procy_api "GET" "/clients/${client_id}")
            tunnel_info_json=$(find_tunnel "${client_info_json}" "${remote_port}" "${remote_host}" "${my_ip}")
            [ -z "${tunnel_info_json}" ] && fail "Tunnel to ${remote_param} exists but could not retrieve its details."
        elif [ "$http_code" -lt 200 ] || [ "$http_code" -ge 300 ]; then
            local err_msg
            err_msg=$(procy_printable "$(procy_error_text "${tunnel_response}")")
            fail "Failed to create tunnel for ${client_name}: HTTP ${http_code} - ${err_msg}"
        else
            tunnel_info_json=$(jq -e '.data | objects' <<<"${tunnel_response}" 2>/dev/null) || fail "Unexpected answer from ${PROCY_HOST} when creating a tunnel."
        fi
    fi
    local lport tunnel_host
    lport=$(echo "${tunnel_info_json}" | jq -r '.lport')
    # On a cluster the tunnel listens on the node holding the device (tunnel_host), not on the API host behind the
    # load balancer; a standalone server leaves tunnel_host empty, so fall back to the API host (PROCY_HOST).
    tunnel_host=$(echo "${tunnel_info_json}" | jq -r '.tunnel_host // empty')
    [ -z "${tunnel_host}" ] && tunnel_host="${PROCY_HOST}"

    # 6. Print the connection details for other scripts to use
    if [ -n "${remote_host}" ]; then
        echo "${tunnel_host}|${lport}"
    else
        echo "${ssh_user}|${tunnel_host}|${lport}"
    fi
}

main "$@"