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
  echo "Usage: $0 [-d] <source> <destination>"
  echo "  Sync files between local and a remote Procy client using rsync over SSH."
  echo "  -d  Delete files in destination that do not exist in source."
  echo "  -h, --help  Show this help message."
  echo "  Remote path must be specified as <client_name>:<path>"
  echo "  Example: $0 ./local-dir/ client-1:/remote/dir/"
  echo "  Example: $0 -d client-1:/remote/dir/ ./local-dir/"
  exit "$exit_code"
}

DELETE_DEST=0
if [[ "${1:-}" == "--help" ]]; then
  usage 0
fi

while getopts ":dh" opt; do
  case "$opt" in
    d) DELETE_DEST=1 ;;
    h) usage 0 ;;
    *) usage 1 ;;
  esac
done
shift $((OPTIND - 1))

if [ $# -ne 2 ]; then
  usage 1
fi

SRC=$1
DST=$2

# Identify which argument is remote
if [[ "$SRC" == *:* && "$DST" != *:* ]]; then
  # Remote to local sync
  CLIENT_NAME=${SRC%%:*}
  REMOTE_PATH=${SRC#*:}
  LOCAL_PATH=$DST
  REMOTE_TO_LOCAL=1
elif [[ "$DST" == *:* && "$SRC" != *:* ]]; then
  # Local to remote sync
  CLIENT_NAME=${DST%%:*}
  REMOTE_PATH=${DST#*:}
  LOCAL_PATH=$SRC
  REMOTE_TO_LOCAL=0
else
  # Error cases
  if [[ "$SRC" == *:* && "$DST" == *:* ]]; then
    echo "Error: Both source and destination cannot be remote." >&2
  else
    echo "Error: One of source or destination must be remote (e.g., client-name:/path/to/dir)." >&2
  fi
  usage
fi

procy_ssh_target "$CLIENT_NAME" rsync

RSYNC_OPTS=("-a" "--info=progress2")
if [ "$DELETE_DEST" -eq 1 ]; then
  RSYNC_OPTS+=("--delete")
fi
if [ "${VIA[0]}" == connect ]; then
  # VIA: connect, organization, user, host name, ProxyCommand. rsync splits -e into words itself: in "...", a " is
  # written "" and a backslash is itself.
  SSH_USER="${VIA[2]}" SSH_HOST="${VIA[3]}"
  dq='"'
  proxy=${VIA[4]//"$dq"/"$dq$dq"}
  RSYNC_SSH_CMD="ssh -o \"ProxyCommand=${proxy}\" -o HostKeyAlias=${VIA[3]}"
else
  RSYNC_SSH_CMD="ssh -p ${SSH_PORT}"
fi
RSYNC_SSH_CMD+=" -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no -o LogLevel=quiet"
REMOTE_SPEC="${SSH_USER}@${SSH_HOST}:${REMOTE_PATH}"

if [ "$REMOTE_TO_LOCAL" -eq 1 ]; then
  echo "rsync: syncing from ${CLIENT_NAME}:${REMOTE_PATH} to ${LOCAL_PATH}" >&2
  rsync "${RSYNC_OPTS[@]}" -e "${RSYNC_SSH_CMD}" "${REMOTE_SPEC}" "${LOCAL_PATH}"
else
  echo "rsync: syncing from ${LOCAL_PATH} to ${CLIENT_NAME}:${REMOTE_PATH}" >&2
  rsync "${RSYNC_OPTS[@]}" -e "${RSYNC_SSH_CMD}" "${LOCAL_PATH}" "${REMOTE_SPEC}"
fi