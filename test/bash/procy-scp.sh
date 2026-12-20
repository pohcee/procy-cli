#!/bin/bash

set -e

# readlink -f resolves symlinks to find the true script directory
SCRIPT_DIR=$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")
UTILS_FILE="${SCRIPT_DIR}/procy-utils.sh"
if [ ! -f "$UTILS_FILE" ]; then
    echo "Error: Missing procy-utils.sh. It should be in the same directory as the script." >&2
    exit 1
fi
# shellcheck source=procy-utils.sh
source "$UTILS_FILE"

# procy-tunnel is called from this script's own directory (symlinks resolved), so it works whichever
# command names (procy-* or the legacy rport-*) are on PATH.
PROCY_TUNNEL="$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/procy-tunnel.sh"
[ -x "$PROCY_TUNNEL" ] || PROCY_TUNNEL="${PROCY_TUNNEL%.sh}"   # scripts copied into a bin dir without .sh
[ -x "$PROCY_TUNNEL" ] || PROCY_TUNNEL=procy-tunnel           # else whatever is on PATH
 

# procy_ssh_target DEVICE SCHEME: sets VIA to how SSH reaches the device (procy_ssh_via): through connect, else on a
# server too old for it through a tunnel, as before, with SSH_USER, SSH_HOST and SSH_PORT.
procy_ssh_target() {
  local client="$1" output
  output=$(procy_ssh_via "$client" "$2") || exit $? # 2 refused, 4 not encrypted under PROCY_END_TO_END
  procy_read_via "$output"
  [ "${VIA[0]}" == connect ] && return 0
  [ -n "${VIA[1]:-}" ] && export PROCY_ORG="${VIA[1]}"
  # procy-tunnel <client_name> returns "user|host|port"
  local conn
  conn=$("$PROCY_TUNNEL" "$client") || exit $?
  if [ -z "$conn" ]; then
    echo "Error: Failed to create tunnel for client '$client'." >&2
    exit 1
  fi
  IFS='|' read -r SSH_USER SSH_HOST SSH_PORT _ <<<"$conn"
}

# Function to print usage and exit
usage() {
  local exit_code="${1:-1}"
  echo "Usage: $0 <source> <destination>"
  echo "  Copy files between local and a remote Procy client."
  echo "  -h, --help  Show this help message."
  echo "  Remote path must be specified as <client_name>:<path>"
  echo "  Example: $0 local.txt client-1:/remote/path/local.txt"
  echo "  Example: $0 client-1:/remote/path/file.txt /local/path/"
  exit "$exit_code"
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
  usage 0
fi
[ "${1:-}" == "--" ] && shift # ends the options, for a device whose name begins with "-"

if [ $# -ne 2 ]; then
  usage 1
fi

SRC=$1
DST=$2

# Identify which argument is remote
if [[ "$SRC" == *:* && "$DST" != *:* ]]; then
  # Remote to local copy
  CLIENT_NAME=${SRC%%:*}
  REMOTE_PATH=${SRC#*:}
  LOCAL_PATH=$DST
  REMOTE_TO_LOCAL=1
elif [[ "$DST" == *:* && "$SRC" != *:* ]]; then
  # Local to remote copy
  CLIENT_NAME=${DST%%:*}
  REMOTE_PATH=${DST#*:}
  LOCAL_PATH=$SRC
  REMOTE_TO_LOCAL=0
else
  # Error cases
  if [[ "$SRC" == *:* && "$DST" == *:* ]]; then
    echo "Error: Both source and destination cannot be remote." >&2
  else
    echo "Error: One of source or destination must be remote (e.g., client-name:/path/to/file)." >&2
  fi
  usage
fi

procy_ssh_target "$CLIENT_NAME" scp
if [ "${VIA[0]}" == connect ]; then
  # VIA: connect, organization, user, host name, ProxyCommand
  SCP_OPTS=("-r" "-o" "ProxyCommand=${VIA[4]}" "-o" "HostKeyAlias=${VIA[3]}")
  SSH_USER="${VIA[2]}" SSH_HOST="${VIA[3]}"
else
  SCP_OPTS=("-r" "-P" "$SSH_PORT")
fi
SCP_OPTS+=("-o" "UserKnownHostsFile=/dev/null" "-o" "StrictHostKeyChecking=no" "-o" "LogLevel=quiet")
REMOTE_SPEC="${SSH_USER}@${SSH_HOST}:${REMOTE_PATH}"

if [ "$REMOTE_TO_LOCAL" -eq 1 ]; then
  echo "scp: copying from ${CLIENT_NAME}:${REMOTE_PATH} to ${LOCAL_PATH}" >&2
  scp "${SCP_OPTS[@]}" "${REMOTE_SPEC}" "${LOCAL_PATH}"
else
  echo "scp: copying from ${LOCAL_PATH} to ${CLIENT_NAME}:${REMOTE_PATH}" >&2
  scp "${SCP_OPTS[@]}" "${LOCAL_PATH}" "${REMOTE_SPEC}"
fi
