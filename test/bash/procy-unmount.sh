#!/bin/bash

# Unmaps a drive of procy mount.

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

usage() {
    cat <<'EOT'
Usage: procy unmount [options] WHERE|DEVICE:FOLDER
       procy unmount [options] --all

Waits until all changes are saved on the device.

Options:
  --now       Do not wait: what is not saved stays on this computer until the drive is mapped again.
  --forget    Also delete what is kept for the drive on this computer, and do not map it at sign-in any more.
  --all       All drives.
EOT
}

case "${1:-}" in
    -h | --help)
        usage
        exit 0
        ;;
esac
procy_drive unmount "$@"
