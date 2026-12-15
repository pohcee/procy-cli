#!/bin/bash

# Lists the credentials saved for a Procy client, without their secrets.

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
    cat <<EOT
Usage: $0 <client_name> [--json]
  List the credentials saved for a Procy client: type, username, kind of secret, default and label.
  It never shows a password or key.
  --json      Print the list as JSON.
  -h, --help  Show this help message.
EOT
    exit "$exit_code"
}

# --- Main Script ---
main() {
    local client_name="" json=""
    while [ $# -gt 0 ]; do
        case "$1" in
            -h|--help) usage 0 ;;
            --json) json=1 ;;
            -*) fail "Unknown option: $1" ;;
            *)
                [ -n "$client_name" ] && usage 1 >&2
                client_name="$1"
                ;;
        esac
        shift
    done
    [ -z "$client_name" ] && usage 1 >&2

    # Check for required environment variables (PROCY_*, falling back to legacy RPORT_*)
    procy_require_env

    # Check for required commands
    command -v jq >/dev/null || fail "'jq' is required but not installed. Please install it."
    command -v curl >/dev/null || fail "'curl' is required but not installed. Please install it."

    procy_resolve_client "${client_name}"

    local endpoint="/clients/${PROCY_CLIENT_ID}/credentials"
    local response http_code body
    response=$(procy_api_raw "GET" "$endpoint")
    http_code=$(procy_uint "$(tail -n1 <<<"$response")" 0)
    body=$(sed '$ d' <<<"$response")
    if procy_route_missing "$http_code" "$body"; then
        fail "${PROCY_HOST} does not support 'procy credentials' (it needs a newer Procy server)."
    fi
    [[ "$http_code" -ge 200 && "$http_code" -lt 300 ]] || procy_fail_response "$endpoint" "$http_code" "$body"

    local credentials
    credentials=$(jq '.data // []' <<<"$body" 2>/dev/null) || fail "Unexpected answer from ${PROCY_HOST} for ${endpoint}."
    if [ -n "$json" ]; then
        echo "$credentials"
        return 0
    fi
    if [ "$(jq 'length' <<<"$credentials")" -eq 0 ]; then
        echo "No credentials are saved for client ${client_name}." >&2
        return 0
    fi
    # Control characters (tabs, terminal escapes) are removed from the fields, so @tsv isn't needed, which would
    # double the backslash of DOMAIN\user.
    jq -r '
        ["TYPE", "USERNAME", "SECRET", "DEFAULT", "LABEL"],
        (.[] | [
            .type,
            (if (.domain // "") != "" then .domain + "\\" else "" end) + (.username // ""),
            (.secret_kind // "none" | gsub("_"; " ")),
            (if .default then "yes" else "no" end),
            .label
        ])
        | map(. // "" | gsub("[[:cntrl:]]"; "")) | join("\t")' <<<"$credentials" |
        awk -F'\t' '
            { for (i = 1; i <= 5; i++) { f[NR, i] = $i; if (length($i) > w[i]) w[i] = length($i) } }
            END {
                for (r = 1; r <= NR; r++) {
                    line = ""
                    for (i = 1; i < 5; i++) line = line sprintf("%-" w[i] "s  ", f[r, i])
                    line = line f[r, 5]
                    sub(/ +$/, "", line)
                    print line
                }
            }'
}

main "$@"
