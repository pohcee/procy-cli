#!/bin/bash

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
  echo "Usage: $0 <remote> <local_mount_point>"
  echo "  Mount a remote Procy client directory locally via SSHFS."
  echo "  -h, --help  Show this help message."
  echo "  Remote must be specified as <client_name>:/remote/path"
  echo "  Example: $0 client-1:/home/user /mnt/remote"
  exit "$exit_code"
}

main() {
    case "${1:-}" in
        -h|--help)
            usage 0
            ;;
        --) shift ;; # ends the options, for a device whose name begins with "-"
    esac

    if [ $# -ne 2 ]; then
        usage 1
    fi

    local remote_spec="$1"
    local local_mount_point="$2"

    if ! [[ "$remote_spec" == *:* ]]; then
        echo "Error: Remote must be in the format <client_name>:/remote/path" >&2
      usage 1
    fi

    local client_name="${remote_spec%%:*}"
    local remote_path="${remote_spec#*:}"

    if [ ! -d "$local_mount_point" ]; then
        echo "Error: Local mount point '$local_mount_point' is not a directory or does not exist." >&2
        exit 1
    fi

    procy_ssh_target "$client_name" sshfs
    local sshfs_opts=()
    if [ "${VIA[0]}" == connect ]; then
        # VIA: connect, organization, user, host name, ProxyCommand. sshfs splits -o at commas; a backslash escapes.
        local bs="\\" proxy="${VIA[4]}"
        proxy="${proxy//"$bs"/"$bs$bs"}"
        SSH_USER="${VIA[2]}" SSH_HOST="${VIA[3]}"
        sshfs_opts=("-o" "ProxyCommand=${proxy//,/"$bs,"}" "-o" "HostKeyAlias=${VIA[3]}")
    else
        sshfs_opts=("-p" "$SSH_PORT")
    fi
    sshfs_opts+=("-o" "UserKnownHostsFile=/dev/null" "-o" "StrictHostKeyChecking=no" "-o" "LogLevel=quiet" "-o" "reconnect" "-o" "ServerAliveInterval=15")
    local remote_fs_spec="${SSH_USER}@${SSH_HOST}:${remote_path}"

    echo "sshfs: mounting ${client_name}:${remote_path} to ${local_mount_point}" >&2
    sshfs "${sshfs_opts[@]}" "${remote_fs_spec}" "${local_mount_point}"
}

main "$@"
