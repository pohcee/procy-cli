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

VERBOSE=0

usage() {
  local exit_code="${1:-1}"
  echo "Usage: $0 [-v|--verbose] [-h|--help] [--] clientName [command]"
  echo "  Open an SSH session (or run a command) on a Procy client, through procy connect (no port on the server)."
  echo "  On a Procy server too old for that, through a tunnel open to this computer's address only."
  echo "  PROCY_END_TO_END=1: only if encrypted from this computer to the device."
  echo "  -v, --verbose  Show verbose diagnostics."
  echo "  -h, --help     Show this help message."
  exit "$exit_code"
}

# Parse flags
while [[ $# -gt 0 ]]; do
  case $1 in
    -v|--verbose)
      VERBOSE=1
      shift
      ;;
    -h|--help)
      usage 0
      ;;
    --)
      shift
      break
      ;;
    *)
      break
      ;;
  esac
done

if [ $# -lt 1 ]; then
  usage 1
fi

clientName=$1
shift

# The options of ssh that are the same either way. Host keys aren't checked, as before.
SSH_OPTS=(-o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no)
if [ $VERBOSE -eq 1 ]; then SSH_OPTS+=(-o LogLevel=verbose); else SSH_OPTS+=(-o LogLevel=quiet); fi

# capture STEP COMMAND [ARGS]: runs it with its output in CAPTURED. Its stderr is kept apart: passed on when it
# succeeds (e.g. the organization a client was found in), shown as the root cause when it fails, and then this script
# ends. Its messages that it is trying again come at once, through file descriptor 3. STEP is via (how to reach the
# device: no tunnel was tried, so only the reason is said, with the exit status of procy connect: 2 refused, 4 not
# encrypted under PROCY_END_TO_END) or tunnel (stdout starts with the line release tooling matches; exit 1,
# or 2 when the server, the device or the organization's public ports refused it).
CAPTURE_ERR=$(mktemp)
trap 'rm -f "$CAPTURE_ERR"' EXIT
exec 3>&2
capture() {
  local step="$1" code=0 output
  shift
  CAPTURED=$(PROCY_NOTICE_FD=3 "$@" 2>"$CAPTURE_ERR") || code=$?
  if [ "$code" -eq 0 ]; then
    [ -s "$CAPTURE_ERR" ] && cat "$CAPTURE_ERR" >&2
    return 0
  fi
  output="${CAPTURED}${CAPTURED:+$'\n'}$(cat "$CAPTURE_ERR")"
  [ "$step" == tunnel ] && echo "Error: Failed to establish tunnel for client '$clientName'"
  if [ $VERBOSE -eq 1 ]; then
    echo "[verbose] $(basename "$1") exit code: $code"
    echo "[verbose] $(basename "$1") output: $output"
  else
    ROOT_CAUSE=$(printf '%s\n' "$output" | grep 'Error:' | tail -n1)
    if [ -z "$ROOT_CAUSE" ]; then
      ROOT_CAUSE=$(printf '%s\n' "$output" | sed '/^[[:space:]]*$/d' | tail -n1)
    fi
    [ -n "$ROOT_CAUSE" ] && echo "$ROOT_CAUSE"
  fi
  if [ "$step" == via ] || [ "$code" -eq 2 ]; then exit "$code"; fi
  exit 1
}

[ $VERBOSE -eq 1 ] && echo "[verbose] Connecting to client: $clientName"
capture via procy_ssh_via "$clientName" ssh
procy_read_via "$CAPTURED"

if [ "${VIA[0]}" == connect ]; then
  # VIA: connect, organization, user, host name, ProxyCommand
  [ $VERBOSE -eq 1 ] && echo "[verbose] ProxyCommand: ${VIA[4]}"
  # shellcheck disable=SC2029 # the command is the user's, for the remote shell
  exec ssh -o "ProxyCommand=${VIA[4]}" -o "HostKeyAlias=${VIA[3]}" "${SSH_OPTS[@]}" "${VIA[2]}@${VIA[3]}" "$@"
fi

# A server too old for connections through a sign-in: a tunnel for this computer's address, as before.
[ -n "${VIA[1]:-}" ] && export PROCY_ORG="${VIA[1]}"
[ $VERBOSE -eq 1 ] && echo "[verbose] Getting tunnel for client: $clientName"
capture tunnel "$PROCY_TUNNEL" "$clientName"
SSH_CONN="$CAPTURED"

[ $VERBOSE -eq 1 ] && echo "[verbose] Tunnel established: $SSH_CONN"

IFS='|' read -r -a SSH_DETAILS <<<"$SSH_CONN"
SSH_PATH=ssh://${SSH_DETAILS[0]}@${SSH_DETAILS[1]}:${SSH_DETAILS[2]}

[ $VERBOSE -eq 1 ] && echo "[verbose] SSH path: $SSH_PATH"
[ $VERBOSE -eq 1 ] && echo "[verbose] User: ${SSH_DETAILS[0]}, Host: ${SSH_DETAILS[1]}, Port: ${SSH_DETAILS[2]}"

echo ssh: connecting to "$clientName" via "$SSH_PATH" >&2
# Since the host/port is reused for the tunnel, we skip host checks
# shellcheck disable=SC2029 # the command is the user's, for the remote shell
ssh "${SSH_OPTS[@]}" "$SSH_PATH" "$@"
